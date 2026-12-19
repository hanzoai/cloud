package workflow

// reservation_gate.go — enforces active exclusive fleet machine reservations on
// BOTH gpu-jobs enqueue (POST /v1/workflow/namespaces/gpu-jobs/activities) and
// worker claim (POST /v1/workflow/namespaces/gpu-jobs/activities/claim).
//
// Asks compute over the internal ZAP plane (client/compute.ComputeReservationCheck),
// which runs the single shared checkJobAdmission predicate used by /v1/fleet/jobs.
// Thus pre-queued shared or lower-priority jobs can never start on a reserved
// machine and contaminate an exclusive window.

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"

	"io"
	"net/http"
	"strconv"
	"strings"

	"hanzo.ai/cloud/client"
	computepeer "hanzo.ai/cloud/client/compute"
	"hanzo.ai/cloud/sdk"
	tasksauth "hanzo.ai/tasks/pkg/auth"
)

const (
	gpuJobsActivitiesPath = "/v1/workflow/namespaces/gpu-jobs/activities"
	gpuJobsClaimPath      = "/v1/workflow/namespaces/gpu-jobs/activities/claim"
)

type reservationCheck func(context.Context, *client.FleetReservationCheckIn) (*client.FleetReservationCheckOut, error)

func reservationGate(next http.Handler) http.Handler {
	return checkedFleetRequests(next, computepeer.ComputeReservationCheck)
}

func checkedFleetRequests(next http.Handler, check reservationCheck) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		isClaim := r.URL.Path == gpuJobsClaimPath
		isEnqueue := r.URL.Path == gpuJobsActivitiesPath
		if !isClaim && !isEnqueue {
			next.ServeHTTP(w, r)
			return
		}
		org := tasksauth.OrgID(r.Context())
		if org == "" {
			http.Error(w, "fleet organization required", http.StatusForbidden)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxInput+1))
		_ = r.Body.Close()
		if len(raw) > maxInput {
			http.Error(w, "fleet request too large", 413)
			return
		}
		if err != nil || !json.Valid(raw) {
			http.Error(w, "invalid fleet request", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))

		var poll struct{ TaskQueue, Identity string }
		if json.Unmarshal(raw, &poll) != nil || strings.Contains(poll.TaskQueue, "@") {
			http.Error(w, "invalid fleet queue", 400)
			return
		}
		in := buildReservationCheckIn(r, raw, isClaim)
		requested := in.ReservationID
		if isClaim {
			if normalizeNodeName(poll.Identity) == "" || strings.TrimSpace(poll.TaskQueue) == "" {
				http.Error(w, "worker identity and queue required", 400)
				return
			}
			// Always resolve the active lease from compute, never trust a poller's ID.
			in.ReservationID = ""
		} else if requested != "" && in.Target == "" {
			http.Error(w, "reservation requires a target", 400)
			return
		}
		if in.Target == "" && !in.WhenIdleOnly {
			next.ServeHTTP(w, r)
			return
		}

		out, err := check(cloud.For(r.Context(), org), in)
		if err != nil || out == nil {
			w.Header().Set("Retry-After", "2")
			http.Error(w, "fleet reservation check unavailable", http.StatusServiceUnavailable)
			return
		}
		if isClaim {
			identity := normalizeNodeName(poll.Identity)
			if identity != in.Target {
				if out.Reserved {
					w.WriteHeader(204)
					return
				}
				out, err = check(cloud.For(r.Context(), org), &client.FleetReservationCheckIn{Target: identity, CallerUser: in.CallerUser})
				if err != nil || out == nil {
					http.Error(w, "fleet reservation check unavailable", 503)
					return
				}
				if out.Reserved {
					w.WriteHeader(204)
					return
				}
			}
			if requested != "" && (!out.Reserved || len(out.BlockingIDs) != 1 || out.BlockingIDs[0] != requested) {
				w.WriteHeader(204)
				return
			}
			// Route the worker's normal pinned poll to the lease-specific queue.
			// Older pinned jobs remain queued until release. Shared polls stay idle.
			if out.Reserved && len(out.BlockingIDs) == 1 && poll.TaskQueue == "gpu:"+identity {
				setLeaseQueue(r, raw, identity, out.BlockingIDs[0])
				next.ServeHTTP(w, r)
				return
			}
		} else if !out.Reserved && requested != "" {
			setLeaseQueue(r, raw, in.Target, requested)
		}
		if !out.Reserved {
			if isClaim {
				setLeaseQueue(r, raw, "", "")
			}
			next.ServeHTTP(w, r)
			return
		}

		if out.RetryAfterSeconds > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(out.RetryAfterSeconds))
		}
		if len(out.BlockingIDs) > 0 {
			w.Header().Set("X-Fleet-Reservation-Id", strings.Join(out.BlockingIDs, ","))
		}
		if out.EarliestAvailableAt != "" {
			w.Header().Set("X-Fleet-Reserved-Until", out.EarliestAvailableAt)
		}
		if isClaim {
			// 204 No Content is the standard worker poll answer meaning "no
			// claimable job for you right now" — keeps workers cleanly idle
			// until the active exclusive reservation expires or is released.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":                     http.StatusConflict,
			"error":                    "target_reserved",
			"blocking_reservation_ids": out.BlockingIDs,
			"conflicting_targets":      out.Targets,
			"earliest_available_at":    out.EarliestAvailableAt,
			"retry_after_seconds":      out.RetryAfterSeconds,
		})
	})
}

