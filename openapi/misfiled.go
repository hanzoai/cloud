package openapi

import (
	"bufio"
	"fmt"
	"os"
	"sort"
	"strings"

	"hanzo.ai/cloud/sdk/spec"
)

// THE ADDRESS IS THE OWNER'S NAME, and this file is the ratchet that makes it so.
//
// HIP-0139 §3: every route a capability serves is under /v1/<name>, where <name>
// is the app. The composed document carries both values on every operation — the
// address as the path, the owner as x-app (which is also the tag, §4) — so
// whether they agree is a pure function of the document, measured here.
//
// misfiled.txt lists every (root, app) pair where they do not: the address root
// an operation answers at and the app that answers it. THE FILE MAY ONLY SHRINK.
// A regeneration whose document carries a pair the file does not is refused,
// naming the pair: a new address under some other capability's name is either a
// new capability (then it is a new app, HIP-0139 §1) or a misfile (then it goes
// under /v1/<app>). Adding a line is a hand edit, reviewed beside the route that
// made it necessary. A pair that stops appearing leaves the file in the same
// regeneration, so the file cannot describe a document nobody has.
//
// Three address families are exempt, each fixed by a protocol the cloud
// implements rather than by us (HIP-0139 §3.2): /.well-known (RFC 8615, at the root
// and under an organization's issuer, /{org}/.well-known), the
// vendor-compatible wire served by ai, and /v1/admin/<app> — the operator's view
// of <app>, served by <app>.

// Wire is the vendor-compatible vocabulary: the first segments every OpenAI and
// Anthropic SDK hard-codes, and the Decisions API's /v1/decisions. They are ai's
// addresses by standard, and only ai's.
var Wire = map[string]bool{
	"chat": true, "completions": true, "embeddings": true, "messages": true,
	"models": true, "images": true, "audio": true, "videos": true,
	"music": true, "foley": true, "3d": true, "frame": true, "frames": true,
	"responses": true, "threads": true, "rerank": true, "decisions": true,
}

// Misfiled is the sorted set of "<root> <app>" lines.
type Misfiled []string

