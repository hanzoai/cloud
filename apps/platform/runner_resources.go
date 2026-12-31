package platform

import (
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	// MinRunnerCPURequestMilli is the minimum CPU request (0.25 vCPU) so every
	// ephemeral runner gets a non-zero cgroup v2 cpu.weight while yielding to
	// serving workloads under contention.
	MinRunnerCPURequestMilli int64 = 250
	// DefaultRunnerCPURequestMilli is the default general-purpose CPU request (0.25 vCPU).
	DefaultRunnerCPURequestMilli int64 = 250
	// DefaultRunnerCPULimitMilli is the default general-purpose CPU burst ceiling (6 vCPU).
	DefaultRunnerCPULimitMilli int64 = 6000
	// MaxRunnerCPULimitMilli is the per-run CPU burst cap (12 vCPU).
	MaxRunnerCPULimitMilli int64 = 12000

	// MinRunnerMemRequestBytes is the hard floor for explicit memory requests (128Mi).
	MinRunnerMemRequestBytes int64 = 128 * mi
	// DefaultRunnerMemRequestBytes is the default Burstable QoS memory request (256Mi).
	DefaultRunnerMemRequestBytes int64 = 256 * mi
	// DefaultRunnerMemLimitBytes is the default general-purpose memory limit (3Gi).
	DefaultRunnerMemLimitBytes int64 = 3 * gi
	// MaxRunnerMemLimitBytes is the defensive per-run memory ceiling when no tighter
	// node allocatable or namespace LimitRange ceiling applies (56Gi).
	MaxRunnerMemLimitBytes int64 = 56 * gi

	// MinRunnerCompilerJobs and MaxRunnerCompilerJobs bound auto-derived compiler
	// parallelism (GOMAXPROCS, CARGO_BUILD_JOBS, CMAKE_BUILD_PARALLEL_LEVEL,
	// RAYON_NUM_THREADS, MAKEFLAGS=-jN).
	MinRunnerCompilerJobs int64 = 2
	MaxRunnerCompilerJobs int64 = 8
)

// RunnerResources describes a runner container's Burstable QoS cgroup sizing
// (requests <= limits) in millicores (CPU) and bytes (memory, ephemeral storage).
type RunnerResources struct {
	CPURequest       int64  // millicores (>= 250m, <= CPULimit)
	CPULimit         int64  // millicores (>= CPURequest, <= 12000m / node allocatable)
	MemRequest       int64  // bytes (>= 128Mi; default profiles >= 256Mi, <= MemLimit)
	MemLimit         int64  // bytes (>= MemRequest, <= node allocatable)
	EphemeralRequest int64  // bytes (default 10Gi)
	EphemeralLimit   int64  // bytes (default 80Gi)
	Jobs             int64  // optional explicit compiler concurrency override (0 = auto)
	Profile          string // resolved profile/preset ("bun", "go", "rust", "default", "size:*", "custom")
	Explicit         bool   // true when the job explicitly requested sizing via workflow labels
}

// Shape converts RunnerResources into the internal placement/rendering shape.
func (r RunnerResources) Shape() shape {
	return shape{
		req: amount{cpu: r.CPURequest, mem: r.MemRequest, disk: r.EphemeralRequest},
		lim: amount{cpu: r.CPULimit, mem: r.MemLimit, disk: r.EphemeralLimit},
	}
}

// CompilerJobs returns the cgroup-aligned compiler parallelism derived from
// ceil(CPULimit) (clamped to [2, 8]) or the explicit Jobs override.
func (r RunnerResources) CompilerJobs() int64 {
	return compilerJobs(r.CPULimit, r.Jobs)
}

func compilerJobs(cpuLimitMilli, override int64) int64 {
	ceilCPU := (cpuLimitMilli + 999) / 1000
	if ceilCPU < 1 {
		ceilCPU = 1
	}
	if override > 0 {
		return max(1, min(override, ceilCPU, MaxRunnerCPULimitMilli/1000))
	}
	return max(MinRunnerCompilerJobs, min(MaxRunnerCompilerJobs, ceilCPU))
}

