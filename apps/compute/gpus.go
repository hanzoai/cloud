// gpus.go — Top-level /v1/gpus resource group and the ONE canonical GPU queue
// implementation (namespace "gpu", with rolling-upgrade compatibility folding
// legacy "gpu-jobs" reads/cancels).
//
// Composes orthogonally with /v1/devices: 1 linked device can host 0..N
// independently addressable physical GPUs (<device_id>:<index>), alongside
// dialed-in BYO fleet workers and Visor-provisioned cloud GPU machines.
//
// Existing /v1/compute/fleet/jobs* routes are thin aliases over the exact same
// queue functions defined here — zero duplicated queue or admission logic.

package compute

import (
	"cmp"
	"context"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	computepeer "hanzo.ai/cloud/client/compute"
	"hanzo.ai/cloud/samples"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

const (
	// gpuNamespace is the canonical tasks namespace for the org's GPU queue.
	gpuNamespace = "gpu"
	// legacyGPUNamespace is the deprecated pre-canonical namespace retained during
	// rolling upgrades so existing hanzod workers polling "gpu-jobs" stay visible
	// and manageable with zero dropped in-flight jobs.
	legacyGPUNamespace = "gpu-jobs"
	// jobsNamespace aliases gpuNamespace for callers inside this package.
	jobsNamespace  = gpuNamespace
	gpuQueuePrefix = "gpu:"
	// evalJobPrefix begins the type of every job the eval service makes. The queue
	// takes them from the service and from nobody else.
	evalJobPrefix = "eval."
)

const maxGPUIndex = 64

var fleetJobRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// deviceRE is the id the device registry issues a machine at link: dev_ (or src_, for
// one linked before /v1/devices) and 32 lowercase hex digits. A queue names a machine
// by it and by nothing its owner typed.
var deviceRE = regexp.MustCompile(`^(?:dev|src)_[0-9a-f]{32}$`)

// mountGPURoutes wires the top-level /v1/gpus resource group onto app.
// Static routes register before /:id so "queue" and "run" are never captured as ids.
func mountGPURoutes(app cloud.Router, o ops) {
	gpus := app.Group("/v1/gpus")
	gpus.Get("", o.listOrgGPUs,
		zip.WithOperationID("listOrgGpus"), zip.WithTags("gpus"))
	gpus.Get("/queue", o.listGPUQueue,
		zip.WithOperationID("listGpuQueue"), zip.WithTags("gpus"))
	gpus.Get("/queue/:id", o.getGPUQueueJob,
		zip.WithOperationID("getGpuQueueJob"), zip.WithTags("gpus"))
	gpus.Post("/queue/:id/claim", o.claimGPUQueueJob,
		zip.WithOperationID("claimGpuQueueJob"), zip.WithTags("gpus"))
	gpus.Post("/queue/:id/renew", o.renewGPUQueueJob,
		zip.WithOperationID("renewGpuQueueJob"), zip.WithTags("gpus"))
	gpus.Post("/queue/:id/complete", o.completeGPUQueueJob,
		zip.WithOperationID("completeGpuQueueJob"), zip.WithTags("gpus"))
	gpus.Delete("/queue/:id", o.cancelGPUQueueJob,
		zip.WithOperationID("deleteGpuQueueJob"), zip.WithTags("gpus"))
	gpus.Post("/queue/:id/cancel", o.cancelGPUQueueJob,
		zip.WithOperationID("cancelGpuQueueJob"), zip.WithTags("gpus"))
	gpus.Post("/run", o.runGPU,
		zip.WithOperationID("runGpu"), zip.WithTags("gpus"))
	gpus.Get("/:id", o.getOrgGPU,
		zip.WithOperationID("getOrgGpu"), zip.WithTags("gpus"))
	gpus.Post("/:id/run", o.runGPUByID,
		zip.WithOperationID("runGpuById"), zip.WithTags("gpus"))
}

// ---- first-class GPU shapes (/v1/gpus) ----

// GPU is a single independently addressable physical accelerator in the caller
// org's fleet, composed across linked devices (/v1/devices), BYO fleet workers,
// and Visor-provisioned cloud GPU machines.
type GPU struct {
	// ID is this physical accelerator's stable address ("<device_id>:<index>",
	// e.g. "dev_0123...cdef:0" or "gpu-1:0").
	ID string `json:"id"`
	// DeviceID is the /v1/devices identifier of the host device holding this GPU,
	// or the host machine id for a cloud-provisioned GPU.
	DeviceID string `json:"device_id"`
	// Index is the zero-based ordinal of this physical accelerator on its host
	// device (0..N-1). Legacy single-GPU devices synthesize index 0.
	Index int `json:"index"`
	// Name is the accelerator model name as reported by the host or provider
	// (e.g. "NVIDIA H100 80GB", "NVIDIA GB10", "AMD Strix Halo").
	Name string `json:"name"`
	// Backend is the compute runtime backend ("cuda", "rocm", "metal", or "vulkan").
	Backend string `json:"backend,omitempty"`
	// MemoryGB is the accelerator's VRAM or unified memory capacity in GiB, when reported.
	MemoryGB int `json:"memory_gb,omitempty"`
	// UtilizationPct is the latest observed GPU utilization percentage (0..100).
	// Omitted when no live telemetry has been reported, never fabricated as 0.
	UtilizationPct *float64 `json:"utilization_pct,omitempty"`
	// Status is the accelerator's operational state: "idle", "busy", "offline", or
	// "unknown" when a queue outage prevents confirming idleness.
	Status string `json:"status"`
	// ActiveJobID is the id of the GPU queue job currently running on this GPU or device.
	ActiveJobID string `json:"active_job_id,omitempty"`
	// Queued is how many jobs are currently waiting in this GPU or device's queue.
	Queued int `json:"queued"`
	// Source identifies the inventory plane this GPU came from: "device", "byo", or "cloud".
	Source string `json:"source,omitempty"`
	// Hostname is the human-readable display label of the host device or machine.
	Hostname string `json:"hostname,omitempty"`
}

// gpuDeviceLink links a GPU back to its host /v1/devices record.
type gpuDeviceLink struct {
	// ID is the host device identifier in /v1/devices.
	ID string `json:"id"`
	// Name is the host device's display label.
	Name string `json:"name,omitempty"`
	// State is the host device's liveness state ("online" or "offline").
	State string `json:"state,omitempty"`
	// Fleet reports whether the org owns this device (true) or an individual member owns it.
	Fleet bool `json:"fleet,omitempty"`
	// ExecutionClasses lists the host device's advertised execution classes.
	ExecutionClasses []string `json:"execution_classes,omitempty"`
}

// gpuDetail is the detailed view of one physical accelerator returned by GET /v1/gpus/:id.
type gpuDetail struct {
	// ID is this physical accelerator's stable address ("<device_id>:<index>").
	ID string `json:"id"`
	// DeviceID is the /v1/devices identifier of the host device holding this GPU,
	// or the host machine id for a cloud-provisioned GPU.
	DeviceID string `json:"device_id"`
	// Index is the zero-based ordinal of this physical accelerator on its host device (0..N-1).
	Index int `json:"index"`
	// Name is the accelerator model name as reported by the host or provider.
	Name string `json:"name"`
	// Backend is the compute runtime backend ("cuda", "rocm", "metal", or "vulkan").
	Backend string `json:"backend,omitempty"`
	// MemoryGB is the accelerator's VRAM or unified memory capacity in GiB, when reported.
	MemoryGB int `json:"memory_gb,omitempty"`
	// UtilizationPct is the latest observed GPU utilization percentage (0..100).
	UtilizationPct *float64 `json:"utilization_pct,omitempty"`
	// Status is the accelerator's operational state: "idle", "busy", "offline", or
	// "unknown" when a queue outage prevents confirming idleness.
	Status string `json:"status"`
	// ActiveJobID is the id of the GPU queue job currently running on this GPU or device.
	ActiveJobID string `json:"active_job_id,omitempty"`
	// Queued is how many jobs are currently waiting in this GPU or device's queue.
	Queued int `json:"queued"`
	// Source identifies the inventory plane this GPU came from: "device", "byo", or "cloud".
	Source string `json:"source,omitempty"`
	// Hostname is the human-readable display label of the host device or machine.
	Hostname string `json:"hostname,omitempty"`
	// Device links back to the host /v1/devices record when hosted on a linked device.
	Device *gpuDeviceLink `json:"device,omitempty"`
	// ActiveJob is the full queue record of the job currently executing on this GPU, when any.
	ActiveJob *gpuJob `json:"active_job,omitempty"`
	// ActiveReservation is the exclusive reservation currently holding this device, when any.
	ActiveReservation *FleetReservation `json:"active_reservation,omitempty"`
	// QueueDepth is the number of queued jobs targeting this GPU or its host device.
	QueueDepth int `json:"queue_depth"`
	// Degraded identifies unavailable sources. Queue depth and active job
	// are unknown when the queue is listed here.
	Degraded []sourceFailure `json:"degraded,omitempty"`
}

// gpuQuery filters GET /v1/gpus within the caller's validated tenant org.
type gpuQuery struct {
	// DeviceID narrows results to GPUs hosted on one device (matched against device_id).
	DeviceID string `json:"device_id"`
	// Backend narrows results to one compute runtime backend ("cuda", "rocm", "metal", or "vulkan").
	Backend string `json:"backend"`
	// Idle, when true, returns only online GPUs that are currently idle (no active job, not busy).
	Idle bool `json:"idle"`
	// MinMemoryGB returns only GPUs with at least this many GiB of reported memory.
	MinMemoryGB int `json:"min_memory_gb"`
	// IncludeOffline, when true, includes stale offline BYO worker rows alongside live devices (still deduplicated per physical GPU).
	IncludeOffline bool `json:"include_offline"`
	// All, when true, disables physical-GPU deduplication and returns every raw device and BYO registration, including historical offline entries.
	All bool `json:"all"`
}

// orgGPUList is the caller org's first-class GPU inventory returned by GET /v1/gpus.
type orgGPUList struct {
	// GPUs is the caller org's physical accelerators matching the query filters,
	// one entry per physical card across linked devices, BYO workers, and cloud GPU machines.
	GPUs []GPU `json:"gpus"`
	// Degraded identifies unavailable sources. Queue counts and active jobs
	// are unknown when the queue is listed here.
	Degraded []sourceFailure `json:"degraded,omitempty"`
}

// gpuRef addresses one physical GPU by path :id.
type gpuRef struct {
	// ID is the physical GPU identifier ("<device_id>:<index>" or "<device_id>"), bound from the URL path.
	ID string `json:"id"`
}

// ---- peer lookup seams (replaced in unit tests) ----

// deviceOf is the active device of org that id names, as the registry answers for the
// caller. A device the org does not hold is a refusal and a registry that cannot answer
// is an error, never a job or a reservation that skips the check. A test replaces it.
var deviceOf = func(ctx context.Context, org, id string) (client.HostDevice, error) {
	out, err := computepeer.DevicesHosts(asCaller(ctx, org), &client.HostIn{ID: id})
	if err != nil {
		return client.HostDevice{}, zip.Errorf(http.StatusServiceUnavailable, "device registry: %v", err)
	}
	if len(out.Devices) != 1 {
		return client.HostDevice{}, zip.ErrBadRequest("no machine of this org has that device id")
	}
	return out.Devices[0], nil
}

// orgDevices returns all active devices visible to the caller in org from the
// device registry over the internal ZAP plane. Fail-soft on /v1/gpus inventory
// reads. A test replaces it.
var orgDevices = func(ctx context.Context, org string) ([]client.HostDevice, error) {
	out, err := computepeer.DevicesHosts(asCaller(ctx, org), &client.HostIn{All: true})
	if err != nil {
		return nil, err
	}
	return out.Devices, nil
}

// ---- GPU inventory composition (devices + BYO workers + cloud machines) ----

// listOrgGPUs returns the caller org's physical GPUs across all devices (linked
// /v1/devices nodes, dialed-in BYO workers, and Visor-provisioned cloud GPU
// machines), each as an independently addressable GPU object. Multi-GPU devices
// emit one entry per accelerator (index 0..N-1); legacy single-GPU devices
// synthesize index 0; CPU-only devices emit none.
//
// Supports query filters ?device_id=, ?backend=, ?idle=true, ?min_memory_gb=,
// ?include_offline=true, and ?all=true. By default, duplicate registrations for
// the same physical (hostname, index, backend) collapse to the freshest active
// registration and stale offline BYO worker rows are omitted.
//
// Response: {"gpus":[{"id":"dev_0123456789abcdef0123456789abcdef:0","device_id":"dev_0123456789abcdef0123456789abcdef","index":0,"name":"NVIDIA H100 80GB","backend":"cuda","memory_gb":80,"status":"idle","queued":0,"source":"device"}]}
func (o ops) listOrgGPUs(ctx context.Context, in *gpuQuery) (*orgGPUList, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	if in != nil && in.MinMemoryGB < 0 {
		return nil, zip.ErrBadRequest("min_memory_gb must be non-negative")
	}
	gpus, meta := o.composeOrgGPUs(ctx, c, org)
	all := in != nil && in.All
	includeOffline := all || (in != nil && in.IncludeOffline)
	hasDeviceFilter := in != nil && strings.TrimSpace(in.DeviceID) != ""
	if !all && !hasDeviceFilter {
		gpus = dedupeOrgGPUs(gpus, meta.freshness)
	}
	if !includeOffline && !hasDeviceFilter {
		gpus = dropStaleOfflineBYO(gpus)
	}
	return &orgGPUList{GPUs: filterOrgGPUs(gpus, in), Degraded: meta.degraded}, nil
}

// getOrgGPU returns detailed status for one physical GPU in the caller's org,
// including its linked /v1/devices metadata, latest telemetry, active job,
// active exclusive reservation, and queue depth. Accepts "<device_id>:<index>"
// or bare "<device_id>" (resolving to index 0).
//
// Response: {"id":"dev_0123456789abcdef0123456789abcdef:0","device_id":"dev_0123456789abcdef0123456789abcdef","index":0,"name":"NVIDIA H100 80GB","backend":"cuda","memory_gb":80,"status":"idle","queued":0,"queue_depth":0}
func (o ops) getOrgGPU(ctx context.Context, in *gpuRef) (*gpuDetail, error) {
	c, org, err := scope(ctx)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return nil, zip.ErrBadRequest("gpu id required")
	}
	gpus, meta := o.composeOrgGPUs(ctx, c, org)
	match, ok := findOrgGPU(gpus, id)
	if !ok {
		return nil, zip.ErrNotFound("gpu not found")
	}
	detail := gpuDetail{
		ID:             match.ID,
		DeviceID:       match.DeviceID,
		Index:          match.Index,
		Name:           match.Name,
		Backend:        match.Backend,
		MemoryGB:       match.MemoryGB,
		UtilizationPct: match.UtilizationPct,
		Status:         match.Status,
		ActiveJobID:    match.ActiveJobID,
		Queued:         match.Queued,
		Source:         match.Source,
		Hostname:       match.Hostname,
		QueueDepth:     match.Queued,
		Degraded:       meta.degraded,
	}
	if d, ok := meta.devices[match.DeviceID]; ok {
		detail.Device = &gpuDeviceLink{
			ID:               d.ID,
			Name:             d.Name,
			State:            d.State,
			Fleet:            d.Fleet,
			ExecutionClasses: d.ExecutionClasses,
		}
	}
	if match.ActiveJobID != "" {
		if j, ok := meta.jobsByID[match.ActiveJobID]; ok {
			cp := j
			detail.ActiveJob = &cp
		}
	}
	if o.State.reservations != nil && deviceRE.MatchString(match.DeviceID) {
		if st, err := o.reservationsFor(org); err == nil {
			if resList, err := st.list(ctx, o.now(), match.DeviceID, false); err == nil && len(resList.Reservations) > 0 {
				cp := resList.Reservations[0]
				detail.ActiveReservation = &cp
			}
		}
	}
	return &detail, nil
}

