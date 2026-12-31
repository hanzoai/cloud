// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package host

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/secret"
	luxlog "lux.network/log"
)

// memHydrateStore is an in-memory secret.Store + secret.Lister used to test
// Tier-1 KMS self-hydration without touching SQLite or the network.
type memHydrateStore struct {
	mu       sync.Mutex
	secrets  map[string]map[string]map[string][]byte // path -> env -> name -> value
	listErr  error
	getErr   error
	getCalls []string
	listOrgs []string
}

var (
	_ secret.Store  = (*memHydrateStore)(nil)
	_ secret.Lister = (*memHydrateStore)(nil)
)

func newMemHydrateStore() *memHydrateStore {
	return &memHydrateStore{
		secrets: make(map[string]map[string]map[string][]byte),
	}
}

func (m *memHydrateStore) seed(path, env, name, value string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.secrets[path] == nil {
		m.secrets[path] = make(map[string]map[string][]byte)
	}
	if m.secrets[path][env] == nil {
		m.secrets[path][env] = make(map[string][]byte)
	}
	m.secrets[path][env][name] = []byte(value)
}

func (m *memHydrateStore) ListSecrets(ctx context.Context, path, env string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listOrgs = append(m.listOrgs, cloud.Who(ctx).Org)
	if m.listErr != nil {
		return nil, m.listErr
	}
	byName := m.secrets[path][env]
	names := make([]string, 0, len(byName))
	for k := range byName {
		names = append(names, k)
	}
	slices.Sort(names)
	return names, nil
}

func (m *memHydrateStore) GetSecret(_ context.Context, ref string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getCalls = append(m.getCalls, ref)
	if m.getErr != nil {
		return nil, m.getErr
	}
	path, name, env := splitTestRef(ref)
	val, ok := m.secrets[path][env][name]
	if !ok {
		return nil, secret.ErrNone
	}
	out := make([]byte, len(val))
	copy(out, val)
	return out, nil
}

func (m *memHydrateStore) PutSecret(context.Context, string, []byte) error { return nil }
func (m *memHydrateStore) DeleteSecret(context.Context, string) error      { return nil }
func (m *memHydrateStore) Sign(context.Context, string, []byte) ([]byte, error) {
	return nil, errors.New("not implemented")
}

func splitTestRef(ref string) (path, name, env string) {
	env = "default"
	if at := strings.LastIndex(ref, "@"); at >= 0 {
		env = ref[at+1:]
		ref = ref[:at]
	}
	if slash := strings.LastIndex(ref, "/"); slash >= 0 {
		name = ref[slash+1:]
		path = "/" + strings.Trim(ref[:slash], "/")
	} else {
		name = ref
		path = "/"
	}
	return path, name, env
}

// clearEnvForTest ensures each key is unset before the test and restored on cleanup.
func clearEnvForTest(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		prev, had := os.LookupEnv(k)
		if err := os.Unsetenv(k); err != nil {
			t.Fatalf("Unsetenv(%s): %v", k, err)
		}
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(k, prev)
			} else {
				_ = os.Unsetenv(k)
			}
		})
	}
}

func TestHydrateFromKMS_NoOpWhenUnset(t *testing.T) {
	clearEnvForTest(t, EnvKMSHydratePaths, EnvKMSHydrateOrg, EnvKMSHydrateEnv, EnvKMSHydrateRequired)

	// Even with nil deps.KMS, unset CLOUD_KMS_HYDRATE_PATHS is a clean no-op.
	ran, err := hydrateFromKMS(context.Background(), nil, luxlog.New("test"))
	if err != nil {
		t.Fatalf("expected no-op error nil, got %v", err)
	}
	if ran {
		t.Fatal("expected hydrated=false when CLOUD_KMS_HYDRATE_PATHS is unset")
	}

	// Whitespace-only is also a no-op.
	t.Setenv(EnvKMSHydratePaths, "   ")
	ran, err = hydrateFromKMS(context.Background(), nil, luxlog.New("test"))
	if err != nil {
		t.Fatalf("expected whitespace-only no-op error nil, got %v", err)
	}
	if ran {
		t.Fatal("expected hydrated=false for whitespace-only CLOUD_KMS_HYDRATE_PATHS")
	}
}

