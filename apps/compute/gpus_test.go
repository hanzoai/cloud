package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/plane"
	tasks "hanzo.ai/tasks/pkg/tasks"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

const (
	multiGPUDevID = "dev_11111111111111111111111111111111"
	legacyGPUDev  = "dev_22222222222222222222222222222222"
	cpuOnlyDevID  = "dev_33333333333333333333333333333333"
	offlineDevID  = "dev_44444444444444444444444444444444"
)

func floatPtr(v float64) *float64 { return &v }

// stubOrgDevices replaces both orgDevices and deviceOf for the duration of a test,
// keyed strictly by org so cross-org isolation is exercised honestly.
func stubOrgDevices(t *testing.T, byOrg map[string][]client.HostDevice) {
	t.Helper()
	origList := orgDevices
	origOne := deviceOf
	orgDevices = func(_ context.Context, org string) ([]client.HostDevice, error) {
		return slices.Clone(byOrg[org]), nil
	}
	deviceOf = func(_ context.Context, org, id string) (client.HostDevice, error) {
		for _, d := range byOrg[org] {
			if d.ID == id {
				return d, nil
			}
		}
		return client.HostDevice{}, zip.ErrBadRequest("no machine of this org has that device id")
	}
	t.Cleanup(func() {
		orgDevices = origList
		deviceOf = origOne
	})
}

// mockWorkflowPeer runs an in-process ZAP peer for workflow ops (activities, enqueue,
// activity, cancel) keyed by (org, namespace, id) so multi-tenant & compat flows run
// over the real plane client.
type mockWorkflowPeer struct {
	mu       sync.Mutex
	jobs     map[string]map[string]map[string]gpuActivityRow // org -> ns -> id -> act
	enqueues []client.EnqueueIn
	cancels  []client.CancelIn
}

func startMockWorkflowPeer(t *testing.T) *mockWorkflowPeer {
	t.Helper()
	return startWorkflowPages(t, nil)
}

func workflowSocket(t *testing.T) {
	t.Helper()
	sockDir, err := os.MkdirTemp("", "gpuswf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	t.Setenv("ZIP_RUNTIME_DIR", sockDir)
	plane.Unbind()
	t.Cleanup(plane.Unbind)
}

func startWorkflowPages(t *testing.T, list func(*client.ActivitiesIn) (*client.Activities, error)) *mockWorkflowPeer {
	t.Helper()
	workflowSocket(t)

	m := &mockWorkflowPeer{
		jobs: map[string]map[string]map[string]gpuActivityRow{},
	}

	peer := zip.New(zip.Config{Logger: luxlog.New("test")})
	peer.Post("/workflow/activities", func(ctx context.Context, in *client.ActivitiesIn) (*client.Activities, error) {
		if list != nil {
			return list(in)
		}
		org := cloud.Who(ctx).Org
		m.mu.Lock()
		defer m.mu.Unlock()
		var rows []gpuActivityRow
		if byNS, ok := m.jobs[org]; ok {
			for _, a := range byNS[in.Namespace] {
				rows = append(rows, a)
			}
		}
		raw, _ := json.Marshal(rows)
		return &client.Activities{Rows: raw}, nil
	}, zip.WithOperationID(client.WorkflowActivities))

	peer.Post("/workflow/enqueue", func(ctx context.Context, in *client.EnqueueIn) (*client.Activity, error) {
		org := cloud.Who(ctx).Org
		m.mu.Lock()
		defer m.mu.Unlock()
		m.enqueues = append(m.enqueues, *in)
		if m.jobs[org] == nil {
			m.jobs[org] = map[string]map[string]gpuActivityRow{}
		}
		if m.jobs[org][in.Namespace] == nil {
			m.jobs[org][in.Namespace] = map[string]gpuActivityRow{}
		}
		if existing, ok := m.jobs[org][in.Namespace][in.ID]; ok {
			b, _ := json.Marshal(existing)
			return &client.Activity{Row: b}, nil
		}
		var decoded any
		_ = json.Unmarshal(in.Input, &decoded)
		act := gpuActivityRow{
			StandaloneActivity: tasks.StandaloneActivity{
				Execution: tasks.ExecutionRef{WorkflowId: in.ID, RunId: in.ID},
				Type:      tasks.TypeRef{Name: in.Type},
				TaskQueue: in.Queue,
				Input:     decoded,
				Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
				Attempt:   1,
				StartTime: time.Now().UTC().Format(time.RFC3339),
			},
		}
		m.jobs[org][in.Namespace][in.ID] = act
		b, _ := json.Marshal(act)
		return &client.Activity{Row: b}, nil
	}, zip.WithOperationID(client.WorkflowEnqueue))

	peer.Post("/workflow/activity", func(ctx context.Context, in *client.ActivityIn) (*client.Activity, error) {
		org := cloud.Who(ctx).Org
		m.mu.Lock()
		defer m.mu.Unlock()
		if byNS, ok := m.jobs[org]; ok {
			if a, ok := byNS[in.Namespace][in.ID]; ok {
				b, _ := json.Marshal(a)
				return &client.Activity{Row: b}, nil
			}
		}
		return nil, zip.ErrNotFound("activity: no such activity")
	}, zip.WithOperationID(client.WorkflowActivity))

	peer.Post("/workflow/cancel", func(ctx context.Context, in *client.CancelIn) (*client.Unit, error) {
		org := cloud.Who(ctx).Org
		m.mu.Lock()
		defer m.mu.Unlock()
		m.cancels = append(m.cancels, *in)
		if byNS, ok := m.jobs[org]; ok {
			if a, ok := byNS[in.Namespace][in.ID]; ok {
				a.Status = "ACTIVITY_TASK_STATE_CANCELED"
				byNS[in.Namespace][in.ID] = a
				return &client.Unit{}, nil
			}
		}
		return nil, zip.ErrNotFound("cancel: no such activity")
	}, zip.WithOperationID(client.WorkflowCancel))

	sock := zip.SocketPath("workflow")
	go func() { _ = peer.Listen(sock) }()
	t.Cleanup(func() { _ = peer.Shutdown() })
	for range 300 {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return m
}

func (m *mockWorkflowPeer) seed(org, ns string, a tasks.StandaloneActivity) {
	m.seedRow(org, ns, gpuActivityRow{StandaloneActivity: a})
}

func (m *mockWorkflowPeer) seedRow(org, ns string, a gpuActivityRow) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.jobs[org] == nil {
		m.jobs[org] = map[string]map[string]gpuActivityRow{}
	}
	if m.jobs[org][ns] == nil {
		m.jobs[org][ns] = map[string]gpuActivityRow{}
	}
	m.jobs[org][ns][a.Execution.WorkflowId] = a
}

func doGPUAs(t *testing.T, app *zip.App, method, path, org, user string, body any) (int, []byte) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org != "" {
		req.Header.Set("X-Org-Id", org)
		req.Header.Set("X-User-Id", user)
		req.Header.Set("X-User-Owner", org)
	}
	resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

// TestListAndFilterMultiGPUDevices verifies that a 4-GPU device emits 4 independently
// addressable GPUs linked to device_id, a legacy single-GPU device synthesizes index 0,
// a CPU-only device emits 0 GPUs, cloud GPU machines fold in cleanly, and query filters
// (?device_id=, ?backend=, ?idle=true, ?min_memory_gb=) all compose accurately.
func TestListAndFilterMultiGPUDevices(t *testing.T) {
	wf := startMockWorkflowPeer(t)
	now := time.Now().UTC()
	// Seed a running job pinned to GPU index 2 on the 4-GPU device, and a queued job on index 1.
	wf.seed("acme", gpuNamespace, tasks.StandaloneActivity{
		Execution:   tasks.ExecutionRef{WorkflowId: "job-busy-gpu2", RunId: "job-busy-gpu2"},
		Type:        tasks.TypeRef{Name: "research.bench"},
		TaskQueue:   "gpu:" + multiGPUDevID,
		Identity:    multiGPUDevID,
		Input:       map[string]any{"name": "bench-gpu2", "gpu_index": 2},
		Status:      "ACTIVITY_TASK_STATE_STARTED",
		StartTime:   now.Add(-time.Minute).Format(time.RFC3339),
		LeaseExpiry: now.Add(time.Hour).Format(time.RFC3339),
	})
	wf.seed("acme", gpuNamespace, tasks.StandaloneActivity{
		Execution: tasks.ExecutionRef{WorkflowId: "job-queued-gpu1", RunId: "job-queued-gpu1"},
		Type:      tasks.TypeRef{Name: "studio.render"},
		TaskQueue: "gpu:" + multiGPUDevID,
		Input:     map[string]any{"gpu_index": 1},
		Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		StartTime: now.Format(time.RFC3339),
	})

	stubOrgDevices(t, map[string][]client.HostDevice{
		"acme": {
			{
				ID:               multiGPUDevID,
				Name:             "hgx-4",
				Owner:            "app:acme/grid",
				Fleet:            true,
				State:            "online",
				ExecutionClasses: []string{"cuda", "train", "inference"},
				GPUs: []client.HostGPU{
					{Index: 0, Name: "NVIDIA H100 80GB", Backend: "cuda", MemoryGB: 80, UtilizationPct: floatPtr(4.5)},
					{Index: 1, Name: "NVIDIA H100 80GB", Backend: "cuda", MemoryGB: 80, UtilizationPct: floatPtr(0.0)},
					{Index: 2, Name: "NVIDIA RTX 4090", Backend: "cuda", MemoryGB: 24, UtilizationPct: floatPtr(92.0)},
					{Index: 3, Name: "NVIDIA RTX 4090", Backend: "cuda", MemoryGB: 24, UtilizationPct: floatPtr(1.0)},
				},
			},
			{
				ID:               legacyGPUDev,
				Name:             "halo",
				Owner:            "app:acme/grid",
				Fleet:            true,
				State:            "online",
				ExecutionClasses: []string{"rocm", "inference"},
				Accelerator:      "AMD Strix Halo",
				MemoryGB:         128,
			},
			{
				ID:               cpuOnlyDevID,
				Name:             "build-box",
				Owner:            "u-alice",
				State:            "online",
				ExecutionClasses: []string{"cpu"},
				MemoryGB:         64,
			},
			{
				ID:          offlineDevID,
				Name:        "sleepy-gpu",
				Owner:       "app:acme/grid",
				Fleet:       true,
				State:       "offline",
				Accelerator: "NVIDIA GB10",
				MemoryGB:    128,
			},
		},
		"other": {
			{
				ID:          "dev_99999999999999999999999999999999",
				Name:        "other-gpu",
				Owner:       "app:other/grid",
				Fleet:       true,
				State:       "online",
				Accelerator: "NVIDIA B200",
				MemoryGB:    192,
			},
		},
	})

	fv := &fakeVisor{
		machinesByOwner: map[string][]map[string]any{
			"acme": {
				{"owner": "acme", "name": "cloud-h100", "id": "m-1", "size": "gpu-h100x2-160gb", "state": "running", "provider": "digitalocean"},
			},
		},
	}
	app := mountApp(t, fv)

	// 1. Unfiltered GET /v1/gpus: 4 (hgx-4) + 1 (legacy halo) + 0 (cpu-only) + 1 (offline) + 2 (cloud-h100) = 8 GPUs.
	code, body := doGPUAs(t, app, http.MethodGet, "/v1/gpus", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus = %d: %s", code, body)
	}
	var all orgGPUList
	if err := json.Unmarshal(body, &all); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if bytes.Contains(body, []byte(`"degraded"`)) {
		t.Fatalf("healthy inventory reported as degraded: %s", body)
	}
	if len(all.GPUs) != 8 {
		t.Fatalf("want 8 GPUs (4 multi + 1 legacy + 0 cpu + 1 offline + 2 cloud), got %d: %+v", len(all.GPUs), all.GPUs)
	}
	for _, g := range all.GPUs {
		if g.DeviceID == cpuOnlyDevID {
			t.Fatalf("CPU-only device must emit 0 GPUs, found %+v", g)
		}
		if g.DeviceID == "dev_99999999999999999999999999999999" {
			t.Fatalf("cross-org GPU leaked into acme: %+v", g)
		}
	}

	// 2. Filter ?device_id=<multiGPUDevID>: returns 4 independently addressable GPUs.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus?device_id="+multiGPUDevID, "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("filter device_id = %d: %s", code, body)
	}
	var devOnly orgGPUList
	_ = json.Unmarshal(body, &devOnly)
	if len(devOnly.GPUs) != 4 {
		t.Fatalf("want 4 GPUs on %s, got %d", multiGPUDevID, len(devOnly.GPUs))
	}
	for i, g := range devOnly.GPUs {
		wantID := multiGPUDevID + ":" + string(rune('0'+i))
		if g.ID != wantID || g.DeviceID != multiGPUDevID || g.Index != i {
			t.Fatalf("gpu[%d] = %+v, want id=%s device_id=%s index=%d", i, g, wantID, multiGPUDevID, i)
		}
	}
	if devOnly.GPUs[2].Status != "busy" || devOnly.GPUs[2].ActiveJobID != "job-busy-gpu2" {
		t.Fatalf("gpu:2 should be busy with job-busy-gpu2, got %+v", devOnly.GPUs[2])
	}
	if devOnly.GPUs[1].Queued != 1 || devOnly.GPUs[1].Status != "idle" {
		t.Fatalf("gpu:1 should have queued=1 and status=idle, got %+v", devOnly.GPUs[1])
	}
	if devOnly.GPUs[0].Status != "idle" || devOnly.GPUs[3].Status != "idle" {
		t.Fatalf("gpu:0 and gpu:3 should stay idle, got %+v / %+v", devOnly.GPUs[0], devOnly.GPUs[3])
	}

	// 3. Filter ?device_id=<multiGPUDevID>&idle=true: excludes busy gpu:2, returns 3 GPUs.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus?device_id="+multiGPUDevID+"&idle=true", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("filter idle = %d: %s", code, body)
	}
	var idleOnly orgGPUList
	_ = json.Unmarshal(body, &idleOnly)
	if len(idleOnly.GPUs) != 3 {
		t.Fatalf("want 3 idle GPUs on multi-GPU device, got %d: %+v", len(idleOnly.GPUs), idleOnly.GPUs)
	}
	for _, g := range idleOnly.GPUs {
		if g.Index == 2 {
			t.Fatalf("busy gpu:2 must be excluded by ?idle=true")
		}
	}

	// 4. Filter ?backend=rocm: returns only legacy single-GPU device synthesized at index 0.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus?backend=rocm", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("filter backend=rocm = %d: %s", code, body)
	}
	var rocmOnly orgGPUList
	_ = json.Unmarshal(body, &rocmOnly)
	if len(rocmOnly.GPUs) != 1 || rocmOnly.GPUs[0].ID != legacyGPUDev+":0" || rocmOnly.GPUs[0].Index != 0 || rocmOnly.GPUs[0].MemoryGB != 128 {
		t.Fatalf("backend=rocm want legacy device index 0 (128GB), got %+v", rocmOnly.GPUs)
	}

	// 5. Filter ?device_id=<multiGPUDevID>&min_memory_gb=80: returns the 2x 80GB H100s, excluding 24GB 4090s.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus?device_id="+multiGPUDevID+"&min_memory_gb=80", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("filter min_memory_gb = %d: %s", code, body)
	}
	var bigMem orgGPUList
	_ = json.Unmarshal(body, &bigMem)
	if len(bigMem.GPUs) != 2 {
		t.Fatalf("want 2 GPUs >=80GB on multi-GPU device, got %d: %+v", len(bigMem.GPUs), bigMem.GPUs)
	}

	// 6. GET /v1/gpus/:id returns detail with device link, active job, and telemetry.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/"+multiGPUDevID+":2", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus/:id = %d: %s", code, body)
	}
	var detail gpuDetail
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.ID != multiGPUDevID+":2" || detail.Device == nil || detail.Device.ID != multiGPUDevID || detail.ActiveJob == nil || detail.ActiveJob.ID != "job-busy-gpu2" || detail.UtilizationPct == nil || *detail.UtilizationPct != 92.0 {
		t.Fatalf("unexpected gpuDetail: %+v", detail)
	}

	// 7. Cross-org caller gets 404 on acme's GPU detail.
	if code, _ := doGPUAs(t, app, http.MethodGet, "/v1/gpus/"+multiGPUDevID+":2", "other", "u-eve", nil); code != http.StatusNotFound {
		t.Fatalf("cross-org GET /v1/gpus/:id want 404, got %d", code)
	}
}

