package search

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/harness/planetest"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// compose installs what a HOST installs. A subsystem never installs cloud.Bridge
// (Mount says why beside its registrations): the program's composer does, once
// at the root. In a test the test IS the composer, so it owes the same install —
// skipping it does not test a stricter program, it tests one where every
// org-scoped op answers 403 for a reason production could never produce.
func compose(app *zip.App) { app.Use(cloud.Bridge()) }

func mount(t *testing.T) *zip.App {
	t.Helper()
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	t.Setenv("CLOUD_DOMAIN", "api.test")
	if err := Use(app, cloud.Deps{KMS: stubKMS{}}); err != nil {
		t.Fatalf("search.Use:  %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	return app
}

// post issues a search with a validated principal (X-User-Id is the signal the
// identity middleware sets only from a verified credential).
func post(t *testing.T, app *zip.App, org string, body any, principal bool) (int, Fusion) {
	t.Helper()
	b, _ := json.Marshal(body)
	hr := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(string(b)))
	hr.Header.Set("Content-Type", "application/json")
	if org != "" {
		hr.Header.Set("X-Org-Id", org)
	}
	if principal {
		hr.Header.Set("X-User-Id", "u_"+org)
	}
	resp, err := app.Test(hr, zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("POST /v1/search: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out Fusion
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

// TestDegradationIsExplicit is the regression test for the failure that hid a
// five-day vector outage: with no store provisioned, the surface must still
// answer 200 AND say, per backend, that it has nothing wired — never an
// unqualified empty result set that a caller reads as "no matches".
func TestDegradationIsExplicit(t *testing.T) {
	app := mount(t)
	code, out := post(t, app, "acme", Request{Query: "how do I rotate a session cookie"}, true)

	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (a retrieval outage must not fail the caller's turn)", code)
	}
	// Asserted by NAME rather than by count: a new leg then goes red saying which
	// one is missing from the report, and the fix is to name it here — where a
	// bare number would be satisfied by any three legs, including the wrong three.
	seen := map[string]bool{}
	for _, b := range out.Backends {
		seen[b.Name] = true
	}
	for _, want := range []string{BackendIndex, BackendVector, BackendCode, BackendFiles} {
		if !seen[want] {
			t.Fatalf("every leg must be reported on every response; %q is missing from %+v", want, out.Backends)
		}
	}
	if len(out.Backends) != len(seen) {
		t.Fatalf("a leg is reported twice: %+v", out.Backends)
	}
	for _, b := range out.Backends {
		if b.Status == StatusOK {
			t.Fatalf("no store is mounted in this test, so no leg can be ok: %+v", b)
		}
		if b.Status != StatusDisabled && b.Status != StatusDegraded && b.Status != StatusSkipped {
			t.Fatalf("unknown backend status %q", b.Status)
		}
	}
	// Unprovisioned is NOT the same fact as broken, and must not be reported as
	// a failed query.
	if out.Status != StatusOK {
		t.Fatalf("with both legs merely unprovisioned the query itself did not fail; status = %q", out.Status)
	}
	if out.Hits == nil {
		t.Fatal("hits must serialize as [] not null")
	}
}

// TestRequiresValidatedPrincipal proves the tenant boundary: a client-supplied
// org with no validated user is Hanzo Factory case and must be refused, not served.
func TestRequiresValidatedPrincipal(t *testing.T) {
	app := mount(t)
	if code, _ := post(t, app, "victim", Request{Query: "anything"}, false); code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 for an unvalidated principal", code)
	}
}

// TestEmptyQueryRejected — an empty query is a client error, not an empty result.
func TestEmptyQueryRejected(t *testing.T) {
	app := mount(t)
	if code, _ := post(t, app, "acme", Request{Query: "   "}, true); code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
}

// TestModeIsHonest proves an explicitly requested leg is never silently widened
// to another, and that the mode actually used is reported back.
func TestModeIsHonest(t *testing.T) {
	app := mount(t)
	_, out := post(t, app, "acme", Request{Query: "x", Mode: ModeText}, true)
	if out.Mode != ModeText {
		t.Fatalf("mode = %q, want %q", out.Mode, ModeText)
	}
	for _, b := range out.Backends {
		if b.Name == BackendVector && b.Status != StatusSkipped {
			t.Fatalf("mode=text must skip the vector leg, got %+v", b)
		}
	}
}

// TestRerankIsReported: with no client the stage says disabled, in the same
// status list as the legs, so a caller can see the order is fusion alone.
func TestRerankIsReported(t *testing.T) {
	app := mount(t)
	_, out := post(t, app, "acme", Request{Query: "x", Mode: ModeText}, true)
	for _, b := range out.Backends {
		if b.Name == BackendRerank {
			if b.Status != StatusDisabled {
				t.Fatalf("no client: rerank must report disabled, got %+v", b)
			}
			return
		}
	}
	t.Fatalf("rerank stage missing from backends: %+v", out.Backends)
}

// peers serves fake knowledge and code peers over the plane, exactly as the
// fleet's separate processes answer, and records what search asked.
type peers struct {
	sem   client.SemanticIn
	spans client.CodeSearchIn
	org   string
}

func servePeers(t *testing.T, semReady, codeReady bool) *peers {
	t.Helper()
	p := &peers{}
	kn := zip.New(zip.Config{AppName: "knowledge"})
	kn.Post("/knowledge/semantic", func(ctx context.Context, in *client.SemanticIn) (*client.SemanticHits, error) {
		if in.Query != "" {
			p.sem, p.org = *in, cloud.Who(ctx).Org
		}
		out := &client.SemanticHits{Ready: semReady, Hits: []client.SemanticHit{}}
		if semReady && in.Query != "" {
			out.Hits = append(out.Hits, client.SemanticHit{DocType: "kb.page", Name: "handbook", Title: "Handbook", Text: "zebra quartz", Score: 0.8})
		}
		return out, nil
	}, zip.WithOperationID(client.KnowledgeSemantic))
	cd := zip.New(zip.Config{AppName: "code"})
	cd.Post("/code/search", func(ctx context.Context, in *client.CodeSearchIn) (*client.CodeSpans, error) {
		if in.Query != "" {
			p.spans = *in
		}
		out := &client.CodeSpans{Ready: codeReady, Spans: []client.CodeSpan{}}
		if codeReady && in.Query != "" {
			out.Capped = true
			out.Spans = append(out.Spans, client.CodeSpan{Repo: "acme/app", File: "main.go", Line: 7, Kind: "func", Symbol: "Vault", Snippet: "func Vault()"})
		}
		return out, nil
	}, zip.WithOperationID(client.CodeSearch))
	planetest.Bind(t, "knowledge", kn)
	planetest.Bind(t, "code", cd)
	return p
}

func leg(t *testing.T, out Fusion, name string) BackendStatus {
	t.Helper()
	i := slices.IndexFunc(out.Backends, func(b BackendStatus) bool { return b.Name == name })
	if i < 0 {
		t.Fatalf("leg %q missing: %+v", name, out.Backends)
	}
	return out.Backends[i]
}

// TestSearchReachesCodeAndKnowledgeOverThePlane: search links neither app. The
// vector and code legs are asked of the processes that own them, as the caller's
// org, with the asking person and the payer riding the request, and what comes
// back is fused with its text and cap intact.
func TestSearchReachesCodeAndKnowledgeOverThePlane(t *testing.T) {
	p := servePeers(t, true, true)
	app := mount(t)
	code, out := post(t, app, "acme", Request{Query: "vault combination", Project: "p1", Mode: ModeHybrid}, true)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if v := leg(t, out, BackendVector); v.Status != StatusOK || v.Hits != 1 {
		t.Fatalf("vector leg: %+v", v)
	}
	if c := leg(t, out, BackendCode); c.Status != StatusOK || c.Hits != 1 || !c.Capped {
		t.Fatalf("code leg: %+v", c)
	}
	if p.org != "acme" || p.sem.Query != "vault combination" || p.sem.Project != "p1" || p.sem.Payer != "org:acme" {
		t.Fatalf("the semantic call must carry the caller's org, project and payer: org=%q %+v", p.org, p.sem)
	}
	if p.spans.Query != "vault combination" {
		t.Fatalf("code call: %+v", p.spans)
	}
	var kinds []string
	for _, h := range out.Hits {
		kinds = append(kinds, h.Corpus)
	}
	slices.Sort(kinds)
	if !slices.Equal(kinds, []string{"code", "kb"}) {
		t.Fatalf("fused corpora: %v", kinds)
	}
}

// TestAPeerThatIsNotReadyIsDisabled: a process that answers but mounts no
// index, and a peer that is absent altogether, both read as a disabled leg.
func TestAPeerThatIsNotReadyIsDisabled(t *testing.T) {
	servePeers(t, false, false)
	app := mount(t)
	_, out := post(t, app, "acme", Request{Query: "x", Mode: ModeHybrid}, true)
	for _, n := range []string{BackendVector, BackendCode} {
		if b := leg(t, out, n); b.Status != StatusDisabled {
			t.Fatalf("%s: %+v", n, b)
		}
	}
}

// TestDefaultModeFollowsThePeers: with no mode named, the vector peer being
// here and the lexical index being absent resolves to semantic.
func TestDefaultModeFollowsThePeers(t *testing.T) {
	servePeers(t, true, false)
	app := mount(t)
	_, out := post(t, app, "acme", Request{Query: "x"}, true)
	if out.Mode != ModeSemantic {
		t.Fatalf("mode = %q, want semantic", out.Mode)
	}
}
