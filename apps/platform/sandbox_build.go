package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/iam"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/cloud/secret"
)

// hanzod /v1/sandbox L1 KVM microVM customer build dispatcher.
//
// Customer builds (lane == customer) run inside isolated, ephemeral hanzo-vm
// L1 KVM microVMs via host hanzod (/v1/sandbox) instead of batch/v1 BuildKit
// Jobs in hanzo-build. This eliminates moby/buildkit:*-rootless pods and
// unconfined AppArmor for untrusted customer code, unblocking tenant-build-hold.
//
// Protocol contract matches hanzoai/node daemon/src/sandbox_vm.rs + policy.rs
// multiplexed over Pure-PQ binary ZAP :9182 (MsgTypeOpRequest 0x82 -> MsgTypeOpResponse 0x83,
// ML-KEM-1024 + FIPS 204 ML-DSA-65, NextProtos: nil, zero internal HTTP):
//   - POST   /v1/sandbox/create      (CreateSandboxReq, deny_unknown_fields)
//   - POST   /v1/sandbox/{id}/exec   (ExecSandboxReq, deny_unknown_fields)
//   - GET    /v1/sandbox/{id}
//   - DELETE /v1/sandbox/{id}
//
// All requests carry Authorization: Bearer <machine-or-service-token>.
const (
	sandboxBuildPrefix = "sb-"

	// Default zero-config Pure-PQ ZAP endpoints for hanzod :9182
	// (ZT dark-network in cluster, loopback locally; zero internal HTTP).
	defaultClusterHanzodURL     = "zap+pq://hanzod.zt:9182"
	defaultLocalHanzodURL       = "zap+pq://127.0.0.1:9182"
	defaultHanzodZAPPort        = "9182"
	defaultSandboxTokenFile     = "/etc/hanzo/sandbox/token"
	defaultSandboxTokenAudience = "hanzo-cloud"
	defaultSandboxTokenTimeout  = 10 * time.Second
	sandboxTokenSkew            = 30 * time.Second

	// Hard ceilings mirroring hanzoai/node daemon/src/sandbox_vm.rs.
	sandboxHardMaxCPUs        uint32 = 16
	sandboxHardMaxMemoryMB    uint64 = 16384
	sandboxHardMaxDiskMB      uint64 = 65536
	sandboxMinMemoryMB        uint64 = 256
	sandboxMinDiskMB          uint64 = 512
	sandboxMaxExecTimeoutSecs uint64 = 600
	sandboxMaxZTServices             = 16
	sandboxMaxAllowHosts             = 32

	sandboxCreateTimeout       = 45 * time.Second
	sandboxDeleteTimeout       = 15 * time.Second
	sandboxMaxLogBytes         = 256 * 1024
	sandboxMaxCompletedRecords = 64
	sandboxCompletedTTL        = 30 * time.Minute
)

// errSandboxUnavailable marks a transport/dial or 503 failure reaching host
// hanzod /v1/sandbox so deployErrStatus returns 503 Service Unavailable instead
// of an opaque 502 Bad Gateway.
var errSandboxUnavailable = errors.New("hanzod build sandbox unavailable")

type sandboxRPCError struct {
	Method string
	Path   string
	Status int
	Msg    string
}

func (e *sandboxRPCError) Error() string {
	return fmt.Sprintf("hanzod zap %s %s: status %d: %s", e.Method, e.Path, e.Status, e.Msg)
}

func (e *sandboxRPCError) Unwrap() error {
	if e.Status == http.StatusServiceUnavailable || e.Status == http.StatusBadGateway || e.Status == http.StatusGatewayTimeout {
		return errSandboxUnavailable
	}
	return nil
}

// sandboxCreateRequest matches hanzod CreateSandboxReq (serde deny_unknown_fields).
type sandboxCreateRequest struct {
	ID         string   `json:"id,omitempty"`
	TenantID   string   `json:"tenant_id,omitempty"`
	CPUs       uint32   `json:"cpus,omitempty"`
	MemoryMB   uint64   `json:"memory_mb,omitempty"`
	DiskMB     uint64   `json:"disk_mb,omitempty"`
	Persistent bool     `json:"persistent"`
	AllowNet   bool     `json:"allow_net"`
	ZTServices []string `json:"zt_services,omitempty"`
	AllowHosts []string `json:"allow_hosts,omitempty"`
}