func TestGPUQueuePages(t *testing.T) {
	// Workflow filters rows by access after paging, so even an empty page can
	// have a successor. A duplicate in the old namespace must lose to gpu.
	startWorkflowPages(t, func(in *client.ActivitiesIn) (*client.Activities, error) {
		if in.Cursor == "" {
			return &client.Activities{Rows: []byte("[]"), Next: "more"}, nil
		}
		if in.Cursor != "more" {
			return nil, zip.ErrBadRequest("unexpected cursor")
		}
		rows := []tasks.StandaloneActivity{{
			Execution: tasks.ExecutionRef{WorkflowId: "same", RunId: "one"},
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		}}
		if in.Namespace == legacyGPUNamespace {
			rows = append(rows, tasks.StandaloneActivity{
				Execution: tasks.ExecutionRef{WorkflowId: "old", RunId: "one"},
				Status:    "ACTIVITY_TASK_STATE_STARTED",
			})
		}
		raw, err := json.Marshal(rows)
		return &client.Activities{Rows: raw}, err
	})
	app := mountApp(t, &fakeVisor{})
	for _, path := range []string{"/v1/gpus/queue", "/v1/compute/fleet/jobs"} {
		code, body := do(t, app, http.MethodGet, path, "acme", nil)
		var got jobList
		if code != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got.Jobs) != 2 ||
			got.Jobs[0].ID != "same" || got.Jobs[0].Namespace != gpuNamespace ||
			got.Jobs[1].ID != "old" || got.Jobs[1].Namespace != legacyGPUNamespace {
			t.Errorf("%s lost or duplicated a visible job: %d %s", path, code, body)
		}
	}
}

