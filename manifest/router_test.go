package manifest

// The ROUTER ORACLE: does a published path reach the app that serves it?
//
// It asks the ROUTER. Not the golden, not another document — the actual zip
// router this manifest builds, loaded through the actual zip.Load the host calls,
// answered by the actual first-match the fleet performs. A request goes in and
// the name of the app that received it comes out.
//
// That is the entire point, and it is the lesson of the check this replaces.
// openapi/compose_test.go used to look for the same defect and could not find it:
// it exempted any path already present in openapi.yaml, which is the artifact it
// was protecting, and it reported what survived with t.Logf. Every one of the
// paths below is in openapi.yaml, so the check printed nothing and passed while
// the fleet routed 58 published paths somewhere else. A gate that compares two
// DERIVED things agrees with itself while both are wrong — plugin/ingress lost
// eight paths from every published SDK exactly that way. One side of a
// comparison has to be SOURCE. Here it is: manifest.Apps is hand-authored, and
// the router is built from it.
//
// The other side is each app's own subset (plugin/<app>/openapi.json), projected
// by that app's binary from that app's router. It is derived — but it is forced
// back to source on every `make test`, which regenerates it and fails on any diff
// (mk/fleet.mk check). Nothing here is forced back to anything by being
// committed.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	"zap-proto.io/zip"
)