type gpuFreshness struct {
	lastSeen int64
	linkedAt int64
}

type gpuComposeMeta struct {
	devices   map[string]client.HostDevice
	jobsByID  map[string]gpuJob
	freshness map[string]gpuFreshness
	degraded  []sourceFailure
}

func parseRFC3339Unix(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC().Unix()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Unix()
	}
	return 0
}

func (o ops) composeOrgGPUs(ctx context.Context, c *zip.Ctx, org string) ([]GPU, gpuComposeMeta) {
	meta := gpuComposeMeta{
		devices:   map[string]client.HostDevice{},
		jobsByID:  map[string]gpuJob{},
		freshness: map[string]gpuFreshness{},
	}
	devs, err := orgDevices(ctx, org)
	if err != nil {
		devs = nil
	}
	workers := byoWorkers(ctx, org)
	workersByKey := map[string]byoWorker{}
	for _, w := range workers {
		workersByKey[strings.ToLower(w.ID)] = w
		if w.Hostname != "" {
			workersByKey[strings.ToLower(w.Hostname)] = w
		}
	}
	matchedWorkers := map[string]bool{}

	out := make([]GPU, 0, len(devs)+len(workers))
	for _, d := range devs {
		meta.devices[d.ID] = d
		var matched *byoWorker
		if w, ok := workersByKey[strings.ToLower(d.ID)]; ok {
			cp := w
			matched = &cp
			matchedWorkers[w.ID] = true
		} else if d.Name != "" {
			if w, ok := workersByKey[strings.ToLower(d.Name)]; ok {
				cp := w
				matched = &cp
				matchedWorkers[w.ID] = true
			}
		}
		f := gpuFreshness{lastSeen: d.LastSeen, linkedAt: d.LinkedAt}
		if matched != nil {
			if hb := parseRFC3339Unix(matched.LastHeartbeat); hb > f.lastSeen {
				f.lastSeen = hb
			}
			if f.linkedAt == 0 {
				f.linkedAt = parseRFC3339Unix(matched.FirstSeen)
			}
		}
		for _, g := range gpusFromDevice(d, matched) {
			meta.freshness[g.ID] = f
			out = append(out, g)
		}
	}

	// Fold in any BYO fleet workers not linked in /v1/devices.
	for _, w := range workers {
		if matchedWorkers[w.ID] {
			continue
		}
		var util *float64
		if w.GPUUtil != nil {
			u := *w.GPUUtil
			util = &u
		}
		f := gpuFreshness{
			lastSeen: parseRFC3339Unix(w.LastHeartbeat),
			linkedAt: parseRFC3339Unix(w.FirstSeen),
		}
		for i, g := range w.GPUs {
			gpu := GPU{
				ID:             w.ID + ":" + strconv.Itoa(i),
				DeviceID:       w.ID,
				Index:          i,
				Name:           g.Name,
				Backend:        inferGPUBackend("", g.Name, nil, w.Cuda, w.Rocm, w.Hip),
				MemoryGB:       parseMemoryGB(g.MemoryTotal),
				UtilizationPct: util,
				Status:         workerGPUStatus(w),
				Source:         "byo",
				Hostname:       w.Hostname,
			}
			meta.freshness[gpu.ID] = f
			out = append(out, gpu)
		}
	}

	// Fold in Visor-provisioned cloud GPU machines.
	if o.Service != nil && o.State.backend != nil && c != nil {
		for _, m := range managedMachines(o.Service, c, org) {
			slug := cmp.Or(strings.TrimSpace(m.Size), m.Type)
			sp, ok := gpuSpecOf(slug)
			if !ok {
				continue
			}
			mid := cmp.Or(strings.TrimSpace(m.Name), m.Id)
			memPerCard := cloudPerCardMemoryGB(slug, sp.perNode)
			st := cloudGPUStatus(m.State)
			backend := inferGPUBackend("", sp.model, nil, "", "", "")
			for i := 0; i < sp.perNode; i++ {
				out = append(out, GPU{
					ID:       mid + ":" + strconv.Itoa(i),
					DeviceID: mid,
					Index:    i,
					Name:     sp.model,
					Backend:  backend,
					MemoryGB: memPerCard,
					Status:   st,
					Source:   "cloud",
					Hostname: cmp.Or(m.DisplayName, mid),
				})
			}
		}
	}

	// Overlay live GPU queue jobs (canonical "gpu" + legacy "gpu-jobs").
	jobs, err := o.gpuJobs(ctx, org)
	if err != nil {
		meta.degraded = queueDown()
		for i := range out {
			if out[i].Status == "idle" {
				out[i].Status = "unknown"
			}
		}
	} else {
		for _, j := range jobs {
			meta.jobsByID[j.ID] = j
		}
		overlayQueueOnGPUs(out, jobs)
	}

	// Overlay latest utilization samples for GPUs without heartbeat telemetry.
	if c != nil {
		if latest, err := samples.Latest(c.Context(), org); err == nil && len(latest) > 0 {
			for i := range out {
				if out[i].UtilizationPct != nil {
					continue
				}
				for _, key := range []string{out[i].DeviceID, out[i].Hostname} {
					if key == "" {
						continue
					}
					if smp, ok := latest[key]; ok && smp.Source == samples.SourceBYO {
						pct := math.Round(smp.GPUUtil*1000) / 10
						out[i].UtilizationPct = &pct
						break
					}
				}
			}
		}
	}

	return out, meta
}