func TestGPUQueueIncomplete(t *testing.T) {
	for _, tc := range []struct{ name, ns, cursor string }{
		{"missing engine", gpuNamespace, ""},
		{"legacy failure", legacyGPUNamespace, ""},
		{"second page", gpuNamespace, "more"},
		{"malformed page", legacyGPUNamespace, "more"},
		{"invalid row", gpuNamespace, "more"},
		{"cursor cycle", gpuNamespace, "more"},
		{"page limit", legacyGPUNamespace, "more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startWorkflowPages(t, func(in *client.ActivitiesIn) (*client.Activities, error) {
				page := &client.Activities{Rows: []byte(`[{"execution":{"workflowId":"partial"},"status":"ACTIVITY_TASK_STATE_SCHEDULED"}]`)}
				if in.Namespace != tc.ns {
					return page, nil
				}
				if in.Cursor == "" && tc.cursor != "" {
					page.Next = tc.cursor
					return page, nil
				}
				switch tc.name {
				case "malformed page":
					page.Rows = []byte("{")
				case "invalid row":
					page.Rows = []byte("[{}]")
				case "cursor cycle":
					page.Next = in.Cursor
				case "page limit":
					page.Next = in.Cursor + "x"
				default:
					return nil, zip.ErrInternal("private backend detail")
				}
				return page, nil
			})
			app := mountApp(t, &fakeVisor{})
			for _, path := range []string{"/v1/gpus/queue", "/v1/compute/fleet/jobs"} {
				code, body := do(t, app, http.MethodGet, path, "acme", nil)
				if code != http.StatusServiceUnavailable || !strings.Contains(string(body), "queue unavailable") ||
					bytes.Contains(body, []byte("private backend detail")) || bytes.Contains(body, []byte(`"jobs"`)) {
					t.Errorf("%s must reject incomplete results: %d %s", path, code, body)
				}
			}
		})
	}
}

func TestGPUInventoryWithoutQueue(t *testing.T) {
	startWorkflowPages(t, func(in *client.ActivitiesIn) (*client.Activities, error) {
		switch in.Namespace {
		case legacyGPUNamespace:
			return nil, zip.ErrInternal("private backend detail")
		case fleetNamespace:
			raw, err := json.Marshal([]tasks.StandaloneActivity{{
				Execution:         tasks.ExecutionRef{WorkflowId: "node"},
				Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
				LastHeartbeatTime: time.Now().UTC().Format(time.RFC3339),
				Input:             fleetRegistration{Hostname: "node", Busy: true, GPUs: []byoGPU{{Name: "GPU"}}},
			}})
			return &client.Activities{Rows: raw}, err
		}
		return &client.Activities{Rows: []byte("[]")}, nil
	})
	stubOrgDevices(t, map[string][]client.HostDevice{"acme": {
		{ID: multiGPUDevID, State: "online", Accelerator: "GPU"},
		{ID: offlineDevID, State: "offline", Accelerator: "GPU"},
	}})
	app := mountApp(t, &fakeVisor{})
	for _, path := range []string{"/v1/gpus", "/v1/gpus?idle=true", "/v1/gpus/" + multiGPUDevID, "/v1/compute/fleet"} {
		code, body := do(t, app, http.MethodGet, path, "acme", nil)
		var got struct {
			Degraded []sourceFailure
			GPUs     []GPU
			Units    []fleetUnit
			Status   string
		}
		if code != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got.Degraded) != 1 ||
			got.Degraded[0].Source != "queue" || got.Degraded[0].Reason == "" || strings.Contains(string(body), "private backend detail") {
			t.Errorf("%s must show unavailable queue: %d %s", path, code, body)
			continue
		}
		switch path {
		case "/v1/gpus":
			if len(got.GPUs) != 3 || got.GPUs[0].Status != "unknown" || got.GPUs[1].Status != "offline" || got.GPUs[2].Status != "busy" {
				t.Errorf("lost inventory or reported false availability: %s", body)
			}
		case "/v1/gpus?idle=true":
			if got.GPUs == nil || len(got.GPUs) != 0 {
				t.Errorf("unknown GPU advertised as idle: %s", body)
			}
		case "/v1/compute/fleet":
			if len(got.Units) != 1 || got.Units[0].Unit != "node" {
				t.Errorf("lost fleet unit: %s", body)
			}
		default:
			if got.Status != "unknown" {
				t.Errorf("misleading GPU status: %s", body)
			}
		}
	}
}

// TestGPURunQueueCancelAndLegacyCompat verifies:
// - POST /v1/gpus/run submits onto canonical "gpu" namespace across workload types
// - POST /v1/gpus/:id/run pins to device queue "gpu:<device_id>" with gpu_index in input
// - GET /v1/gpus/queue folds canonical "gpu" + legacy "gpu-jobs" cleanly and filters by ?gpu=, ?device_id=, ?status=
// - GET /v1/gpus/queue/:id & DELETE /v1/gpus/queue/:id work for BOTH canonical "gpu" and legacy "gpu-jobs"
func TestGPURunQueueCancelAndLegacyCompat(t *testing.T) {
	wf := startMockWorkflowPeer(t)
	stubOrgDevices(t, map[string][]client.HostDevice{
		"acme": {
			{ID: multiGPUDevID, Name: "hgx-4", Owner: "app:acme/grid", Fleet: true, State: "online"},
		},
	})
	app := mountApp(t, &fakeVisor{})

	// Seed a legacy in-flight job on "gpu-jobs" (from an un-upgraded hanzod/0.6.13 worker).
	wf.seed("acme", legacyGPUNamespace, tasks.StandaloneActivity{
		Execution: tasks.ExecutionRef{WorkflowId: "legacy-job-1", RunId: "legacy-job-1"},
		Type:      tasks.TypeRef{Name: "studio.render"},
		TaskQueue: "gpu-jobs",
		Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
		StartTime: time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339),
	})

	// 1. Submit shared-lane jobs across workload types via POST /v1/gpus/run.
	for _, typ := range []string{"research.bench", "engine.serve", "studio.render", "fn.run", "hanzod.run"} {
		jobID := "run-" + strings.ReplaceAll(typ, ".", "-")
		code, body := doGPUAs(t, app, http.MethodPost, "/v1/gpus/run", "acme", "u-bob", map[string]any{
			"id":    jobID,
			"type":  typ,
			"input": map[string]any{"name": jobID, "command": "echo " + jobID},
		})
		if code != http.StatusOK {
			t.Fatalf("POST /v1/gpus/run (%s) = %d: %s", typ, code, body)
		}
		var sub jobSubmitted
		_ = json.Unmarshal(body, &sub)
		if sub.ID != jobID || sub.Type != typ || sub.Status != "queued" || sub.GPU != "" {
			t.Fatalf("submit (%s) = %+v", typ, sub)
		}
	}

	// Verify all 5 shared submissions went onto canonical namespace "gpu" and queue "gpu".
	if len(wf.enqueues) != 5 {
		t.Fatalf("want 5 enqueues, got %d", len(wf.enqueues))
	}
	for _, enq := range wf.enqueues {
		if enq.Namespace != gpuNamespace || enq.Queue != gpuNamespace {
			t.Fatalf("shared run enqueued on ns=%q queue=%q, want %q/%q", enq.Namespace, enq.Queue, gpuNamespace, gpuNamespace)
		}
	}

	// 2. Submit pinned GPU job via POST /v1/gpus/<device_id>:3/run.
	code, body := doGPUAs(t, app, http.MethodPost, "/v1/gpus/"+multiGPUDevID+":3/run", "acme", "u-bob", map[string]any{
		"job_id": "pinned-gpu3",
		"type":   "engine.serve",
		"input":  map[string]any{"model": "zen-4"},
	})
	if code != http.StatusOK {
		t.Fatalf("POST /v1/gpus/:id/run = %d: %s", code, body)
	}
	last := wf.enqueues[len(wf.enqueues)-1]
	if last.Namespace != gpuNamespace || last.Queue != "gpu:"+multiGPUDevID || last.Type != "engine.serve" {
		t.Fatalf("pinned enqueue = %+v, want ns=gpu queue=gpu:%s type=engine.serve", last, multiGPUDevID)
	}
	var pinnedIn map[string]any
	_ = json.Unmarshal(last.Input, &pinnedIn)
	if pinnedIn["gpu_index"] != float64(3) || pinnedIn["model"] != "zen-4" {
		t.Fatalf("pinned input = %v, want gpu_index=3 and model=zen-4", pinnedIn)
	}

	// 3. GET /v1/gpus/queue folds BOTH canonical "gpu" (6) + legacy "gpu-jobs" (1) = 7 jobs.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue", "acme", "u-bob", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus/queue = %d: %s", code, body)
	}
	var q jobList
	_ = json.Unmarshal(body, &q)
	if len(q.Jobs) != 7 {
		t.Fatalf("want 7 jobs (6 canonical + 1 legacy), got %d", len(q.Jobs))
	}
	namespaces := map[string]int{}
	for _, j := range q.Jobs {
		namespaces[j.Namespace]++
	}
	if namespaces["gpu"] != 6 || namespaces["gpu-jobs"] != 1 {
		t.Fatalf("namespace fold = %v, want gpu=6 gpu-jobs=1", namespaces)
	}

	// 4. Filter queue by ?device_id=<multiGPUDevID> returns only pinned-gpu3.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue?device_id="+multiGPUDevID, "acme", "u-bob", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus/queue?device_id = %d: %s", code, body)
	}
	var filtered jobList
	_ = json.Unmarshal(body, &filtered)
	if len(filtered.Jobs) != 1 || filtered.Jobs[0].ID != "pinned-gpu3" {
		t.Fatalf("device_id filter = %+v, want [pinned-gpu3]", filtered.Jobs)
	}

	// 5. GET /v1/gpus/queue/:id finds legacy job via 404 fallback.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue/legacy-job-1", "acme", "u-bob", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus/queue/legacy-job-1 = %d: %s", code, body)
	}
	var leg gpuJob
	_ = json.Unmarshal(body, &leg)
	if leg.ID != "legacy-job-1" || leg.Namespace != legacyGPUNamespace {
		t.Fatalf("legacy job read = %+v", leg)
	}

	// 6. DELETE /v1/gpus/queue/:id cancels canonical job AND legacy job.
	code, body = doGPUAs(t, app, http.MethodDelete, "/v1/gpus/queue/pinned-gpu3", "acme", "u-bob", nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE /v1/gpus/queue/pinned-gpu3 = %d: %s", code, body)
	}
	code, body = doGPUAs(t, app, http.MethodDelete, "/v1/gpus/queue/legacy-job-1", "acme", "u-bob", nil)
	if code != http.StatusOK {
		t.Fatalf("DELETE /v1/gpus/queue/legacy-job-1 = %d: %s", code, body)
	}
	// Verify both are now canceled.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue?status=canceled", "acme", "u-bob", nil)
	var canceledList jobList
	_ = json.Unmarshal(body, &canceledList)
	if code != http.StatusOK || len(canceledList.Jobs) != 2 {
		t.Fatalf("canceled jobs = %d %+v, want 2", code, canceledList.Jobs)
	}

	// 7. Cross-org caller sees empty queue and cannot cancel acme's jobs (404).
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue", "other", "u-eve", nil)
	var otherQ jobList
	if code != http.StatusOK || json.Unmarshal(body, &otherQ) != nil || otherQ.Jobs == nil || len(otherQ.Jobs) != 0 {
		t.Fatalf("cross-org queue want empty, got %d %+v", code, otherQ.Jobs)
	}
	if code, _ := doGPUAs(t, app, http.MethodDelete, "/v1/gpus/queue/run-research-bench", "other", "u-eve", nil); code != http.StatusNotFound {
		t.Fatalf("cross-org DELETE want 404, got %d", code)
	}
}

