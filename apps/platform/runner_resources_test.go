package platform

import (
	"context"
	"testing"

	"hanzo.ai/cloud/sdk"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestRunnerResourcesBurstableSpecParsingAndClamping(t *testing.T) {
	t.Run("0.25 to 12 CPU burstable spec parsing", func(t *testing.T) {
		got := ResolveRunnerResources("hanzoai/app", []string{
			"linux-amd64", "cpu-req=0.25", "cpu=12", "mem-req=256Mi", "mem=6Gi",
		})
		if !got.Explicit {
			t.Fatal("expected Explicit=true for explicit sizing labels")
		}
		if got.CPURequest != 250 || got.CPULimit != 12000 {
			t.Fatalf("cpu = %dm->%dm, want 250m->12000m", got.CPURequest, got.CPULimit)
		}
		if got.MemRequest != 256*mi || got.MemLimit != 6*gi {
			t.Fatalf("mem = %d->%d, want 256Mi->6Gi", got.MemRequest, got.MemLimit)
		}
		if got.EphemeralRequest != runnerDisk || got.EphemeralLimit != runnerDiskLimit {
			t.Fatalf("disk = %d->%d, want 10Gi->80Gi", got.EphemeralRequest, got.EphemeralLimit)
		}
		if got.CompilerJobs() != 8 {
			t.Fatalf("CompilerJobs() = %d, want 8 for 12 CPU limit", got.CompilerJobs())
		}
	})

	t.Run("case-insensitive memory, disk, size presets, and profile+override", func(t *testing.T) {
		got := ResolveRunnerResources("hanzoai/app", []string{
			"linux-amd64", "profile=bun", "cpu=8", "mem-req=128mi", "mem=3gi", "disk-req=4gi", "disk=32gi", "jobs=3",
		})
		if got.CPURequest != 250 || got.CPULimit != 8000 {
			t.Fatalf("cpu = %dm->%dm, want 250m->8000m", got.CPURequest, got.CPULimit)
		}
		if got.MemRequest != 128*mi || got.MemLimit != 3*gi {
			t.Fatalf("mem = %d->%d, want 128Mi->3Gi", got.MemRequest, got.MemLimit)
		}
		if got.EphemeralRequest != 4*gi || got.EphemeralLimit != 32*gi {
			t.Fatalf("disk = %d->%d, want 4Gi->32Gi", got.EphemeralRequest, got.EphemeralLimit)
		}
		if got.CompilerJobs() != 3 {
			t.Fatalf("CompilerJobs() = %d, want explicit 3", got.CompilerJobs())
		}

		for _, tc := range []struct {
			size                 string
			cpuReq, cpuLim       int64
			memReq, memLim       int64
			wantCompilerParallel int64
		}{
			{"xs", 250, 2000, 256 * mi, 1 * gi, 2},
			{"s", 250, 4000, 256 * mi, 2 * gi, 4},
			{"m", 500, 6000, 512 * mi, 4 * gi, 6},
			{"l", 1000, 8000, 1 * gi, 8 * gi, 8},
			{"xl", 1000, 12000, 1 * gi, 16 * gi, 8},
		} {
			sz := ResolveRunnerResources("hanzoai/app", []string{"linux-amd64", "size=" + tc.size})
			if !sz.Explicit || sz.CPURequest != tc.cpuReq || sz.CPULimit != tc.cpuLim ||
				sz.MemRequest != tc.memReq || sz.MemLimit != tc.memLim || sz.CompilerJobs() != tc.wantCompilerParallel {
				t.Errorf("size=%s: got %+v (jobs=%d), want cpu=%d->%d mem=%d->%d jobs=%d",
					tc.size, sz, sz.CompilerJobs(), tc.cpuReq, tc.cpuLim, tc.memReq, tc.memLim, tc.wantCompilerParallel)
			}
		}
	})
}

func TestRunnerResourcesSmartProfiles(t *testing.T) {
	for _, tc := range []struct {
		name           string
		repo           string
		labels         []string
		profile        string
		cpuReq, cpuLim int64
		memReq, memLim int64
		wantJobs       int64
	}{
		{"bun repo", "hanzoai/bun-starter", []string{"linux-amd64"}, "bun", 250, 4000, 256 * mi, 2 * gi, 4},
		{"docs repo", "hanzoai/docs", []string{"linux-amd64"}, "bun", 250, 4000, 256 * mi, 2 * gi, 4},
		{"site repo", "hanzoai/site", []string{"ubuntu-latest"}, "bun", 250, 4000, 256 * mi, 2 * gi, 4},
		{"web repo", "hanzoai/web", []string{"linux-amd64"}, "bun", 250, 4000, 256 * mi, 2 * gi, 4},
		{"sdk-ts repo", "hanzoai/sdk-ts", []string{"linux-amd64"}, "bun", 250, 4000, 256 * mi, 2 * gi, 4},
		{"go repo", "hanzoai/sdk-go", []string{"linux-amd64"}, "go", 500, 8000, 512 * mi, 4 * gi, 8},
		{"golang label", "hanzoai/app", []string{"golang-linux-amd64"}, "go", 500, 8000, 512 * mi, 4 * gi, 8},
		{"rust repo", "hanzoai/rust-core", []string{"linux-amd64"}, "rust", 1000, 12000, 1 * gi, 6 * gi, 8},
		{"vm repo", "hanzoai/vm", []string{"linux-amd64"}, "rust", 1000, 12000, 1 * gi, 6 * gi, 8},
		{"node repo", "luxfi/node", []string{"linux-arm64"}, "rust", 1000, 12000, 1 * gi, 6 * gi, 8},
		{"kernel repo", "hanzoai/kernel", []string{"linux-amd64"}, "rust", 1000, 12000, 1 * gi, 6 * gi, 8},
		{"default general", "hanzoai/app", []string{"linux-amd64"}, "default", 250, 6000, 256 * mi, 3 * gi, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveRunnerResources(tc.repo, tc.labels)
			if got.Explicit {
				t.Fatalf("smart profile %s should have Explicit=false", tc.name)
			}
			if got.Profile != tc.profile || got.CPURequest != tc.cpuReq || got.CPULimit != tc.cpuLim ||
				got.MemRequest != tc.memReq || got.MemLimit != tc.memLim || got.CompilerJobs() != tc.wantJobs {
				t.Fatalf("got %+v (jobs=%d), want profile=%s cpu=%d->%d mem=%d->%d jobs=%d",
					got, got.CompilerJobs(), tc.profile, tc.cpuReq, tc.cpuLim, tc.memReq, tc.memLim, tc.wantJobs)
			}
		})
	}
}