const defaultBusyGPUUtilPct = 15.0

func utilIsBusy(u *float64) bool {
	return u != nil && *u >= defaultBusyGPUUtilPct
}

func workerIsBusy(w byoWorker) bool {
	return w.Busy || w.GPUBusy || w.ActiveResearchRuns > 0 || w.ActiveDevSessions > 0 || utilIsBusy(w.GPUUtil)
}

func gpusFromDevice(d client.HostDevice, w *byoWorker) []GPU {
	baseStatus := deviceGPUStatus(d.State)
	var workerUtil *float64
	if w != nil {
		if baseStatus == "offline" && w.Status == "online" {
			baseStatus = "idle"
		}
		if baseStatus == "idle" && workerIsBusy(*w) {
			baseStatus = "busy"
		}
		if w.GPUUtil != nil {
			u := *w.GPUUtil
			workerUtil = &u
		}
	}
	var cuda, rocm, hip string
	if w != nil {
		cuda, rocm, hip = w.Cuda, w.Rocm, w.Hip
	}
	if len(d.GPUs) > 0 {
		out := make([]GPU, 0, len(d.GPUs))
		for i, g := range d.GPUs {
			idx := g.Index
			if idx < 0 {
				idx = i
			}
			mem := g.MemoryGB
			if mem == 0 && len(d.GPUs) == 1 {
				mem = d.MemoryGB
			}
			var util *float64
			if g.UtilizationPct != nil {
				u := *g.UtilizationPct
				util = &u
			} else if workerUtil != nil {
				u := *workerUtil
				util = &u
			}
			status := baseStatus
			if status == "idle" && utilIsBusy(util) {
				status = "busy"
			}
			out = append(out, GPU{
				ID:             d.ID + ":" + strconv.Itoa(idx),
				DeviceID:       d.ID,
				Index:          idx,
				Name:           g.Name,
				Backend:        inferGPUBackend(g.Backend, g.Name, d.ExecutionClasses, cuda, rocm, hip),
				MemoryGB:       mem,
				UtilizationPct: util,
				Status:         status,
				Source:         "device",
				Hostname:       d.Name,
			})
		}
		return out
	}
	// If the linked device has not yet reported per-GPU telemetry but its matching
	// BYO worker reported multiple physical GPUs, emit one entry per physical card.
	if w != nil && len(w.GPUs) > 0 {
		out := make([]GPU, 0, len(w.GPUs))
		for i, g := range w.GPUs {
			mem := parseMemoryGB(g.MemoryTotal)
			if mem == 0 && len(w.GPUs) == 1 {
				mem = d.MemoryGB
			}
			out = append(out, GPU{
				ID:             d.ID + ":" + strconv.Itoa(i),
				DeviceID:       d.ID,
				Index:          i,
				Name:           cmp.Or(g.Name, d.Accelerator),
				Backend:        inferGPUBackend("", g.Name, d.ExecutionClasses, cuda, rocm, hip),
				MemoryGB:       mem,
				UtilizationPct: workerUtil,
				Status:         baseStatus,
				Source:         "device",
				Hostname:       d.Name,
			})
		}
		return out
	}
	// Legacy single-GPU device: synthesize index 0 when an accelerator or GPU
	// execution class is declared; CPU-only devices emit 0 GPUs.
	if !deviceHasGPU(d) {
		return nil
	}
	name := cmp.Or(strings.TrimSpace(d.Accelerator), inferGPUNameFromClasses(d.ExecutionClasses))
	return []GPU{{
		ID:             d.ID + ":0",
		DeviceID:       d.ID,
		Index:          0,
		Name:           name,
		Backend:        inferGPUBackend("", name, d.ExecutionClasses, cuda, rocm, hip),
		MemoryGB:       d.MemoryGB,
		UtilizationPct: workerUtil,
		Status:         baseStatus,
		Source:         "device",
		Hostname:       d.Name,
	}}
}