func TestHydrateFromKMS_MultiPathPopulatesUnsetAndNeverLogsValues(t *testing.T) {
	const (
		kCloud    = "TEST_HYDRATE_CLOUD_KEY"
		kAPI      = "TEST_HYDRATE_API_KEY"
		kCommerce = "TEST_HYDRATE_COMMERCE_KEY"
		kIAM      = "TEST_HYDRATE_IAM_KEY"
		kOverlap  = "TEST_HYDRATE_OVERLAP_KEY"
	)
	clearEnvForTest(t,
		EnvKMSHydratePaths, EnvKMSHydrateOrg, EnvKMSHydrateEnv, EnvKMSHydrateRequired,
		kCloud, kAPI, kCommerce, kIAM, kOverlap,
	)

	store := newMemHydrateStore()
	store.seed("/orgs/hanzo/cloud", "prod", kCloud, "val-cloud-secret-1")
	store.seed("/orgs/hanzo/cloud", "prod", kOverlap, "first-path-wins")
	store.seed("/orgs/hanzo/cloud-api-secrets", "prod", kAPI, "val-api-secret-2")
	store.seed("/orgs/hanzo/commerce-secrets", "prod", kCommerce, "val-commerce-secret-3")
	store.seed("/orgs/hanzo/commerce-secrets", "prod", kOverlap, "later-path-ignored")
	store.seed("/orgs/hanzo/iam", "prod", kIAM, "val-iam-secret-4")

	t.Setenv(EnvKMSHydratePaths, "/cloud, /cloud-api-secrets, commerce-secrets, /iam")
	t.Setenv(EnvKMSHydrateRequired, kCloud+","+kIAM)

	var logBuf bytes.Buffer
	logger := luxlog.NewWriter(&logBuf).Level(luxlog.InfoLevel)

	ran, err := hydrateFromKMS(context.Background(), store, logger)
	if err != nil {
		t.Fatalf("hydrateFromKMS failed: %v", err)
	}
	if !ran {
		t.Fatal("expected hydrated=true")
	}

	want := map[string]string{
		kCloud:    "val-cloud-secret-1",
		kAPI:      "val-api-secret-2",
		kCommerce: "val-commerce-secret-3",
		kIAM:      "val-iam-secret-4",
		kOverlap:  "first-path-wins",
	}
	for k, w := range want {
		if got := os.Getenv(k); got != w {
			t.Errorf("env %s = %q, want %q", k, got, w)
		}
	}

	// Verify ctx carried org="hanzo" (default) on every list call.
	for i, org := range store.listOrgs {
		if org != "hanzo" {
			t.Errorf("list call %d org = %q, want %q", i, org, "hanzo")
		}
	}

	// Security invariant: secret values MUST NEVER appear in logs.
	logged := logBuf.String()
	for _, secretVal := range []string{
		"val-cloud-secret-1",
		"val-api-secret-2",
		"val-commerce-secret-3",
		"val-iam-secret-4",
		"first-path-wins",
		"later-path-ignored",
	} {
		if strings.Contains(logged, secretVal) {
			t.Errorf("log leaked secret value %q", secretVal)
		}
	}
}

func TestHydrateFromKMS_CustomOrgAndEnv(t *testing.T) {
	const kCustom = "TEST_HYDRATE_CUSTOM_ORG_KEY"
	clearEnvForTest(t, EnvKMSHydratePaths, EnvKMSHydrateOrg, EnvKMSHydrateEnv, EnvKMSHydrateRequired, kCustom)

	store := newMemHydrateStore()
	store.seed("/orgs/lux/cloud", "staging", kCustom, "lux-staging-val")

	t.Setenv(EnvKMSHydratePaths, "/cloud")
	t.Setenv(EnvKMSHydrateOrg, "lux")
	t.Setenv(EnvKMSHydrateEnv, "staging")

	ran, err := hydrateFromKMS(context.Background(), store, luxlog.New("test"))
	if err != nil {
		t.Fatalf("hydrateFromKMS custom org/env failed: %v", err)
	}
	if !ran {
		t.Fatal("expected hydrated=true")
	}
	if got := os.Getenv(kCustom); got != "lux-staging-val" {
		t.Fatalf("%s = %q, want %q", kCustom, got, "lux-staging-val")
	}
}