// unreachable is the LEDGER: every published path the fleet does NOT deliver to
// the app that serves it, and where it goes instead. These are DEFECTS, recorded
// so that the 59th cannot hide among them — not exemptions, and not a shape a new
// one may take. The list may only SHRINK: an entry that stops being true fails
// this test as loudly as a new one, because a fix nobody records is a fix nobody
// can see. Fixing one is one line here and one line in Apps.
//
// Three causes, all of them at the composition root:
//
//   - AN ADDRESS ANOTHER APP OWNS (0). A prefix is a SUBTREE and it is
//     exclusive, so a row holding the bare stem of a family other apps serve
//     swallows every leaf the manifest does not name deeper. The /v1/billing and
//     /v1/commerce REMAINDERS were account-bridge's — a wildcard forwarder that
//     re-served both families over an HTTP hop — and the entire self-service paid
//     path sat here because of it: plans, invoices, subscriptions, subscribe/card,
//     topup/token, alerts, payouts, payment-config, payment-methods. Every
//     one was registered co-resident and reachable by nobody, so the public plan
//     catalog answered "sign in to view billing" to a pricing page and the card
//     endpoints answered it to a buyer. commerce's and billing's rows name each
//     one deeper now, which left the forwarder holding two stems and no leaf —
//     so it is gone, and NOTHING claims the bare stems. A billing or commerce
//     leaf that is not named deeper reaches no app at all, which is the loud
//     failure, not the silent one.
//   - NO APP AT ALL (12). git's /:org/:repo tree and iam's /.well-known/* are
//     claimed by nobody, so they fall past every prefix to the console the host
//     serves at "/" — an SDK call gets the HTML shell. The three newest are the
//     PROJECT-scoped form of git's smart-HTTP transport (811ff080): a bare-root
//     /:org/:project/:repo alongside the /:org/:repo it joins, unclaimed for the
//     same reason and reaching the same shell. They are recorded on the first
//     regeneration that published them, not on the commit that served them — which
//     is the gap this ledger exists to close. (team's /collaborator pair
//     used to sit here: the Team front derives BOTH the Y.js WebSocket and the
//     markup-snapshot RPC from COLLABORATOR_URL, so neither is under /v1/team, and
//     unnamed in Apps the collaborative editor got the console shell while the
//     typed RPC — published in openapi.yaml, in every generated SDK and in the MCP
//     tool list — reached no app at all. team's row names /collaborator now.)
//   - ONE NAME, TWO OWNERS (0). /v1/todo was the last; analytics dropped
//     the claim and the entry with it.
//
// Regenerating it is mechanical: the failure below prints the current list, in
// this format, ready to paste.
var unreachable = []string{
	// The five analytics INGESTION endpoints that used to sit here were not a backlog
	// item: they were a live outage. Every beacon the products emit landed on
	// commerce's bare "/v1" and answered 405, so the warehouse stopped receiving
	// events at 2026-07-29 04:15:29 — eighteen seconds after the ReplicaSet running
	// the first image where manifest.Apps is the actual router. Routed now.
	//
	// /v1/todo is no longer here. apps/analytics published it as the
	// @hanzo/capture unload beacon while apps/todo owned the name for the issue
	// todo and got there first, so the beacon 405'd in the fleet and passed in
	// analytics' own single-app tests — a name with two claimants, recorded rather
	// than resolved. It is resolved now: analytics dropped the claim (its wire is
	// /v1/event), the todo product keeps the name, and this ledger records only
	// paths that are still owned twice.
	// /v1/billing/methods is no longer here either, and it went the same
	// way. apps/commerce registered a POST at an address manifest.Apps gives to the
	// BILLING app — which serves both methods there, because the GET is billing's
	// proxy to commerce's /v1/billing/portal/methods and the host claims a
	// prefix for every method at once. So the registration was unreachable in the
	// fleet AND a second claim on one address, which openapi.Compose refuses rather
	// than pick a winner between: the fleet document could not be composed at all until
	// commerce dropped it. The published operation is identical from either app —
	// same id, same tag, no declared body — so nothing moved but the ownership.
	// iam /.well-known/{wildcard1} is no longer here, and it is the first entry this
	// ledger has lost to a CHILD becoming describable rather than to a route moving.
	// iam was relayed through a wildcard, so the only thing it could publish at the
	// issuer root was /.well-known/{wildcard1} — and the only prefix that could have
	// routed it was /.well-known, which owns the whole subtree and would have taken
	// skills' with it. Composed, iam declares the three exact documents its
	// router holds (jwks, openid-configuration, oauth-authorization-server), so the
	// host routes exactly those. A relying party's FIRST call reaches an app now.
	// Three lines lived here: /v1/bot/{connect,nodes,peer/invoke}, held by `bot`
	// inside the subtree `bots` relayed. bots published /v1/bot/{wildcard1} — every
	// path under /v1/bot — and bot owned those three more specifically, so the
	// router delivered them correctly while the relay's surface was decided
	// UPSTREAM: a path the runtime added under one of those names would have
	// arrived at bot instead, and neither document said so.
	//
	// They are gone because the two apps became one (HIP-0139 §2.4: bot and bots
	// differ only in number and are one capability). There is no second app to
	// shadow anything, and the relay forwards from its own segment,
	// /v1/bot/runtime, where it can reach no sibling at all.
	//
	// git's eleven root-level lines are gone too, and they are the first this
	// ledger has lost to routes being DELETED. They were the bare-URL forms of the
	// browse pages and the clone protocol — GET /, /:org/:repo/…, /:org/:repo/info/refs
	// — answering only when the request Host was the dedicated git host, which is
	// the standalone forge's in production. A prefix must start with a literal
	// segment, so no manifest row could ever name /:org, which is exactly why they
	// read "-> nothing" here for as long as they did: published, and deliverable
	// by no host in the fleet. The browse pages moved to /v1/git and the clone
	// address is /v1/git/<org>/<repo>.
}

// oracle is the transport the probe mounts every app on. A mounted app is
// whatever answers at its address, so an address that answers with its own NAME
// turns "where does this request go" into a value the test can read. It replaces
// only the WIRE — Load, Mount, the route patterns and the match are the fleet's
// own, so nothing about routing is reimplemented here.
type oracle string

func (o oracle) Do(_ *fasthttp.Request, resp *fasthttp.Response) error {
	resp.SetStatusCode(http.StatusOK)
	resp.SetBodyString(string(o))
	return nil
}