func deviceHasGPU(d client.HostDevice) bool {
	if strings.TrimSpace(d.Accelerator) != "" {
		return true
	}
	for _, ec := range d.ExecutionClasses {
		switch strings.ToLower(strings.TrimSpace(ec)) {
		case "cuda", "rocm", "metal", "vulkan":
			return true
		}
	}
	return false
}

func inferGPUNameFromClasses(classes []string) string {
	for _, ec := range classes {
		switch strings.ToLower(strings.TrimSpace(ec)) {
		case "cuda":
			return "CUDA GPU"
		case "rocm":
			return "ROCm GPU"
		case "metal":
			return "Apple GPU"
		case "vulkan":
			return "Vulkan GPU"
		}
	}
	return "GPU"
}

func inferGPUBackend(explicit, name string, classes []string, cuda, rocm, hip string) string {
	if b := strings.ToLower(strings.TrimSpace(explicit)); b != "" {
		return b
	}
	for _, ec := range classes {
		switch strings.ToLower(strings.TrimSpace(ec)) {
		case "cuda", "rocm", "metal", "vulkan":
			return strings.ToLower(strings.TrimSpace(ec))
		}
	}
	if cuda != "" {
		return "cuda"
	}
	if rocm != "" || hip != "" {
		return "rocm"
	}
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "nvidia"), strings.Contains(lower, "rtx"),
		strings.Contains(lower, "h100"), strings.Contains(lower, "h200"),
		strings.Contains(lower, "a100"), strings.Contains(lower, "b200"),
		strings.Contains(lower, "l40"), strings.Contains(lower, "gb10"):
		return "cuda"
	case strings.Contains(lower, "amd"), strings.Contains(lower, "radeon"),
		strings.Contains(lower, "mi300"), strings.Contains(lower, "strix"),
		strings.Contains(lower, "instinct"):
		return "rocm"
	case strings.Contains(lower, "apple"), strings.Contains(lower, "m1"),
		strings.Contains(lower, "m2"), strings.Contains(lower, "m3"),
		strings.Contains(lower, "m4"):
		return "metal"
	}
	return ""
}