// TestGPUsRequireTenantFailClosed verifies every /v1/gpus route refuses unauthenticated callers with 401.
func TestGPUsRequireTenantFailClosed(t *testing.T) {
	app := mountApp(t, &fakeVisor{})
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/v1/gpus", nil},
		{http.MethodGet, "/v1/gpus/" + multiGPUDevID + ":0", nil},
		{http.MethodGet, "/v1/gpus/queue", nil},
		{http.MethodGet, "/v1/gpus/queue/job-1", nil},
		{http.MethodPost, "/v1/gpus/run", map[string]any{"type": "research.bench"}},
		{http.MethodPost, "/v1/gpus/" + multiGPUDevID + ":0/run", map[string]any{"type": "research.bench"}},
		{http.MethodDelete, "/v1/gpus/queue/job-1", nil},
		{http.MethodPost, "/v1/gpus/queue/job-1/cancel", nil},
	} {
		if code, body := doGPUAs(t, app, tc.method, tc.path, "", "", tc.body); code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s %s want 401, got %d: %s", tc.method, tc.path, code, body)
		}
	}
}

func doGPURawAs(t *testing.T, app *zip.App, method, path, org, user string, rawJSON string) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(rawJSON))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Org-Id", org)
	req.Header.Set("X-User-Id", user)
	req.Header.Set("X-User-Owner", org)
	resp, err := app.Test(req, zip.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.Bytes()
}

// TestCLIToCloudToHanzodCrossBoundaryContract feeds the EXACT verbatim JSON emitted
// by hanzoai/cli's `build_run_body` through POST /v1/gpus/run and POST /v1/gpus/:id/run
// and asserts that the enqueued activity on namespace "gpu" carries the exact field names
// and JSON types decoded by hanzoai/node's `daemon/src/tasks_worker/claim.rs`:
//   - input.command: string (Value::as_str)
//   - input.required_backend: uppercase string ("CUDA" / "METAL" / "ROCM")
//   - input.memory_gb: whole-GiB integer (Value::as_u64)
//   - input.when_idle_only: bool (Value::as_bool)
//
// Also verifies top-level convenience folding (so flat callers never silently lose
// command/backend/memory_gb/when_idle) and fail-closed 422 on commandless runs.
func TestCLIToCloudToHanzodCrossBoundaryContract(t *testing.T) {
	wf := startMockWorkflowPeer(t)
	stubOrgDevices(t, map[string][]client.HostDevice{
		"acme": {
			{ID: multiGPUDevID, Name: "hgx-4", Owner: "app:acme/grid", Fleet: true, State: "online"},
		},
	})
	app := mountApp(t, &fakeVisor{})

	decodeStrictInt := func(t *testing.T, raw json.RawMessage) map[string]any {
		t.Helper()
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var out map[string]any
		if err := dec.Decode(&out); err != nil {
			t.Fatalf("decode enqueued input %s: %v", string(raw), err)
		}
		return out
	}

	// 1. Minimal verbatim CLI output (`hanzo gpu run -- nvidia-smi`)
	minimalCLI := `{"type":"hanzod.run","input":{"command":"nvidia-smi"}}`
	if code, body := doGPURawAs(t, app, http.MethodPost, "/v1/gpus/run", "acme", "u-bob", minimalCLI); code != http.StatusOK {
		t.Fatalf("minimal CLI payload = %d: %s", code, body)
	}
	enq := wf.enqueues[len(wf.enqueues)-1]
	if enq.Namespace != "gpu" || enq.Queue != "gpu" || enq.Type != "hanzod.run" {
		t.Fatalf("minimal enqueue meta = %+v", enq)
	}
	in1 := decodeStrictInt(t, enq.Input)
	if in1["command"] != "nvidia-smi" {
		t.Fatalf("minimal input.command = %#v, want \"nvidia-smi\"", in1["command"])
	}
	if _, hasIdle := in1["when_idle_only"]; hasIdle {
		t.Fatalf("minimal input must not fabricate when_idle_only: %v", in1)
	}

	// 2. Full verbatim CLI output with --gpu, --backend cuda, --memory-gb 80, --when-idle
	fullCLI := `{"type":"hanzod.run","gpu":"` + multiGPUDevID + `:2","when_idle_only":true,"input":{"command":"python3 train.py --fp16 --note 'hello world'","required_backend":"CUDA","memory_gb":80,"when_idle_only":true}}`
	if code, body := doGPURawAs(t, app, http.MethodPost, "/v1/gpus/run", "acme", "u-bob", fullCLI); code != http.StatusOK {
		t.Fatalf("full CLI payload = %d: %s", code, body)
	}
	enq = wf.enqueues[len(wf.enqueues)-1]
	if enq.Namespace != "gpu" || enq.Queue != "gpu:"+multiGPUDevID || enq.Type != "hanzod.run" {
		t.Fatalf("full enqueue meta = %+v", enq)
	}
	in2 := decodeStrictInt(t, enq.Input)
	if in2["command"] != "python3 train.py --fp16 --note 'hello world'" {
		t.Fatalf("full input.command = %#v", in2["command"])
	}
	if in2["required_backend"] != "CUDA" {
		t.Fatalf("full input.required_backend = %#v, want \"CUDA\"", in2["required_backend"])
	}
	if n, ok := in2["memory_gb"].(json.Number); !ok || n.String() != "80" {
		t.Fatalf("full input.memory_gb = %#v, want integer 80", in2["memory_gb"])
	}
	if in2["when_idle_only"] != true {
		t.Fatalf("full input.when_idle_only = %#v, want true", in2["when_idle_only"])
	}
	if idx, ok := in2["gpu_index"].(json.Number); !ok || idx.String() != "2" {
		t.Fatalf("full input.gpu_index = %#v, want integer 2", in2["gpu_index"])
	}

	// 3. Targeted route POST /v1/gpus/<device_id>:1/run with verbatim CLI output (--backend rocm --memory-gb 24.5 -> 25)
	targetedCLI := `{"type":"hanzod.run","gpu":"` + multiGPUDevID + `:1","input":{"command":"rocminfo","required_backend":"ROCM","memory_gb":25}}`
	if code, body := doGPURawAs(t, app, http.MethodPost, "/v1/gpus/"+multiGPUDevID+":1/run", "acme", "u-bob", targetedCLI); code != http.StatusOK {
		t.Fatalf("targeted CLI payload = %d: %s", code, body)
	}
	enq = wf.enqueues[len(wf.enqueues)-1]
	if enq.Namespace != "gpu" || enq.Queue != "gpu:"+multiGPUDevID || enq.Type != "hanzod.run" {
		t.Fatalf("targeted enqueue meta = %+v", enq)
	}
	in3 := decodeStrictInt(t, enq.Input)
	if in3["command"] != "rocminfo" || in3["required_backend"] != "ROCM" {
		t.Fatalf("targeted input = %v", in3)
	}
	if n, ok := in3["memory_gb"].(json.Number); !ok || n.String() != "25" {
		t.Fatalf("targeted input.memory_gb = %#v, want integer 25", in3["memory_gb"])
	}
	if idx, ok := in3["gpu_index"].(json.Number); !ok || idx.String() != "1" {
		t.Fatalf("targeted input.gpu_index = %#v, want integer 1", in3["gpu_index"])
	}

	// 4. Top-level convenience fields fold cleanly into input (zero silent drops).
	flatCaller := `{"type":"hanzod.run","command":["python3","eval.py","--tag","a b"],"backend":"metal","memory_gb":24.5,"when_idle":true,"input":{"benchmark":"gsm8k","split":"test"}}`
	if code, body := doGPURawAs(t, app, http.MethodPost, "/v1/gpus/run", "acme", "u-bob", flatCaller); code != http.StatusOK {
		t.Fatalf("flat convenience payload = %d: %s", code, body)
	}
	enq = wf.enqueues[len(wf.enqueues)-1]
	in4 := decodeStrictInt(t, enq.Input)
	if in4["command"] != "python3 eval.py --tag 'a b'" {
		t.Fatalf("folded command = %#v", in4["command"])
	}
	if in4["required_backend"] != "METAL" {
		t.Fatalf("folded required_backend = %#v, want \"METAL\"", in4["required_backend"])
	}
	if n, ok := in4["memory_gb"].(json.Number); !ok || n.String() != "25" {
		t.Fatalf("folded memory_gb = %#v, want ceiling integer 25", in4["memory_gb"])
	}
	if in4["when_idle_only"] != true {
		t.Fatalf("folded when_idle_only = %#v, want true", in4["when_idle_only"])
	}
	if in4["benchmark"] != "gsm8k" || in4["split"] != "test" {
		t.Fatalf("existing input fields must be preserved verbatim: %v", in4)
	}

	// 5. input.script satisfies command requirement (matches hanzod claim.rs:1506).
	withScript := `{"type":"research.bench","input":{"script":"nvidia-smi && echo ok"}}`
	if code, body := doGPURawAs(t, app, http.MethodPost, "/v1/gpus/run", "acme", "u-bob", withScript); code != http.StatusOK {
		t.Fatalf("script payload = %d: %s", code, body)
	}

	// 6. Fail closed (422) on commandless hanzod.run / research.bench — never enqueue a no-op job!
	beforeRejects := len(wf.enqueues)
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"hanzod.run empty body", "/v1/gpus/run", `{"type":"hanzod.run"}`},
		{"hanzod.run blank command", "/v1/gpus/run", `{"type":"hanzod.run","input":{"command":"   "}}`},
		{"hanzod.run empty argv", "/v1/gpus/run", `{"type":"hanzod.run","command":[]}`},
		{"research.bench missing command", "/v1/gpus/run", `{"type":"research.bench","input":{"name":"noop"}}`},
		{"default type missing command", "/v1/gpus/run", `{}`},
		{"targeted hanzod.run missing command", "/v1/gpus/" + multiGPUDevID + ":0/run", `{"type":"hanzod.run","input":{"memory_gb":8}}`},
	} {
		code, body := doGPURawAs(t, app, http.MethodPost, tc.path, "acme", "u-bob", tc.body)
		if code != http.StatusUnprocessableEntity {
			t.Errorf("%s: got %d (%s), want 422", tc.name, code, body)
		}
	}
	if len(wf.enqueues) != beforeRejects {
		t.Fatalf("commandless jobs must never enqueue: enqueues grew from %d to %d", beforeRejects, len(wf.enqueues))
	}
}

