package host

// A lazy app's operations answer to the same rule an eager app's do.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cloud "hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

var bothMounts = map[string]bool{"eager": false, "lazy": true}

func (r *tollRig) post(t *testing.T, path string, headers map[string]string) (int, string) {
	req, _ := http.NewRequest(http.MethodPost, r.base+path, strings.NewReader(`{"n":1}`))
	req.Header.Set("Content-Type", "application/json")
	identify(req.Header)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Errorf("POST %s: %v", path, err)
		return 0, ""
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// One charge for the call that loads the app and one for each after it, whether
// the edge gate takes it or the rule does.
func TestALazyOpIsChargedOnce(t *testing.T) {
	for name, lazy := range bothMounts {
		for gate, edge := range map[string]bool{"edge": true, "rule": false} {
			t.Run(name+"/"+gate, func(t *testing.T) {
				r := tollRigOf(t, edge, lazy, nil)
				r.fund(t, 100, "lazy")
				for i := range 2 {
					if code, body := r.post(t, "/v1/probe/run", nil); code != http.StatusOK {
						t.Fatalf("call %d = %d %s", i, code, body)
					}
					r.settled(t, int64(100-tollPrice*(i+1)))
				}
				time.Sleep(50 * time.Millisecond)
				if got := r.balance(t); got != 100-2*tollPrice {
					t.Fatalf("balance %dc after two calls", got)
				}
			})
		}
	}
}

func TestADenyingRuleRefusesALazyOp(t *testing.T) {
	deny := func(context.Context, zip.Op, any) (zip.Decision, error) {
		return zip.Decision{}, zip.ErrForbidden("no")
	}
	for name, lazy := range bothMounts {
		t.Run(name, func(t *testing.T) {
			r := tollRigOf(t, false, lazy, deny)
			for range 2 {
				if code, body := r.post(t, "/v1/probe/run", nil); code != http.StatusForbidden {
					t.Fatalf("= %d %s, want 403", code, body)
				}
			}
			if r.ran.Load() != 0 {
				t.Fatal("the handler ran")
			}
		})
	}
}

// The questions the composed Rule asks, of an app mounted each way: a support
// session, and a change nobody asked for.
func TestTheRuleConfinesAndChecksALazyOp(t *testing.T) {
	for name, lazy := range bothMounts {
		t.Run(name, func(t *testing.T) {
			index(t, &cloud.Config{}, cloud.Plugin{Name: "webhook", Price: cloud.Free}, cloud.Plugin{Name: "benchmark", Price: cloud.Free})
			var ran atomic.Int64
			app := zip.New(zip.Config{ReadBufferSize: 16 << 10})
			app.Use(cloud.Bridge())
			cloud.Govern(app, cloud.Rule(mustClient(t, forbiddenCommerce(t)), nil))
			var plugins []cloud.Plugin
			for _, n := range []string{"webhook", "benchmark"} {
				plugins = append(plugins, cloud.Plugin{Name: n, Price: cloud.Free, Lazy: lazy, Use: func(r cloud.Router, _ cloud.Deps) error {
					r.Group("/v1/"+n).Post("/add", func(context.Context, *tollIn) (*tollOut, error) {
						ran.Add(1)
						return &tollOut{OK: true}, nil
					}, zip.WithOperationID(n+"_add"))
					return nil
				}})
			}
			if _, err := cloud.UseAllWithStats(app, plugins, &cloud.Config{Enable: []string{"webhook", "benchmark"}}, cloud.Deps{}); err != nil {
				t.Fatal(err)
			}
			if err := app.Build(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = app.Shutdown() })
			call := func(path string, headers map[string]string) (int, string) {
				r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"n":1}`))
				r.Header.Set("Content-Type", "application/json")
				identify(r.Header)
				for k, v := range headers {
					r.Header.Set(k, v)
				}
				res, err := app.Test(r, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				b, _ := io.ReadAll(res.Body)
				return res.StatusCode, string(b)
			}

			if code, body := call("/v1/webhook/add", map[string]string{zip.HeaderActedBy: "admin/z"}); code != http.StatusForbidden || !strings.Contains(body, "support session") {
				t.Errorf("support session = %d %s, want 403", code, body)
			}
			crossSite := map[string]string{"Cookie": "a=b", "Sec-Fetch-Site": "cross-site"}
			if code, body := call("/v1/benchmark/add", crossSite); code != http.StatusForbidden || !strings.Contains(body, cloud.Unasked) {
				t.Errorf("unasked change = %d %s, want 403", code, body)
			}
			if ran.Load() != 0 {
				t.Fatal("a refused operation ran")
			}
			if code, body := call("/v1/webhook/add", nil); code != http.StatusOK {
				t.Errorf("the person's own call = %d %s", code, body)
			}
		})
	}
}

// One outcome per invoke, loading call included, under concurrency.
func TestALazyOpReportsOnce(t *testing.T) {
	for name, lazy := range bothMounts {
		t.Run(name, func(t *testing.T) {
			allow := func(context.Context, zip.Op, any) (zip.Decision, error) {
				return zip.Decision{Effect: zip.Allow}, nil
			}
			var asked, told atomic.Int64
			r := tollRigOf(t, false, lazy, func(ctx context.Context, op zip.Op, in any) (zip.Decision, error) {
				asked.Add(1)
				return allow(ctx, op, in)
			})
			// Told before the first call, as a composer does.
			cloud.OnOutcome(r.app, func(context.Context, zip.Op, error) { told.Add(1) })
			var wg sync.WaitGroup
			for range 20 {
				wg.Go(func() {
					if code, body := r.post(t, "/v1/probe/run", nil); code != http.StatusOK {
						t.Errorf("= %d %s", code, body)
					}
				})
			}
			wg.Wait()
			if asked.Load() != 20 || told.Load() != 20 || r.ran.Load() != 20 {
				t.Fatalf("asked %d told %d ran %d, want 20 each", asked.Load(), told.Load(), r.ran.Load())
			}
		})
	}
}