// sandboxExecRequest matches hanzod ExecSandboxReq (serde deny_unknown_fields).
type sandboxExecRequest struct {
	Argv        []string `json:"argv"`
	TimeoutSecs uint64   `json:"timeout_secs,omitempty"`
}

// sandboxExecResponse matches hanzod POST /v1/sandbox/{id}/exec reply.
type sandboxExecResponse struct {
	OK        bool            `json:"ok"`
	ID        string          `json:"id"`
	Transport string          `json:"transport"`
	ExecMS    float64         `json:"exec_ms"`
	Result    json.RawMessage `json:"result"`
	Error     string          `json:"error,omitempty"`
}

type sandboxExecResult struct {
	ExitCode *int   `json:"exit_code"`
	Code     *int   `json:"code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

type sandboxGetResponse struct {
	OK      bool `json:"ok"`
	Sandbox struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"sandbox"`
}

type sandboxErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// sandboxBuildRequest is the validated customer build specification dispatched
// to an ephemeral hanzod /v1/sandbox L1 KVM microVM.
type sandboxBuildRequest struct {
	BuildID    string
	Org        string
	Tier       buildTier
	Image      string
	Argv       []string
	ZTServices []string
	AllowNet   bool
	AllowHosts []string
	CPUs       uint32
	MemoryMB   uint64
	DiskMB     uint64
	TimeoutSec uint64
}

type sandboxBuildRecord struct {
	sandboxID   string
	buildID     string
	org         string
	endpoint    string
	startedAt   time.Time
	completedAt time.Time
	done        bool
	succeeded   bool
	reason      string
	logs        string
	digest      string
	finished    chan struct{}
}

// sandboxBuilder dispatches customer builds to hanzod /v1/sandbox L1 KVM microVMs
// and tracks their execution state, logs, digest, and guaranteed VM cleanup.
type sandboxBuilder struct {
	endpoint string
	client   *http.Client
	tokenFn  func(context.Context) (string, error)

	mu      sync.RWMutex
	wake    func(*sandboxBuildRecord)
	byJob   map[string]*sandboxBuildRecord
	byBuild map[string]*sandboxBuildRecord
}

// newSandboxBuilder constructs the default zero-config hanzod /v1/sandbox builder.
// Endpoint auto-discovers hanzod over Pure-PQ ZAP (:9182, ML-KEM-1024 + ML-DSA-65);
// auth reads the mounted service bearer token without requiring extra env vars.
func sandboxZAPClient() *http.Client {
	return &http.Client{
		Timeout:   time.Duration(sandboxMaxExecTimeoutSecs+30) * time.Second,
		Transport: cloudzt.PurePQZAPRoundTripper(),
	}
}

func newSandboxBuilder() *sandboxBuilder {
	return &sandboxBuilder{
		endpoint: discoverHanzodEndpoint(),
		client:   sandboxZAPClient(),
		tokenFn:  defaultSandboxToken,
		byJob:    make(map[string]*sandboxBuildRecord),
		byBuild:  make(map[string]*sandboxBuildRecord),
	}
}

// newSandboxBuilderWith constructs a sandboxBuilder with an explicit Pure-PQ ZAP
// endpoint (or comma-separated list), client, and bearer token provider.
func newSandboxBuilderWith(endpoint string, client *http.Client, tokenFn func(context.Context) (string, error)) *sandboxBuilder {
	if client == nil {
		client = sandboxZAPClient()
	}
	if tokenFn == nil {
		tokenFn = defaultSandboxToken
	}
	return &sandboxBuilder{
		endpoint: trimSandboxEndpointList(endpoint),
		client:   client,
		tokenFn:  tokenFn,
		byJob:    make(map[string]*sandboxBuildRecord),
		byBuild:  make(map[string]*sandboxBuildRecord),
	}
}

func trimSandboxEndpointList(raw string) string {
	parts := strings.Split(strings.TrimSpace(raw), ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimRight(strings.TrimSpace(p), "/"); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, ",")
}

func discoverHanzodEndpoint() string {
	if u := trimSandboxEndpointList(os.Getenv("HANZOD_ZAP_ENDPOINTS")); u != "" {
		return u
	}
	if u := trimSandboxEndpointList(os.Getenv("HANZOD_URL")); u != "" {
		return u
	}
	if strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")) != "" {
		return defaultClusterHanzodURL
	}
	return defaultLocalHanzodURL
}