func TestRunnerResourcesInvalidAndOutOfBoundsClamping(t *testing.T) {
	t.Run("below minimums clamp up to 250m CPU and 128Mi RAM", func(t *testing.T) {
		got := (RunnerResources{
			CPURequest: 50,
			CPULimit:   100,
			MemRequest: 32 * mi,
			MemLimit:   64 * mi,
		}).Clamp(amount{cpu: 16000, mem: 64 * gi, disk: 400 * gi})
		if got.CPURequest != 250 || got.CPULimit != 250 {
			t.Fatalf("cpu = %dm->%dm, want 250m->250m", got.CPURequest, got.CPULimit)
		}
		if got.MemRequest != 128*mi || got.MemLimit != 128*mi {
			t.Fatalf("mem = %d->%d, want 128Mi->128Mi", got.MemRequest, got.MemLimit)
		}
	})

	t.Run("request greater than limit raises limit up to request bounded by cap", func(t *testing.T) {
		got := (RunnerResources{
			CPURequest: 8000,
			CPULimit:   4000,
			MemRequest: 4 * gi,
			MemLimit:   2 * gi,
		}).Clamp(amount{cpu: 20000, mem: 64 * gi, disk: 400 * gi})
		if got.CPURequest != 8000 || got.CPULimit != 8000 {
			t.Fatalf("cpu = %dm->%dm, want 8000m->8000m", got.CPURequest, got.CPULimit)
		}
		if got.MemRequest != 4*gi || got.MemLimit != 4*gi {
			t.Fatalf("mem = %d->%d, want 4Gi->4Gi", got.MemRequest, got.MemLimit)
		}
	})

	t.Run("above 12 CPU and above node allocatable clamp cleanly", func(t *testing.T) {
		// On a large 32-core node, CPU burst caps at 12 cores.
		large := (RunnerResources{
			CPURequest: 250,
			CPULimit:   24000,
			MemRequest: 256 * mi,
			MemLimit:   80 * gi,
		}).Clamp(amount{cpu: 32000, mem: 128 * gi, disk: 400 * gi})
		if large.CPURequest != 250 || large.CPULimit != 12000 {
			t.Fatalf("large node cpu = %dm->%dm, want 250m->12000m", large.CPURequest, large.CPULimit)
		}
		if large.MemLimit != MaxRunnerMemLimitBytes {
			t.Fatalf("large node memLimit = %d, want %d", large.MemLimit, MaxRunnerMemLimitBytes)
		}

		// On a smaller 6-core / 8Gi node, limits and requests clamp to node allocatable.
		small := (RunnerResources{
			CPURequest: 8000,
			CPULimit:   12000,
			MemRequest: 12 * gi,
			MemLimit:   16 * gi,
		}).Clamp(amount{cpu: 6000, mem: 8 * gi, disk: 20 * gi})
		if small.CPURequest != 6000 || small.CPULimit != 6000 {
			t.Fatalf("small node cpu = %dm->%dm, want 6000m->6000m", small.CPURequest, small.CPULimit)
		}
		if small.MemRequest != 8*gi || small.MemLimit != 8*gi {
			t.Fatalf("small node mem = %d->%d, want 8Gi->8Gi", small.MemRequest, small.MemLimit)
		}
		if small.EphemeralLimit != 20*gi || small.EphemeralRequest != 10*gi {
			t.Fatalf("small node disk = %d->%d, want 10Gi->20Gi", small.EphemeralRequest, small.EphemeralLimit)
		}
	})

	t.Run("label validator accepts bounded key=value sizing labels and rejects shell chars", func(t *testing.T) {
		for _, good := range []string{"cpu-req=0.25", "cpu=12", "mem-req=256Mi", "mem=6Gi", "size=xl", "profile=bun", "linux-amd64"} {
			if !isValidRunnerLabel(good) {
				t.Errorf("isValidRunnerLabel(%q) = false, want true", good)
			}
		}
		for _, bad := range []string{"", "=4", "cpu=", "cpu=4=8", "cpu=4;rm", "cpu=4 8", "cpu=$(id)"} {
			if isValidRunnerLabel(bad) {
				t.Errorf("isValidRunnerLabel(%q) = true, want false", bad)
			}
		}
	})
}

