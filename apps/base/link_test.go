package base

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/base/core"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/audit"
	"hanzo.ai/cloud/sdk/mint"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

const shopPage = "https://portal.acme.example"

// world is one deployment with two orgs, a quote in each, and what was logged.
type world struct {
	t                      *testing.T
	url                    string
	admin, member, outside string
	quote, other           string
	log                    *safeBuffer
	trail                  *audit.Recorder
	mu                     sync.Mutex
	people                 map[string]client.MemberStanding
}

// stands sets what IAM says of a person from now on.
func (l *world) stands(who string, st client.MemberStanding) {
	l.mu.Lock()
	l.people[who] = st
	l.mu.Unlock()
	mounted.links.standings = remembered[client.MemberStanding]{}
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

func newWorld(t *testing.T) *world {
	t.Helper()
	i := newIAM(t)
	t.Setenv("CLOUD_BASE_EMBED", "1")
	t.Setenv("BASE_API_PREFIX", apiPrefix)
	t.Setenv("CLOUD_DATA_DIR", t.TempDir())
	trail, err := audit.Open(t.TempDir(), "audit", nil)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	l := &world{t: t, log: &safeBuffer{}, trail: trail}
	// Each test has its own minute: the windows are the process's.
	linkAddresses = cloud.NewWindow("base-link-address", linkAddressRate, time.Minute)
	linkGrants = cloud.NewWindow("base-link-grant", linkGrantRate, time.Minute)
	app := zip.New(zip.Config{Logger: luxlog.NewWriter(l.log), ReadBufferSize: 32 << 10})
	app.Use(cloud.SanitizeIdentity(cloud.BoundaryOf(&cloud.Config{IAMIssuer: i.issuer, Discovery: i.issuer + cloud.WellKnown})))
	if err := Use(app, cloud.Deps{Discovery: i.issuer + cloud.WellKnown, Audit: trail}); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })
	mounted.pool.changes = nil
	linkOrgs = cloud.NewWindow("base-link-org", linkOrgRate, time.Minute)
	l.people = map[string]client.MemberStanding{
		"acme/a":   {Member: true, Role: "admin", Email: "a@test"},
		"acme/m":   {Member: true, Role: "member", Email: "m@test"},
		"globex/o": {Member: true, Role: "admin", Email: "o@test"},
	}
	mounted.links.ask = func(_ context.Context, org, sub string) (client.MemberStanding, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.people[org+"/"+sub], nil
	}
	mounted.links.pages = func(_ context.Context, org string) ([]string, error) {
		if org == "acme" {
			return []string{shopPage}, nil
		}
		return nil, nil
	}
	l.url = "http://" + listen(t, app)
	l.admin, l.member, l.outside = i.token(t, "a", "acme", "admin"), i.token(t, "m", "acme", "member"), i.token(t, "o", "globex", "admin")
	l.quote = l.seed("acme")
	l.other = l.seed("globex")
	return l
}

