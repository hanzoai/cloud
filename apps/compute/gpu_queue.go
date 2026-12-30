// gpu_queue.go — The ONE canonical GPU queue implementation (namespace "gpu",
// with rolling-upgrade compatibility folding legacy "gpu-jobs" reads/cancels).
//
// Serves /v1/gpus/queue*, /v1/gpus/run, /v1/gpus/:id/run, and backs the thin
// /v1/compute/fleet/jobs* aliases in fleet.go with zero duplication.

package compute

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/workflow"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
	tasks "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

const (
	defaultJobTimeoutSecs = 3600
	maxJobTimeoutSecs     = 14400
	defaultJobHeartbeat   = 2 * time.Minute
	defaultJobWaitWindow  = 7 * 24 * time.Hour
	maxJobAttempts        = 10
)

// gpuQueueFilter narrows GET /v1/gpus/queue within the caller's validated tenant org.
type gpuQueueFilter struct {
	// GPU selects one GPU or device's lane: "<device_id>:<index>", "<device_id>",
	// "gpu:<device_id>", or "shared" for the any-GPU lane.
	GPU string `json:"gpu"`
	// DeviceID selects jobs targeted at or claimed by one device id ("dev_...").
	DeviceID string `json:"device_id"`
	// Status selects one lifecycle state: queued, running, stalled, completed, failed, or canceled.
	Status string `json:"status"`
	// ZooFamily selects jobs belonging to one canonical Zoo family (e.g. "zen6", "zen7", "kai", "satori").
	ZooFamily string `json:"zoo_family"`
	// StudyID selects jobs linked to one Hanzo Research study identifier.
	StudyID string `json:"study_id"`
	// ExperimentID selects jobs linked to one Hanzo Research experiment identifier.
	ExperimentID string `json:"experiment_id"`
	// LineageID selects jobs linked to one Zoo model lineage or specimen ancestry identifier.
	LineageID string `json:"lineage_id"`
}

// gpuRunReq submits a workload onto the caller org's canonical "gpu" namespace via POST /v1/gpus/run.
type gpuRunReq struct {
	// ID is an optional caller-chosen job id for idempotent submission; re-submitting
	// an existing id returns the existing job unchanged. Generated when omitted.
	ID string `json:"id,omitempty"`
	// Type is the worker handler to invoke: "research.bench", "engine.serve",
	// "studio.render", "fn.run", "hanzod.run", "research.tick", or "echo".
	// Defaults to "research.bench" when omitted. "eval.*" types are refused (422).
	Type string `json:"type,omitempty"`
	// GPU targets a specific GPU ("dev_...:0") or linked device ("dev_...").
	// Omit or pass "shared" to submit onto the org's shared "gpu" lane.
	GPU string `json:"gpu,omitempty"`
	// DeviceID optionally targets a specific linked device ("dev_...") when GPU is omitted.
	DeviceID string `json:"device_id,omitempty"`
	// Input is the handler-specific JSON payload handed verbatim to the claiming worker
	// (at most 1 MiB; defaults to {} when empty).
	Input json.RawMessage `json:"input,omitempty"`
	// Command is an optional top-level shell command string or argv array folded into
	// input.command when input.command is not already set.
	Command json.RawMessage `json:"command,omitempty"`
	// Backend is an optional top-level compute backend ("cuda", "metal", "rocm", "cpu")
	// folded into input.required_backend (uppercased) when not already set.
	Backend string `json:"backend,omitempty"`
	// MemoryGB is an optional top-level required GPU memory in GiB folded into
	// input.memory_gb as a whole-GiB ceiling integer when not already set.
	MemoryGB *float64 `json:"memory_gb,omitempty"`
	// TimeoutSeconds bounds one execution attempt in seconds (default 3600, max 14400).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Attempts is the maximum number of claim attempts before permanent failure (default 1, max 10).
	Attempts int `json:"attempts,omitempty"`
	// ReservationID authorizes this job to run on a device held under an active exclusive
	// reservation owned by the caller.
	ReservationID string `json:"reservation_id,omitempty"`
	// FencingToken optionally pins the expected monotonic Quasar fencing token for the
	// targeted device reservation; stale or expired tokens are rejected fail-closed.
	FencingToken uint64 `json:"fencing_token,omitempty"`
	// WhenIdleOnly refuses submission with 409 Conflict when the target device (or any
	// device on the shared lane) currently has an active exclusive reservation, and sets
	// input.when_idle_only=true for the claiming worker.
	WhenIdleOnly bool `json:"when_idle_only,omitempty"`
	// WhenIdle is an alias for when_idle_only accepted for top-level convenience and folded
	// into input.when_idle_only=true.
	WhenIdle bool `json:"when_idle,omitempty"`
	// ZooFamily identifies the canonical Zoo model family (e.g. "zen6", "zen7", "kai", "satori"),
	// normalized lowercase/trimmed and folded into input.zoo_family when not already set.
	ZooFamily string `json:"zoo_family,omitempty"`
	// Species identifies the canonical Zoo top-level AI species (e.g. "zen", "kai", "satori"),
	// normalized lowercase/trimmed and folded into input.species when not already set.
	Species string `json:"species,omitempty"`
	// StudyID links this job to a Hanzo Research study record and folds into input.study_id.
	StudyID string `json:"study_id,omitempty"`
	// ExperimentID links this job to a Hanzo Research experiment record and folds into input.experiment_id.
	ExperimentID string `json:"experiment_id,omitempty"`
	// HypothesisID links this job to a preregistered Science hypothesis and folds into input.hypothesis_id.
	HypothesisID string `json:"hypothesis_id,omitempty"`
	// LineageID links this job to a Zoo model lineage or specimen ancestry id and folds into input.lineage_id.
	LineageID string `json:"lineage_id,omitempty"`
	// ScienceRunID links this job to a Science Ledger run identifier and folds into input.science_run_id.
	ScienceRunID string `json:"science_run_id,omitempty"`
}

// gpuRunByIDReq submits a workload pinned to one GPU or device via POST /v1/gpus/:id/run.
type gpuRunByIDReq struct {
	// ID is the target GPU identifier ("<device_id>:<index>") or device identifier
	// ("<device_id>"), bound from the URL path.
	ID string `json:"id"`
	// JobID is an optional caller-chosen job id for idempotent submission. Generated when omitted.
	JobID string `json:"job_id,omitempty"`
	// Type is the worker handler to invoke: "research.bench", "engine.serve",
	// "studio.render", "fn.run", "hanzod.run", "research.tick", or "echo".
	// Defaults to "research.bench" when omitted.
	Type string `json:"type,omitempty"`
	// Input is the handler-specific JSON payload handed verbatim to the claiming worker
	// (at most 1 MiB; defaults to {} when empty).
	Input json.RawMessage `json:"input,omitempty"`
	// Command is an optional top-level shell command string or argv array folded into
	// input.command when input.command is not already set.
	Command json.RawMessage `json:"command,omitempty"`
	// Backend is an optional top-level compute backend ("cuda", "metal", "rocm", "cpu")
	// folded into input.required_backend (uppercased) when not already set.
	Backend string `json:"backend,omitempty"`
	// MemoryGB is an optional top-level required GPU memory in GiB folded into
	// input.memory_gb as a whole-GiB ceiling integer when not already set.
	MemoryGB *float64 `json:"memory_gb,omitempty"`
	// TimeoutSeconds bounds one execution attempt in seconds (default 3600, max 14400).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Attempts is the maximum number of claim attempts before permanent failure (default 1, max 10).
	Attempts int `json:"attempts,omitempty"`
	// ReservationID authorizes this job to run on a device held under an active exclusive
	// reservation owned by the caller.
	ReservationID string `json:"reservation_id,omitempty"`
	// FencingToken optionally pins the expected monotonic Quasar fencing token for the
	// targeted device reservation; stale or expired tokens are rejected fail-closed.
	FencingToken uint64 `json:"fencing_token,omitempty"`
	// WhenIdleOnly refuses submission with 409 Conflict when the target device currently
	// has an active exclusive reservation, and sets input.when_idle_only=true for the claiming worker.
	WhenIdleOnly bool `json:"when_idle_only,omitempty"`
	// WhenIdle is an alias for when_idle_only accepted for top-level convenience and folded
	// into input.when_idle_only=true.
	WhenIdle bool `json:"when_idle,omitempty"`
	// ZooFamily identifies the canonical Zoo model family (e.g. "zen6", "zen7", "kai", "satori"),
	// normalized lowercase/trimmed and folded into input.zoo_family when not already set.
	ZooFamily string `json:"zoo_family,omitempty"`
	// Species identifies the canonical Zoo top-level AI species (e.g. "zen", "kai", "satori"),
	// normalized lowercase/trimmed and folded into input.species when not already set.
	Species string `json:"species,omitempty"`
	// StudyID links this job to a Hanzo Research study record and folds into input.study_id.
	StudyID string `json:"study_id,omitempty"`
	// ExperimentID links this job to a Hanzo Research experiment record and folds into input.experiment_id.
	ExperimentID string `json:"experiment_id,omitempty"`
	// HypothesisID links this job to a preregistered Science hypothesis and folds into input.hypothesis_id.
	HypothesisID string `json:"hypothesis_id,omitempty"`
	// LineageID links this job to a Zoo model lineage or specimen ancestry id and folds into input.lineage_id.
	LineageID string `json:"lineage_id,omitempty"`
	// ScienceRunID links this job to a Science Ledger run identifier and folds into input.science_run_id.
	ScienceRunID string `json:"science_run_id,omitempty"`
}

// gpuProgress summarizes live worker progress reported via activity heartbeat details.
type gpuProgress struct {
	// Pct is completion percentage in [0, 100], reported directly or derived from step/total_steps.
	Pct *float64 `json:"pct,omitempty"`
	// Step is the worker's current iteration, epoch, or evaluation step.
	Step int64 `json:"step,omitempty"`
	// TotalSteps is the planned total step count when reported by the worker.
	TotalSteps int64 `json:"total_steps,omitempty"`
	// Phase names the worker's current execution phase (e.g. "loading", "train", "qat", "eval").
	Phase string `json:"phase,omitempty"`
	// Message is a short status line from the worker's latest heartbeat.
	Message string `json:"message,omitempty"`
	// Metrics carries structured numeric or scalar telemetry reported on the latest heartbeat.
	Metrics map[string]any `json:"metrics,omitempty"`
}