func TestLaunchAppliesBurstableProfilesExplicitLabelsAndCompilerEnv(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name          string
		repo          string
		labels        []string
		wantCPUReq    string
		wantCPULim    string
		wantMemReq    string
		wantMemLim    string
		wantJobs      string
		wantMakeFlags string
		nodeCPU       string
		nodeMem       string
	}{
		{
			name:          "bun docs profile",
			repo:          "hanzoai/docs",
			labels:        []string{"linux-amd64"},
			wantCPUReq:    "250m",
			wantCPULim:    "4",
			wantMemReq:    "256Mi",
			wantMemLim:    "2Gi",
			wantJobs:      "4",
			wantMakeFlags: "-j4",
		},
		{
			name:          "go profile",
			repo:          "hanzoai/sdk-go",
			labels:        []string{"linux-amd64"},
			wantCPUReq:    "500m",
			wantCPULim:    "8",
			wantMemReq:    "512Mi",
			wantMemLim:    "4Gi",
			wantJobs:      "8",
			wantMakeFlags: "-j8",
		},
		{
			name:          "rust vm profile",
			repo:          "hanzoai/vm",
			labels:        []string{"linux-amd64"},
			wantCPUReq:    "1",
			wantCPULim:    "12",
			wantMemReq:    "1Gi",
			wantMemLim:    "6Gi",
			wantJobs:      "8",
			wantMakeFlags: "-j8",
		},
		{
			name:          "explicit 0.25 to 12 CPU and burstable memory labels",
			repo:          "hanzoai/app",
			labels:        []string{"linux-amd64", "cpu-req=0.25", "cpu=12", "mem-req=256Mi", "mem=4Gi"},
			wantCPUReq:    "250m",
			wantCPULim:    "12",
			wantMemReq:    "256Mi",
			wantMemLim:    "4Gi",
			wantJobs:      "8",
			wantMakeFlags: "-j8",
		},
		{
			name:          "explicit jobs override and node allocatable CPU clamp",
			repo:          "hanzoai/app",
			labels:        []string{"linux-amd64", "cpu-req=0.25", "cpu=12", "mem-req=256Mi", "mem=2Gi", "jobs=3"},
			wantCPUReq:    "250m",
			wantCPULim:    "6",
			wantMemReq:    "256Mi",
			wantMemLim:    "2Gi",
			wantJobs:      "3",
			wantMakeFlags: "-j3",
			nodeCPU:       "6",
			nodeMem:       "32Gi",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(runnerRuntimeEnv, "")
			nodes := lanNodes()
			if tc.nodeCPU != "" {
				nodes = []runtime.Object{testNode("small", "amd64", tc.nodeCPU, tc.nodeMem, nil)}
			}
			s := clusterService(t, []string{microVMRuntime}, append(nodes, liveLimits())...)
			name, err := launch(s, ctx, cloud.JobEvent{
				Org:      "hanzo",
				Provider: "factory",
				Repo:     tc.repo,
				ID:       int64(700 + i),
				Labels:   tc.labels,
			})
			if err != nil {
				t.Fatalf("launch: %v", err)
			}
			job, err := s.State.k8s.dyn.Resource(jobsGVR).Namespace("hanzo").Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get job: %v", err)
			}
			containers, _, _ := unstructured.NestedSlice(job.Object, "spec", "template", "spec", "containers")
			c := containers[0].(map[string]any)
			res := c["resources"].(map[string]any)
			req := res["requests"].(map[string]any)
			lim := res["limits"].(map[string]any)
			if req["cpu"] != tc.wantCPUReq || lim["cpu"] != tc.wantCPULim || req["memory"] != tc.wantMemReq || lim["memory"] != tc.wantMemLim {
				t.Fatalf("resources = req:%v lim:%v, want req:%s/%s lim:%s/%s",
					req, lim, tc.wantCPUReq, tc.wantMemReq, tc.wantCPULim, tc.wantMemLim)
			}
			env := map[string]string{}
			for _, raw := range c["env"].([]any) {
				m := raw.(map[string]any)
				if v, ok := m["value"].(string); ok {
					env[m["name"].(string)] = v
				}
			}
			for _, key := range []string{"GOMAXPROCS", "CARGO_BUILD_JOBS", "CMAKE_BUILD_PARALLEL_LEVEL", "RAYON_NUM_THREADS"} {
				if env[key] != tc.wantJobs {
					t.Errorf("%s = %q, want %q", key, env[key], tc.wantJobs)
				}
			}
			if env["MAKEFLAGS"] != tc.wantMakeFlags {
				t.Errorf("MAKEFLAGS = %q, want %q", env["MAKEFLAGS"], tc.wantMakeFlags)
			}
		})
	}
}

func TestLightweightBunRunnersPackFifteenOnOneNode(t *testing.T) {
	t.Setenv(runnerRuntimeEnv, "")
	ctx := context.Background()
	evo := testNode("evo", "amd64", "29", "98Gi", nil)
	rc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass",
		"metadata": map[string]any{"name": microVMRuntime},
		"handler":  runtimeHandlerFor(microVMRuntime),
		"overhead": map[string]any{"podFixed": map[string]any{"cpu": "100m", "memory": "256Mi"}},
	}}
	s := clusterService(t, nil, evo, rc, liveLimits())
	for i := range 15 {
		if _, err := launch(s, ctx, cloud.JobEvent{
			Org:      "hanzo",
			Provider: "factory",
			Repo:     "hanzoai/docs",
			ID:       int64(900 + i),
			Labels:   []string{"linux-amd64"},
		}); err != nil {
			t.Fatalf("bun/docs runner %d of 15 refused on evo: %v", i+1, err)
		}
	}
}
