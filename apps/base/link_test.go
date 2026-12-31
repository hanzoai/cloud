package base

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/base/core"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/mint"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

const shopPage = "https://portal.acme.example"

// links is one deployment with two orgs, a quote in each, and what was logged.
type links struct {
	t                      *testing.T
	url                    string
	admin, member, outside string
	quote, other           string
	log                    *safeBuffer
	trail                  *audit.Recorder
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newLinks(t *testing.T) *links {
	t.Helper()
	i := newIAM(t)
	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("BASE_API_PREFIX", apiPrefix)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	trail, err := audit.Open(t.TempDir(), "audit", nil)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	l := &links{t: t, log: &safeBuffer{}, trail: trail}
	// Each test has its own minute: the windows are the process's.
	linkAddresses = cloud.NewWindow("base-link-address", linkRate, time.Minute)
	linkGrants = cloud.NewWindow("base-link-grant", linkRate, time.Minute)
	app := zip.New(zip.Config{Logger: luxlog.NewWriter(l.log), ReadBufferSize: 32 << 10})
	app.Use(cloud.SanitizeIdentity(cloud.BoundaryOf(&cloud.Config{IAMIssuer: i.issuer, Discovery: i.issuer + cloud.WellKnown})))
	if err := Use(app, cloud.Deps{Discovery: i.issuer + cloud.WellKnown, Audit: trail}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	mounted.pool.changes = nil
	mounted.origins = func(_ context.Context, org string) []string {
		if org == "acme" {
			return []string{shopPage}
		}
		return nil
	}
	l.url = "http://" + listen(t, app)
	l.admin, l.member, l.outside = i.token(t, "a", "acme", "admin"), i.token(t, "m", "acme", "member"), i.token(t, "o", "globex", "admin")
	l.quote = l.seed("acme")
	l.other = l.seed("globex")
	return l
}

// seed makes quotes: members read them, admins update them.
func (l *links) seed(org string) string {
	l.t.Helper()
	app, err := mounted.pool.appFor(org)
	if err != nil {
		l.t.Fatalf("appFor: %v", err)
	}
	c := core.NewBaseCollection("quotes")
	c.Fields.Add(&core.TextField{Name: "title"}, &core.TextField{Name: "margin"}, &core.BoolField{Name: "accepted"},
		&core.NumberField{Name: "seats"}, &core.TextField{Name: "secret", Hidden: true})
	member := `@request.auth.role = "admin" || @request.auth.role = "member"`
	admin := `@request.auth.role = "admin"`
	c.ViewRule, c.UpdateRule = &member, &admin
	if err := app.Save(c); err != nil {
		l.t.Fatalf("collection: %v", err)
	}
	r := core.NewRecord(c)
	r.Set("title", "Roof at "+org)
	r.Set("margin", "41%")
	r.Set("secret", "s3")
	r.Set("seats", 2)
	if err := app.Save(r); err != nil {
		l.t.Fatalf("record: %v", err)
	}
	return r.Id
}

func (l *links) do(method, path string, headers map[string]string, body any) (int, http.Header, map[string]any, string) {
	l.t.Helper()
	var r io.Reader
	if s, ok := body.(string); ok {
		r = strings.NewReader(s)
	} else if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	rq, err := http.NewRequest(method, l.url+path, r)
	if err != nil {
		l.t.Fatal(err)
	}
	rq.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		rq.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(rq)
	if err != nil {
		l.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, resp.Header, out, string(raw)
}

func bearer(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

func (l *links) body(write []string, extra map[string]any) map[string]any {
	in := map[string]any{"collection": "quotes", "record": l.quote, "read": []string{"title", "accepted", "seats"},
		"write": write, "expires": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	for k, v := range extra {
		in[k] = v
	}
	return in
}

// make creates a grant as the admin and answers its id and token.
func (l *links) make(write []string, extra map[string]any) (string, string) {
	l.t.Helper()
	code, _, out, raw := l.do(http.MethodPost, "/v1/base/link", bearer(l.admin), l.body(write, extra))
	if code != http.StatusOK {
		l.t.Fatalf("create: %d %s", code, raw)
	}
	return out["id"].(string), out["token"].(string)
}

func (l *links) use(method, id, token string, body any) (int, string) {
	l.t.Helper()
	// The holder as the proxy in front of Cloud names them.
	code, _, _, raw := l.do(method, "/v1/base/link/acme/"+id, map[string]string{linkHeader: token, "X-Forwarded-For": "203.0.113.9"}, body)
	return code, raw
}

func TestALinkReadsAndWritesItsFieldsOfItsRecord(t *testing.T) {
	l := newLinks(t)
	id, token := l.make([]string{"accepted"}, map[string]any{"maxWrites": 1})
	if len(token) != 43 {
		t.Fatalf("the token is 256 bits, got %d characters", len(token))
	}
	code, raw := l.use(http.MethodGet, id, token, nil)
	if code != http.StatusOK || raw != `{"accepted":false,"seats":2,"title":"Roof at acme"}` && !strings.Contains(raw, "Roof at acme") {
		t.Fatalf("read: %d %s", code, raw)
	}
	var got map[string]any
	_ = json.Unmarshal([]byte(raw), &got)
	if len(got) != 3 {
		t.Fatalf("only the allow-listed fields are answered, got %s", raw)
	}
	// A field added after the grant was made is not on it.
	app, _ := mounted.pool.appFor("acme")
	c, _ := app.FindCollectionByNameOrId("quotes")
	c.Fields.Add(&core.TextField{Name: "iban"})
	if err := app.Save(c); err != nil {
		t.Fatal(err)
	}
	if _, raw = l.use(http.MethodGet, id, token, nil); strings.Contains(raw, "iban") || strings.Contains(raw, "41%") || strings.Contains(raw, "s3") {
		t.Fatalf("a field the grant does not name was answered: %s", raw)
	}
	for _, stray := range []string{`{"margin":"0%"}`, `{"iban":"x"}`, `{"accepted":true,"title":"mine"}`, `{"id":"x"}`, `{"accepted":"yes"}`,
		`{"accepted+":1}`, `[]`, `{}`, `{"accepted":true}{"accepted":false}`} {
		if code, raw := l.use(http.MethodPatch, id, token, stray); code != http.StatusBadRequest {
			t.Errorf("PATCH %s: %d %s, want 400", stray, code, raw)
		}
	}
	if code, raw := l.use(http.MethodPatch, id, token, `{"accepted":true}`); code != http.StatusOK || !strings.Contains(raw, `"accepted":true`) {
		t.Fatalf("accept: %d %s", code, raw)
	}
	if code, raw := l.use(http.MethodPatch, id, token, `{"accepted":false}`); code != http.StatusConflict {
		t.Fatalf("a second write of a one-write link: %d %s", code, raw)
	}
	if _, raw = l.use(http.MethodGet, id, token, nil); !strings.Contains(raw, `"accepted":true`) {
		t.Fatalf("the refused write changed the record: %s", raw)
	}
}

func TestEveryRefusalOfAHolderLooksTheSame(t *testing.T) {
	l := newLinks(t)
	id, token := l.make(nil, nil)
	second, others := l.make(nil, nil)
	_, want := l.use(http.MethodGet, "nosuchgrant0000", token, nil)

	refused := func(what, id, tok string) {
		t.Helper()
		if code, raw := l.use(http.MethodGet, id, tok, nil); code != http.StatusNotFound || raw != want {
			t.Errorf("%s: %d %s, want 404 %s", what, code, raw, want)
		}
	}
	refused("unknown grant", "nosuchgrant0000", token)
	refused("wrong token", id, strings.Repeat("A", 43))
	refused("no token", id, "")
	refused("another grant's token", id, others)
	app, _ := mounted.pool.appFor("acme")
	g, err := app.FindRecordById(linkCollection, id)
	if err != nil {
		t.Fatal(err)
	}
	if g.GetString("hash") == token || g.GetString("hash") != mint.Hash(token) {
		t.Fatal("the token itself is kept")
	}
	g.Set("expires", time.Now().Add(-time.Second))
	if err := app.Save(g); err != nil {
		t.Fatal(err)
	}
	refused("expired", id, token)

	if code, _, _, raw := l.do(http.MethodDelete, "/v1/base/link/"+second, bearer(l.admin), nil); code != http.StatusOK {
		t.Fatalf("revoke: %d %s", code, raw)
	}
	refused("revoked", second, others)

	third, tok := l.make(nil, nil)
	r, _ := app.FindRecordById("quotes", l.quote)
	if err := app.Delete(r); err != nil {
		t.Fatal(err)
	}
	refused("record deleted", third, tok)
	// Another org's Base holds no such grant, and naming an org makes none.
	for _, org := range []string{"globex", "nobody-org"} {
		if code, _, _, raw := l.do(http.MethodGet, "/v1/base/link/"+org+"/"+third, map[string]string{linkHeader: tok}, nil); code != http.StatusNotFound || raw != want {
			t.Errorf("%s: %d %s", org, code, raw)
		}
	}
	if mounted.pool.exists("nobody-org") {
		t.Fatal("a signed-out request made an org's Base")
	}
}

func TestOnlyWhoAnswersForTheRecordMakesALink(t *testing.T) {
	l := newLinks(t)
	for what, c := range map[string]struct {
		who  string
		body map[string]any
	}{
		"another organization's admin": {l.outside, l.body(nil, nil)},
		"a member without update":      {l.member, l.body([]string{"accepted"}, nil)},
		"a member, read only":          {l.member, l.body(nil, nil)},
		"signed out":                   {"", l.body(nil, nil)},
		"no expiry":                    {l.admin, l.body(nil, map[string]any{"expires": ""})},
		"an expiry past the maximum":   {l.admin, l.body(nil, map[string]any{"expires": time.Now().Add(maxLinkLife + time.Hour).Format(time.RFC3339)})},
		"a hidden field to read":       {l.admin, l.body(nil, map[string]any{"read": []string{"secret"}})},
		"a system field to write":      {l.admin, l.body([]string{"id"}, nil)},
		"the grant collection":         {l.admin, l.body(nil, map[string]any{"collection": linkCollection})},
		"a field nobody has":           {l.admin, l.body(nil, map[string]any{"read": []string{"nope"}})},
	} {
		headers := map[string]string{}
		if c.who != "" {
			headers = bearer(c.who)
		}
		code, _, _, raw := l.do(http.MethodPost, "/v1/base/link", headers, c.body)
		if code < 400 {
			t.Errorf("%s made a link: %d %s", what, code, raw)
		}
	}
	// Staff list and revoke; a member does neither, and nobody reads the grants
	// as records.
	if code, _, _, raw := l.do(http.MethodGet, "/v1/base/link", bearer(l.admin), nil); code != http.StatusOK || strings.TrimSpace(raw) != "[]" {
		t.Fatalf("list before any link: %d %s", code, raw)
	}
	id, token := l.make(nil, nil)
	code, _, _, raw := l.do(http.MethodGet, "/v1/base/link", bearer(l.admin), nil)
	if code != http.StatusOK || !strings.Contains(raw, id) || strings.Contains(raw, token) || strings.Contains(raw, mint.Hash(token)) {
		t.Fatalf("list: %d %s", code, raw)
	}
	for _, path := range []string{"/v1/base/link", "/v1/base/link/" + id} {
		if code, _, _, _ := l.do(http.MethodGet, path, bearer(l.member), nil); code != http.StatusForbidden {
			t.Errorf("a member read %s: %d", path, code)
		}
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/base/collections/_links/records"},
		{http.MethodPatch, "/v1/base/collections/_links/records/" + id},
		{http.MethodPatch, "/v1/base/collections/_links"},
		{http.MethodDelete, "/v1/base/collections/_links"},
	} {
		if code, _, _, raw := l.do(c.method, c.path, bearer(l.admin), map[string]any{"listRule": "", "revoked": false}); code < 400 {
			t.Errorf("an org admin reached the grants: %s %s = %d %s", c.method, c.path, code, raw)
		}
	}
}

// A link never does more than its maker: the update rule is asked again with
// what the holder writes.
func TestAWriteTheMakersRuleRefusesIsRefused(t *testing.T) {
	l := newLinks(t)
	app, _ := mounted.pool.appFor("acme")
	c, _ := app.FindCollectionByNameOrId("quotes")
	rule := `@request.auth.role = "admin" && @request.body.seats:isset = false`
	c.UpdateRule = &rule
	if err := app.Save(c); err != nil {
		t.Fatal(err)
	}
	id, token := l.make([]string{"seats", "accepted"}, nil)
	if code, raw := l.use(http.MethodPatch, id, token, `{"seats":99}`); code != http.StatusNotFound {
		t.Fatalf("a write the maker may not make: %d %s", code, raw)
	}
	if code, raw := l.use(http.MethodPatch, id, token, `{"accepted":true}`); code != http.StatusOK {
		t.Fatalf("a write the maker may make: %d %s", code, raw)
	}
}

func TestALinkIsForTheOrgsOwnPages(t *testing.T) {
	l := newLinks(t)
	id, token := l.make(nil, nil)
	at := "/v1/base/link/acme/" + id
	for origin, want := range map[string]string{shopPage: shopPage, "https://evil.example": ""} {
		_, h, _, _ := l.do(http.MethodOptions, at, map[string]string{"Origin": origin, "Access-Control-Request-Method": "GET"}, nil)
		if got := h.Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("preflight from %s: %q", origin, got)
		}
		_, h, _, _ = l.do(http.MethodGet, at, map[string]string{"Origin": origin, linkHeader: token}, nil)
		if got := h.Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("read from %s: %q", origin, got)
		}
	}
}

func TestATokenIsInNoLogAndNoAuditRecord(t *testing.T) {
	l := newLinks(t)
	id, token := l.make([]string{"accepted"}, nil)
	for _, u := range []struct {
		method, token, body string
		want                int
	}{{http.MethodGet, token, "", http.StatusOK}, {http.MethodPatch, token, `{"accepted":true}`, http.StatusOK},
		{http.MethodPatch, token, `{"margin":"x"}`, http.StatusBadRequest}, {http.MethodGet, "wrong-" + token, "", http.StatusNotFound}} {
		var body any
		if u.body != "" {
			body = u.body
		}
		if code, raw := l.use(u.method, id, u.token, body); code != u.want {
			t.Fatalf("%s: %d %s", u.method, code, raw)
		}
	}
	rows, _, err := l.trail.Query(context.Background(), audit.Filter{Org: "acme", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	trail, _ := json.Marshal(rows)
	for _, want := range []string{"base.link.read", "base.link.write", "denied", "link:" + id, "203.0.113.9"} {
		if !strings.Contains(string(trail), want) {
			t.Errorf("the trail does not say %q: %s", want, trail)
		}
	}
	if logged := l.log.String(); strings.Contains(logged, token) || strings.Contains(string(trail), token) || !strings.Contains(logged, id) {
		t.Fatalf("the token was written down, or nothing was logged at all")
	}
}

func TestALinkIsRateLimited(t *testing.T) {
	l := newLinks(t)
	id, token := l.make(nil, nil)
	var codes []int
	for range linkRate + 5 {
		code, _ := l.use(http.MethodGet, id, token, nil)
		codes = append(codes, code)
	}
	if !slices.Contains(codes, http.StatusTooManyRequests) {
		t.Fatalf("never limited after %s requests", strconv.Itoa(len(codes)))
	}
}