// Clamp enforces Burstable QoS invariants and bounds against nodeAlloc (when non-zero):
//   - CPURequest >= 250m, CPULimit >= CPURequest, CPULimit <= min(12, nodeAlloc.cpu)
//   - MemRequest >= 128Mi (256Mi when unset), MemLimit >= MemRequest, MemLimit <= min(56Gi, nodeAlloc.mem)
//   - EphemeralRequest <= EphemeralLimit <= nodeAlloc.disk
func (r RunnerResources) Clamp(nodeAlloc amount) RunnerResources {
	maxCPU := MaxRunnerCPULimitMilli
	if nodeAlloc.cpu > 0 && nodeAlloc.cpu < maxCPU {
		maxCPU = nodeAlloc.cpu
	}
	minCPU := MinRunnerCPURequestMilli
	if maxCPU > 0 && minCPU > maxCPU {
		minCPU = maxCPU
	}
	if r.CPULimit <= 0 {
		r.CPULimit = DefaultRunnerCPULimitMilli
	}
	if r.CPURequest < minCPU {
		r.CPURequest = minCPU
	}
	if r.CPURequest > maxCPU {
		r.CPURequest = maxCPU
	}
	if r.CPULimit < r.CPURequest {
		r.CPULimit = r.CPURequest
	}
	if r.CPULimit > maxCPU {
		r.CPULimit = maxCPU
	}
	if r.CPURequest > r.CPULimit {
		r.CPURequest = r.CPULimit
	}

	maxMem := MaxRunnerMemLimitBytes
	if nodeAlloc.mem > 0 && nodeAlloc.mem < maxMem {
		maxMem = nodeAlloc.mem
	}
	if maxMem >= mi {
		maxMem &^= mi - 1
	}
	minMem := MinRunnerMemRequestBytes
	if maxMem > 0 && minMem > maxMem {
		minMem = maxMem
	}
	roundMiB := func(v int64) int64 {
		if v <= 0 {
			return v
		}
		return (v + mi - 1) &^ (mi - 1)
	}
	if r.MemLimit <= 0 {
		r.MemLimit = DefaultRunnerMemLimitBytes
	} else {
		r.MemLimit = roundMiB(r.MemLimit)
	}
	if r.MemRequest == 0 {
		r.MemRequest = DefaultRunnerMemRequestBytes
	} else if r.MemRequest < minMem {
		r.MemRequest = minMem
	} else {
		r.MemRequest = roundMiB(r.MemRequest)
	}
	if r.MemRequest > maxMem {
		r.MemRequest = maxMem
	}
	if r.MemLimit < r.MemRequest {
		r.MemLimit = r.MemRequest
	}
	if r.MemLimit > maxMem {
		r.MemLimit = maxMem
	}
	if r.MemRequest > r.MemLimit {
		r.MemRequest = r.MemLimit
	}

	if r.EphemeralRequest <= 0 {
		r.EphemeralRequest = runnerDisk
	}
	if r.EphemeralLimit <= 0 {
		r.EphemeralLimit = runnerDiskLimit
	}
	if nodeAlloc.disk > 0 && r.EphemeralLimit > nodeAlloc.disk {
		r.EphemeralLimit = nodeAlloc.disk
	}
	if r.EphemeralLimit < r.EphemeralRequest {
		r.EphemeralLimit = r.EphemeralRequest
	}
	if nodeAlloc.disk > 0 && r.EphemeralLimit > nodeAlloc.disk {
		r.EphemeralLimit = nodeAlloc.disk
	}
	if r.EphemeralRequest > r.EphemeralLimit {
		r.EphemeralRequest = r.EphemeralLimit
	}

	return r
}

// runnerProfileDefaults returns the canonical Burstable profile sizing for a
// named toolchain/workload profile.
func runnerProfileDefaults(name string) (RunnerResources, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bun", "docs", "doc", "site", "web", "sdk-ts", "ts", "ui", "frontend":
		return RunnerResources{
			CPURequest:       250,
			CPULimit:         4000,
			MemRequest:       256 * mi,
			MemLimit:         2 * gi,
			EphemeralRequest: runnerDisk,
			EphemeralLimit:   runnerDiskLimit,
			Profile:          "bun",
		}, true
	case "go", "golang":
		return RunnerResources{
			CPURequest:       500,
			CPULimit:         8000,
			MemRequest:       512 * mi,
			MemLimit:         4 * gi,
			EphemeralRequest: runnerDisk,
			EphemeralLimit:   runnerDiskLimit,
			Profile:          "go",
		}, true
	case "rust", "cargo", "vm", "node", "kernel", "engine":
		return RunnerResources{
			CPURequest:       1000,
			CPULimit:         12000,
			MemRequest:       1 * gi,
			MemLimit:         6 * gi,
			EphemeralRequest: runnerDisk,
			EphemeralLimit:   runnerDiskLimit,
			Profile:          "rust",
		}, true
	case "default", "general":
		return RunnerResources{
			CPURequest:       DefaultRunnerCPURequestMilli,
			CPULimit:         DefaultRunnerCPULimitMilli,
			MemRequest:       DefaultRunnerMemRequestBytes,
			MemLimit:         DefaultRunnerMemLimitBytes,
			EphemeralRequest: runnerDisk,
			EphemeralLimit:   runnerDiskLimit,
			Profile:          "default",
		}, true
	default:
		return RunnerResources{}, false
	}
}