// gpuActivityRow extends tasks.StandaloneActivity with optional worker heartbeat
// detail payloads so queue reads surface live worker progress cleanly.
type gpuActivityRow struct {
	tasks.StandaloneActivity
	LastHeartbeatDetails json.RawMessage `json:"lastHeartbeatDetails,omitempty"`
	HeartbeatDetails     json.RawMessage `json:"heartbeatDetails,omitempty"`
	Details              json.RawMessage `json:"details,omitempty"`
	Progress             json.RawMessage `json:"progress,omitempty"`
}

// ---- unified GPU queue (canonical "gpu" + rolling-upgrade compat "gpu-jobs") ----

// gpuJob is one row of the org's GPU queue, normalized for the console + CLI.
// The full ComfyUI graph (activity Input) is intentionally OMITTED — the list is
// a queue view, not a render spec; `label` carries the cheap SaveImage prefix.
type gpuJob struct {
	// ID is the job's id, and the id the cancel route takes.
	ID string `json:"id"`
	// RunID identifies this execution of the job.
	RunID string `json:"runId,omitempty"`
	// Namespace is the durable engine namespace holding this job ("gpu", or legacy
	// "gpu-jobs" for in-flight jobs submitted before rollout).
	Namespace string `json:"namespace,omitempty"`
	// Type is the work being done ("research.bench", "engine.serve", "studio.render",
	// "fn.run", "hanzod.run") — what the claiming worker has to be able to execute.
	Type string `json:"type,omitempty"`
	// Status is the job's lifecycle state: queued, running, completed, failed or
	// canceled — plus "stalled" when a STARTED job's lease has elapsed.
	Status string `json:"status"`
	// GPU is the device id of the machine this job is aimed AT — the lane "gpu:<id>"
	// it was submitted on. Empty means the shared any-GPU lane.
	GPU string `json:"gpu,omitempty"`
	// GPUIndex is the zero-based physical GPU index targeted on a multi-GPU device, when pinned.
	GPUIndex *int `json:"gpu_index,omitempty"`
	// Worker is the node that actually CLAIMED the job. Empty while still waiting.
	Worker string `json:"worker,omitempty"`
	// Label is the cheap human name for the job (e.g. benchmark name or SaveImage prefix).
	Label string `json:"label,omitempty"`
	// Attempt is which try this is, counting from 1.
	Attempt int `json:"attempt,omitempty"`
	// StartTime is when a worker began executing the job, RFC 3339.
	StartTime string `json:"startTime,omitempty"`
	// CloseTime is when the job reached a terminal state, RFC 3339.
	CloseTime string `json:"closeTime,omitempty"`
	// LastHeartbeat is the claiming worker's most recent beat on this job, RFC 3339.
	LastHeartbeat string `json:"lastHeartbeat,omitempty"`
	// LeaseExpiry is when the worker's claim lapses, RFC 3339.
	LeaseExpiry string `json:"leaseExpiry,omitempty"`
	// FailureCause is the engine's reason the job failed. Empty unless it did.
	FailureCause string `json:"failureCause,omitempty"`
	// Result is the claiming worker's terminal JSON output once completed,
	// populated on single-job reads and omitted on the queue summary list.
	Result json.RawMessage `json:"result,omitempty"`
	// ZooFamily is the canonical Zoo model family identifier (explicitly supplied or
	// deterministically inferred from species, model, label, or job id).
	ZooFamily string `json:"zoo_family,omitempty"`
	// Species is the canonical Zoo top-level AI species associated with this job.
	Species string `json:"species,omitempty"`
	// StudyID is the Hanzo Research study identifier associated with this job.
	StudyID string `json:"study_id,omitempty"`
	// ExperimentID is the Hanzo Research experiment identifier associated with this job.
	ExperimentID string `json:"experiment_id,omitempty"`
	// HypothesisID is the preregistered Science hypothesis identifier associated with this job.
	HypothesisID string `json:"hypothesis_id,omitempty"`
	// LineageID is the Zoo model lineage or specimen ancestry identifier associated with this job.
	LineageID string `json:"lineage_id,omitempty"`
	// ScienceRunID is the Science Ledger run identifier associated with this job.
	ScienceRunID string `json:"science_run_id,omitempty"`
	// Progress carries the latest live worker progress extracted from activity heartbeat details.
	Progress *gpuProgress `json:"progress,omitempty"`
}

// gpuTarget parses the GPU device id a job targets from its taskQueue:
// "gpu:<id>" → "<id>"; the shared lane ("gpu", "gpu-jobs") or non-prefixed → "".
func gpuTarget(taskQueue string) string {
	if id, ok := strings.CutPrefix(taskQueue, gpuQueuePrefix); ok {
		return id
	}
	return ""
}

// normalizeStatus maps the engine's ACTIVITY_TASK_STATE_* enum to the console's
// lifecycle vocabulary.
func normalizeStatus(s string) string {
	switch s {
	case "ACTIVITY_TASK_STATE_SCHEDULED":
		return "queued"
	case "ACTIVITY_TASK_STATE_STARTED":
		return "running"
	case "ACTIVITY_TASK_STATE_COMPLETED":
		return "completed"
	case "ACTIVITY_TASK_STATE_FAILED":
		return "failed"
	case "ACTIVITY_TASK_STATE_CANCELED":
		return "canceled"
	}
	return strings.ToLower(strings.TrimPrefix(s, "ACTIVITY_TASK_STATE_"))
}

// renderLabel extracts the cheap human label for a job from its activity Input.
func renderLabel(input any) string {
	m, ok := input.(map[string]any)
	if !ok {
		return ""
	}
	prompt, ok := m["prompt"].(map[string]any)
	if !ok {
		if n, ok := m["name"].(string); ok {
			return strings.TrimSpace(n)
		}
		return ""
	}
	for _, n := range prompt {
		node, ok := n.(map[string]any)
		if !ok {
			continue
		}
		switch node["class_type"] {
		case "SaveImage", "SaveVideo", "SaveWEBM":
			if inp, ok := node["inputs"].(map[string]any); ok {
				if p, ok := inp["filename_prefix"].(string); ok && strings.TrimSpace(p) != "" {
					return p
				}
			}
		}
	}
	return ""
}

func extractGPUIndex(input any) *int {
	m, ok := input.(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := m["gpu_index"]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case float64:
		n := int(v)
		if n >= 0 && float64(n) == v && n < maxGPUIndex {
			return &n
		}
	case int:
		if v >= 0 && v < maxGPUIndex {
			return &v
		}
	}
	return nil
}

const (
	activityPageSize = 10000
	maxActivityPages = 50
	maxTerminalJobs  = 50
	queueUnavailable = "GPU queue unavailable"
)

func inputStringField(input any, key string) string {
	m, ok := input.(map[string]any)
	if !ok {
		return ""
	}
	v, ok := m[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func tokenizeIdentifier(s string) []string {
	return strings.FieldsFunc(strings.ToLower(strings.TrimSpace(s)), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	})
}

func hasToken(tokens []string, want string) bool {
	for _, tok := range tokens {
		if tok == want {
			return true
		}
	}
	return false
}

func hasAdjacentTokens(tokens []string, a, b string) bool {
	for i := 0; i+1 < len(tokens); i++ {
		if tokens[i] == a && tokens[i+1] == b {
			return true
		}
	}
	return false
}

func hasAnyPrefixPhrase(low string, phrases ...string) bool {
	for _, p := range phrases {
		idx := strings.Index(low, p)
		for idx >= 0 {
			beforeOK := idx == 0 || !isIdentChar(low[idx-1])
			end := idx + len(p)
			afterOK := end == len(low) || !isIdentChar(low[end])
			if beforeOK && afterOK {
				return true
			}
			next := strings.Index(low[idx+1:], p)
			if next < 0 {
				break
			}
			idx = idx + 1 + next
		}
	}
	return false
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// matchCanonicalZooFamily resolves a free-form identifier (model, label, job id)
// to its canonical Zoo family slug defined in apps/science/zoo/families_catalog.go
// and frontier_seed.go (zen1..zen8, kai, enso, sekai, jin, satori, zoo, search,
// guard, agents). Returns "" for unrelated workloads.
func matchCanonicalZooFamily(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" {
		return ""
	}
	norm := strings.NewReplacer("_", "-", "/", "-", " ", "-").Replace(low)
	tokens := tokenizeIdentifier(low)

	// 1. Canonical specialist prefixes (checked before core zen so zen-* specialists
	// route to their exact species rather than a generic Zen generation).
	switch {
	case hasAnyPrefixPhrase(norm, "zen-embedding", "zen-reranker", "embeddings-rerankers"):
		return "search"
	case hasAnyPrefixPhrase(norm, "zen-guard", "hanzo-gate", "safety-guardrails"):
		return "guard"
	case hasAnyPrefixPhrase(norm, "zen-router"):
		return "enso"
	case hasAnyPrefixPhrase(norm, "zen-world", "zen-3d", "zen-video", "zen-director", "video-3d-world"):
		return "sekai"
	case hasAnyPrefixPhrase(norm, "zen-image", "zen-designer", "zen-ocr", "zen-asr", "zen-aligner",
		"zen-tts", "zen-voice", "zen-custom-voice", "zen-dub", "zen-translator", "zen-musician",
		"zen-audio", "vision-image", "speech-audio"):
		return "jin"
	case hasAnyPrefixPhrase(norm, "zen-eco", "zoo-dso", "zoo-science", "zoo-commons"):
		return "zoo"
	case hasAnyPrefixPhrase(norm, "zen-agent", "zen-scribe", "zen-blog", "hanzo-gen", "hanzo-dev",
		"zen-pro", "zen-finance", "zen-legal", "zen-medical", "zen-multilingual", "zen-sql",
		"zen-translate", "agents-domain"):
		return "agents"
	}

	// 2. Core Zen generations (zen1..zen8).
	for _, gen := range []struct {
		id  string
		num string
	}{
		{"zen8", "8"},
		{"zen7", "7"},
		{"zen6", "6"},
		{"zen5", "5"},
		{"zen4", "4"},
		{"zen3", "3"},
		{"zen2", "2"},
		{"zen1", "1"},
	} {
		if hasToken(tokens, gen.id) || hasAdjacentTokens(tokens, "zen", gen.num) {
			return gen.id
		}
	}

	// 3. Unversioned core Zen SKU shorthands (canonical generations in families_catalog.go / frontier_seed.go).
	switch {
	case hasAnyPrefixPhrase(norm, "zen-coder", "zen-cyber"):
		return "zen7"
	case hasAnyPrefixPhrase(norm, "zen-mini") && hasToken(tokens, "35b"):
		return "zen7"
	case hasAnyPrefixPhrase(norm, "zen-nano", "zen-mini"):
		return "zen6"
	}

	// 4. Non-Zen canonical species tokens (token-bounded so e.g. "sensor" or "minijinja" never false-match).
	switch {
	case hasToken(tokens, "kai") || hasToken(tokens, "jev"):
		return "kai"
	case hasToken(tokens, "enso"):
		return "enso"
	case hasToken(tokens, "sekai"):
		return "sekai"
	case hasToken(tokens, "jin"):
		return "jin"
	case hasToken(tokens, "satori") || hasToken(tokens, "hmem") || hasToken(tokens, "bitdelta") || hasAnyPrefixPhrase(norm, "latent-ttt"):
		return "satori"
	case hasToken(tokens, "zoo"):
		return "zoo"
	}

	// 5. Exact canonical species slug (matches explicit family/species fields without substring noise).
	switch low {
	case "zen", "kai", "enso", "sekai", "jin", "satori", "zoo", "search", "guard", "agents":
		return low
	}
	return ""
}

// inferZooFamily returns the normalized canonical Zoo family for a GPU job.
// Explicit zoo_family always wins (lowercased & trimmed). Otherwise it infers
// deterministically from input.zoo_family, input.family/model_id/model, label,
// jobID, and finally species. Returns "" for unrelated workloads.
func inferZooFamily(explicit, species string, input any, label, jobID string) string {
	if f := strings.ToLower(strings.TrimSpace(explicit)); f != "" {
		return f
	}
	if f := strings.ToLower(inputStringField(input, "zoo_family")); f != "" {
		return f
	}
	for _, cand := range []string{
		inputStringField(input, "family"),
		inputStringField(input, "model_id"),
		inputStringField(input, "model"),
		label,
		jobID,
	} {
		if fam := matchCanonicalZooFamily(cand); fam != "" {
			return fam
		}
	}
	sp := strings.ToLower(strings.TrimSpace(species))
	if sp == "" {
		sp = strings.ToLower(inputStringField(input, "species"))
	}
	if sp != "" {
		if fam := matchCanonicalZooFamily(sp); fam != "" {
			return fam
		}
		return sp
	}
	return ""
}

func jsonFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if !math.IsNaN(n) && !math.IsInf(n, 0) {
			return n, true
		}
	case json.Number:
		if f, err := n.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, true
		}
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

func jsonInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n {
			return int64(n), true
		}
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, true
		}
	case int:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}

func parseProgressMap(m map[string]any) *gpuProgress {
	if len(m) == 0 {
		return nil
	}
	if nested, ok := m["progress"].(map[string]any); ok && len(nested) > 0 {
		if p := parseProgressMap(nested); p != nil {
			return p
		}
	}
	var p gpuProgress
	hasAny := false

	for _, key := range []string{"pct", "percent", "progress_pct"} {
		if raw, ok := m[key]; ok && raw != nil {
			if f, ok := jsonFloat(raw); ok {
				clamped := math.Round(math.Min(100, math.Max(0, f))*100) / 100
				p.Pct = &clamped
				hasAny = true
				break
			}
		}
	}
	for _, key := range []string{"step", "current_step", "currentStep"} {
		if raw, ok := m[key]; ok && raw != nil {
			if i, ok := jsonInt64(raw); ok && i >= 0 {
				p.Step = i
				hasAny = true
				break
			}
		}
	}
	for _, key := range []string{"total_steps", "totalSteps", "max_steps", "maxSteps"} {
		if raw, ok := m[key]; ok && raw != nil {
			if i, ok := jsonInt64(raw); ok && i > 0 {
				p.TotalSteps = i
				hasAny = true
				break
			}
		}
	}
	for _, key := range []string{"phase", "stage"} {
		if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
			p.Phase = strings.TrimSpace(s)
			hasAny = true
			break
		}
	}
	for _, key := range []string{"message", "status", "detail"} {
		if s, ok := m[key].(string); ok && strings.TrimSpace(s) != "" {
			p.Message = strings.TrimSpace(s)
			hasAny = true
			break
		}
	}
	if metrics, ok := m["metrics"].(map[string]any); ok && len(metrics) > 0 {
		p.Metrics = metrics
		hasAny = true
	}

	if !hasAny {
		return nil
	}
	if p.Pct == nil && p.TotalSteps > 0 && p.Step >= 0 {
		derived := math.Round(math.Min(100, math.Max(0, float64(p.Step)*100.0/float64(p.TotalSteps)))*100) / 100
		p.Pct = &derived
	}
	return &p
}

func extractGPUProgress(row gpuActivityRow) *gpuProgress {
	for _, raw := range []json.RawMessage{
		row.LastHeartbeatDetails,
		row.HeartbeatDetails,
		row.Details,
		row.Progress,
	} {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var obj map[string]any
		if json.Unmarshal(trimmed, &obj) == nil && len(obj) > 0 {
			if p := parseProgressMap(obj); p != nil {
				return p
			}
			continue
		}
		var msg string
		if json.Unmarshal(trimmed, &msg) == nil && strings.TrimSpace(msg) != "" {
			return &gpuProgress{Message: strings.TrimSpace(msg)}
		}
	}
	return nil
}

// An empty page may have a successor because workflow filters rows for the
// caller after paging. Only an empty cursor proves the read is complete.
func allActivitiesForOrg(ctx context.Context, org, ns string) ([]gpuActivityRow, error) {
	var out []gpuActivityRow
	seen := map[string]bool{}
	cursor := ""
	for range maxActivityPages {
		page, err := workflow.WorkflowActivities(asCaller(ctx, org),
			&client.ActivitiesIn{Namespace: ns, Cursor: cursor, Size: activityPageSize})
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, errors.New("missing activities page")
		}
		var rows []gpuActivityRow
		if err := json.Unmarshal(page.Rows, &rows); err != nil {
			return nil, err
		}
		for i := range rows {
			if rows[i].Execution.WorkflowId == "" || rows[i].Status == "" {
				return nil, errors.New("incomplete activity")
			}
		}
		out = append(out, rows...)
		cursor = page.Next
		if cursor == "" {
			return out, nil
		}
		if seen[cursor] {
			return nil, errors.New("repeated activities cursor")
		}
		seen[cursor] = true
	}
	return nil, errors.New("activities page limit exceeded")
}

func queueDown() []sourceFailure {
	return []sourceFailure{{Source: "queue", Reason: queueUnavailable}}
}

func leaseElapsed(leaseExpiry string, now time.Time) bool {
	if leaseExpiry == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339, leaseExpiry)
	return err == nil && now.After(exp)
}

func toGPUJob(a tasks.StandaloneActivity, now time.Time) gpuJob {
	return toGPUJobRow(gpuActivityRow{StandaloneActivity: a}, now)
}

func toGPUJobRow(row gpuActivityRow, now time.Time) gpuJob {
	a := row.StandaloneActivity
	label := renderLabel(a.Input)
	species := strings.ToLower(inputStringField(a.Input, "species"))
	j := gpuJob{
		ID:            a.Execution.WorkflowId,
		RunID:         a.Execution.RunId,
		Type:          a.Type.Name,
		Status:        normalizeStatus(a.Status),
		GPU:           gpuTarget(a.TaskQueue),
		GPUIndex:      extractGPUIndex(a.Input),
		Worker:        a.Identity,
		Label:         label,
		Attempt:       a.Attempt,
		StartTime:     a.StartTime,
		CloseTime:     a.CloseTime,
		LastHeartbeat: a.LastHeartbeatTime,
		LeaseExpiry:   a.LeaseExpiry,
		FailureCause:  a.FailureCause,
		ZooFamily:     inferZooFamily(inputStringField(a.Input, "zoo_family"), species, a.Input, label, a.Execution.WorkflowId),
		Species:       species,
		StudyID:       inputStringField(a.Input, "study_id"),
		ExperimentID:  inputStringField(a.Input, "experiment_id"),
		HypothesisID:  inputStringField(a.Input, "hypothesis_id"),
		LineageID:     inputStringField(a.Input, "lineage_id"),
		ScienceRunID:  inputStringField(a.Input, "science_run_id"),
		Progress:      extractGPUProgress(row),
	}
	if j.Status == "running" && leaseElapsed(a.LeaseExpiry, now) {
		j.Status = "stalled"
	}
	return j
}

func jobRecency(j gpuJob) string {
	return max(j.CloseTime, max(j.LastHeartbeat, j.StartTime))
}

func isTerminalJob(status string) bool {
	switch status {
	case "completed", "failed", "canceled":
		return true
	}
	return false
}

// gpuJobs reads the org's ENTIRE GPU queue across canonical "gpu" and legacy
// rolling-upgrade "gpu-jobs" (deduplicated with canonical winning), ordered
// most-recent-first with every live job kept and terminal history bounded.
func (o ops) gpuJobs(ctx context.Context, org string) ([]gpuJob, error) {
	now := time.Now().UTC()
	seen := map[string]struct{}{}
	all := make([]gpuJob, 0)
	for _, ns := range []string{gpuNamespace, legacyGPUNamespace} {
		rows, err := allActivitiesForOrg(ctx, org, ns)
		if err != nil {
			o.Log.Warn(queueUnavailable, "org", org, "namespace", ns, "err", terse(err))
			return nil, err
		}
		for _, a := range rows {
			key := a.Execution.WorkflowId + "\x00" + a.Execution.RunId
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			j := toGPUJobRow(a, now)
			j.Namespace = ns
			all = append(all, j)
		}
	}
	return orderAndBoundJobs(all), nil
}