func deviceGPUStatus(state string) string {
	if strings.EqualFold(strings.TrimSpace(state), "online") {
		return "idle"
	}
	return "offline"
}

func workerGPUStatus(w byoWorker) string {
	if !strings.EqualFold(w.Status, "online") {
		return "offline"
	}
	if workerIsBusy(w) {
		return "busy"
	}
	return "idle"
}

func cloudGPUStatus(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "running", "active", "online":
		return "idle"
	default:
		return "offline"
	}
}

var memGBParseRE = regexp.MustCompile(`(?i)^\s*([0-9]+(?:\.[0-9]+)?)\s*(tib|tb|gib|gb|g|mib|mb|m)?\s*$`)

func parseMemoryGB(raw string) int {
	m := memGBParseRE.FindStringSubmatch(raw)
	if m == nil {
		return 0
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || v <= 0 {
		return 0
	}
	switch strings.ToLower(m[2]) {
	case "tib", "tb":
		return int(math.Round(v * 1024))
	case "gib", "gb", "g":
		return int(math.Round(v))
	case "mib", "mb", "m":
		return int(math.Round(v / 1024))
	default:
		if v >= 1024 {
			return int(math.Round(v / 1024))
		}
		return int(math.Round(v))
	}
}

func cloudPerCardMemoryGB(slug string, perNode int) int {
	if perNode <= 0 {
		return 0
	}
	_, totalGB := parseSizeSlug(slug)
	if totalGB <= 0 {
		return 0
	}
	return totalGB / perNode
}

func overlayQueueOnGPUs(gpus []GPU, jobs []gpuJob) {
	if len(gpus) == 0 || len(jobs) == 0 {
		return
	}
	for _, j := range jobs {
		switch j.Status {
		case "running":
			target := cmp.Or(j.Worker, j.GPU)
			if target == "" {
				continue
			}
			for i := range gpus {
				if gpuMatchesJob(gpus[i], target, j.GPUIndex) {
					if gpus[i].ActiveJobID == "" {
						gpus[i].ActiveJobID = j.ID
					}
					if gpus[i].Status != "offline" {
						gpus[i].Status = "busy"
					}
				}
			}
		case "queued":
			if j.GPU == "" {
				continue
			}
			for i := range gpus {
				if gpuMatchesJob(gpus[i], j.GPU, j.GPUIndex) {
					gpus[i].Queued++
				}
			}
		}
	}
}

func gpuMatchesJob(g GPU, target string, gpuIdx *int) bool {
	t := strings.ToLower(strings.TrimSpace(target))
	if t == "" {
		return false
	}
	if strings.EqualFold(g.ID, t) {
		return true
	}
	sameDevice := strings.EqualFold(g.DeviceID, t) || (g.Hostname != "" && strings.EqualFold(g.Hostname, t))
	if !sameDevice {
		return false
	}
	if gpuIdx != nil {
		return g.Index == *gpuIdx
	}
	return g.Index == 0
}

func filterOrgGPUs(gpus []GPU, q *gpuQuery) []GPU {
	if q == nil {
		return gpus
	}
	devFilter := strings.ToLower(strings.TrimSpace(q.DeviceID))
	devFilter = strings.TrimPrefix(devFilter, gpuQueuePrefix)
	backendFilter := strings.ToLower(strings.TrimSpace(q.Backend))
	out := make([]GPU, 0, len(gpus))
	for _, g := range gpus {
		if devFilter != "" && !strings.EqualFold(g.DeviceID, devFilter) {
			continue
		}
		if backendFilter != "" && !strings.EqualFold(g.Backend, backendFilter) {
			continue
		}
		if q.Idle && g.Status != "idle" {
			continue
		}
		if q.MinMemoryGB > 0 && g.MemoryGB < q.MinMemoryGB {
			continue
		}
		out = append(out, g)
	}
	return out
}

var legacyGPUHostSuffixes = []string{"-hanzod", "-queue", "-zood"}

// canonicalGPUHost normalizes a GPU's host label for physical-card deduplication,
// stripping legacy BYO daemon/queue suffixes ("-hanzod", "-queue", "-zood") so
// stale presence rows collapse onto the same physical host as live /v1/devices rows.
func canonicalGPUHost(hostname, source string) string {
	h := strings.ToLower(strings.TrimSpace(hostname))
	if h == "" {
		return ""
	}
	if source == "byo" || source == "" {
		for _, suffix := range legacyGPUHostSuffixes {
			if base, ok := strings.CutSuffix(h, suffix); ok && base != "" {
				return base
			}
		}
	}
	return h
}

type gpuDedupeKey struct {
	scope   string
	host    string
	index   int
	backend string
	name    string
}

func dedupeKeyForGPU(g GPU) gpuDedupeKey {
	if g.Source == "cloud" {
		return gpuDedupeKey{
			scope: "cloud",
			host:  strings.ToLower(strings.TrimSpace(g.DeviceID)),
			index: g.Index,
		}
	}
	host := canonicalGPUHost(g.Hostname, g.Source)
	if host == "" {
		return gpuDedupeKey{
			scope: "id",
			host:  strings.ToLower(strings.TrimSpace(g.DeviceID)),
			index: g.Index,
		}
	}
	backend := strings.ToLower(strings.TrimSpace(g.Backend))
	name := ""
	if backend == "" {
		name = strings.ToLower(strings.TrimSpace(g.Name))
	}
	return gpuDedupeKey{
		scope:   "host",
		host:    host,
		index:   g.Index,
		backend: backend,
		name:    name,
	}
}

// gpuBetter reports whether candidate a strictly outranks candidate b for the
// same physical GPU. The order is total and independent of input slice order.
func gpuBetter(a, b GPU, freshness map[string]gpuFreshness) bool {
	aOnline := a.Status != "offline"
	bOnline := b.Status != "offline"
	if aOnline != bOnline {
		return aOnline
	}
	aJob := a.ActiveJobID != ""
	bJob := b.ActiveJobID != ""
	if aJob != bJob {
		return aJob
	}
	aBusy := a.Status == "busy"
	bBusy := b.Status == "busy"
	if aBusy != bBusy {
		return aBusy
	}
	aDev := a.Source == "device"
	bDev := b.Source == "device"
	if aDev != bDev {
		return aDev
	}
	fa := freshness[a.ID]
	fb := freshness[b.ID]
	if fa.lastSeen != fb.lastSeen {
		return fa.lastSeen > fb.lastSeen
	}
	if fa.linkedAt != fb.linkedAt {
		return fa.linkedAt > fb.linkedAt
	}
	aUtil := a.UtilizationPct != nil
	bUtil := b.UtilizationPct != nil
	if aUtil != bUtil {
		return aUtil
	}
	if a.MemoryGB != b.MemoryGB {
		return a.MemoryGB > b.MemoryGB
	}
	aName := strings.TrimSpace(a.Name) != ""
	bName := strings.TrimSpace(b.Name) != ""
	if aName != bName {
		return aName
	}
	aModernDev := strings.HasPrefix(a.DeviceID, "dev_")
	bModernDev := strings.HasPrefix(b.DeviceID, "dev_")
	if aModernDev != bModernDev {
		return aModernDev
	}
	return a.ID < b.ID
}

// mergeLiveGPUSignal copies missing live telemetry/spec fields from a losing
// online duplicate onto the winning physical GPU without letting stale offline
// registrations pollute live status or double-counting hostname-targeted queues.
func mergeLiveGPUSignal(winner *GPU, loser GPU) {
	if loser.Status == "offline" {
		return
	}
	if winner.UtilizationPct == nil && loser.UtilizationPct != nil {
		u := *loser.UtilizationPct
		winner.UtilizationPct = &u
		if winner.Status == "idle" && utilIsBusy(winner.UtilizationPct) {
			winner.Status = "busy"
		}
	}
	if loser.Queued > winner.Queued {
		winner.Queued = loser.Queued
	}
	if winner.MemoryGB == 0 && loser.MemoryGB > 0 {
		winner.MemoryGB = loser.MemoryGB
	}
	if strings.TrimSpace(winner.Name) == "" && strings.TrimSpace(loser.Name) != "" {
		winner.Name = loser.Name
	}
}

// dedupeOrgGPUs collapses duplicate registrations for the same physical GPU
// (same canonical host, index, and backend) into a single deterministic winner,
// preserving first-seen slot ordering for distinct physical GPUs.
func dedupeOrgGPUs(gpus []GPU, freshness map[string]gpuFreshness) []GPU {
	if len(gpus) <= 1 {
		return gpus
	}
	out := make([]GPU, 0, len(gpus))
	slot := make(map[gpuDedupeKey]int, len(gpus))
	for _, g := range gpus {
		key := dedupeKeyForGPU(g)
		idx, seen := slot[key]
		if !seen {
			slot[key] = len(out)
			out = append(out, g)
			continue
		}
		cur := out[idx]
		if gpuBetter(g, cur, freshness) {
			winner := g
			mergeLiveGPUSignal(&winner, cur)
			out[idx] = winner
		} else {
			mergeLiveGPUSignal(&cur, g)
			out[idx] = cur
		}
	}
	return out
}

// dropStaleOfflineBYO hides stale offline legacy BYO fleet presence entries by
// default while keeping active BYO workers and explicit /v1/devices or cloud rows.
func dropStaleOfflineBYO(gpus []GPU) []GPU {
	out := make([]GPU, 0, len(gpus))
	for _, g := range gpus {
		if g.Source == "byo" && g.Status == "offline" {
			continue
		}
		out = append(out, g)
	}
	return out
}

func findOrgGPU(gpus []GPU, rawID string) (GPU, bool) {
	want := strings.ToLower(strings.TrimSpace(rawID))
	for _, g := range gpus {
		if strings.EqualFold(g.ID, want) {
			return g, true
		}
	}
	// Bare device_id without ":index" resolves to index 0 of that device.
	for _, g := range gpus {
		if strings.EqualFold(g.DeviceID, want) && g.Index == 0 {
			return g, true
		}
	}
	return GPU{}, false
}