// runnerSizePreset returns explicit t-shirt Burstable sizing presets for size=xs|s|m|l|xl.
func runnerSizePreset(size string) (RunnerResources, bool) {
	switch strings.ToLower(strings.TrimSpace(size)) {
	case "xs":
		return RunnerResources{
			CPURequest: 250, CPULimit: 2000, MemRequest: 256 * mi, MemLimit: 1 * gi,
			EphemeralRequest: runnerDisk, EphemeralLimit: runnerDiskLimit, Profile: "size:xs",
		}, true
	case "s":
		return RunnerResources{
			CPURequest: 250, CPULimit: 4000, MemRequest: 256 * mi, MemLimit: 2 * gi,
			EphemeralRequest: runnerDisk, EphemeralLimit: runnerDiskLimit, Profile: "size:s",
		}, true
	case "m":
		return RunnerResources{
			CPURequest: 500, CPULimit: 6000, MemRequest: 512 * mi, MemLimit: 4 * gi,
			EphemeralRequest: runnerDisk, EphemeralLimit: runnerDiskLimit, Profile: "size:m",
		}, true
	case "l":
		return RunnerResources{
			CPURequest: 1000, CPULimit: 8000, MemRequest: 1 * gi, MemLimit: 8 * gi,
			EphemeralRequest: runnerDisk, EphemeralLimit: runnerDiskLimit, Profile: "size:l",
		}, true
	case "xl":
		return RunnerResources{
			CPURequest: 1000, CPULimit: 12000, MemRequest: 1 * gi, MemLimit: 16 * gi,
			EphemeralRequest: runnerDisk, EphemeralLimit: runnerDiskLimit, Profile: "size:xl",
		}, true
	default:
		return RunnerResources{}, false
	}
}

// inferRunnerProfile selects a smart Burstable profile from repository name
// and non-key=value runner labels when the workflow specifies no explicit sizing.
func inferRunnerProfile(repo string, labels []string) string {
	splitTokens := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(strings.TrimSpace(s)), func(r rune) bool {
			return r == '-' || r == '_' || r == '.'
		})
	}
	// Check non-kv label hints first (e.g. rust-linux-amd64, go-linux-amd64, bun-linux-amd64).
	for _, raw := range labels {
		if strings.Contains(raw, "=") {
			continue
		}
		for _, tok := range splitTokens(raw) {
			switch tok {
			case "rust", "cargo", "kernel":
				return "rust"
			case "go", "golang":
				return "go"
			case "bun", "docs", "site", "web":
				return "bun"
			}
		}
	}
	_, name, ok := strings.Cut(repo, "/")
	if !ok {
		name = repo
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "default"
	}
	if name == "sdk-ts" || name == "ts-sdk" || strings.HasSuffix(name, "-ts") {
		return "bun"
	}
	if name == "sdk-go" || name == "go-sdk" || strings.HasSuffix(name, "-go") {
		return "go"
	}
	for _, tok := range splitTokens(name) {
		switch tok {
		case "bun", "docs", "doc", "site", "www", "web", "blog", "landing", "storybook", "frontend":
			return "bun"
		}
	}
	for _, tok := range splitTokens(name) {
		switch tok {
		case "rust", "cargo", "vm", "node", "kernel", "candle", "rs", "hanzod", "luxd", "zood", "engine":
			return "rust"
		}
	}
	for _, tok := range splitTokens(name) {
		switch tok {
		case "go", "golang":
			return "go"
		}
	}
	return "default"
}