// router builds the host's routing surface: every app, at its declared prefixes,
// through the same zip.Load cmd/cloud calls. It starts no process and opens no
// socket.
func router(t *testing.T) *zip.App {
	t.Helper()
	zip.RegisterTransport("oracle", zip.Transport{Dial: func(addr string) zip.Client { return oracle(addr) }})
	app := zip.New(zip.Config{AppName: "router-oracle", DisableStartupMessage: true})
	for _, a := range Apps {
		// The oracle must be the router the HOST builds, and the host skips a
		// co-resident app (cmd/cloud mount): it claims no prefix, so including it
		// here would ask the oracle about a route the fleet does not have.
		if a.Coresident || len(a.Prefixes) == 0 {
			continue
		}
		leaf, err := zip.Load(zip.Plugin{Name: a.Name, Addr: "oracle://" + a.Name}, a.Prefixes...)
		if err != nil {
			t.Fatalf("%s: %v", a.Name, err)
		}
		app.Use(leaf)
	}
	return app
}

// destination is the app a request for path reaches, or "nothing" when no prefix
// matches — in the deployed host that case falls through to the console at "/",
// which answers an SDK with the HTML shell.
//
// One method answers for all of them: the host mounts a plugin with All(prefix)
// and All(prefix+"/*") (zip load.go → mountVia), so which app receives a request
// is a function of the PATH alone.
func destination(t *testing.T, app *zip.App, path string) string {
	t.Helper()
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, concrete(path), nil), zip.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "nothing"
	}
	name, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return string(name)
}

// concrete turns a document path into a request the router can match: an OpenAPI
// template names its parameters ({org}) and a request carries values. The value
// is deliberately one no route spells literally, so a substitution can never land
// on a sibling's static segment and report the wrong app.
func concrete(path string) string {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		if strings.HasPrefix(s, "{") {
			segs[i] = "zzq"
		}
	}
	return strings.Join(segs, "/")
}