// TestGPUJobsZooFamilyLineageAndFilters verifies first-class Zoo family and
// Science/Research lineage propagation through POST /v1/gpus/run, POST /v1/gpus/:id/run,
// GET /v1/gpus/queue, and GET /v1/gpus/queue/:id, along with deterministic
// zoo_family inference and query filtering.
func TestGPUJobsZooFamilyLineageAndFilters(t *testing.T) {
	wf := startMockWorkflowPeer(t)
	stubOrgDevices(t, map[string][]client.HostDevice{
		"acme": {
			{ID: multiGPUDevID, Name: "hgx-4", Owner: "app:acme/grid", Fleet: true, State: "online"},
		},
	})
	app := mountApp(t, &fakeVisor{})

	// 1. POST /v1/gpus/run with explicit Zoo family + Science/Research lineage fields.
	code, body := doGPUAs(t, app, http.MethodPost, "/v1/gpus/run", "acme", "u-alice", map[string]any{
		"id":             "zen7-bf16-train-r1",
		"type":           "hanzod.run",
		"command":        "hanzo-train kl-pgd --steps 1000",
		"zoo_family":     "  Zen7  ",
		"species":        "  ZEN ",
		"study_id":       "study-zen7-qat",
		"experiment_id":  "exp-zen7-ptq1-01",
		"hypothesis_id":  "hyp-zen7-kl-recovery",
		"lineage_id":     "lin-zen7-35b-a3b-v2g",
		"science_run_id": "srun-zen7-0001",
	})
	if code != http.StatusOK {
		t.Fatalf("POST /v1/gpus/run = %d: %s", code, body)
	}
	// Verify fields folded cleanly into activity input JSON (normalized lowercase for zoo_family/species).
	var enqIn map[string]any
	if err := json.Unmarshal(wf.enqueues[0].Input, &enqIn); err != nil {
		t.Fatalf("decode enqueued input: %v", err)
	}
	for k, want := range map[string]string{
		"zoo_family":     "zen7",
		"species":        "zen",
		"study_id":       "study-zen7-qat",
		"experiment_id":  "exp-zen7-ptq1-01",
		"hypothesis_id":  "hyp-zen7-kl-recovery",
		"lineage_id":     "lin-zen7-35b-a3b-v2g",
		"science_run_id": "srun-zen7-0001",
	} {
		if enqIn[k] != want {
			t.Errorf("enqueued input[%q] = %#v, want %q", k, enqIn[k], want)
		}
	}

	// 2. POST /v1/gpus/:id/run with explicit Zoo family + Science/Research lineage fields.
	code, body = doGPUAs(t, app, http.MethodPost, "/v1/gpus/"+multiGPUDevID+":1/run", "acme", "u-alice", map[string]any{
		"job_id":         "kai-1-cal-gpu1",
		"type":           "research.bench",
		"command":        "hanzo-gate --model kai-1",
		"zoo_family":     "KAI",
		"species":        "kai",
		"study_id":       "study-kai-ece",
		"experiment_id":  "exp-kai-02",
		"hypothesis_id":  "hyp-kai-ece-01",
		"lineage_id":     "lin-kai-1",
		"science_run_id": "srun-kai-0002",
	})
	if code != http.StatusOK {
		t.Fatalf("POST /v1/gpus/:id/run = %d: %s", code, body)
	}

	// 3. Seed historical/in-flight jobs WITHOUT explicit zoo_family to prove automatic inference.
	now := time.Now().UTC()
	for _, seed := range []struct {
		id    string
		input map[string]any
	}{
		{"zen6-0.8b-gates-v5", map[string]any{"name": "zen6-0.8b-gates-v5"}},
		{"zen-nano-2b-train-r4", map[string]any{"study_id": "study-zen6-nano", "lineage_id": "lin-zen6-nano-2b"}},
		{"zen3-clean", map[string]any{"experiment_id": "exp-zen3-lts"}},
		{"probe-evo-01", map[string]any{"name": "probe-evo"}},
	} {
		wf.seed("acme", gpuNamespace, tasks.StandaloneActivity{
			Execution: tasks.ExecutionRef{WorkflowId: seed.id, RunId: seed.id},
			Type:      tasks.TypeRef{Name: "research.bench"},
			TaskQueue: gpuNamespace,
			Input:     seed.input,
			Status:    "ACTIVITY_TASK_STATE_SCHEDULED",
			StartTime: now.Format(time.RFC3339),
		})
	}

	// 4. Read back via GET /v1/gpus/queue/:id and verify all metadata fields.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue/zen7-bf16-train-r1", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus/queue/:id = %d: %s", code, body)
	}
	var gotZen7 gpuJob
	if err := json.Unmarshal(body, &gotZen7); err != nil {
		t.Fatalf("decode zen7 job: %v", err)
	}
	if gotZen7.ZooFamily != "zen7" || gotZen7.Species != "zen" ||
		gotZen7.StudyID != "study-zen7-qat" || gotZen7.ExperimentID != "exp-zen7-ptq1-01" ||
		gotZen7.HypothesisID != "hyp-zen7-kl-recovery" || gotZen7.LineageID != "lin-zen7-35b-a3b-v2g" ||
		gotZen7.ScienceRunID != "srun-zen7-0001" {
		t.Fatalf("zen7 job metadata mismatch: %+v", gotZen7)
	}

	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue/kai-1-cal-gpu1", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus/queue/kai-1-cal-gpu1 = %d: %s", code, body)
	}
	var gotKai gpuJob
	_ = json.Unmarshal(body, &gotKai)
	if gotKai.ZooFamily != "kai" || gotKai.Species != "kai" || gotKai.StudyID != "study-kai-ece" ||
		gotKai.ExperimentID != "exp-kai-02" || gotKai.HypothesisID != "hyp-kai-ece-01" ||
		gotKai.LineageID != "lin-kai-1" || gotKai.ScienceRunID != "srun-kai-0002" {
		t.Fatalf("kai job metadata mismatch: %+v", gotKai)
	}

	// 5. Verify inferred zoo_family on GET /v1/gpus/queue and clean omission for probe-evo-01.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus/queue = %d: %s", code, body)
	}
	var allQ jobList
	_ = json.Unmarshal(body, &allQ)
	byID := map[string]gpuJob{}
	for _, j := range allQ.Jobs {
		byID[j.ID] = j
	}
	for id, wantFam := range map[string]string{
		"zen7-bf16-train-r1":   "zen7",
		"kai-1-cal-gpu1":       "kai",
		"zen6-0.8b-gates-v5":   "zen6",
		"zen-nano-2b-train-r4": "zen6",
		"zen3-clean":           "zen3",
		"probe-evo-01":         "",
	} {
		if byID[id].ZooFamily != wantFam {
			t.Errorf("queue[%q].ZooFamily = %q, want %q", id, byID[id].ZooFamily, wantFam)
		}
	}

	// 6. Query filters: ?zoo_family=, ?study_id=, ?experiment_id=, ?lineage_id= (individually & combined).
	for _, tc := range []struct {
		query   string
		wantIDs []string
	}{
		{"?zoo_family=ZEN6", []string{"zen6-0.8b-gates-v5", "zen-nano-2b-train-r4"}},
		{"?zoo_family=zen7&study_id=study-zen7-qat&experiment_id=exp-zen7-ptq1-01&lineage_id=lin-zen7-35b-a3b-v2g", []string{"zen7-bf16-train-r1"}},
		{"?study_id=study-zen6-nano&lineage_id=lin-zen6-nano-2b", []string{"zen-nano-2b-train-r4"}},
		{"?experiment_id=exp-zen3-lts", []string{"zen3-clean"}},
		{"?zoo_family=zen7&study_id=study-kai-ece", nil},
	} {
		code, body := doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue"+tc.query, "acme", "u-alice", nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/gpus/queue%s = %d: %s", tc.query, code, body)
		}
		var ql jobList
		_ = json.Unmarshal(body, &ql)
		gotIDs := gpuJobIDs(ql.Jobs)
		slices.Sort(gotIDs)
		wantSorted := slices.Clone(tc.wantIDs)
		slices.Sort(wantSorted)
		if !slices.Equal(gotIDs, wantSorted) {
			t.Errorf("GET /v1/gpus/queue%s = %v, want %v", tc.query, gotIDs, wantSorted)
		}
	}
}

