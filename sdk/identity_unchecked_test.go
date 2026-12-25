package cloud

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/sdk/principal"
)

// uncheckedApp is the boundary over four routes: one anybody may call, one that
// wants a principal as a typed refusal, one that writes its own 401 and one that
// refuses for another reason. strikes counts the credentials held against an
// address.
func uncheckedApp(t *testing.T, v *Boundary) (func(path, token string) (int, http.Header, string), *int) {
	t.Helper()
	strikes := 0
	prev := hostHooks.Load()
	t.Cleanup(func() { hostHooks.Store(prev) })
	h := hooks()
	h.Nobody = func(_ *zip.Ctx, refusal error, strike bool) error {
		if strike {
			strikes++
		}
		return refusal
	}
	SetHooks(h)

	app := zip.New(zip.Config{ReadBufferSize: 16 << 10, ErrorHandler: ErrorHandler})
	app.Use(SanitizeIdentity(v))
	app.Raw(http.MethodGet, "/public", func(c *zip.Ctx) error { return c.JSON(200, map[string]string{"ok": "1"}) })
	app.Raw(http.MethodGet, "/private", func(c *zip.Ctx) error {
		if !principal.Validated(c) {
			return principal.Unauthenticated()
		}
		return c.JSON(200, map[string]string{"user": c.User()})
	})
	app.Raw(http.MethodGet, "/written", func(c *zip.Ctx) error {
		c.SetHeader("WWW-Authenticate", "Bearer")
		return c.JSON(401, map[string]string{"error": "sign in"})
	})
	app.Raw(http.MethodGet, "/forbidden", func(c *zip.Ctx) error { return zip.ErrForbidden("not yours") })

	return func(path, token string) (int, http.Header, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := app.Test(req, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(body)
	}, &strikes
}

// refusedUnavailable asserts what a request is answered when its credential could
// not be checked: public routes as ever, 503 where the answer was 401, and no
// strike.
func refusedUnavailable(t *testing.T, get func(string, string) (int, http.Header, string), strikes *int, token string) {
	t.Helper()
	for _, path := range []string{"/private", "/written"} {
		status, header, body := get(path, token)
		if status != 503 || header.Get("Retry-After") == "" || header.Get("WWW-Authenticate") != "" || !strings.Contains(body, "temporarily_unavailable") {
			t.Errorf("%s: %d Retry-After %q challenge %q %s, want 503 temporarily_unavailable", path, status, header.Get("Retry-After"), header.Get("WWW-Authenticate"), body)
		}
	}
	if status, _, body := get("/public", token); status != 200 {
		t.Errorf("/public: %d %s", status, body)
	}
	if status, _, body := get("/forbidden", token); status != 403 {
		t.Errorf("/forbidden: %d %s", status, body)
	}
	if status, _, body := get("/private", ""); status != 401 {
		t.Errorf("no credential: %d %s", status, body)
	}
	if *strikes != 0 {
		t.Errorf("strikes = %d for a credential nobody checked", *strikes)
	}
}

// A secret key IAM does not answer for is not an unknown key.
func TestAKeyNobodyCouldCheckIsUnavailable(t *testing.T) {
	var down atomic.Bool
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Query().Get("accessKey") == "sk-live-goodkey0000":
			_, _ = w.Write([]byte(`{"status":"ok","data":{"owner":"acme","name":"z"}}`))
		default:
			_, _ = w.Write([]byte(`{"status":"error","code":"key_unknown"}`))
		}
	}))
	t.Cleanup(iam.Close)

	v := newIdentityValidator(testIssuer, iam.URL, 0)
	v.keys = &iamKeys{base: iam.URL, auth: "Basic test", http: iam.Client(), cache: NewCache[keyID, keyAnswer](time.Minute), refused: NewCache[keyID, keyAnswer](time.Minute)}
	get, strikes := uncheckedApp(t, v)

	down.Store(true)
	refusedUnavailable(t, get, strikes, "sk-live-goodkey0000")

	// Nothing was remembered about it: it works as soon as IAM answers, and a key
	// IAM refuses is still refused and counted.
	down.Store(false)
	if status, _, body := get("/private", "sk-live-goodkey0000"); status != 200 {
		t.Errorf("healed: %d %s", status, body)
	}
	if status, _, body := get("/private", "sk-live-nosuchkey00"); status != 401 || *strikes != 1 {
		t.Errorf("unknown key: %d strikes %d %s", status, *strikes, body)
	}
	if a := v.keys.resolve(context.Background(), "sk-live-nosuchkey00"); a.unchecked {
		t.Error("a refused key reads as unchecked")
	}

	// A deployment with no key resolver asks nobody, and answers as ever.
	v.keys = &iamKeys{}
	if status, _, body := get("/private", "sk-live-goodkey0000"); status != 401 {
		t.Errorf("unconfigured: %d %s", status, body)
	}
}