// Misfile measures a document: every (root, app) pair HIP-0139 §3 does not
// allow, one line each, sorted.
func Misfile(d *spec.Document) Misfiled {
	seen := map[string]bool{}
	for path, item := range d.Paths {
		for _, op := range item {
			if r, bad := misfiled(path, op.App); bad {
				seen[r+" "+op.App] = true
			}
		}
	}
	out := make(Misfiled, 0, len(seen))
	for l := range seen {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

// root is the address an operation is filed under: /v1/<segment> inside the
// contract's namespace, /<segment> outside it. A parameter or a wildcard in
// first position is the bare namespace — /v1/{id} is filed at /v1.
func root(path string) string {
	if rest, ok := strings.CutPrefix(path, "/v1/"); ok {
		seg, _, _ := strings.Cut(rest, "/")
		if seg == "" || strings.ContainsAny(seg, ":*{}") {
			return "/v1"
		}
		return "/v1/" + seg
	}
	seg, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return "/" + seg
}

// misfiled is the rule, asked of one operation: the root it is filed under, and
// whether that root is a defect.
func misfiled(path, app string) (string, bool) {
	r := root(path)
	switch {
	case app == "":
		return r, false // the compose stamps every operation; nothing to compare
	case r == "/v1/"+app || protocol(path, app):
		return r, false
	case r == "/v1/admin" && second(path) == app:
		return r, false
	case (app == "tax" || app == "treasury") && r == "/v1/finance" && second(path) == app:
		// Both are sub-resources of finance, each served over its own store.
		return r, false
	case (app == "social" || app == "post") && (r == "/v1/channel" || r == "/v1/post"):
		// /v1/channel and /v1/post are the two domain nouns over social's single
		// store, scheduler, and publisher (HIP-0139 §7.2), served by the post plugin.
		return r, false
	case app == "flow" && (r == "/v1/flows" || r == "/v1/cron" || r == "/v1/workflow" || (r == "/v1/admin" && second(path) == "workflow")):
		// /v1/flows, /v1/cron, /v1/workflow, and /v1/admin/workflow/* live in the unified flow app (hanzoai/tasks).
		return r, false
	case app == "pubsub" && r == "/v1/mq":
		// /v1/mq is the folded JetStream HTTP admin surface inside pubsub (kept
		// for existing callers and https://api.hanzo.ai/v1/mq/health checks).
		return r, false
	case app == "cloudflare" && r == "/v1/edge":
		// A downstream app serving /v1/edge/cloudflare.
		return r, false
	case app == "notify" && (r == "/v1/email" || r == "/v1/tel"):
		// /v1/email and /v1/tel are folded into notify (Wave 2).
		return r, false
	case app == "auto" && (r == "/v1/autopilot" || r == "/v1/inbox"):
		// /v1/autopilot (flows, routines, rules) and /v1/inbox (Unified Inbox, HIP-1452) are
		// canonical resource planes hosted by auto over its single store.
		return r, false
	case app == "compute" && (r == "/v1/gpus" || r == "/v1/devices" || r == "/v1/link" || r == "/v1/node"):
		// /v1/gpus, /v1/devices, /v1/link, and /v1/node are folded into compute.
		return r, false
	case app == "science" && (r == "/v1/benchmark" || r == "/v1/eval" || r == "/v1/experiment" || r == "/v1/leaderboard" || (r == "/v1/admin" && second(path) == "leaderboard") || r == "/v1/zoo"):
		// /v1/benchmark, /v1/eval, /v1/experiment, /v1/leaderboard, /v1/admin/leaderboard, and /v1/zoo are folded into science (Wave 3).
		return r, false
	case app == "security" && (r == "/v1/cyber" || r == "/v1/compliance" || r == "/v1/trust" || r == "/v1/sbom"):
		// /v1/cyber, /v1/compliance, /v1/trust, and /v1/sbom are folded into security (Wave 3).
		return r, false
	case app == "search" && (r == "/v1/seo" || r == "/v1/taxonomy" || r == "/v1/catalog" || r == "/v1/ask"):
		// /v1/seo, /v1/taxonomy, /v1/catalog, and /v1/ask are folded into search (Wave 3).
		return r, false
	case app == "code" && (r == "/v1/lsp" || r == "/v1/review"):
		// /v1/lsp and /v1/review are folded into code (Wave 3).
		return r, false
	case r == "/v1/ai" && (app == "engine" || app == "ml" || app == "prompt"):
		// The engine, model-serving and prompt planes are addressed under ai.
		return r, false
	case app == "platform" && r == "/v1/serve":
		// /v1/serve is the canonical language-agnostic project serve verb hosted alongside /v1/build inside platform.
		return r, false
	case app == "exec" && r == "/v1/test":
		// /v1/test is the canonical language-agnostic test verb hosted alongside /v1/exec inside exec.
		return r, false
	}
	return r, true
}

// protocol reports an address a protocol fixes rather than the capability's
// name (HIP-0139 §3.2).
func protocol(path, app string) bool {
	switch {
	case strings.HasPrefix(path, "/.well-known/"):
		return true
	case orgWellKnown(path):
		// An organization's issuer is `<origin>/<org>`, and OIDC discovery (RFC 8414)
		// puts its documents under it, served by iam.
		return true
	case app == "ai":
		return Wire[strings.TrimPrefix(root(path), "/v1/")]
	}
	// The host's own endpoints: the document, the MCP server and the index.
	return app == "openapi" && Host(path)
}

// second is a path's second segment under /v1/, "" when there is none.
// orgWellKnown reports whether path is /{org}/.well-known/...: an organization's
// issuer-relative discovery address.
func orgWellKnown(path string) bool {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	return len(segs) > 2 && strings.HasPrefix(segs[0], "{") && segs[1] == ".well-known"
}

func second(path string) string {
	rest, _ := strings.CutPrefix(path, "/v1/")
	_, tail, _ := strings.Cut(rest, "/")
	seg, _, _ := strings.Cut(tail, "/")
	return seg
}

// ReadMisfiled reads the committed ratchet. Comments and blank lines are not
// entries; an absent file is an empty ratchet, since the first regeneration is
// what writes it.
func ReadMisfiled(path string) (Misfiled, error) {
	return lines(path)
}

// lines reads a ratchet file: one entry per line, # comments, absent is empty.
func lines(path string) ([]string, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	sort.Strings(out)
	return out, sc.Err()
}

// Shrink is the ratchet: the measured set may be a subset of the committed one
// and nothing else. It returns what to commit — the measured set — or refuses,
// naming every pair the document grew.
func (was Misfiled) Shrink(now Misfiled) (Misfiled, error) {
	known := make(map[string]bool, len(was))
	for _, l := range was {
		known[l] = true
	}
	var grew []string
	for _, l := range now {
		if !known[l] {
			grew = append(grew, l)
		}
	}
	if len(grew) > 0 {
		return nil, fmt.Errorf("%d address(es) answered by an app that is not named in them (HIP-0139 §3):\n  %s\n"+
			"A route belongs under /v1/<app>. Fold it there, or — if this is a new capability — make it an app.\n"+
			"If it must ship first, add the line to openapi/misfiled.txt in this commit, with the reason.",
			len(grew), strings.Join(grew, "\n  "))
	}
	return now, nil
}

// Write commits the ratchet. The header is written every time so it cannot
// drift from the rule it describes.
func (m Misfiled) Write(path string) error {
	var b strings.Builder
	b.WriteString(misfiledHeader)
	for _, l := range m {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

const misfiledHeader = `# Addresses answered by an app that is not named in them. THIS FILE MAY ONLY SHRINK.
#
# One line per (address root, app). HIP-0139 §3: every route a capability serves
# is under /v1/<app>; a line here is an address that is not yet, and each is
# closed by fold, split or rename (§7). TestNoOperationIsMisfiled refuses a pair
# this file does not carry and drops a line the document no longer has.
#
# Exempt by rule, never listed: /.well-known/* (RFC 8615), the OpenAI- and
# Anthropic-compatible wire served by ai, and /v1/admin/<app> served by <app>.
`