func TestHydrateFromKMS_ExplicitEnvNeverOverwritten(t *testing.T) {
	const (
		kExplicit  = "TEST_HYDRATE_EXPLICIT_DSN"
		kEmptyKeep = "TEST_HYDRATE_EXPLICIT_EMPTY"
		kHydrated  = "TEST_HYDRATE_UNSET_SECRET"
	)
	clearEnvForTest(t, EnvKMSHydratePaths, EnvKMSHydrateOrg, EnvKMSHydrateEnv, EnvKMSHydrateRequired, kExplicit, kEmptyKeep, kHydrated)

	t.Setenv(kExplicit, "postgres://explicit-bootstrap-wins")
	t.Setenv(kEmptyKeep, "")

	store := newMemHydrateStore()
	store.seed("/orgs/hanzo/cloud", "prod", kExplicit, "postgres://kms-must-not-overwrite")
	store.seed("/orgs/hanzo/cloud", "prod", kEmptyKeep, "kms-must-not-overwrite-explicit-empty")
	store.seed("/orgs/hanzo/cloud", "prod", kHydrated, "hydrated-from-kms")

	t.Setenv(EnvKMSHydratePaths, "/cloud")

	ran, err := hydrateFromKMS(context.Background(), store, luxlog.New("test"))
	if err != nil {
		t.Fatalf("hydrateFromKMS failed: %v", err)
	}
	if !ran {
		t.Fatal("expected hydrated=true")
	}

	if got := os.Getenv(kExplicit); got != "postgres://explicit-bootstrap-wins" {
		t.Errorf("explicit env %s overwritten: got %q", kExplicit, got)
	}
	if got, ok := os.LookupEnv(kEmptyKeep); !ok || got != "" {
		t.Errorf("explicit empty env %s overwritten: ok=%v got=%q", kEmptyKeep, ok, got)
	}
	if got := os.Getenv(kHydrated); got != "hydrated-from-kms" {
		t.Errorf("unset env %s = %q, want %q", kHydrated, got, "hydrated-from-kms")
	}

	// Verify we did not even call GetSecret for already-set env vars.
	if len(store.getCalls) != 1 || !strings.Contains(store.getCalls[0], kHydrated) {
		t.Errorf("expected GetSecret only for unset key %s, got calls %v", kHydrated, store.getCalls)
	}
}

func TestHydrateFromKMS_FailClosedWhenKMSNilOrDisabled(t *testing.T) {
	clearEnvForTest(t, EnvKMSHydratePaths, EnvKMSHydrateOrg, EnvKMSHydrateEnv, EnvKMSHydrateRequired)
	t.Setenv(EnvKMSHydratePaths, "/cloud")

	if ran, err := hydrateFromKMS(context.Background(), nil, luxlog.New("test")); err == nil || ran {
		t.Fatalf("nil deps.KMS must fail closed: ran=%v err=%v", ran, err)
	}

	if ran, err := hydrateFromKMS(context.Background(), secret.Disabled(), luxlog.New("test")); err == nil || ran {
		t.Fatalf("disabled deps.KMS must fail closed: ran=%v err=%v", ran, err)
	}
}

func TestHydrateFromKMS_FailClosedWhenRequiredKeyMissing(t *testing.T) {
	const (
		kPresent = "TEST_HYDRATE_REQ_PRESENT"
		kMissing = "TEST_HYDRATE_REQ_MISSING"
	)
	clearEnvForTest(t, EnvKMSHydratePaths, EnvKMSHydrateOrg, EnvKMSHydrateEnv, EnvKMSHydrateRequired, kPresent, kMissing)

	store := newMemHydrateStore()
	store.seed("/orgs/hanzo/cloud", "prod", kPresent, "present-val")

	t.Setenv(EnvKMSHydratePaths, "/cloud")
	t.Setenv(EnvKMSHydrateRequired, kPresent+","+kMissing)

	ran, err := hydrateFromKMS(context.Background(), store, luxlog.New("test"))
	if err == nil {
		t.Fatal("expected fail-closed error when required key is missing")
	}
	if ran {
		t.Fatal("expected hydrated=false on required-key failure")
	}
	if !strings.Contains(err.Error(), kMissing) {
		t.Errorf("error %q must name missing key %q", err.Error(), kMissing)
	}
}