// ResolveRunnerResources resolves the Burstable cgroup sizing for a queued job
// from smart profile defaults plus any explicit workflow runner labels:
//   - profile=bun|go|rust|default
//   - size=xs|s|m|l|xl
//   - cpu-req=<qty>, cpu=<qty> (e.g. cpu-req=0.25, cpu=12)
//   - mem-req=<qty>, mem=<qty> (e.g. mem-req=256Mi, mem=6Gi)
//   - disk-req=<qty>, disk=<qty> (or ephemeral-req / ephemeral)
//   - jobs=<N> (explicit compiler concurrency override)
func ResolveRunnerResources(repo string, labels []string) RunnerResources {
	res, _ := runnerProfileDefaults(inferRunnerProfile(repo, labels))

	// Pass 1: apply explicit profile= or size= presets first.
	for _, raw := range labels {
		k, v, ok := parseSizingKV(raw)
		if !ok {
			continue
		}
		switch k {
		case "profile":
			if p, ok := runnerProfileDefaults(v); ok {
				p.Explicit = true
				res = p
			}
		case "size":
			if s, ok := runnerSizePreset(v); ok {
				s.Explicit = true
				res = s
			}
		}
	}

	// Pass 2: overlay explicit per-resource overrides on top of the resolved profile/preset.
	for _, raw := range labels {
		k, v, ok := parseSizingKV(raw)
		if !ok {
			continue
		}
		switch k {
		case "cpu-req", "cpu-request":
			if q, err := resource.ParseQuantity(v); err == nil {
				res.CPURequest = q.MilliValue()
				res.Explicit = true
			}
		case "cpu", "cpu-lim", "cpu-limit":
			if q, err := resource.ParseQuantity(v); err == nil {
				res.CPULimit = q.MilliValue()
				res.Explicit = true
			}
		case "mem-req", "mem-request", "memory-req", "memory-request":
			if b, ok := parseByteQuantity(v); ok {
				res.MemRequest = b
				res.Explicit = true
			}
		case "mem", "mem-lim", "mem-limit", "memory", "memory-lim", "memory-limit":
			if b, ok := parseByteQuantity(v); ok {
				res.MemLimit = b
				res.Explicit = true
			}
		case "ephemeral-req", "ephemeral-request", "disk-req", "disk-request":
			if b, ok := parseByteQuantity(v); ok {
				res.EphemeralRequest = b
				res.Explicit = true
			}
		case "ephemeral", "ephemeral-lim", "ephemeral-limit", "disk", "disk-lim", "disk-limit":
			if b, ok := parseByteQuantity(v); ok {
				res.EphemeralLimit = b
				res.Explicit = true
			}
		case "jobs", "build-jobs":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				res.Jobs = n
				res.Explicit = true
			}
		}
	}

	return res.Clamp(amount{})
}

func parseSizingKV(raw string) (string, string, bool) {
	k, v, ok := strings.Cut(strings.TrimSpace(raw), "=")
	if !ok {
		return "", "", false
	}
	key := strings.ToLower(strings.TrimSpace(k))
	val := strings.TrimSpace(v)
	if key == "" || val == "" {
		return "", "", false
	}
	return key, val, true
}

// isSizingLabel reports whether label is a per-run sizing directive (key=value).
func isSizingLabel(label string) bool {
	k, _, ok := parseSizingKV(label)
	if !ok {
		return false
	}
	switch k {
	case "profile", "size",
		"cpu", "cpu-req", "cpu-request", "cpu-lim", "cpu-limit",
		"mem", "mem-req", "mem-request", "mem-lim", "mem-limit",
		"memory", "memory-req", "memory-request", "memory-lim", "memory-limit",
		"disk", "disk-req", "disk-request", "disk-lim", "disk-limit",
		"ephemeral", "ephemeral-req", "ephemeral-request", "ephemeral-lim", "ephemeral-limit",
		"jobs", "build-jobs":
		return true
	default:
		return false
	}
}

// isValidRunnerLabel admits standard runner labels ([safeLabel]) plus bounded
// single key=value directives (e.g. cpu-req=0.25, mem=2Gi, profile=bun) whose
// key and value each satisfy [safeLabel] with total length <= 64.
func isValidRunnerLabel(label string) bool {
	if len(label) == 0 || len(label) > 64 {
		return false
	}
	if safeLabel.MatchString(label) {
		return true
	}
	k, v, ok := strings.Cut(label, "=")
	return ok && safeLabel.MatchString(k) && safeLabel.MatchString(v)
}

// parseByteQuantity parses Kubernetes byte quantities while accepting common
// case-insensitive binary suffixes (e.g. 256mi, 2gi, 512ki, 10g).
func parseByteQuantity(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if q, err := resource.ParseQuantity(s); err == nil {
		return q.Value(), true
	}
	low := strings.ToLower(s)
	for _, suf := range []struct{ from, to string }{
		{"ki", "Ki"}, {"mi", "Mi"}, {"gi", "Gi"}, {"ti", "Ti"},
		{"kb", "Ki"}, {"mb", "Mi"}, {"gb", "Gi"}, {"tb", "Ti"},
		{"g", "Gi"}, {"t", "Ti"},
	} {
		if strings.HasSuffix(low, suf.from) {
			norm := s[:len(s)-len(suf.from)] + suf.to
			if q, err := resource.ParseQuantity(norm); err == nil {
				return q.Value(), true
			}
		}
	}
	return 0, false
}