// TestInferZooFamilyCanonicalCases exhaustively checks deterministic canonical
// Zoo family inference across Zen 1..8, specialist species, and non-Zoo negatives.
func TestInferZooFamilyCanonicalCases(t *testing.T) {
	for _, tc := range []struct {
		name     string
		explicit string
		species  string
		input    map[string]any
		label    string
		jobID    string
		want     string
	}{
		{"explicit normalized", "  Zen7 ", "", nil, "", "probe-evo", "zen7"},
		{"input zoo_family", "", "", map[string]any{"zoo_family": " Satori "}, "", "job-1", "satori"},
		{"zen6 gates", "", "", nil, "", "zen6-0.8b-gates-v5", "zen6"},
		{"zen-nano defaults to zen6", "", "", nil, "", "zen-nano-2b-train-r4", "zen6"},
		{"zen7 qat", "", "", nil, "", "zen7-35b-a3b-qat", "zen7"},
		{"zen3 clean", "", "", nil, "", "zen3-clean", "zen3"},
		{"zen2 eval", "", "", nil, "", "zen2-7b-eval", "zen2"},
		{"zen1 gate", "", "", nil, "", "zen1-7b-gate", "zen1"},
		{"zen4 model hyphen", "", "", map[string]any{"model": "zen-4"}, "", "pinned-gpu3", "zen4"},
		{"zen5 nano", "", "", nil, "", "zen5-nano-9b-gdn", "zen5"},
		{"zen8 adaptive hmem", "", "", nil, "", "zen8-adaptive-hmem-ttt", "zen8"},
		{"zen-coder maps to zen7", "", "", map[string]any{"model_id": "zen-coder-35b"}, "", "job-2", "zen7"},
		{"zen-3d maps to sekai", "", "", nil, "", "zen-3d-mesh-eval", "sekai"},
		{"zen-world maps to sekai", "", "", nil, "", "zen-world-sim", "sekai"},
		{"zen-image maps to jin", "", "", nil, "", "zen-image-edit-train", "jin"},
		{"zen-tts maps to jin", "", "", nil, "", "zen-tts-1.7b-bench", "jin"},
		{"zen-embedding maps to search", "", "", nil, "", "zen-embedding-4b-mteb", "search"},
		{"zen-guard maps to guard", "", "", nil, "", "zen-guard-5.8b-audit", "guard"},
		{"zen-agent maps to agents", "", "", nil, "", "zen-agent-4b-mcp", "agents"},
		{"zen-eco maps to zoo", "", "", nil, "", "zen-eco-4b-instruct", "zoo"},
		{"kai-1", "", "", nil, "", "kai-1-calibration", "kai"},
		{"satori hmem", "", "", nil, "", "hmem-plebank-bench", "satori"},
		{"species fallback", "", "enso", nil, "", "job-999", "enso"},
		{"generic probe-evo", "", "", nil, "", "probe-evo", ""},
		{"generic echo", "", "", nil, "", "echo", ""},
		{"no sensor false match", "", "", nil, "", "sensor-calibration-1", ""},
		{"no minijinja false match", "", "", nil, "", "minijinja-template-bench", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := inferZooFamily(tc.explicit, tc.species, tc.input, tc.label, tc.jobID)
			if got != tc.want {
				t.Fatalf("inferZooFamily(%q, %q, %v, %q, %q) = %q, want %q",
					tc.explicit, tc.species, tc.input, tc.label, tc.jobID, got, tc.want)
			}
		})
	}
}

// TestGPUJobHeartbeatProgressExtraction verifies that worker heartbeat details
// surface cleanly on gpuJob.Progress for both GET /v1/gpus/queue and GET /v1/gpus/queue/:id,
// while non-progress heartbeats omit Progress cleanly.
func TestGPUJobHeartbeatProgressExtraction(t *testing.T) {
	wf := startMockWorkflowPeer(t)
	now := time.Now().UTC()

	wf.seedRow("acme", gpuNamespace, gpuActivityRow{
		StandaloneActivity: tasks.StandaloneActivity{
			Execution:         tasks.ExecutionRef{WorkflowId: "zen7-qat-live", RunId: "zen7-qat-live"},
			Type:              tasks.TypeRef{Name: "hanzod.run"},
			TaskQueue:         gpuNamespace,
			Identity:          "dgx",
			Status:            "ACTIVITY_TASK_STATE_STARTED",
			StartTime:         now.Add(-2 * time.Minute).Format(time.RFC3339),
			LastHeartbeatTime: now.Format(time.RFC3339),
			LeaseExpiry:       now.Add(10 * time.Minute).Format(time.RFC3339),
		},
		LastHeartbeatDetails: json.RawMessage(`{"pct":42.5,"step":425,"total_steps":1000,"phase":"qat","message":"KL step 425/1000","metrics":{"loss":0.31,"kl":0.014}}`),
	})

	wf.seedRow("acme", gpuNamespace, gpuActivityRow{
		StandaloneActivity: tasks.StandaloneActivity{
			Execution:         tasks.ExecutionRef{WorkflowId: "zen6-eval-derived", RunId: "zen6-eval-derived"},
			Type:              tasks.TypeRef{Name: "research.bench"},
			TaskQueue:         gpuNamespace,
			Identity:          "evo",
			Status:            "ACTIVITY_TASK_STATE_STARTED",
			StartTime:         now.Add(-time.Minute).Format(time.RFC3339),
			LastHeartbeatTime: now.Format(time.RFC3339),
			LeaseExpiry:       now.Add(10 * time.Minute).Format(time.RFC3339),
		},
		HeartbeatDetails: json.RawMessage(`{"step":3,"total_steps":12,"phase":"gate","message":"running gate 3/12"}`),
	})

	wf.seedRow("acme", gpuNamespace, gpuActivityRow{
		StandaloneActivity: tasks.StandaloneActivity{
			Execution:         tasks.ExecutionRef{WorkflowId: "zen6-nested-details", RunId: "zen6-nested-details"},
			Type:              tasks.TypeRef{Name: "hanzod.run"},
			TaskQueue:         gpuNamespace,
			Identity:          "dgx",
			Status:            "ACTIVITY_TASK_STATE_STARTED",
			StartTime:         now.Add(-30 * time.Second).Format(time.RFC3339),
			LastHeartbeatTime: now.Format(time.RFC3339),
			LeaseExpiry:       now.Add(10 * time.Minute).Format(time.RFC3339),
		},
		Details: json.RawMessage(`{"busy":true,"progress":{"pct":75,"phase":"upload","message":"uploading checkpoint"}}`),
	})

	wf.seedRow("acme", gpuNamespace, gpuActivityRow{
		StandaloneActivity: tasks.StandaloneActivity{
			Execution:         tasks.ExecutionRef{WorkflowId: "probe-busy-only", RunId: "probe-busy-only"},
			Type:              tasks.TypeRef{Name: "echo"},
			TaskQueue:         gpuNamespace,
			Identity:          "dgx",
			Status:            "ACTIVITY_TASK_STATE_STARTED",
			StartTime:         now.Add(-10 * time.Second).Format(time.RFC3339),
			LastHeartbeatTime: now.Format(time.RFC3339),
			LeaseExpiry:       now.Add(10 * time.Minute).Format(time.RFC3339),
		},
		LastHeartbeatDetails: json.RawMessage(`{"busy":true,"busyReason":"local_gpu_lock_held"}`),
	})

	app := mountApp(t, &fakeVisor{})

	// 1. Single-job read GET /v1/gpus/queue/zen7-qat-live.
	code, body := doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue/zen7-qat-live", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus/queue/zen7-qat-live = %d: %s", code, body)
	}
	var j1 gpuJob
	if err := json.Unmarshal(body, &j1); err != nil {
		t.Fatalf("decode j1: %v", err)
	}
	if j1.ZooFamily != "zen7" || j1.Progress == nil || j1.Progress.Pct == nil || *j1.Progress.Pct != 42.5 ||
		j1.Progress.Step != 425 || j1.Progress.TotalSteps != 1000 || j1.Progress.Phase != "qat" ||
		j1.Progress.Message != "KL step 425/1000" || j1.Progress.Metrics["kl"] != 0.014 {
		t.Fatalf("unexpected j1 progress: %+v (raw=%s)", j1.Progress, body)
	}

	// 2. Queue list GET /v1/gpus/queue populates progress on all live jobs with progress and omits on busy-only.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/queue", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus/queue = %d: %s", code, body)
	}
	var ql jobList
	_ = json.Unmarshal(body, &ql)
	byID := map[string]gpuJob{}
	for _, j := range ql.Jobs {
		byID[j.ID] = j
	}
	jDerived := byID["zen6-eval-derived"]
	if jDerived.Progress == nil || jDerived.Progress.Pct == nil || *jDerived.Progress.Pct != 25 ||
		jDerived.Progress.Step != 3 || jDerived.Progress.TotalSteps != 12 || jDerived.Progress.Phase != "gate" {
		t.Fatalf("derived progress mismatch: %+v", jDerived.Progress)
	}
	jNested := byID["zen6-nested-details"]
	if jNested.Progress == nil || jNested.Progress.Pct == nil || *jNested.Progress.Pct != 75 ||
		jNested.Progress.Phase != "upload" || jNested.Progress.Message != "uploading checkpoint" {
		t.Fatalf("nested progress mismatch: %+v", jNested.Progress)
	}
	if byID["probe-busy-only"].Progress != nil {
		t.Fatalf("non-progress heartbeat must omit Progress, got %+v", byID["probe-busy-only"].Progress)
	}
}