func TestHydrateFromKMS_FailClosedOnStoreErrorsAndBadPaths(t *testing.T) {
	const kErr = "TEST_HYDRATE_ERR_KEY"
	clearEnvForTest(t, EnvKMSHydratePaths, EnvKMSHydrateOrg, EnvKMSHydrateEnv, EnvKMSHydrateRequired, kErr)

	t.Run("list error", func(t *testing.T) {
		store := newMemHydrateStore()
		store.listErr = errors.New("kms store unavailable")
		t.Setenv(EnvKMSHydratePaths, "/cloud")
		if _, err := hydrateFromKMS(context.Background(), store, luxlog.New("test")); err == nil {
			t.Fatal("expected fail-closed error on ListSecrets failure")
		}
	})

	t.Run("get error", func(t *testing.T) {
		store := newMemHydrateStore()
		store.seed("/orgs/hanzo/cloud", "prod", kErr, "val")
		store.getErr = errors.New("decrypt failed")
		t.Setenv(EnvKMSHydratePaths, "/cloud")
		if _, err := hydrateFromKMS(context.Background(), store, luxlog.New("test")); err == nil {
			t.Fatal("expected fail-closed error on GetSecret failure")
		}
	})

	t.Run("path traversal rejected", func(t *testing.T) {
		store := newMemHydrateStore()
		t.Setenv(EnvKMSHydratePaths, "/cloud,../escape")
		if _, err := hydrateFromKMS(context.Background(), store, luxlog.New("test")); err == nil {
			t.Fatal("expected fail-closed error on invalid subpath")
		}
	})

	t.Run("commas only rejected", func(t *testing.T) {
		store := newMemHydrateStore()
		t.Setenv(EnvKMSHydratePaths, " , , ")
		if _, err := hydrateFromKMS(context.Background(), store, luxlog.New("test")); err == nil {
			t.Fatal("expected fail-closed error when CLOUD_KMS_HYDRATE_PATHS has only commas")
		}
	})
}

func TestRefreshConfigFromEnv_BackfillsOnlyEmptyFields(t *testing.T) {
	clearEnvForTest(t, "IAM_CLIENT_ID", "IAM_CLIENT_SECRET", "CLOUD_AI_API_KEY", "CLOUD_COMMERCE_HTTP_URL")
	t.Setenv("IAM_CLIENT_ID", "hydrated-client-id")
	t.Setenv("IAM_CLIENT_SECRET", "hydrated-client-secret")
	t.Setenv("CLOUD_AI_API_KEY", "sk-hydrated")
	t.Setenv("CLOUD_COMMERCE_HTTP_URL", "http://commerce.internal")

	cfg := &cloud.Config{
		AIAuthClientID: "explicit-client-id",
	}
	refreshConfigFromEnv(cfg)

	if cfg.AIAuthClientID != "explicit-client-id" {
		t.Errorf("explicit AIAuthClientID overwritten: got %q", cfg.AIAuthClientID)
	}
	if cfg.AIAuthClientSecret != "hydrated-client-secret" {
		t.Errorf("AIAuthClientSecret = %q, want hydrated-client-secret", cfg.AIAuthClientSecret)
	}
	if cfg.AIAPIKey != "sk-hydrated" {
		t.Errorf("AIAPIKey = %q, want sk-hydrated", cfg.AIAPIKey)
	}
	if cfg.CommerceHTTPURL != "http://commerce.internal" {
		t.Errorf("CommerceHTTPURL = %q, want http://commerce.internal", cfg.CommerceHTTPURL)
	}
}