func orderAndBoundJobs(all []gpuJob) []gpuJob {
	sort.SliceStable(all, func(i, j int) bool { return jobRecency(all[i]) > jobRecency(all[j]) })
	out := make([]gpuJob, 0, len(all))
	terminal := 0
	for _, j := range all {
		if isTerminalJob(j.Status) {
			if terminal >= maxTerminalJobs {
				continue
			}
			terminal++
		}
		out = append(out, j)
	}
	return out
}

// filterGPUJobs narrows jobs to one GPU/device lane and/or a lifecycle status.
func filterGPUJobs(jobs []gpuJob, gpu, status string) []gpuJob {
	gpu = strings.ToLower(strings.TrimSpace(gpu))
	if node, ok := strings.CutPrefix(gpu, gpuQueuePrefix); ok && node != "" {
		gpu = node
	}
	var wantIdx *int
	if devPart, idxPart, hasColon := strings.Cut(gpu, ":"); hasColon && devPart != "" {
		if n, err := strconv.Atoi(idxPart); err == nil && n >= 0 {
			gpu = devPart
			wantIdx = &n
		}
	}
	status = strings.ToLower(strings.TrimSpace(status))
	sharedOnly := gpu == "shared" || gpu == gpuNamespace || gpu == legacyGPUNamespace
	out := make([]gpuJob, 0, len(jobs))
	for _, j := range jobs {
		switch {
		case sharedOnly:
			if j.GPU != "" || j.Worker != "" {
				continue
			}
		case gpu != "":
			if !strings.EqualFold(j.GPU, gpu) && !strings.EqualFold(j.Worker, gpu) {
				continue
			}
			if wantIdx != nil && (j.GPUIndex == nil || *j.GPUIndex != *wantIdx) {
				continue
			}
		}
		if status != "" && j.Status != status {
			continue
		}
		out = append(out, j)
	}
	return out
}

func filterGPUJobsMetadata(jobs []gpuJob, in *gpuQueueFilter) []gpuJob {
	if in == nil {
		return jobs
	}
	wantFamily := strings.ToLower(strings.TrimSpace(in.ZooFamily))
	wantStudy := strings.TrimSpace(in.StudyID)
	wantExp := strings.TrimSpace(in.ExperimentID)
	wantLineage := strings.TrimSpace(in.LineageID)
	if wantFamily == "" && wantStudy == "" && wantExp == "" && wantLineage == "" {
		return jobs
	}
	out := make([]gpuJob, 0, len(jobs))
	for _, j := range jobs {
		if wantFamily != "" && !strings.EqualFold(j.ZooFamily, wantFamily) {
			continue
		}
		if wantStudy != "" && j.StudyID != wantStudy {
			continue
		}
		if wantExp != "" && j.ExperimentID != wantExp {
			continue
		}
		if wantLineage != "" && j.LineageID != wantLineage {
			continue
		}
		out = append(out, j)
	}
	return out
}

type jobCount struct{ queued, running int }

func gpuJobCounts(jobs []gpuJob) map[string]jobCount {
	out := map[string]jobCount{}
	for _, j := range jobs {
		switch j.Status {
		case "queued":
			if j.GPU != "" {
				c := out[j.GPU]
				c.queued++
				out[j.GPU] = c
			}
		case "running":
			if j.Worker != "" {
				c := out[j.Worker]
				c.running++
				out[j.Worker] = c
			}
		}
	}
	return out
}

// jobTarget reads the machine a job or reservation is aimed at: "" for the shared
// lane, else the device id.
func jobTarget(raw string) (string, error) {
	id := strings.ToLower(strings.TrimSpace(raw))
	switch id {
	case "", "shared", gpuNamespace, legacyGPUNamespace:
		return "", nil
	}
	id = strings.TrimPrefix(id, gpuQueuePrefix)
	if !deviceRE.MatchString(id) {
		return "", zip.ErrBadRequest("invalid gpu: a machine is named by its device id (dev_…), or shared")
	}
	return id, nil
}

// parseGPUTarget parses a /v1/gpus run target: empty/"shared"/"gpu"/"gpu-jobs"
// selects the shared org lane; "<device_id>" targets that device; "<device_id>:<index>"
// targets a specific physical GPU ordinal on that device.
func parseGPUTarget(raw string, allowShared bool) (deviceID string, gpuIdx *int, err error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "shared", "any", gpuNamespace, legacyGPUNamespace:
		if !allowShared {
			return "", nil, zip.ErrBadRequest("invalid gpu id: pass <device_id>:<index> or <device_id>")
		}
		return "", nil, nil
	}
	s = strings.TrimPrefix(s, gpuQueuePrefix)
	if devPart, idxPart, hasColon := strings.Cut(s, ":"); hasColon {
		if !deviceRE.MatchString(devPart) {
			return "", nil, zip.ErrBadRequest("invalid gpu: a machine is named by its device id (dev_…), or shared")
		}
		n, convErr := strconv.Atoi(idxPart)
		if convErr != nil || n < 0 || n >= maxGPUIndex {
			return "", nil, zip.ErrBadRequest("invalid gpu index: must be an integer between 0 and 63")
		}
		return devPart, &n, nil
	}
	if !deviceRE.MatchString(s) {
		return "", nil, zip.ErrBadRequest("invalid gpu: a machine is named by its device id (dev_…), or shared")
	}
	return s, nil, nil
}

func mintFleetJobID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "job-" + hex.EncodeToString(b[:])
}

func shellQuoteArg(s string) string {
	if s != "" {
		safe := true
		for i := range len(s) {
			b := s[i]
			if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
				strings.IndexByte("/._-+:=,@%", b) >= 0) {
				safe = false
				break
			}
		}
		if safe {
			return s
		}
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// normalizeCommandValue decodes either a shell command string or an argv string array
// into the single shell command string expected by hanzod's tasks_worker (claim.rs).
func normalizeCommandValue(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var str string
	if err := json.Unmarshal(trimmed, &str); err == nil {
		return strings.TrimSpace(str), nil
	}
	var argv []string
	if err := json.Unmarshal(trimmed, &argv); err == nil {
		if len(argv) == 0 {
			return "", nil
		}
		if len(argv) == 1 {
			return strings.TrimSpace(argv[0]), nil
		}
		if strings.TrimSpace(argv[0]) == "" {
			return "", nil
		}
		quoted := make([]string, len(argv))
		for i, arg := range argv {
			quoted[i] = shellQuoteArg(arg)
		}
		return strings.Join(quoted, " "), nil
	}
	return "", zip.ErrBadRequest("command must be a string or array of strings")
}

func isRawNullOrEmpty(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) == 0 || bytes.Equal(t, []byte("null"))
}

// prepareGPUJobInput validates and normalizes the activity input handed to hanzod's
// tasks_worker on namespace "gpu":
//   - preserves every canonical field inside input verbatim;
//   - folds top-level convenience fields (command, backend, memory_gb, when_idle_only/when_idle)
//     into input when not already set in input;
//   - normalizes command to a string, required_backend to uppercase, memory_gb to a positive
//     whole-GiB ceiling integer (hanzod decodes via Value::as_u64), and when_idle_only to bool;
//   - fails closed (422) when hanzod.run or research.bench carries neither command nor script.
func prepareGPUJobInput(jobType string, in *jobSubmit, gpuIdx *int) (json.RawMessage, bool, error) {
	rawInput := bytes.TrimSpace(in.Input)
	if len(rawInput) == 0 {
		rawInput = []byte("{}")
	}
	if !json.Valid(rawInput) {
		return nil, false, zip.ErrBadRequest("input must be valid JSON")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rawInput, &obj); err != nil {
		return nil, false, zip.ErrBadRequest("input must be a JSON object")
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}

	// 1. Command / script normalization + top-level command folding.
	var cmd string
	if rawCmd, ok := obj["command"]; ok && !isRawNullOrEmpty(rawCmd) {
		var err error
		cmd, err = normalizeCommandValue(rawCmd)
		if err != nil {
			return nil, false, err
		}
	}
	if cmd == "" && !isRawNullOrEmpty(in.Command) {
		var err error
		cmd, err = normalizeCommandValue(in.Command)
		if err != nil {
			return nil, false, err
		}
	}
	if cmd != "" {
		b, err := json.Marshal(cmd)
		if err != nil {
			return nil, false, err
		}
		obj["command"] = b
	} else {
		delete(obj, "command")
	}

	var script string
	if rawScript, ok := obj["script"]; ok && !isRawNullOrEmpty(rawScript) {
		if err := json.Unmarshal(rawScript, &script); err != nil {
			return nil, false, zip.ErrBadRequest("input.script must be a string")
		}
		script = strings.TrimSpace(script)
	}

	if (jobType == "hanzod.run" || jobType == "research.bench") && cmd == "" && script == "" {
		return nil, false, zip.Errorf(http.StatusUnprocessableEntity,
			"%s requires a non-empty command (in input.command or top-level command)", jobType)
	}

	// 2. required_backend validation & top-level backend folding (hanzod expects uppercase).
	if rawBackend, ok := obj["required_backend"]; ok && !isRawNullOrEmpty(rawBackend) {
		var b string
		if err := json.Unmarshal(rawBackend, &b); err != nil {
			return nil, false, zip.ErrBadRequest("input.required_backend must be a string")
		}
		b = strings.ToUpper(strings.TrimSpace(b))
		if b != "" {
			enc, err := json.Marshal(b)
			if err != nil {
				return nil, false, err
			}
			obj["required_backend"] = enc
		} else {
			delete(obj, "required_backend")
		}
	} else if b := strings.ToUpper(strings.TrimSpace(in.Backend)); b != "" {
		enc, err := json.Marshal(b)
		if err != nil {
			return nil, false, err
		}
		obj["required_backend"] = enc
	}

	// 3. memory_gb validation & top-level folding (hanzod reads whole GiB via Value::as_u64).
	if rawMem, ok := obj["memory_gb"]; ok && !isRawNullOrEmpty(rawMem) {
		var gb float64
		if err := json.Unmarshal(rawMem, &gb); err != nil || math.IsNaN(gb) || math.IsInf(gb, 0) || gb <= 0 {
			return nil, false, zip.ErrBadRequest("input.memory_gb must be a positive number")
		}
		obj["memory_gb"] = json.RawMessage(strconv.FormatInt(int64(math.Ceil(gb)), 10))
	} else if in.MemoryGB != nil {
		gb := *in.MemoryGB
		if math.IsNaN(gb) || math.IsInf(gb, 0) || gb <= 0 {
			return nil, false, zip.ErrBadRequest("memory_gb must be a positive number")
		}
		obj["memory_gb"] = json.RawMessage(strconv.FormatInt(int64(math.Ceil(gb)), 10))
	}

	// 4. when_idle_only validation & top-level when_idle_only/when_idle folding.
	whenIdleOnly := in.WhenIdleOnly || in.WhenIdle
	if rawIdle, ok := obj["when_idle_only"]; ok && !isRawNullOrEmpty(rawIdle) {
		var v bool
		if err := json.Unmarshal(rawIdle, &v); err != nil {
			return nil, false, zip.ErrBadRequest("input.when_idle_only must be a boolean")
		}
		if v {
			whenIdleOnly = true
		}
	}
	if rawIdleAlias, ok := obj["when_idle"]; ok && !isRawNullOrEmpty(rawIdleAlias) {
		var v bool
		if err := json.Unmarshal(rawIdleAlias, &v); err != nil {
			return nil, false, zip.ErrBadRequest("input.when_idle must be a boolean")
		}
		if v {
			whenIdleOnly = true
		}
	}
	if whenIdleOnly {
		obj["when_idle_only"] = json.RawMessage("true")
	}

	// 5. Attach pinned GPU ordinal if targeting <device_id>:<index>.
	if gpuIdx != nil {
		if _, exists := obj["gpu_index"]; !exists {
			obj["gpu_index"] = json.RawMessage(strconv.Itoa(*gpuIdx))
		}
	}

	// 6. Fold Zoo family + Science/Research lineage metadata into input JSON so
	// workers and durable tasks rows preserve them with zero schema migration.
	for _, field := range []struct {
		key       string
		val       string
		lowercase bool
	}{
		{"zoo_family", in.ZooFamily, true},
		{"species", in.Species, true},
		{"study_id", in.StudyID, false},
		{"experiment_id", in.ExperimentID, false},
		{"hypothesis_id", in.HypothesisID, false},
		{"lineage_id", in.LineageID, false},
		{"science_run_id", in.ScienceRunID, false},
	} {
		var resolved string
		if rawVal, ok := obj[field.key]; ok && !isRawNullOrEmpty(rawVal) {
			var s string
			if err := json.Unmarshal(rawVal, &s); err != nil {
				return nil, false, zip.Errorf(http.StatusBadRequest, "input.%s must be a string", field.key)
			}
			resolved = strings.TrimSpace(s)
		}
		if resolved == "" {
			resolved = strings.TrimSpace(field.val)
		}
		if field.lowercase {
			resolved = strings.ToLower(resolved)
		}
		if resolved != "" {
			enc, err := json.Marshal(resolved)
			if err != nil {
				return nil, false, err
			}
			obj[field.key] = enc
		} else {
			delete(obj, field.key)
		}
	}

	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false, err
	}
	return out, whenIdleOnly, nil
}

