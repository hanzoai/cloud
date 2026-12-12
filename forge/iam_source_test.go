package forge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type nativeKMS struct {
	issuer      string
	legacyReads int
}

func (k *nativeKMS) GetSecret(_ context.Context, ref string) ([]byte, error) {
	switch ref {
	case TokenRef:
		k.legacyReads++
		return []byte("legacy-token"), nil
	case HostKeyRef:
		return []byte("forge.test ssh-ed25519 AAAAPINNED"), nil
	default:
		return nil, errors.New("not found")
	}
}

func TestSourceNativeIAMUsesExpiringBearerAndCachesOnlyInsideLifetime(t *testing.T) {
	var issuer string
	var minted atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/identity-authority":
			_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": issuer, "machineAPI": true, "credentialRole": "machine"})
		case "/v1/iam/oauth/token":

			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || r.Form.Get("assertion") != "projected.assertion" {
				http.Error(w, "bad client", 401)
				return
			}
			minted.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "eyTest.e30.signature", "token_type": "Bearer", "expires_in": 120})
		case "/v1/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"is_admin": true})
		case "/v1/repos/hanzoai/test":
			if r.Header.Get("Authorization") != "Bearer eyTest.e30.signature" {
				http.Error(w, "not a native bearer", 401)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "test", "full_name": "hanzoai/test"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	issuer = server.URL
	nativeWorkload(t, issuer)
	kms := &nativeKMS{issuer: issuer}
	source := &Source{Host: server.URL}
	for range 2 {
		c, err := source.Client(t.Context(), kms, "api.hanzo.ai")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.Machine().Repo(t.Context(), "hanzoai", "test"); err != nil {
			t.Fatal(err)
		}
	}
	if minted.Load() != 1 || kms.legacyReads != 0 || source.window > 90*time.Second {
		t.Fatalf("minted=%d legacy=%d ttl=%s", minted.Load(), kms.legacyReads, source.window)
	}
}

// Every replica of a deployment presents the credential the forge takes. A pod
// carries a workload identity, so it mints the IAM bearer whatever its
// environment says — the retired CLOUD_FORGE_AUTH_MODE included, whose unset
// default was the static token an IAM-only forge refuses — and never reads the
// static token or remembers having seen it.
func TestEveryReplicaPresentsTheCredentialTheForgeTakes(t *testing.T) {
	var issuer string
	var minted, authenticated atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/identity-authority":
			_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": issuer, "machineAPI": true, "credentialRole": "machine"})
		case "/v1/iam/oauth/token":
			minted.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "eyTest.e30.signature", "token_type": "Bearer", "expires_in": 3600})
		case "/v1/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"is_admin": true})
		case "/v1/repos/hanzoai/test":
			if r.Header.Get("Authorization") != "Bearer eyTest.e30.signature" {
				http.Error(w, "the forge accepts only an IAM bearer", 401)
				return
			}
			authenticated.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "test", "full_name": "hanzoai/test"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	issuer = server.URL
	nativeWorkload(t, issuer)
	modes := []string{"", "legacy", "auto", "iam"}
	for _, mode := range modes {
		t.Setenv("CLOUD_FORGE_AUTH_MODE", mode)
		kms := &nativeKMS{issuer: issuer}
		c, err := (&Source{Host: server.URL}).Client(t.Context(), kms, "api.hanzo.ai")
		if err != nil {
			t.Fatalf("env %q: %v", mode, err)
		}
		if _, err := c.Machine().Repo(t.Context(), "hanzoai", "test"); err != nil {
			t.Fatalf("env %q: the forge refused the replica: %v", mode, err)
		}
		if kms.legacyReads != 0 {
			t.Fatalf("env %q read the static token", mode)
		}
	}
	if int(minted.Load()) != len(modes) || int(authenticated.Load()) != len(modes) {
		t.Fatalf("minted=%d authenticated=%d, want %d each", minted.Load(), authenticated.Load(), len(modes))
	}
}

// A pod whose forge is not ready for IAM is an error on every replica. The staged
// mode answered the forge's 404 with the static token, per process, so replicas
// diverged for as long as the forge was in between.
func TestAPodNeverFallsBackToTheStaticToken(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	nativeWorkload(t, server.URL)
	kms := &nativeKMS{issuer: server.URL}
	if _, err := (&Source{Host: server.URL}).Client(t.Context(), kms, "api.hanzo.ai"); err == nil {
		t.Fatal("a forge with no native authority yielded a client")
	}
	if kms.legacyReads != 0 {
		t.Fatalf("a pod fell back to reading the static token (%d reads)", kms.legacyReads)
	}
}

// A process with no workload identity — a developer's machine — reads the static
// token, because it has nothing IAM can exchange.
func TestAProcessWithNoWorkloadIdentityReadsTheStaticToken(t *testing.T) {
	t.Setenv("HANZO_SA_TOKEN", t.TempDir()+"/absent")
	kms := &nativeKMS{}
	if _, err := (&Source{Host: "forge.test"}).Client(t.Context(), kms, "api.hanzo.ai"); err != nil || kms.legacyReads != 1 {
		t.Fatalf("err=%v legacyReads=%d, want the static token read once", err, kms.legacyReads)
	}
}

func TestSourceIAMRefusesMismatchedAuthorityAndNeverLogsSecretResponses(t *testing.T) {
	var issuer string
	var wrong atomic.Bool
	wrong.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/identity-authority" {
			iss := issuer
			if wrong.Load() {
				iss = "https://elsewhere.example"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"authority": "hanzo-iam", "issuer": iss, "machineAPI": true, "credentialRole": "machine"})
			return
		}
		http.Error(w, "secret-value-never-logged", 401)
	}))
	defer server.Close()
	issuer = server.URL
	nativeWorkload(t, issuer)
	kms := &nativeKMS{issuer: issuer}
	for _, mismatch := range []bool{true, false} {
		wrong.Store(mismatch)
		_, err := (&Source{Host: server.URL}).Client(t.Context(), kms, "api.hanzo.ai")
		if err == nil || strings.Contains(err.Error(), "secret-value-never-logged") {
			t.Fatalf("unavailable authority was accepted or leaked credentials: %v", err)
		}
	}
	if kms.legacyReads != 0 {
		t.Fatal("refusal fell back to legacy")
	}
}

func nativeWorkload(t *testing.T, issuer string) {
	t.Helper()
	path := t.TempDir() + "/token"
	if err := os.WriteFile(path, []byte("projected.assertion"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HANZO_SA_TOKEN", path)
	t.Setenv("HANZO_IAM_URL", issuer)
	t.Setenv("HANZO_IAM_ISSUER", issuer)
}