func normalizeSandboxEndpoint(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("hanzod endpoint is required")
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "zap+pq://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid hanzod endpoint %q: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "zap+pq", "zap+purepq", "zap+native+pq", "zap+pq+zt", "zap+purepq+zt", "zap+native+pq+zt":
	case "http", "https", "zt", "zap", "zap-http", "zap+http", "zaphttp":
		return "", fmt.Errorf("hanzod endpoint %q rejected (internal HTTP and plaintext ZAP are forbidden; use zap+pq://<host>:9182): %w", raw, cloudzt.ErrPQRequired)
	default:
		return "", fmt.Errorf("hanzod endpoint %q: unsupported scheme %q (use zap+pq://): %w", raw, u.Scheme, cloudzt.ErrPQRequired)
	}
	if u.User != nil {
		return "", fmt.Errorf("hanzod endpoint %q: userinfo is not allowed", raw)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("hanzod endpoint %q: host is required", raw)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("hanzod endpoint %q: path, query, and fragment are not allowed", raw)
	}
	port := strings.TrimSpace(u.Port())
	if port == "" {
		port = defaultHanzodZAPPort
	}
	return scheme + "://" + net.JoinHostPort(host, port), nil
}

func parseSandboxEndpoints(raw string) ([]string, error) {
	parts := strings.Split(strings.TrimSpace(raw), ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			continue
		}
		norm, err := normalizeSandboxEndpoint(p)
		if err != nil {
			return nil, err
		}
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil, errors.New("hanzod endpoint is required")
	}
	return out, nil
}

func validateSandboxEndpoint(raw string) error {
	_, err := parseSandboxEndpoints(raw)
	return err
}

var sandboxTokenCache struct {
	mu          sync.Mutex
	workloadKey string
	workloadTok *oauth2.Token
	machineKey  string
	machineSrc  oauth2.TokenSource
}

func sandboxTokenAudience() string {
	return strings.TrimSpace(env.Or("HANZO_SANDBOX_IAM_AUDIENCE", defaultSandboxTokenAudience))
}

func cachedSandboxWorkloadToken(ctx context.Context, audience string) (string, error) {
	key := strings.Join([]string{
		env.Or("HANZO_SA_TOKEN", ""),
		env.Or("HANZO_IAM_URL", ""),
		env.Or("IAM_URL", ""),
		audience,
	}, "\x00")

	sandboxTokenCache.mu.Lock()
	held := sandboxTokenCache.workloadTok
	if sandboxTokenCache.workloadKey == key && held != nil && strings.TrimSpace(held.AccessToken) != "" &&
		(held.Expiry.IsZero() || time.Until(held.Expiry) > sandboxTokenSkew) {
		tok := strings.TrimSpace(held.AccessToken)
		sandboxTokenCache.mu.Unlock()
		return tok, nil
	}
	sandboxTokenCache.mu.Unlock()

	tokCtx, cancel := context.WithTimeout(ctx, defaultSandboxTokenTimeout)
	defer cancel()
	tok, err := secret.WorkloadToken(tokCtx, iam.MachineScope, audience)
	if err != nil {
		return "", err
	}
	if tok == nil || strings.TrimSpace(tok.AccessToken) == "" {
		return "", errors.New("workload token response is empty")
	}

	sandboxTokenCache.mu.Lock()
	sandboxTokenCache.workloadKey = key
	sandboxTokenCache.workloadTok = tok
	sandboxTokenCache.mu.Unlock()
	return strings.TrimSpace(tok.AccessToken), nil
}

func cachedSandboxMachineSource(audience string) oauth2.TokenSource {
	id, secretVal, endpoint, ok := iam.MachineClient()
	signingKeys := env.Or("IAM_SIGNING_KEYS", "")
	if !ok {
		id = env.Or("IAM_CLIENT_ID", "")
		if id == "" || signingKeys == "" {
			return nil
		}
	}
	key := strings.Join([]string{id, secretVal, endpoint, env.Or("IAM_URL", ""), env.Or("IAM_ISSUER", ""), signingKeys, audience}, "\x00")

	sandboxTokenCache.mu.Lock()
	defer sandboxTokenCache.mu.Unlock()
	if sandboxTokenCache.machineKey == key && sandboxTokenCache.machineSrc != nil {
		return sandboxTokenCache.machineSrc
	}
	src := iam.MachineFor(audience)
	if src == nil {
		return nil
	}
	sandboxTokenCache.machineKey = key
	sandboxTokenCache.machineSrc = src
	return src
}