// seed makes quotes: members read them, admins update them.
func (l *world) seed(org string) string {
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

func (l *world) do(method, path string, headers map[string]string, body any) (int, http.Header, map[string]any, string) {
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

func (l *world) body(write []string, extra map[string]any) map[string]any {
	in := map[string]any{"collection": "quotes", "record": l.quote, "read": []string{"title", "accepted", "seats"},
		"write": write, "expires": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	for k, v := range extra {
		in[k] = v
	}
	return in
}

// make creates a grant as the admin and answers its id and token.
func (l *world) make(write []string, extra map[string]any) (string, string) {
	l.t.Helper()
	code, _, out, raw := l.do(http.MethodPost, "/v1/base/link", bearer(l.admin), l.body(write, extra))
	if code != http.StatusOK {
		l.t.Fatalf("create: %d %s", code, raw)
	}
	return out["id"].(string), out["token"].(string)
}

func (l *world) use(method, id, token string, body any) (int, string) {
	l.t.Helper()
	// The holder as the proxy in front of Cloud names them.
	code, _, _, raw := l.do(method, "/v1/base/link/acme/"+id, map[string]string{linkHeader: token, "X-Forwarded-For": "203.0.113.9"}, body)
	return code, raw
}

func TestALinkReadsAndWritesItsFieldsOfItsRecord(t *testing.T) {
	l := newWorld(t)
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
	l := newWorld(t)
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
	h, err := mounted.links.index.get(context.Background(), "acme", id)
	if err != nil || h.hash != mint.Hash(token) || strings.Contains(fmt.Sprint(g.FieldsData()), token) {
		t.Fatalf("the token itself is kept, or its hash is not: %v", err)
	}
	if _, err := mounted.links.index.db.Exec(`UPDATE base_links SET expires = $1 WHERE id = $2`, time.Now().Add(-time.Second).Unix(), id); err != nil {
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
	if _, err := os.Stat(filepath.Join(mounted.pool.dir, tenantSegment("nobody-org"))); err == nil {
		t.Fatal("a signed-out request made an org's Base")
	}
}

func TestOnlyWhoAnswersForTheRecordMakesALink(t *testing.T) {
	l := newWorld(t)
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
	l := newWorld(t)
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
	l := newWorld(t)
	id, token := l.make([]string{"accepted"}, nil)
	at := "/v1/base/link/acme/" + id
	page := func(origin string) map[string]string {
		return map[string]string{"Origin": origin, linkHeader: token, "X-Forwarded-For": "203.0.113.9"}
	}
	if code, _, out, raw := l.do(http.MethodGet, at, page(shopPage), nil); code != http.StatusOK || out["title"] == nil {
		t.Fatalf("the org's own page: %d %s", code, raw)
	}
	if code, _, _, raw := l.do(http.MethodPatch, at, page("https://evil.example"), `{"accepted":true}`); code != http.StatusNotFound || strings.Contains(raw, "Roof") {
		t.Fatalf("another page's write: %d %s", code, raw)
	}
	if _, raw := l.use(http.MethodGet, id, token, nil); !strings.Contains(raw, `"accepted":false`) {
		t.Fatalf("another page wrote the record: %s", raw)
	}
}

func TestATokenIsInNoLogAndNoAuditRecord(t *testing.T) {
	l := newWorld(t)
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
	for _, want := range []string{"base.link.read", "base.link.write", "link:" + id, "203.0.113.9"} {
		if !strings.Contains(string(trail), want) {
			t.Errorf("the trail does not say %q: %s", want, trail)
		}
	}
	if logged := l.log.String(); strings.Contains(logged, token) || strings.Contains(string(trail), token) || !strings.Contains(logged, id) {
		t.Fatalf("the token was written down, or nothing was logged at all")
	}
}

func TestALinkIsRateLimited(t *testing.T) {
	l := newWorld(t)
	id, token := l.make(nil, nil)
	var codes []int
	for range linkAddressRate + 5 {
		code, _ := l.use(http.MethodGet, id, token, nil)
		codes = append(codes, code)
	}
	if !slices.Contains(codes, http.StatusTooManyRequests) {
		t.Fatalf("never limited after %s requests", strconv.Itoa(len(codes)))
	}
}

// answer is everything a signed-out caller can see of one, but the request's own id.
func (l *world) answer(method, org, id, token, from string) string {
	l.t.Helper()
	headers := map[string]string{"Origin": shopPage, "X-Forwarded-For": from, "Access-Control-Request-Method": "PATCH"}
	if token != "" {
		headers[linkHeader] = token
	}
	var body any
	if method == http.MethodPatch {
		body = `{"accepted":true}`
	}
	code, h, _, raw := l.do(method, "/v1/base/link/"+org+"/"+id, headers, body)
	for _, own := range []string{"Date", "X-Request-Id", "Traceparent", "Tracestate", "X-Trace-Id", "Link"} { // Link names the address asked for
		h.Del(own)
	}
	return fmt.Sprintf("%d %v %s", code, h, raw)
}

func TestNothingTellsWhichRefusalItWas(t *testing.T) {
	l := newWorld(t)
	id, token := l.make([]string{"accepted"}, nil)
	expired, old := l.make(nil, nil)
	if _, err := mounted.links.index.db.Exec(`UPDATE base_links SET expires = 1 WHERE id = $1`, expired); err != nil {
		t.Fatal(err)
	}
	revoked, gone := l.make(nil, nil)
	l.do(http.MethodDelete, "/v1/base/link/"+revoked, bearer(l.admin), nil)
	if err := mounted.pool.closeAll(); err != nil {
		t.Fatal(err)
	}
	before, _, _ := l.trail.Query(context.Background(), audit.Filter{Limit: 1000})
	n := 0
	from := func() string { n++; return "198.51.100." + strconv.Itoa(n) }
	for _, method := range []string{http.MethodGet, http.MethodPatch, http.MethodOptions} {
		want := l.answer(method, "nobody-org", "nosuchgrant0000", token, from())
		for what, c := range map[string][3]string{
			"unknown grant": {"acme", "nosuchgrant0000", token},
			"wrong token":   {"acme", id, strings.Repeat("A", 43)},
			"no token":      {"acme", id, ""},
			"expired":       {"acme", expired, old},
			"revoked":       {"acme", revoked, gone},
			"an unsafe org": {"a%20b..", id, token},
		} {
			if got := l.answer(method, c[0], c[1], c[2], from()); got != want {
				t.Errorf("%s %s answered\n %s\nwant\n %s", method, what, got, want)
			}
		}
	}
	// Junk opens no org, writes no trail and is only counted.
	mounted.pool.mu.Lock()
	open := len(mounted.pool.m)
	mounted.pool.mu.Unlock()
	after, _, _ := l.trail.Query(context.Background(), audit.Filter{Limit: 1000})
	if open != 0 || len(after) != len(before) || mounted.links.refused.Load() == 0 {
		t.Fatalf("junk opened %d Bases, wrote %d rows, counted %d", open, len(after)-len(before), mounted.links.refused.Load())
	}
	// And it spends nothing of the link's or the org's: the holder still works.
	for range linkGrantRate + 5 {
		l.answer(http.MethodGet, "acme", id, "wrong", from())
	}
	if code, raw := l.use(http.MethodGet, id, token, nil); code != http.StatusOK {
		t.Fatalf("junk locked the holder out: %d %s", code, raw)
	}
}

func TestOneOrgsLinksDoNotSpendAnothers(t *testing.T) {
	l := newWorld(t)
	id, token := l.make(nil, nil)
	for range linkOrgRate {
		linkOrgs.Take("globex")
	}
	if linkOrgs.Take("globex") {
		t.Fatal("an org has no cap")
	}
	if code, raw := l.use(http.MethodGet, id, token, nil); code != http.StatusOK {
		t.Fatalf("another org's cap held this one back: %d %s", code, raw)
	}
	for range linkOrgRate {
		linkOrgs.Take("acme")
	}
	if code, raw := l.use(http.MethodGet, id, token, nil); code != http.StatusTooManyRequests {
		t.Fatalf("the org's cap: %d %s", code, raw)
	}
}

func TestAGrantFollowsItsFieldsNotTheirNames(t *testing.T) {
	l := newWorld(t)
	id, token := l.make([]string{"accepted"}, map[string]any{"read": []string{"title"}})
	app, _ := mounted.pool.appFor("acme")
	c, _ := app.FindCollectionByNameOrId("quotes")
	c.Fields.GetByName("title").SetName("heading")
	c.Fields.GetByName("margin").SetName("title")
	c.Fields.GetByName("accepted").SetName("agreed")
	c.Fields.Add(&core.BoolField{Name: "accepted"})
	if err := app.Save(c); err != nil {
		t.Fatal(err)
	}
	code, raw := l.use(http.MethodGet, id, token, nil)
	if code != http.StatusOK || strings.Contains(raw, "41%") || !strings.Contains(raw, `"heading":"Roof at acme"`) {
		t.Fatalf("after a rename: %d %s", code, raw)
	}
	if code, raw := l.use(http.MethodPatch, id, token, `{"accepted":true}`); code != http.StatusBadRequest {
		t.Fatalf("a new field with an old name was written: %d %s", code, raw)
	}
	if code, raw := l.use(http.MethodPatch, id, token, `{"agreed":true}`); code != http.StatusOK {
		t.Fatalf("the granted field under its new name: %d %s", code, raw)
	}
}

func TestALinkStopsWhenItsMakerNoLongerCouldMakeIt(t *testing.T) {
	l := newWorld(t)
	id, token := l.make(nil, nil)
	for what, st := range map[string]client.MemberStanding{
		"left, or barred from sign-in":  {},
		"demoted below the update rule": {Member: true, Role: "member", Email: "a@test"},
	} {
		l.stands("acme/a", st)
		if code, raw := l.use(http.MethodGet, id, token, nil); code != http.StatusNotFound {
			t.Errorf("%s: %d %s", what, code, raw)
		}
	}
	l.stands("acme/a", client.MemberStanding{Member: true, Role: "admin", Email: "a@test"})
	if code, raw := l.use(http.MethodGet, id, token, nil); code != http.StatusOK {
		t.Fatalf("restored: %d %s", code, raw)
	}
	// The rules see the maker as they are now, not as they were.
	app, _ := mounted.pool.appFor("acme")
	c, _ := app.FindCollectionByNameOrId("quotes")
	rule := `@request.auth.email != "a@suspended.test"`
	c.ViewRule, c.UpdateRule = &rule, &rule
	if err := app.Save(c); err != nil {
		t.Fatal(err)
	}
	l.stands("acme/a", client.MemberStanding{Member: true, Role: "admin", Email: "a@suspended.test"})
	if code, raw := l.use(http.MethodGet, id, token, nil); code != http.StatusNotFound {
		t.Fatalf("a rule on the maker's address as it is now: %d %s", code, raw)
	}
}