func TestGPUBusyFromSnakeCaseHeartbeatTelemetryAndUtil(t *testing.T) {
	nowHB := time.Now().UTC().Format(time.RFC3339)

	// Worker has when_idle_only=false (busy=false), but heartbeat details report
	// snake_case `gpu_busy=true`, `gpu_util=88.5`, `active_research_runs=1`.
	rawDetails, _ := json.Marshal(map[string]any{
		"busy":                 false,
		"busy_reason":          nil,
		"gpu_busy":             true,
		"gpu_busy_reason":      "active_research_run",
		"gpu_util":             88.5,
		"active_research_runs": 1,
	})
	startWorkflowPages(t, func(in *client.ActivitiesIn) (*client.Activities, error) {
		if in.Namespace != fleetNamespace {
			return &client.Activities{Rows: []byte("[]")}, nil
		}
		row := fleetActivityRow{
			StandaloneActivity: tasks.StandaloneActivity{
				Execution:         tasks.ExecutionRef{WorkflowId: "isis"},
				Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
				LastHeartbeatTime: nowHB,
				Input: fleetRegistration{
					Hostname: "isis",
					Os:       "darwin",
					GPUs:     []byoGPU{{Name: "Apple M4 Max", MemoryTotal: "131072 MiB"}},
				},
			},
			LastHeartbeatDetails: rawDetails,
		}
		b, _ := json.Marshal([]fleetActivityRow{row})
		return &client.Activities{Rows: b}, nil
	})
	stubOrgDevices(t, map[string][]client.HostDevice{
		"acme": {
			{
				ID:               multiGPUDevID,
				Name:             "isis",
				State:            "online",
				ExecutionClasses: []string{"metal"},
				GPUs:             []client.HostGPU{{Index: 0, Name: "Apple M4 Max", Backend: "metal", MemoryGB: 128}},
			},
		},
	})
	app := mountApp(t, &fakeVisor{})

	code, body := do(t, app, http.MethodGet, "/v1/compute/fleet/workers", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/compute/fleet/workers = %d: %s", code, body)
	}
	var wl workerList
	if err := json.Unmarshal(body, &wl); err != nil {
		t.Fatalf("decode workers: %v", err)
	}
	if len(wl.Workers) != 1 || wl.Workers[0].Busy || !wl.Workers[0].GPUBusy || wl.Workers[0].ActiveResearchRuns != 1 || wl.Workers[0].GPUUtil == nil || *wl.Workers[0].GPUUtil != 88.5 {
		t.Fatalf("unexpected worker telemetry: %+v", wl.Workers)
	}

	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus", "acme", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus = %d: %s", code, body)
	}
	var gl orgGPUList
	if err := json.Unmarshal(body, &gl); err != nil {
		t.Fatalf("decode gpus: %v", err)
	}
	if len(gl.GPUs) != 1 || gl.GPUs[0].Status != "busy" || gl.GPUs[0].UtilizationPct == nil || *gl.GPUs[0].UtilizationPct != 88.5 {
		t.Fatalf("expected busy GPU with 88.5%% util, got %+v", gl.GPUs)
	}

	code, body = do(t, app, http.MethodGet, "/v1/compute/gpus", "acme", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/compute/gpus = %d: %s", code, body)
	}
	var cgp gpuList
	if err := json.Unmarshal(body, &cgp); err != nil || len(cgp.GPUs) != 1 || cgp.GPUs[0].Status != "busy" {
		t.Fatalf("expected /v1/compute/gpus status=busy, got %d %s", code, body)
	}
}