// carved is the sibling prefixes that fall inside a WILDCARD path's subtree.
//
// It exists because concrete() is deliberately blind here, and rightly so for the
// shape it was written for: a named parameter takes a value no route spells
// literally, so {org} can never land on a sibling's static segment and report the
// wrong owner. A greedy wildcard is the opposite kind of address. Its value is a
// whole sub-path the app forwards, so the subtree it publishes is unbounded and a
// sibling's static prefix inside it is a real division of that surface — not a
// substitution artefact. Probed with one synthetic segment, the one address shape
// whose surface has no edges was tested with the single value guaranteed not to
// collide.
//
// Neither side can see the division alone: the wildcard's own document names one
// path, and the sibling's row names a prefix that routes exactly as declared.
// Only the pair is wrong, so the pair is what this returns.
func carved(owner, path string) []string {
	root, _, wild := strings.Cut(path, "/{wildcard")
	if !wild {
		return nil
	}
	var out []string
	for _, a := range Apps {
		if a.Name == owner {
			continue
		}
		for _, p := range a.Prefixes {
			if strings.HasPrefix(p, root+"/") {
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out
}

// served is every path an app's own binary answers, read from the subset that
// binary projected from its own router.
func served(t *testing.T, app string) []string {
	t.Helper()
	path := filepath.Join("..", "plugin", app, "openapi.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v\n\nEvery app publishes its own subset. Run `make -f mk/fleet.mk describe`.", path, err)
	}
	var doc struct {
		Paths map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	out := make([]string, 0, len(doc.Paths))
	for p := range doc.Paths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// TestEveryServedPathReachesTheAppThatServesIt is the gate. A path an app
// publishes and the fleet delivers elsewhere is published surface that answers
// someone else's 404 — and it is published: openapi.yaml is composed from these same
// subsets, so every generated SDK in every language carries a method for it.
func TestEveryServedPathReachesTheAppThatServesIt(t *testing.T) {
	fleet := router(t)
	known := map[string]bool{}
	for _, e := range unreachable {
		known[e] = true
	}

	var found, unrecorded []string
	paths := 0
	for _, a := range Apps {
		for _, p := range served(t, a.Name) {
			// The path itself, then the sibling prefixes carved out of it when it is
			// a wildcard — an unbounded subtree is published one path at a time.
			for _, probe := range append([]string{p}, carved(a.Name, p)...) {
				paths++
				to := destination(t, fleet, probe)
				if to == a.Name {
					continue
				}
				entry := a.Name + " " + probe + " -> " + to
				found = append(found, entry)
				if !known[entry] {
					unrecorded = append(unrecorded, entry)
				}
				delete(known, entry)
			}
		}
	}

	// A gate that examined nothing passes. Say how much it examined, and refuse the
	// vacuous run outright — every way this could inspect zero paths (an empty
	// manifest, subsets that decoded to nothing) is a defect somewhere else that
	// would otherwise arrive here as a green tick.
	if paths == 0 {
		t.Fatal("no published paths were examined — this gate proved nothing")
	}

	// A NEW one. This is the failure the gate exists for: it fires on the routing,
	// so no committed document can talk it out of firing.
	for _, e := range unrecorded {
		t.Errorf("UNREACHABLE: %s — the fleet publishes this path and routes it elsewhere. "+
			"Name the prefix that reaches it in this app's manifest.Apps row (a prefix owns its whole "+
			"SUBTREE, so it must be deeper than the sibling that currently wins), or stop serving it.", e)
	}
	// A FIXED one, still recorded. The ledger is the count of the defect; a stale
	// entry inflates it and hides the next real one behind a number nobody trusts.
	for e := range known {
		t.Errorf("FIXED, STILL LISTED: %q — this path now reaches its app. Delete the line from `unreachable`.", e)
	}
	if len(unrecorded) > 0 || len(known) > 0 {
		sort.Strings(found)
		t.Logf("the ledger as it stands now — paste over `unreachable`:\n\t%q,", strings.Join(found, "\",\n\t\""))
	}
	t.Logf("%d published paths across %d apps; %d reach their app, %d do not (all recorded)",
		paths, len(Apps), paths-len(found), len(found))
}

// TestOpenAISurfaceLandsOnAI pins the requests every OpenAI-compatible SDK
// actually sends. The oracle above sees ai's surface as ONE published path — the
// /v1 catch-all — so a wrong owner of the /v1 remainder costs it a single entry;
// here it is spelled out as the concrete user-facing endpoints, because each of
// these misrouting is the whole product being down for every caller. No other
// app names any of these paths deeper, so whichever row holds "/v1" answers all
// of them: that row must be ai's.
func TestOpenAISurfaceLandsOnAI(t *testing.T) {
	fleet := router(t)
	for _, p := range []string{
		"/v1/chat/completions",
		"/v1/completions",
		"/v1/messages",
		"/v1/models",
		"/v1/embeddings",
		"/v1/responses",
		"/v1/decisions",
		"/v1/audio/speech",
		"/v1/audio/transcriptions",
		"/v1/images/generations",
	} {
		if to := destination(t, fleet, p); to != "ai" {
			t.Errorf("%s -> %s, want ai — the OpenAI-compatible surface is unreachable", p, to)
		}
	}
}

// An organization's issuer is `<origin>/<org>`: its discovery and key set are
// `/<org>/.well-known/...` and reach IAM, while every sibling that shares a segment
// with them keeps its owner. The parameter at the root is bounded by the literal that
// follows it, so a two-segment request and anything outside `.well-known` never reach
// iam through it.
func TestAnOrgsIssuerPathsReachIAMAndNothingElseMoves(t *testing.T) {
	fleet := router(t)
	for path, want := range map[string]string{
		"/acme/.well-known/jwks":                 "iam",
		"/acme/.well-known/openid-configuration": "iam",
		"/.well-known/jwks":                      "iam",
		"/.well-known/openid-configuration":      "iam",
		"/.well-known/agent-skills/index.json":   "skills",
		"/v1/iam/.well-known/jwks":               "iam",
		"/v1/chat/completions":                   "ai",
		"/acme/other":                            "nothing",
		"/acme/.well-known/other":                "nothing",
	} {
		if to := destination(t, fleet, path); to != want {
			t.Errorf("%s -> %s, want %s", path, to, want)
		}
	}
}