func defaultSandboxToken(ctx context.Context) (string, error) {
	if path := strings.TrimSpace(os.Getenv("HANZO_SANDBOX_TOKEN_FILE")); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read sandbox token file: %w", err)
		}
		tok := strings.TrimSpace(string(b))
		if tok == "" {
			return "", errors.New("sandbox token file is empty")
		}
		return tok, nil
	}
	if tok := strings.TrimSpace(os.Getenv("HANZO_SANDBOX_TOKEN")); tok != "" {
		return tok, nil
	}
	if b, err := os.ReadFile(defaultSandboxTokenFile); err == nil {
		if tok := strings.TrimSpace(string(b)); tok != "" {
			return tok, nil
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	audience := sandboxTokenAudience()

	var workloadErr error
	if secret.Projected() == nil {
		tok, err := cachedSandboxWorkloadToken(ctx, audience)
		if err == nil {
			return tok, nil
		}
		workloadErr = err
	}

	if src := cachedSandboxMachineSource(audience); src != nil {
		tokCtx, cancel := context.WithTimeout(ctx, defaultSandboxTokenTimeout)
		defer cancel()
		tok, err := iam.TokenWithin(tokCtx, src)
		if err == nil && tok != nil && strings.TrimSpace(tok.AccessToken) != "" {
			return strings.TrimSpace(tok.AccessToken), nil
		}
		if err != nil {
			return "", fmt.Errorf("hanzod sandbox machine token: %w", err)
		}
		return "", errors.New("hanzod sandbox machine token: empty access token")
	}

	if workloadErr != nil {
		return "", fmt.Errorf("hanzod sandbox workload token: %w", workloadErr)
	}
	return "", errors.New("hanzod sandbox credential not configured")
}

// isSandboxBuild reports whether jobName identifies an L1 KVM sandbox build.
func isSandboxBuild(jobName string) bool {
	return strings.HasPrefix(jobName, sandboxBuildPrefix)
}

// sandboxIDForBuild formats buildID into a valid hanzod sandbox identifier:
// 3..=48 characters of [a-z0-9-], starting and ending with alphanumeric.
func sandboxIDForBuild(buildID string) string {
	var b strings.Builder
	b.Grow(48)
	b.WriteString(sandboxBuildPrefix)
	prevDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(buildID)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case !prevDash:
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	out := strings.TrimRight(b.String(), "-")
	if len(out) < 3 {
		out = "sb-build"
	}
	return out
}

// sandboxTierResources returns the clamped (cpus, memoryMB, diskMB, timeoutSecs)
// for tier, guaranteed to respect hanzod hard ceilings.
func sandboxTierResources(tier buildTier, cpus uint32, memoryMB, diskMB, timeoutSecs uint64) (uint32, uint64, uint64, uint64) {
	var defCPU uint32 = 4
	var defMem uint64 = 4096
	var defDisk uint64 = 16384
	var defTimeout uint64 = sandboxMaxExecTimeoutSecs
	switch tier {
	case tierFree:
		defCPU, defMem, defDisk, defTimeout = 2, 2048, 8192, 300
	case tierEstate:
		defCPU, defMem, defDisk, defTimeout = 4, 8192, 32768, sandboxMaxExecTimeoutSecs
	}
	if cpus == 0 {
		cpus = defCPU
	}
	if cpus > sandboxHardMaxCPUs {
		cpus = sandboxHardMaxCPUs
	}
	if memoryMB == 0 {
		memoryMB = defMem
	}
	if memoryMB < sandboxMinMemoryMB {
		memoryMB = sandboxMinMemoryMB
	}
	if memoryMB > sandboxHardMaxMemoryMB {
		memoryMB = sandboxHardMaxMemoryMB
	}
	if diskMB == 0 {
		diskMB = defDisk
	}
	if diskMB < sandboxMinDiskMB {
		diskMB = sandboxMinDiskMB
	}
	if diskMB > sandboxHardMaxDiskMB {
		diskMB = sandboxHardMaxDiskMB
	}
	if timeoutSecs == 0 {
		timeoutSecs = defTimeout
	}
	if timeoutSecs > sandboxMaxExecTimeoutSecs {
		timeoutSecs = sandboxMaxExecTimeoutSecs
	}
	return cpus, memoryMB, diskMB, timeoutSecs
}

// buildSandboxCreatePayload builds and validates the exact CreateSandboxReq payload
// for hanzod /v1/sandbox/create. Sandboxes default to ephemeral dark-network --zt mode.
func buildSandboxCreatePayload(req sandboxBuildRequest) (sandboxCreateRequest, uint64, error) {
	org := strings.TrimSpace(req.Org)
	if org == "" || len(org) > 128 || hasControlChar(org) {
		return sandboxCreateRequest{}, 0, errors.New("sandbox build requires a valid tenant org")
	}
	if strings.TrimSpace(req.BuildID) == "" {
		return sandboxCreateRequest{}, 0, errors.New("sandbox build requires a build ID")
	}
	if len(req.Argv) == 0 {
		return sandboxCreateRequest{}, 0, errors.New("sandbox build requires non-empty exec argv")
	}
	if len(req.ZTServices) > sandboxMaxZTServices {
		return sandboxCreateRequest{}, 0, fmt.Errorf("too many zt_services (%d > %d)", len(req.ZTServices), sandboxMaxZTServices)
	}
	if !req.AllowNet && len(req.AllowHosts) > 0 {
		return sandboxCreateRequest{}, 0, errors.New("allow_hosts requires allow_net=true")
	}
	if len(req.AllowHosts) > sandboxMaxAllowHosts {
		return sandboxCreateRequest{}, 0, fmt.Errorf("too many allow_hosts (%d > %d)", len(req.AllowHosts), sandboxMaxAllowHosts)
	}

	cpus, memMB, diskMB, timeoutSecs := sandboxTierResources(req.Tier, req.CPUs, req.MemoryMB, req.DiskMB, req.TimeoutSec)
	payload := sandboxCreateRequest{
		ID:         sandboxIDForBuild(req.BuildID),
		TenantID:   org,
		CPUs:       cpus,
		MemoryMB:   memMB,
		DiskMB:     diskMB,
		Persistent: false,
		AllowNet:   req.AllowNet,
		ZTServices: req.ZTServices,
	}
	if req.AllowNet {
		payload.AllowHosts = req.AllowHosts
	}
	return payload, timeoutSecs, nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func anySliceToStrings(in []any) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Launch creates an ephemeral L1 KVM sandbox on hanzod synchronously over
// Pure-PQ ZAP (:9182, failing fast on auth/admission/capacity errors), then
// executes the build argv in the background on the same pinned node and
// guarantees DELETE /v1/sandbox/{id} on exit.
func (sb *sandboxBuilder) Launch(ctx context.Context, req sandboxBuildRequest) (string, error) {
	if sb == nil || strings.TrimSpace(sb.endpoint) == "" {
		return "", errors.New("hanzod sandbox endpoint not configured")
	}
	endpoints, err := parseSandboxEndpoints(sb.endpoint)
	if err != nil {
		return "", err
	}
	createReq, timeoutSecs, err := buildSandboxCreatePayload(req)
	if err != nil {
		return "", err
	}
	token, err := sb.tokenFn(ctx)
	if err != nil {
		return "", fmt.Errorf("sandbox auth: %w", err)
	}

	createCtx, cancel := context.WithTimeout(ctx, sandboxCreateTimeout)
	defer cancel()
	var chosenEP string
	var lastErr error
	for i, ep := range endpoints {
		if _, err := sb.doZAP(createCtx, ep, http.MethodPost, "/v1/sandbox/create", token, createReq); err != nil {
			lastErr = err
			if errors.Is(err, errSandboxUnavailable) && i+1 < len(endpoints) {
				continue
			}
			return "", fmt.Errorf("create L1 KVM build sandbox %s: %w", createReq.ID, err)
		}
		chosenEP = ep
		break
	}
	if chosenEP == "" {
		return "", fmt.Errorf("create L1 KVM build sandbox %s: %w", createReq.ID, lastErr)
	}

	rec := &sandboxBuildRecord{
		sandboxID: createReq.ID,
		buildID:   req.BuildID,
		org:       req.Org,
		endpoint:  chosenEP,
		startedAt: time.Now(),
		finished:  make(chan struct{}),
	}
	sb.mu.Lock()
	sb.pruneLocked(rec.startedAt)
	sb.byJob[createReq.ID] = rec
	sb.byBuild[req.BuildID] = rec
	sb.mu.Unlock()

	execReq := sandboxExecRequest{
		Argv:        append([]string(nil), req.Argv...),
		TimeoutSecs: timeoutSecs,
	}
	go sb.runBuild(rec, execReq)
	return createReq.ID, nil
}

func (sb *sandboxBuilder) runBuild(rec *sandboxBuildRecord, execReq sandboxExecRequest) {
	defer close(rec.finished)
	defer sb.cleanupSandbox(rec.endpoint, rec.sandboxID)

	runTimeout := time.Duration(execReq.TimeoutSecs+30) * time.Second
	execCtx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()

	token, err := sb.tokenFn(execCtx)
	if err != nil {
		sb.finish(rec, false, "sandbox auth: "+err.Error(), "")
		return
	}
	raw, err := sb.doZAP(execCtx, rec.endpoint, http.MethodPost, "/v1/sandbox/"+rec.sandboxID+"/exec", token, execReq)
	if err != nil {
		sb.finish(rec, false, err.Error(), "")
		return
	}

	var resp sandboxExecResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		sb.finish(rec, false, "decode sandbox exec response: "+err.Error(), "")
		return
	}
	if !resp.OK {
		msg := strings.TrimSpace(resp.Error)
		if msg == "" {
			msg = "sandbox exec returned ok=false"
		}
		sb.finish(rec, false, msg, "")
		return
	}

	var res sandboxExecResult
	_ = json.Unmarshal(resp.Result, &res)
	logs := combineSandboxLogs(res.Stdout, res.Stderr)

	exitCode := 0
	switch {
	case res.ExitCode != nil:
		exitCode = *res.ExitCode
	case res.Code != nil:
		exitCode = *res.Code
	}
	if exitCode != 0 {
		reason := solveError(logs)
		if reason == "" {
			reason = fmt.Sprintf("sandbox build exited with status %d", exitCode)
		}
		sb.finish(rec, false, reason, logs)
		return
	}
	sb.finish(rec, true, "", logs)
}

func (sb *sandboxBuilder) cleanupSandbox(endpoint, sandboxID string) {
	ctx, cancel := context.WithTimeout(context.Background(), sandboxDeleteTimeout)
	defer cancel()
	token, err := sb.tokenFn(ctx)
	if err != nil {
		return
	}
	_, _ = sb.doZAP(ctx, endpoint, http.MethodDelete, "/v1/sandbox/"+sandboxID, token, nil)
}

func (sb *sandboxBuilder) finish(rec *sandboxBuildRecord, succeeded bool, reason, logs string) {
	digest := ""
	if succeeded && logs != "" {
		digest = parseBuildDigest(logs)
	}
	now := time.Now()
	sb.mu.Lock()
	rec.done = true
	rec.completedAt = now
	rec.succeeded = succeeded
	rec.reason = reason
	rec.logs = logs
	rec.digest = digest
	sb.pruneLocked(now)
	wake := sb.wake
	sb.mu.Unlock()
	if wake != nil {
		wake(rec)
	}
}

// pruneLocked drops expired completed records and caps completed history so
// finished builds (up to 256 KiB of logs each) never accumulate unbounded.
// Caller holds sb.mu. Active (!done) records are never evicted.
func (sb *sandboxBuilder) pruneLocked(now time.Time) {
	completed := 0
	for id, rec := range sb.byJob {
		if !rec.done {
			continue
		}
		if now.Sub(rec.completedAt) >= sandboxCompletedTTL {
			delete(sb.byJob, id)
			delete(sb.byBuild, rec.buildID)
			continue
		}
		completed++
	}
	for completed > sandboxMaxCompletedRecords {
		var oldestID string
		var oldest *sandboxBuildRecord
		for id, rec := range sb.byJob {
			if !rec.done {
				continue
			}
			if oldest == nil || rec.completedAt.Before(oldest.completedAt) {
				oldestID = id
				oldest = rec
			}
		}
		if oldest == nil {
			break
		}
		delete(sb.byJob, oldestID)
		delete(sb.byBuild, oldest.buildID)
		completed--
	}
}

func combineSandboxLogs(stdout, stderr string) string {
	var b strings.Builder
	if stdout != "" {
		b.WriteString(stdout)
		if !strings.HasSuffix(stdout, "\n") && stderr != "" {
			b.WriteByte('\n')
		}
	}
	if stderr != "" {
		b.WriteString(stderr)
	}
	out := b.String()
	if len(out) > sandboxMaxLogBytes {
		out = out[len(out)-sandboxMaxLogBytes:]
	}
	return out
}

func (sb *sandboxBuilder) doZAP(ctx context.Context, endpoint, method, path, token string, body any) ([]byte, error) {
	norm, err := normalizeSandboxEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	// http.Request is used strictly as the typed request carrier for
	// cloudzt.PurePQZAPTransport (zero HTTP bytes emitted; binary ZAP 0x82/0x83
	// over Strict Pure-PQ mTLS 1.3 ML-KEM-1024 + ML-DSA-65).
	req, err := http.NewRequestWithContext(ctx, method, norm+path, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := sb.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSandboxUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*sandboxMaxLogBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var er sandboxErrorResponse
		_ = json.Unmarshal(raw, &er)
		msg := strings.TrimSpace(er.Error)
		if msg == "" {
			msg = strings.TrimSpace(er.Message)
		}
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, &sandboxRPCError{Method: method, Path: path, Status: resp.StatusCode, Msg: msg}
	}
	return raw, nil
}

// Result reports completion status for a sandbox build. If not tracked in local
// memory (e.g. replica failover), it probes GET /v1/sandbox/{id} on hanzod over
// Pure-PQ ZAP (:9182).
func (sb *sandboxBuilder) Result(ctx context.Context, jobName string) (done, succeeded bool, err error) {
	sb.mu.RLock()
	rec := sb.byJob[jobName]
	if rec != nil {
		done, succeeded = rec.done, rec.succeeded
		sb.mu.RUnlock()
		return done, succeeded, nil
	}
	sb.mu.RUnlock()

	endpoints, err := parseSandboxEndpoints(sb.endpoint)
	if err != nil {
		return false, false, err
	}
	token, tErr := sb.tokenFn(ctx)
	if tErr != nil {
		return false, false, tErr
	}
	var raw []byte
	var lastErr error
	for i, ep := range endpoints {
		raw, lastErr = sb.doZAP(ctx, ep, http.MethodGet, "/v1/sandbox/"+jobName, token, nil)
		if lastErr == nil {
			break
		}
		var rpcErr *sandboxRPCError
		notFound := errors.As(lastErr, &rpcErr) && rpcErr.Status == http.StatusNotFound
		if (notFound || errors.Is(lastErr, errSandboxUnavailable)) && i+1 < len(endpoints) {
			continue
		}
		return false, false, lastErr
	}
	if lastErr != nil {
		return false, false, lastErr
	}
	var st sandboxGetResponse
	if err := json.Unmarshal(raw, &st); err != nil {
		return false, false, err
	}
	if st.Sandbox.State == "running" || st.Sandbox.State == "busy" {
		return false, false, nil
	}
	return true, false, nil
}

// Started reports whether buildID is running in an L1 KVM sandbox.
func (sb *sandboxBuilder) Started(buildID string) (waiting bool, started time.Time, ok bool) {
	sb.mu.RLock()
	rec := sb.byBuild[buildID]
	if rec == nil {
		sb.mu.RUnlock()
		return false, time.Time{}, false
	}
	started = rec.startedAt
	sb.mu.RUnlock()
	return false, started, true
}

func (sb *sandboxBuilder) Logs(jobName string) (string, bool) {
	sb.mu.RLock()
	rec := sb.byJob[jobName]
	if rec == nil || rec.logs == "" {
		sb.mu.RUnlock()
		return "", false
	}
	logs := rec.logs
	sb.mu.RUnlock()
	return logs, true
}

func (sb *sandboxBuilder) Reason(jobName string) string {
	sb.mu.RLock()
	rec := sb.byJob[jobName]
	if rec == nil {
		sb.mu.RUnlock()
		return ""
	}
	reason := rec.reason
	sb.mu.RUnlock()
	return reason
}

func (sb *sandboxBuilder) Digest(jobName string) string {
	sb.mu.RLock()
	rec := sb.byJob[jobName]
	if rec == nil {
		sb.mu.RUnlock()
		return ""
	}
	digest := rec.digest
	sb.mu.RUnlock()
	return digest
}