// TestListOrgGPUsDeduplicatesLiveAndLegacyRows verifies that GET /v1/gpus:
//   - collapses duplicate live dev_* registrations on the same (hostname, index, backend)
//     to the freshest active registration (highest last_seen, then linked_at, with active jobs winning),
//   - collapses stale offline legacy *-hanzod / *-queue / *-zood BYO rows behind live host rows,
//   - omits stale offline BYO rows by default while supporting ?include_offline=true (deduped + offline)
//     and ?all=true (raw un-deduplicated registrations), and
//   - preserves direct addressing via ?device_id= and GET /v1/gpus/:id.
func TestListOrgGPUsDeduplicatesLiveAndLegacyRows(t *testing.T) {
	now := time.Now().UTC()
	staleHB := now.Add(-2 * time.Hour).Format(time.RFC3339)

	const (
		evoOlder  = "dev_70360867daa0a66762844d003b9046d9"
		evoNewer  = "dev_bad5781b75703189ff37b20ef9b1cc53"
		isisOld   = "dev_2b1e753278d7046712b2129791b476a3"
		isisMid   = "dev_c49fc6e9cfa663738ef7ef5df7e256e0"
		isisFresh = "dev_d339cf9849769ab8bea09f6fb85db013"
		dgxBusy   = "dev_137554a2f1dbfede2037b1803a439be1"
		dgxIdle   = "dev_d8719c13aecd2f62e840d45ad8293e55"
		raLive    = "src_5b20998d596752ea4efdce53d05e86a9"
	)

	byoRows := []tasks.StandaloneActivity{
		{
			Execution:         tasks.ExecutionRef{WorkflowId: "dgx-hanzod"},
			Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
			LastHeartbeatTime: staleHB,
			Input:             fleetRegistration{Hostname: "dgx-hanzod", Cuda: "12.8", GPUs: []byoGPU{{Name: "NVIDIA GB10", MemoryTotal: "122 GiB"}}},
		},
		{
			Execution:         tasks.ExecutionRef{WorkflowId: "dgx-queue"},
			Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
			LastHeartbeatTime: staleHB,
			Input:             fleetRegistration{Hostname: "dgx-queue", Cuda: "12.8", GPUs: []byoGPU{{Name: "NVIDIA GB10", MemoryTotal: "122 GiB"}}},
		},
		{
			Execution:         tasks.ExecutionRef{WorkflowId: "evo-hanzod"},
			Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
			LastHeartbeatTime: staleHB,
			Input:             fleetRegistration{Hostname: "evo-hanzod", Rocm: "7.0", GPUs: []byoGPU{{Name: "Radeon 8060S Graphics", MemoryTotal: "122 GiB"}}},
		},
		{
			Execution:         tasks.ExecutionRef{WorkflowId: "evo-queue"},
			Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
			LastHeartbeatTime: staleHB,
			Input:             fleetRegistration{Hostname: "evo-queue", Rocm: "7.0", GPUs: []byoGPU{{Name: "Radeon 8060S Graphics", MemoryTotal: "122 GiB"}}},
		},
		{
			Execution:         tasks.ExecutionRef{WorkflowId: "isis-hanzod"},
			Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
			LastHeartbeatTime: staleHB,
			Input:             fleetRegistration{Hostname: "isis-hanzod", GPUs: []byoGPU{{Name: "Apple M4 Max", MemoryTotal: "128 GiB"}}},
		},
		{
			Execution:         tasks.ExecutionRef{WorkflowId: "isis-zood"},
			Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
			LastHeartbeatTime: staleHB,
			Input:             fleetRegistration{Hostname: "isis-zood", GPUs: []byoGPU{{Name: "Apple M4 Max", MemoryTotal: "128 GiB"}}},
		},
		{
			Execution:         tasks.ExecutionRef{WorkflowId: "ra-hanzod"},
			Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
			LastHeartbeatTime: staleHB,
			Input:             fleetRegistration{Hostname: "ra-hanzod", GPUs: []byoGPU{{Name: "Apple M1 Max", MemoryTotal: "64 GiB"}}},
		},
		{
			Execution:         tasks.ExecutionRef{WorkflowId: "dbc"},
			Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
			LastHeartbeatTime: staleHB,
			Input:             fleetRegistration{Hostname: "dbc", GPUs: []byoGPU{{Name: "Apple M4 Max", MemoryTotal: "128 GiB"}}},
		},
		{
			Execution:         tasks.ExecutionRef{WorkflowId: "denis-ku128"},
			Status:            "ACTIVITY_TASK_STATE_SCHEDULED",
			LastHeartbeatTime: staleHB,
			Input: fleetRegistration{Hostname: "denis-ku128", GPUs: []byoGPU{
				{Name: "Intel(R) UHD Graphics (TGL GT1)", MemoryTotal: "126 GiB"},
				{Name: "NVIDIA RTX A2000 Laptop GPU (NVK GA107)"},
			}},
		},
	}

	wf := startWorkflowPages(t, func(in *client.ActivitiesIn) (*client.Activities, error) {
		switch in.Namespace {
		case fleetNamespace:
			raw, err := json.Marshal(byoRows)
			return &client.Activities{Rows: raw}, err
		case gpuNamespace:
			// Active running job pinned to dgxBusy must keep dgx reporting busy on dgxBusy
			// even though dgxIdle has a slightly newer heartbeat.
			raw, err := json.Marshal([]tasks.StandaloneActivity{{
				Execution:   tasks.ExecutionRef{WorkflowId: "job-dgx-live", RunId: "job-dgx-live"},
				Type:        tasks.TypeRef{Name: "hanzod.run"},
				TaskQueue:   "gpu:" + dgxBusy,
				Identity:    dgxBusy,
				Status:      "ACTIVITY_TASK_STATE_STARTED",
				StartTime:   now.Add(-time.Minute).Format(time.RFC3339),
				LeaseExpiry: now.Add(10 * time.Minute).Format(time.RFC3339),
			}})
			return &client.Activities{Rows: raw}, err
		default:
			return &client.Activities{Rows: []byte("[]")}, nil
		}
	})
	_ = wf

	base := now.Unix()
	stubOrgDevices(t, map[string][]client.HostDevice{
		"hanzo": {
			// evo: 2 live registrations — evoNewer has fresher last_seen.
			{ID: evoOlder, Name: "evo", State: "online", LastSeen: base - 25, LinkedAt: base - 500, ExecutionClasses: []string{"rocm"}, Accelerator: "Radeon 8060S Graphics", MemoryGB: 122},
			{ID: evoNewer, Name: "evo", State: "online", LastSeen: base - 5, LinkedAt: base - 200, ExecutionClasses: []string{"rocm"}, Accelerator: "Radeon 8060S Graphics", MemoryGB: 122},
			// isis: 3 live registrations — isisFresh ties last_seen with isisMid but has newer linked_at.
			{ID: isisOld, Name: "isis", State: "online", LastSeen: base - 40, LinkedAt: base - 900, ExecutionClasses: []string{"metal"}, Accelerator: "Apple M4 Max", MemoryGB: 128},
			{ID: isisMid, Name: "isis", State: "online", LastSeen: base - 10, LinkedAt: base - 300, ExecutionClasses: []string{"metal"}, Accelerator: "Apple M4 Max", MemoryGB: 128},
			{ID: isisFresh, Name: "isis", State: "online", LastSeen: base - 10, LinkedAt: base - 100, ExecutionClasses: []string{"metal"}, Accelerator: "Apple M4 Max", MemoryGB: 128},
			// dgx: 2 live registrations — dgxBusy has an active job, so it wins over fresher idle dgxIdle.
			{ID: dgxIdle, Name: "dgx", State: "online", LastSeen: base - 2, LinkedAt: base - 50, ExecutionClasses: []string{"cuda"}, Accelerator: "NVIDIA GB10", MemoryGB: 122},
			{ID: dgxBusy, Name: "dgx", State: "online", LastSeen: base - 15, LinkedAt: base - 400, ExecutionClasses: []string{"cuda"}, Accelerator: "NVIDIA GB10", MemoryGB: 122},
			// ra: 1 live registration (plus offline ra-hanzod BYO shadow).
			{ID: raLive, Name: "ra", State: "online", LastSeen: base - 8, LinkedAt: base - 800, ExecutionClasses: []string{"metal"}, Accelerator: "Apple M1 Max", MemoryGB: 64},
		},
	})

	app := mountApp(t, &fakeVisor{})

	// 1. Default GET /v1/gpus: exactly 4 clean physical GPUs (evo, isis, dgx, ra) — zero duplicates, zero offline BYO clutter.
	code, body := doGPUAs(t, app, http.MethodGet, "/v1/gpus", "hanzo", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus = %d: %s", code, body)
	}
	var def orgGPUList
	if err := json.Unmarshal(body, &def); err != nil {
		t.Fatalf("decode default: %v", err)
	}
	if len(def.GPUs) != 4 {
		t.Fatalf("default GET /v1/gpus want 4 deduplicated live GPUs, got %d: %+v", len(def.GPUs), def.GPUs)
	}
	byHost := map[string]GPU{}
	for _, g := range def.GPUs {
		if _, dup := byHost[g.Hostname]; dup {
			t.Fatalf("duplicate host %q in default response: %+v", g.Hostname, def.GPUs)
		}
		byHost[g.Hostname] = g
	}
	if byHost["evo"].DeviceID != evoNewer || byHost["evo"].Status != "idle" {
		t.Fatalf("evo winner = %+v, want %s idle", byHost["evo"], evoNewer)
	}
	if byHost["isis"].DeviceID != isisFresh || byHost["isis"].Status != "idle" {
		t.Fatalf("isis winner = %+v, want %s idle", byHost["isis"], isisFresh)
	}
	if byHost["dgx"].DeviceID != dgxBusy || byHost["dgx"].Status != "busy" || byHost["dgx"].ActiveJobID != "job-dgx-live" {
		t.Fatalf("dgx winner = %+v, want %s busy with job-dgx-live", byHost["dgx"], dgxBusy)
	}
	if byHost["ra"].DeviceID != raLive || byHost["ra"].Status != "idle" {
		t.Fatalf("ra winner = %+v, want %s idle", byHost["ra"], raLive)
	}

	// 2. ?include_offline=true: deduplicated live GPUs (4) + standalone offline BYO GPUs (dbc:0, denis-ku128:0, denis-ku128:1) = 7,
	// with all *-hanzod / *-queue / *-zood shadows and duplicate dev_* rows still collapsed.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus?include_offline=true", "hanzo", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus?include_offline=true = %d: %s", code, body)
	}
	var withOffline orgGPUList
	_ = json.Unmarshal(body, &withOffline)
	if len(withOffline.GPUs) != 7 {
		t.Fatalf("?include_offline=true want 7 deduplicated GPUs, got %d: %+v", len(withOffline.GPUs), withOffline.GPUs)
	}
	for _, g := range withOffline.GPUs {
		if strings.HasSuffix(g.Hostname, "-hanzod") || strings.HasSuffix(g.Hostname, "-queue") || strings.HasSuffix(g.Hostname, "-zood") {
			t.Fatalf("legacy shadow %+v should have collapsed under ?include_offline=true", g)
		}
	}

	// 3. ?all=true: raw un-deduplicated inventory (8 live device + 10 offline BYO = 18).
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus?all=true", "hanzo", "u-alice", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/gpus?all=true = %d: %s", code, body)
	}
	var raw orgGPUList
	_ = json.Unmarshal(body, &raw)
	if len(raw.GPUs) != 18 {
		t.Fatalf("?all=true want 18 raw GPUs, got %d", len(raw.GPUs))
	}

	// 4. Explicit ?device_id= and GET /v1/gpus/:id still resolve a non-winning duplicate registration.
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus?device_id="+evoOlder, "hanzo", "u-alice", nil)
	var byDev orgGPUList
	_ = json.Unmarshal(body, &byDev)
	if code != http.StatusOK || len(byDev.GPUs) != 1 || byDev.GPUs[0].DeviceID != evoOlder {
		t.Fatalf("?device_id=%s want 1 GPU, got %d %+v", evoOlder, code, byDev.GPUs)
	}
	code, body = doGPUAs(t, app, http.MethodGet, "/v1/gpus/"+evoOlder+":0", "hanzo", "u-alice", nil)
	if code != http.StatusOK || !bytes.Contains(body, []byte(evoOlder)) {
		t.Fatalf("GET /v1/gpus/%s:0 = %d: %s", evoOlder, code, body)
	}
}