func isEvalJob(jobType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(jobType)), evalJobPrefix)
}

func isNotFoundErr(err error) bool {
	if he, ok := errors.AsType[*zip.HTTPError](err); ok && he.Status == http.StatusNotFound {
		return true
	}
	return false
}

// ---- /v1/gpus queue + run handlers (and single shared implementation) ----

// listGPUQueue returns the caller org's unified GPU queue across canonical "gpu"
// and legacy rolling-upgrade "gpu-jobs", filterable by ?gpu=, ?device_id=, and ?status=.
// Returns 503 if either namespace cannot be read in full.
//
// Response: {"jobs":[{"id":"job-1","runId":"job-1","namespace":"gpu","type":"research.bench","status":"queued","gpu":"dev_0123456789abcdef0123456789abcdef"}]}
func (o ops) listGPUQueue(ctx context.Context, in *gpuQueueFilter) (*jobList, error) {
	_, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	gpuSel, statusSel := "", ""
	if in != nil {
		gpuSel = cmp.Or(strings.TrimSpace(in.GPU), strings.TrimSpace(in.DeviceID))
		statusSel = in.Status
	}
	jobs, err := o.gpuJobs(ctx, org)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, queueUnavailable)
	}
	jobs = filterGPUJobs(jobs, gpuSel, statusSel)
	if in != nil && strings.TrimSpace(in.GPU) != "" && strings.TrimSpace(in.DeviceID) != "" {
		jobs = filterGPUJobs(jobs, in.DeviceID, "")
	}
	jobs = filterGPUJobsMetadata(jobs, in)
	return &jobList{Jobs: jobs}, nil
}

// getGPUQueueJob returns one job from the caller org's GPU queue by id, checking
// canonical "gpu" first and falling back to legacy "gpu-jobs" during rolling upgrades.
//
// Response: {"id":"job-1","runId":"job-1","namespace":"gpu","type":"research.bench","status":"completed","gpu":"dev_0123456789abcdef0123456789abcdef","worker":"dgx","attempt":1}
func (o ops) getGPUQueueJob(ctx context.Context, in *jobRef) (*gpuJob, error) {
	_, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	return o.getJob(ctx, org, in.ID)
}

// runGPU submits a workload onto the caller org's canonical "gpu" namespace,
// targeting either a specific GPU/device or the shared org "gpu" lane. Uses the
// workflow plane's IAM-vouched HMAC seal and org-member admission.
//
// Example: {"type":"hanzod.run","input":{"command":"nvidia-smi","required_backend":"CUDA","memory_gb":8,"when_idle_only":true}}
// Response: {"id":"job-1","runId":"job-1","type":"hanzod.run","status":"queued"}
func (o ops) runGPU(ctx context.Context, in *gpuRunReq) (*jobSubmitted, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	target := cmp.Or(strings.TrimSpace(in.GPU), strings.TrimSpace(in.DeviceID))
	return o.enqueueGPUJob(ctx, c, org, &jobSubmit{
		ID:             in.ID,
		Type:           in.Type,
		GPU:            target,
		Input:          in.Input,
		Command:        in.Command,
		Backend:        in.Backend,
		MemoryGB:       in.MemoryGB,
		TimeoutSeconds: in.TimeoutSeconds,
		Attempts:       in.Attempts,
		ReservationID:  in.ReservationID,
		FencingToken:   in.FencingToken,
		WhenIdleOnly:   in.WhenIdleOnly,
		WhenIdle:       in.WhenIdle,
		ZooFamily:      in.ZooFamily,
		Species:        in.Species,
		StudyID:        in.StudyID,
		ExperimentID:   in.ExperimentID,
		HypothesisID:   in.HypothesisID,
		LineageID:      in.LineageID,
		ScienceRunID:   in.ScienceRunID,
	}, true)
}

// runGPUByID submits a workload pinned to one GPU ("<device_id>:<index>") or
// device ("<device_id>") onto the caller org's canonical "gpu" namespace.
//
// Example: {"type":"engine.serve","input":{"model":"zen-4"}}
// Response: {"id":"job-1","runId":"job-1","type":"engine.serve","status":"queued","gpu":"dev_0123456789abcdef0123456789abcdef"}
func (o ops) runGPUByID(ctx context.Context, in *gpuRunByIDReq) (*jobSubmitted, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	return o.enqueueGPUJob(ctx, c, org, &jobSubmit{
		ID:             in.JobID,
		Type:           in.Type,
		GPU:            in.ID,
		Input:          in.Input,
		Command:        in.Command,
		Backend:        in.Backend,
		MemoryGB:       in.MemoryGB,
		TimeoutSeconds: in.TimeoutSeconds,
		Attempts:       in.Attempts,
		ReservationID:  in.ReservationID,
		FencingToken:   in.FencingToken,
		WhenIdleOnly:   in.WhenIdleOnly,
		WhenIdle:       in.WhenIdle,
		ZooFamily:      in.ZooFamily,
		Species:        in.Species,
		StudyID:        in.StudyID,
		ExperimentID:   in.ExperimentID,
		HypothesisID:   in.HypothesisID,
		LineageID:      in.LineageID,
		ScienceRunID:   in.ScienceRunID,
	}, false)
}

// cancelGPUQueueJob cancels a queued or running job on the caller org's GPU queue,
// checking canonical "gpu" first and falling back to legacy "gpu-jobs" on 404.
//
// Response: {"canceled":"job-1","run":"job-1"}
func (o ops) cancelGPUQueueJob(ctx context.Context, in *jobCancel) (*jobCanceled, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	return o.cancelJob(ctx, c, org, in.ID, in.Run, in.Reason, in.FencingToken)
}

const (
	minJobLeaseSeconds = 10
	maxJobLeaseSeconds = 3600
)

// gpuJobClaimReq acquires an exclusive Quasar lease for a worker to execute one GPU job.
type gpuJobClaimReq struct {
	// ID is the GPU job identifier bound from the URL path.
	ID string `json:"id"`
	// RunID optionally identifies the workflow run execution; defaults to ID when omitted.
	RunID string `json:"run_id,omitempty"`
	// WorkerID identifies the claiming compute worker node; defaults to the authenticated principal when omitted.
	WorkerID string `json:"worker_id,omitempty"`
	// DeviceID optionally binds the claim to one linked device id ("dev_..."), enforcing active Quasar device reservations.
	DeviceID string `json:"device_id,omitempty"`
	// ReservationID authorizes execution on a device held under an active exclusive reservation.
	ReservationID string `json:"reservation_id,omitempty"`
	// DeviceFencingToken optionally pins the expected monotonic Quasar fencing token of the targeted device reservation.
	DeviceFencingToken uint64 `json:"device_fencing_token,omitempty"`
	// LeaseSeconds bounds the initial exclusive claim lease duration in seconds (default 120, min 10, max 3600).
	LeaseSeconds int `json:"lease_seconds,omitempty"`
	// IdempotencyKey makes duplicate claim retries by the same worker return the existing active lease and signed receipt instead of 409.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	// TrustPlane optionally declares the claiming worker's trust plane ("corp-private" or "community-oss"); Plane-1 workers are rejected fail-closed on corp-private GPU queues.
	TrustPlane string `json:"trust_plane,omitempty"`
	// Sandbox optionally declares the claiming worker's isolation runtime (e.g. "hanzo-vm").
	Sandbox string `json:"sandbox,omitempty"`
}