func buildReservationCheckIn(r *http.Request, raw []byte, isClaim bool) *client.FleetReservationCheckIn {
	user := tasksauth.UserID(r.Context())

	hdrResID := strings.TrimSpace(r.Header.Get("X-Fleet-Reservation-Id"))

	if isClaim {
		var body struct {
			TaskQueue     string `json:"taskQueue"`
			Identity      string `json:"identity"`
			ReservationID string `json:"reservation_id"`
		}
		_ = json.Unmarshal(raw, &body)
		target := parseQueueNode(body.TaskQueue)
		if target == "" {
			target = normalizeNodeName(body.Identity)
			body.ReservationID = ""
			hdrResID = "" // shared work never consumes an exclusive lease
		}
		return &client.FleetReservationCheckIn{
			Target:        target,
			ReservationID: cmp.Or(strings.TrimSpace(body.ReservationID), hdrResID),
			CallerUser:    user,
		}
	}

	var body struct {
		TaskQueue     string `json:"taskQueue"`
		ReservationID string `json:"reservation_id"`
		WhenIdleOnly  bool   `json:"when_idle_only"`
		Input         struct {
			Target        string `json:"target"`
			ReservationID string `json:"reservation_id"`
			WhenIdleOnly  bool   `json:"when_idle_only"`
		} `json:"input"`
	}
	_ = json.Unmarshal(raw, &body)
	target := parseQueueNode(body.TaskQueue)
	if target == "" {
		target = normalizeNodeName(body.Input.Target)
	}
	return &client.FleetReservationCheckIn{
		Target:        target,
		ReservationID: cmp.Or(strings.TrimSpace(body.ReservationID), strings.TrimSpace(body.Input.ReservationID), hdrResID),
		CallerUser:    user,

		WhenIdleOnly: body.WhenIdleOnly || body.Input.WhenIdleOnly,
	}
}

// parseQueueNode extracts a specific machine name from gpu-jobs task queues:
//   - "gpu:dgx"       -> "dgx"
//   - "queue:dgx.p2"  -> "dgx"
//   - "queue:any.p2"  -> ""
//   - "gpu-jobs"      -> ""
func parseQueueNode(taskQueue string) string {
	q := strings.ToLower(strings.TrimSpace(taskQueue))
	if q == "" || q == laneNS || q == "shared" {
		return ""
	}
	if node, ok := strings.CutPrefix(q, "hanzod:"); ok {
		return normalizeNodeName(node)
	}
	if node, ok := strings.CutPrefix(q, "gpu:"); ok {
		return normalizeNodeName(node)
	}
	if rest, ok := strings.CutPrefix(q, "queue:"); ok {
		node, _, _ := strings.Cut(rest, ".")
		return normalizeNodeName(node)
	}
	return ""
}

func normalizeNodeName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "gpu:")
	if s == "" || s == "any" || s == "shared" || s == laneNS {
		return ""
	}
	return s
}

func setLeaseQueue(r *http.Request, raw []byte, target, id string) {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if id != "" {
		for key := range fields {
			if strings.EqualFold(key, "taskQueue") {
				delete(fields, key)
			}
		}
		fields["taskQueue"], _ = json.Marshal("gpu:" + target + "@" + id)
	}
	// Do not hold a lease decision across a long poll.
	for key := range fields {
		if strings.EqualFold(key, "waitSeconds") {
			delete(fields, key)
		}
	}
	data, _ := json.Marshal(fields)
	r.Body = io.NopCloser(bytes.NewReader(data))
	r.ContentLength = int64(len(data))
}