// gpuJobRenewReq extends an active GPU job lease while enforcing the worker's
// current monotonic Quasar fencing token.
type gpuJobRenewReq struct {
	// ID is the GPU job identifier bound from the URL path.
	ID string `json:"id"`
	// WorkerID identifies the worker holding the active claim; defaults to the authenticated principal when omitted.
	WorkerID string `json:"worker_id,omitempty"`
	// FencingToken is the worker's current monotonic Quasar fencing token; zero or stale tokens are rejected fail-closed with 409 Conflict.
	FencingToken uint64 `json:"fencing_token" validate:"required"`
	// LeaseSeconds bounds the renewed lease duration in seconds (default 120, min 10, max 3600).
	LeaseSeconds int `json:"lease_seconds,omitempty"`
}

// gpuJobCompleteReq commits a terminal GPU job execution outcome gated by the
// worker's monotonic Quasar fencing token and emits a signed ML-DSA-65 receipt.
type gpuJobCompleteReq struct {
	// ID is the GPU job identifier bound from the URL path.
	ID string `json:"id"`
	// WorkerID identifies the worker committing completion; defaults to the authenticated principal when omitted.
	WorkerID string `json:"worker_id,omitempty"`
	// FencingToken is the worker's current monotonic Quasar fencing token; split-brain workers with lower tokens are rejected fail-closed with 409 Conflict.
	FencingToken uint64 `json:"fencing_token" validate:"required"`
	// Status is the terminal execution outcome: "succeeded" (default) or "failed".
	Status string `json:"status,omitempty"`
	// Result is the optional canonical JSON execution output bound into the signed receipt's SHA3-256 output_commitment.
	Result json.RawMessage `json:"result,omitempty"`
	// ErrorMessage records the failure reason when Status is "failed".
	ErrorMessage string `json:"error_message,omitempty"`
	// DurationMS is the measured execution duration in milliseconds recorded in the signed receipt.
	DurationMS int64 `json:"duration_ms,omitempty"`
	// GPUSeconds is the measured accelerator runtime in GPU-seconds recorded in the signed receipt.
	GPUSeconds float64 `json:"gpu_seconds,omitempty"`
	// IdempotencyKey makes identical completion retries by the committing worker return the original signed receipt idempotently.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// gpuJobLeaseOut returns the Quasar-certified GPU job lease state, monotonic
// fencing token, and signed ML-DSA-65 execution receipt.
type gpuJobLeaseOut struct {
	// JobID is the GPU job identifier.
	JobID string `json:"job_id"`
	// RunID identifies this execution of the job.
	RunID string `json:"run_id,omitempty"`
	// Org is the owning IAM organization slug.
	Org string `json:"org"`
	// DeviceID is the targeted compute device id when device-pinned.
	DeviceID string `json:"device_id,omitempty"`
	// ReservationID is the authorizing reservation id when bound to a reserved device.
	ReservationID string `json:"reservation_id,omitempty"`
	// WorkerID identifies the worker holding or completing the exclusive job lease.
	WorkerID string `json:"worker_id,omitempty"`
	// Attempt is the 1-based execution attempt number, incremented on each re-claim after expiry.
	Attempt int `json:"attempt"`
	// State is the closed job lease lifecycle state: claimed, completed, failed, or canceled.
	State JobLeaseState `json:"state"`
	// FencingToken is the strictly monotonic Quasar fencing epoch authorizing this lease state.
	FencingToken uint64 `json:"fencing_token"`
	// DeviceFencingToken is the Quasar device lease epoch verified at claim time, when device-pinned.
	DeviceFencingToken uint64 `json:"device_fencing_token,omitempty"`
	// LeaseKey is the canonical org-scoped Quasar consensus key ("/hanzo/ha/compute/orgs/<org>/jobs/<job_id>").
	LeaseKey string `json:"lease_key"`
	// ClaimedAt is the RFC3339 UTC timestamp when the current attempt was claimed.
	ClaimedAt string `json:"claimed_at,omitempty"`
	// ExpiresAt is the RFC3339 UTC timestamp when an active claim lease expires.
	ExpiresAt string `json:"expires_at,omitempty"`
	// CompletedAt is the RFC3339 UTC timestamp when the job reached a terminal state.
	CompletedAt string `json:"completed_at,omitempty"`
	// ResultDigest is the 64-hex SHA3-256 digest of the canonical completion output.
	ResultDigest string `json:"result_digest,omitempty"`
	// Receipt is the FIPS 204 ML-DSA-65 signed execution receipt emitted for claim or completion transitions.
	Receipt *ComputeReceiptEnvelope `json:"receipt,omitempty"`
}

func parseJobLeaseTTL(seconds int) (time.Duration, error) {
	if seconds == 0 {
		return defaultJobHeartbeat, nil
	}
	if seconds < minJobLeaseSeconds || seconds > maxJobLeaseSeconds {
		return 0, zip.Errorf(http.StatusBadRequest, "lease_seconds must be between %d and %d", minJobLeaseSeconds, maxJobLeaseSeconds)
	}
	return time.Duration(seconds) * time.Second, nil
}

func toGPUJobLeaseOut(jl JobLease, rcpt *ComputeReceiptEnvelope) *gpuJobLeaseOut {
	out := &gpuJobLeaseOut{
		JobID:              jl.JobID,
		RunID:              jl.RunID,
		Org:                jl.Org,
		DeviceID:           jl.DeviceID,
		ReservationID:      jl.ReservationID,
		WorkerID:           jl.WorkerID,
		Attempt:            jl.Attempt,
		State:              jl.State,
		FencingToken:       jl.FencingToken,
		DeviceFencingToken: jl.DeviceFencingToken,
		LeaseKey:           jl.LeaseKey,
		ResultDigest:       jl.ResultDigest,
		Receipt:            rcpt,
	}
	if !jl.ClaimedAt.IsZero() {
		out.ClaimedAt = jl.ClaimedAt.UTC().Format(time.RFC3339)
	}
	if !jl.ExpiresAt.IsZero() {
		out.ExpiresAt = jl.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if !jl.CompletedAt.IsZero() {
		out.CompletedAt = jl.CompletedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func resolveWorkerID(c *zip.Ctx, requested string) (string, error) {
	callerUser, _ := reservationHolder(c)
	req := strings.TrimSpace(requested)
	if req == "" {
		if callerUser == "" {
			return "", zip.ErrBadRequest("worker_id is required")
		}
		return callerUser, nil
	}
	if !principal.Super(c) && req != callerUser {
		return "", zip.ErrForbidden("worker_id must match authenticated principal")
	}
	return req, nil
}

func mapJobLeaseError(c *zip.Ctx, now time.Time, err error) error {
	var jConflict *JobLeaseConflictError
	if errors.As(err, &jConflict) {
		retry := max(int(math.Ceil(jConflict.ExpiresAt.Sub(now).Seconds())), 1)
		c.SetHeader("Retry-After", strconv.Itoa(retry))
		return (&zip.HTTPError{
			Status: http.StatusConflict,
			Code:   "job_already_claimed",
			Msg:    jConflict.Error(),
		}).With(map[string]any{
			"lease_key":           jConflict.LeaseKey,
			"expires_at":          jConflict.ExpiresAt.UTC().Format(time.RFC3339),
			"retry_after_seconds": retry,
		})
	}
	var resConflict *ReservationConflictError
	if errors.As(err, &resConflict) {
		c.SetHeader("Retry-After", strconv.Itoa(resConflict.RetryAfterSeconds))
		return resConflict.HTTPError()
	}
	switch {
	case errors.Is(err, ErrLeaseQuorumLost):
		return zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	case errors.Is(err, ErrLeaseNotFound):
		return zip.ErrNotFound("gpu job lease not found")
	case errors.Is(err, ErrLeaseHolderMismatch):
		return zip.ErrForbidden("caller does not hold this gpu job lease")
	case errors.Is(err, ErrStaleFencingToken):
		return &zip.HTTPError{Status: http.StatusConflict, Code: "stale_fencing_token", Msg: "stale or invalid fencing token"}
	case errors.Is(err, ErrLeaseExpired):
		return &zip.HTTPError{Status: http.StatusConflict, Code: "lease_expired", Msg: err.Error()}
	case errors.Is(err, ErrJobLeaseTerminal):
		return &zip.HTTPError{Status: http.StatusConflict, Code: "job_terminal", Msg: err.Error()}
	default:
		return err
	}
}

// claimGPUQueueJob acquires an exclusive Quasar-backed lease with a strictly
// monotonic fencing token for one GPU job and emits an ML-DSA-65 signed claim
// receipt. Duplicate claims by contending workers fail closed with 409 Conflict;
// expired leases may be re-claimed with a strictly higher fencing token.
//
// Example: {"worker_id":"worker-1","lease_seconds":120}
// Response: {"job_id":"job-1","run_id":"job-1","org":"hanzo","worker_id":"worker-1","attempt":1,"state":"claimed","fencing_token":1,"lease_key":"/hanzo/ha/compute/orgs/hanzo/jobs/job-1"}
func (o ops) claimGPUQueueJob(ctx context.Context, in *gpuJobClaimReq) (*gpuJobLeaseOut, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if o.State.leases == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	jobID := strings.TrimSpace(in.ID)
	if jobID == "" || !fleetJobRE.MatchString(jobID) {
		return nil, zip.ErrBadRequest("invalid job id")
	}
	ttl, err := parseJobLeaseTTL(in.LeaseSeconds)
	if err != nil {
		return nil, err
	}
	callerUser, _ := reservationHolder(c)
	workerID, err := resolveWorkerID(c, in.WorkerID)
	if err != nil {
		return nil, err
	}
	if rawPlane := strings.TrimSpace(in.TrustPlane); rawPlane != "" {
		parsedPlane, ok := ParseTrustPlane(rawPlane)
		if !ok {
			return nil, mapWorkerBeeError(fmt.Errorf("%w: unknown trust_plane %q", ErrPlaneIsolationDenied, rawPlane))
		}
		if err := CheckDispatchToWorker(
			JobIsolationSpec{Org: org, Visibility: "private", WorkloadClass: "gpu-queue"},
			WorkerIsolationProfile{WorkerID: workerID, TrustPlane: parsedPlane, Sandbox: in.Sandbox},
		); err != nil {
			return nil, mapWorkerBeeError(err)
		}
	}
	deviceID := ""
	if rawDev := strings.TrimSpace(in.DeviceID); rawDev != "" {
		deviceID, err = jobTarget(rawDev)
		if err != nil {
			return nil, err
		}
		// Verify caller's org owns deviceID BEFORE touching Quasar or returning
		// any device/reservation conflict metadata.
		if _, err = deviceOf(ctx, org, deviceID); err != nil {
			return nil, err
		}
	}
	// Verify the job belongs to org BEFORE touching Quasar or returning any
	// device/reservation conflict metadata.
	job, err := o.getJob(ctx, org, jobID)
	if err != nil {
		return nil, err
	}
	if job.GPU != "" {
		if deviceID != "" && !strings.EqualFold(deviceID, job.GPU) {
			return nil, zip.ErrBadRequest("device_id does not match job target device")
		}
		if deviceID == "" {
			deviceID = job.GPU
			if _, err = deviceOf(ctx, org, deviceID); err != nil {
				return nil, err
			}
		}
	}

	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	idem := cmp.Or(strings.TrimSpace(in.IdempotencyKey), strings.TrimSpace(c.Header("Idempotency-Key")))

	jl, _, qerr := o.State.leases.ClaimJobLease(ctx, JobClaimRequest{
		Org:                org,
		JobID:              jobID,
		RunID:              cmp.Or(strings.TrimSpace(in.RunID), job.RunID),
		DeviceID:           deviceID,
		ReservationID:      strings.TrimSpace(in.ReservationID),
		Holder:             callerUser,
		IsSuper:            principal.Super(c),
		WorkerID:           workerID,
		DeviceFencingToken: in.DeviceFencingToken,
		TTL:                ttl,
		IdempotencyKey:     idem,
	})
	if qerr != nil {
		return nil, mapJobLeaseError(c, o.now(), qerr)
	}

	if err := st.upsertJobLease(ctx, jl); err != nil {
		return nil, mapJobLeaseError(c, o.now(), err)
	}
	rcpt, rerr := o.emitComputeReceipt(ctx, st, buildJobClaimReceipt(o.verifierID(), jl))
	if rerr != nil {
		if he, ok := errors.AsType[*zip.HTTPError](rerr); ok {
			return nil, he
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "sign gpu job claim receipt: %v", rerr)
	}
	return toGPUJobLeaseOut(jl, rcpt), nil
}

// renewGPUQueueJob extends an active Quasar GPU job lease and strictly advances
// its monotonic fencing token. Workers presenting a zero, stale, or superseded
// fencing token or an expired lease are rejected fail-closed with 409 Conflict.
//
// Example: {"worker_id":"worker-1","fencing_token":1,"lease_seconds":120}
// Response: {"job_id":"job-1","run_id":"job-1","org":"hanzo","worker_id":"worker-1","attempt":1,"state":"claimed","fencing_token":2,"lease_key":"/hanzo/ha/compute/orgs/hanzo/jobs/job-1"}
func (o ops) renewGPUQueueJob(ctx context.Context, in *gpuJobRenewReq) (*gpuJobLeaseOut, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if o.State.leases == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	jobID := strings.TrimSpace(in.ID)
	if jobID == "" || !fleetJobRE.MatchString(jobID) {
		return nil, zip.ErrBadRequest("invalid job id")
	}
	ttl, err := parseJobLeaseTTL(in.LeaseSeconds)
	if err != nil {
		return nil, err
	}
	workerID, err := resolveWorkerID(c, in.WorkerID)
	if err != nil {
		return nil, err
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}

	jl, qerr := o.State.leases.RenewJobLease(ctx, JobRenewRequest{
		Org:            org,
		JobID:          jobID,
		WorkerID:       workerID,
		PresentedToken: in.FencingToken,
		TTL:            ttl,
	})
	if qerr != nil {
		return nil, mapJobLeaseError(c, o.now(), qerr)
	}
	if err := st.upsertJobLease(ctx, jl); err != nil {
		return nil, mapJobLeaseError(c, o.now(), err)
	}
	return toGPUJobLeaseOut(jl, nil), nil
}

// completeGPUQueueJob commits a terminal GPU job outcome ("succeeded" or "failed")
// gated by the worker's current monotonic Quasar fencing token and emits an
// idempotent FIPS 204 ML-DSA-65 signed execution completion receipt. Split-brain
// stale workers with lower fencing tokens are rejected fail-closed with 409 Conflict.
//
// Example: {"worker_id":"worker-1","fencing_token":2,"status":"succeeded","result":{"exitCode":0},"duration_ms":4200,"gpu_seconds":4.2}
// Response: {"job_id":"job-1","run_id":"job-1","org":"hanzo","worker_id":"worker-1","attempt":1,"state":"completed","fencing_token":3,"lease_key":"/hanzo/ha/compute/orgs/hanzo/jobs/job-1"}
func (o ops) completeGPUQueueJob(ctx context.Context, in *gpuJobCompleteReq) (*gpuJobLeaseOut, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if o.State.leases == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	jobID := strings.TrimSpace(in.ID)
	if jobID == "" || !fleetJobRE.MatchString(jobID) {
		return nil, zip.ErrBadRequest("invalid job id")
	}
	workerID, err := resolveWorkerID(c, in.WorkerID)
	if err != nil {
		return nil, err
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}

	var failed bool
	switch strings.ToLower(strings.TrimSpace(in.Status)) {
	case "", "succeeded", "completed":
		failed = false
	case "failed":
		failed = true
	default:
		return nil, zip.ErrBadRequest("status must be succeeded or failed")
	}

	outputBytes := bytes.TrimSpace(in.Result)
	if len(outputBytes) > 0 && !json.Valid(outputBytes) {
		return nil, zip.ErrBadRequest("result must be valid JSON")
	}
	if len(outputBytes) == 0 {
		if failed && strings.TrimSpace(in.ErrorMessage) != "" {
			outputBytes, _ = json.Marshal(map[string]string{"error": strings.TrimSpace(in.ErrorMessage)})
		} else {
			outputBytes = []byte("{}")
		}
	}
	var canonicalAny any
	if json.Unmarshal(outputBytes, &canonicalAny) == nil {
		if canon, merr := json.Marshal(canonicalAny); merr == nil {
			outputBytes = canon
		}
	}
	resultDigest := ComputeSHA3Commitment(outputBytes)
	idem := cmp.Or(strings.TrimSpace(in.IdempotencyKey), strings.TrimSpace(c.Header("Idempotency-Key")))

	jl, _, qerr := o.State.leases.CompleteJobLease(ctx, JobCompleteRequest{
		Org:            org,
		JobID:          jobID,
		WorkerID:       workerID,
		PresentedToken: in.FencingToken,
		Failed:         failed,
		ResultDigest:   resultDigest,
		Reason:         strings.TrimSpace(in.ErrorMessage),
		IdempotencyKey: idem,
	})
	if qerr != nil {
		return nil, mapJobLeaseError(c, o.now(), qerr)
	}

	if err := st.upsertJobLease(ctx, jl); err != nil {
		return nil, mapJobLeaseError(c, o.now(), err)
	}
	rcpt, rerr := o.emitComputeReceipt(ctx, st, buildJobCompleteReceipt(o.verifierID(), jl, in.DurationMS, in.GPUSeconds, outputBytes))
	if rerr != nil {
		if he, ok := errors.AsType[*zip.HTTPError](rerr); ok {
			return nil, he
		}
		return nil, zip.Errorf(http.StatusInternalServerError, "sign gpu job completion receipt: %v", rerr)
	}
	return toGPUJobLeaseOut(jl, rcpt), nil
}

func (o ops) enqueueGPUJob(ctx context.Context, c *zip.Ctx, org string, in *jobSubmit, allowShared bool) (*jobSubmitted, error) {
	id := strings.TrimSpace(in.ID)
	if id == "" {
		id = mintFleetJobID()
	} else if !fleetJobRE.MatchString(id) {
		return nil, zip.ErrBadRequest("invalid job id")
	}
	jobType := cmp.Or(strings.TrimSpace(in.Type), "research.bench")
	if isEvalJob(jobType) {
		return nil, zip.Errorf(http.StatusUnprocessableEntity, "%s jobs are made by the eval service for a run of POST /v1/eval/runs; a caller does not submit them", jobType)
	}
	target, gpuIdx, err := parseGPUTarget(in.GPU, allowShared)
	if err != nil {
		return nil, err
	}
	queue := gpuNamespace
	if target != "" {
		queue = gpuQueuePrefix + target
		if _, err = deviceOf(ctx, org, target); err != nil {
			return nil, err
		}
	}
	rawInput, whenIdleOnly, err := prepareGPUJobInput(jobType, in, gpuIdx)
	if err != nil {
		return nil, err
	}
	timeoutSecs := in.TimeoutSeconds
	if timeoutSecs <= 0 {
		timeoutSecs = defaultJobTimeoutSecs
	}
	if timeoutSecs > maxJobTimeoutSecs {
		timeoutSecs = maxJobTimeoutSecs
	}
	attempts := in.Attempts
	if attempts <= 0 {
		attempts = 1
	}
	if attempts > maxJobAttempts {
		attempts = maxJobAttempts
	}
	resID, whenIdle, presentedToken := fleetJobLeaseHints(in, rawInput)
	whenIdle = whenIdle || whenIdleOnly
	callerUser, _ := reservationHolder(c)
	var admittedToken uint64
	if target != "" {
		if o.State.leases == nil {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
		}
		tok, qerr := o.State.leases.CheckDeviceAdmission(ctx, org, target, resID, callerUser, principal.Super(c), presentedToken)
		if qerr != nil {
			var conflict *ReservationConflictError
			if errors.As(qerr, &conflict) {
				c.SetHeader("Retry-After", strconv.Itoa(conflict.RetryAfterSeconds))
				return nil, conflict.HTTPError()
			}
			if errors.Is(qerr, ErrStaleFencingToken) {
				return nil, &zip.HTTPError{Status: http.StatusConflict, Code: "stale_fencing_token", Msg: "stale or invalid fencing token"}
			}
			if errors.Is(qerr, ErrLeaseExpired) {
				return nil, &zip.HTTPError{Status: http.StatusConflict, Code: "lease_expired", Msg: qerr.Error()}
			}
			if errors.Is(qerr, ErrLeaseQuorumLost) {
				return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
			}
			return nil, qerr
		}
		admittedToken = tok
	}
	st, err := o.reservationsFor(org)
	if err != nil {
		return nil, err
	}
	if err := st.checkJobAdmission(ctx, target, resID, callerUser, principal.Super(c), whenIdle, o.now()); err != nil {
		var conflict *ReservationConflictError
		if errors.As(err, &conflict) {
			c.SetHeader("Retry-After", strconv.Itoa(conflict.RetryAfterSeconds))
			return nil, conflict.HTTPError()
		}
		return nil, err
	}
	if admittedToken > 0 && target != "" {
		rawInput = attachJobFencingMetadata(rawInput, target, admittedToken)
	}
	act, err := workflow.WorkflowEnqueue(asCaller(ctx, org), &client.EnqueueIn{
		Namespace: gpuNamespace,
		ID:        id,
		Type:      jobType,
		Queue:     queue,
		Input:     rawInput,
		Attempts:  attempts,
		Heartbeat: defaultJobHeartbeat.String(),
		Start:     defaultJobWaitWindow.String(),
		Close:     (time.Duration(timeoutSecs) * time.Second).String(),
	})
	if err != nil {
		if errors.Is(err, cloud.ErrNoPeer) {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "tasks engine not ready")
		}
		if he, ok := errors.AsType[*zip.HTTPError](err); ok {
			return nil, he
		}
		return nil, zip.Errorf(http.StatusBadGateway, "enqueue: %v", err)
	}
	runID := id
	status := "queued"
	if act != nil && len(act.Row) > 0 {
		var row tasks.StandaloneActivity
		if json.Unmarshal(act.Row, &row) == nil {
			if row.TaskQueue != "" {
				target = gpuTarget(row.TaskQueue)
			}
			if row.Type.Name != "" {
				jobType = row.Type.Name
			}
			if row.Execution.RunId != "" {
				runID = row.Execution.RunId
			}
			if row.Status != "" {
				status = normalizeStatus(row.Status)
			}
		}
	}
	return &jobSubmitted{
		ID:           id,
		RunID:        runID,
		Type:         jobType,
		Status:       status,
		GPU:          target,
		FencingToken: admittedToken,
	}, nil
}

func attachJobFencingMetadata(rawInput json.RawMessage, deviceID string, token uint64) json.RawMessage {
	if token == 0 || strings.TrimSpace(deviceID) == "" {
		return rawInput
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rawInput, &obj); err != nil || obj == nil {
		return rawInput
	}
	obj["fencing_token"] = json.RawMessage(strconv.FormatUint(token, 10))
	if key, err := QuasarDeviceLeaseKey(deviceID); err == nil {
		if b, merr := json.Marshal(key); merr == nil {
			obj["lease_key"] = b
		}
	}
	if enc, err := json.Marshal(obj); err == nil {
		return enc
	}
	return rawInput
}

func (o ops) getJob(ctx context.Context, org, rawID string) (*gpuJob, error) {
	id := strings.TrimSpace(rawID)
	if id == "" {
		return nil, zip.ErrBadRequest("job id required")
	}
	ns := gpuNamespace
	act, err := workflow.WorkflowActivity(asCaller(ctx, org), &client.ActivityIn{
		Namespace: ns,
		ID:        id,
	})
	if isNotFoundErr(err) {
		ns = legacyGPUNamespace
		act, err = workflow.WorkflowActivity(asCaller(ctx, org), &client.ActivityIn{
			Namespace: ns,
			ID:        id,
		})
	}
	if err != nil {
		if errors.Is(err, cloud.ErrNoPeer) {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "tasks engine not ready")
		}
		if he, ok := errors.AsType[*zip.HTTPError](err); ok {
			return nil, he
		}
		return nil, zip.Errorf(http.StatusBadGateway, "describe job: %v", err)
	}
	if act == nil || len(act.Row) == 0 {
		return nil, zip.ErrNotFound("job not found")
	}
	var row gpuActivityRow
	if err := json.Unmarshal(act.Row, &row); err != nil {
		return nil, zip.Errorf(http.StatusBadGateway, "decode job: %v", err)
	}
	j := toGPUJobRow(row, time.Now().UTC())
	j.Namespace = ns
	if row.Result != nil && !isEvalJob(row.Type.Name) {
		if b, err := json.Marshal(row.Result); err == nil && string(b) != "null" {
			j.Result = b
		}
	}
	return &j, nil
}

func (o ops) cancelJob(ctx context.Context, c *zip.Ctx, org, rawID, rawRun, rawReason string, presentedToken uint64) (*jobCanceled, error) {
	id := strings.TrimSpace(rawID)
	if id == "" {
		return nil, zip.ErrBadRequest("job id required")
	}
	run := cmp.Or(strings.TrimSpace(rawRun), id)
	reason := cmp.Or(strings.TrimSpace(rawReason), "canceled from console")
	isSuper := principal.Super(c)
	if c != nil {
		if rawTok := strings.TrimSpace(c.Header("X-Fencing-Token")); rawTok != "" {
			tok, perr := strconv.ParseUint(rawTok, 10, 64)
			if perr != nil || tok == 0 {
				return nil, zip.ErrBadRequest("X-Fencing-Token must be a positive integer")
			}
			if presentedToken > 0 && presentedToken != tok {
				return nil, zip.ErrBadRequest("X-Fencing-Token does not match fencing_token")
			}
			presentedToken = tok
		}
	}

	var (
		hasLease   bool
		existingJL JobLease
	)
	if o.State.leases == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
	}
	jl, ok, qerr := o.State.leases.InspectJobLease(ctx, org, id)
	if qerr != nil {
		if errors.Is(qerr, ErrLeaseQuorumLost) {
			return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
		}
		if errors.Is(qerr, ErrLeaseHolderMismatch) {
			return nil, zip.ErrNotFound("job not found")
		}
		return nil, qerr
	}
	if ok {
		hasLease = true
		existingJL = jl
		if jl.State == JobLeaseCompleted || jl.State == JobLeaseFailed {
			return nil, &zip.HTTPError{Status: http.StatusConflict, Code: "job_terminal", Msg: fmt.Sprintf("job %s already %s", id, jl.State)}
		}
		if !isSuper && presentedToken == 0 {
			return nil, zip.ErrBadRequest("fencing_token (or X-Fencing-Token header) is required to cancel a leased gpu job")
		}
		if presentedToken > 0 {
			if jl.State != JobLeaseCanceled && presentedToken != jl.FencingToken {
				return nil, &zip.HTTPError{Status: http.StatusConflict, Code: "stale_fencing_token", Msg: "stale or invalid fencing token"}
			}
			if jl.State == JobLeaseCanceled && presentedToken < jl.FencingToken {
				return nil, &zip.HTTPError{Status: http.StatusConflict, Code: "stale_fencing_token", Msg: "stale or invalid fencing token"}
			}
		}
	}

	_, err := workflow.WorkflowCancel(asCaller(ctx, org), &client.CancelIn{
		Namespace: gpuNamespace, ID: id, Run: run, Reason: reason,
	})
	if isNotFoundErr(err) {
		_, err = workflow.WorkflowCancel(asCaller(ctx, org), &client.CancelIn{
			Namespace: legacyGPUNamespace, ID: id, Run: run, Reason: reason,
		})
	}
	if err != nil {
		// If this job is actively held under a Quasar job lease in this org and
		// no workflow peer is mounted (e.g. direct lease-plane cancel), still
		// seal the Quasar cancellation tombstone; otherwise preserve workflow error.
		if !(hasLease && errors.Is(err, cloud.ErrNoPeer)) {
			if errors.Is(err, cloud.ErrNoPeer) {
				return nil, zip.Errorf(http.StatusServiceUnavailable, "tasks engine not ready")
			}
			if he, ok := errors.AsType[*zip.HTTPError](err); ok {
				return nil, he
			}
			return nil, zip.Errorf(http.StatusBadGateway, "cancel: %v", err)
		}
	}

	out := &jobCanceled{Canceled: id, Run: run}
	if o.State.leases != nil {
		canceledJL, _, cerr := o.State.leases.CancelJobLease(ctx, JobCancelRequest{
			Org:            org,
			JobID:          id,
			RunID:          cmp.Or(existingJL.RunID, run),
			DeviceID:       existingJL.DeviceID,
			PresentedToken: presentedToken,
			IsSuper:        isSuper,
			Reason:         reason,
		})
		if cerr != nil {
			switch {
			case errors.Is(cerr, ErrLeaseQuorumLost):
				return nil, zip.Errorf(http.StatusServiceUnavailable, "quasar lease authority unavailable (fail-closed)")
			case errors.Is(cerr, ErrLeaseHolderMismatch):
				return nil, zip.ErrForbidden("caller does not own this gpu job lease")
			case errors.Is(cerr, ErrStaleFencingToken):
				return nil, &zip.HTTPError{Status: http.StatusConflict, Code: "stale_fencing_token", Msg: "stale or invalid fencing token"}
			case errors.Is(cerr, ErrJobLeaseTerminal):
				return nil, &zip.HTTPError{Status: http.StatusConflict, Code: "job_terminal", Msg: cerr.Error()}
			default:
				return nil, cerr
			}
		}
		out.FencingToken = canceledJL.FencingToken
		out.LeaseKey = canceledJL.LeaseKey
		var st *reservationStore
		if o.State.reservations != nil {
			if s, serr := o.reservationsFor(org); serr == nil {
				st = s
				_ = st.upsertJobLease(ctx, canceledJL)
			}
		}
		rcpt, rerr := o.emitComputeReceipt(ctx, st, buildJobCancelReceipt(
			o.verifierID(), org, canceledJL.JobID, canceledJL.RunID,
			canceledJL.DeviceID, canceledJL.WorkerID, canceledJL.LeaseKey,
			canceledJL.FencingToken, reason, canceledJL.CompletedAt,
		))
		if rerr != nil {
			if he, ok := errors.AsType[*zip.HTTPError](rerr); ok {
				return nil, he
			}
			return nil, zip.Errorf(http.StatusInternalServerError, "sign gpu job cancel receipt: %v", rerr)
		}
		out.Receipt = rcpt
	}
	return out, nil
}
