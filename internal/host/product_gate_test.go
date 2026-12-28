package host_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// ONE NAME, ONE PRODUCT, ONE PLACE.
//
// cloud/apps/<name> is plugin-mode wiring for github.com/hanzoai/<name>: the
// product owns its functionality and ships its own standalone daemon, and the
// app MOUNTS it into the cloud process — the way apps/iam mounts hanzoai/iam.
// When that boundary is only a convention, functionality accretes on the cloud
// side until the app IS the product and the OSS repo is a shell. The root's
// IAM history is the worked example, and apps/team/token — a whole bearer
// authority one directory over from the guards that deleted its twin — is what
// the drift looks like when nobody counts.
//
// So the boundary counts itself. Every app either mounts its product or holds
// a pin below naming which kind of debt it is, and the lists only ratchet
// DOWN: wiring an app means deleting its pin, and a new app either arrives
// mounted or arrives with a pin somebody wrote on purpose.
//
// The buckets record what existed in the working set when each pin was
// written. A same-named repo is not proof of the same product, so an entry is
// re-verified at its migration, never trusted from here.

// mismatched apps mount a real product that carries ANOTHER name. The rule
// wants the names equal, so each entry is a rename decision owed at migration
// — one of the two names gives way — not a settled state.
var mismatched = map[string]string{
	"deploy": "cd", // gitops delivery — the product repo is hanzoai/cd (Hanzo CD)
}

// unwired apps have an upstream repo to mount and do not mount it yet: the
// functionality is (at least partly) duplicated on the cloud side. The worst
// bucket, and the front of the migration worklist.
var unwired = []string{
	"billing", "bot", "dns",
	"engine", "event", "functions", "git",
	"ml", "network", "platform", "research", "skills",
	"social", "team", "usage", "compute", "world", "studio",
}

// unextracted apps have no upstream repo at all: the functionality lives only
// here. At migration each either becomes hanzoai/<name> with the app reduced
// to wiring, or proves it is cloud's own machinery that belongs below apps/ —
// either way the pin comes off.
var unextracted = []string{
	"blueprint", "captable", "dataroom", "edge", "esign", "science", "template",
	"ad", "affiliate", "agents", "allowance",
	// analytics is cloud's own read plane over the shared analytics warehouse
	// (HIP-1405), mounted by admin, which owns /v1/analytics in manifest.Apps.
	// No hanzoai/analytics product daemon exists to mount, so the pin is the
	// second branch: this is cloud's machinery until it earns its own product.
	"analytics",
	"auditlog", "author", "auto",
	"campaign", "cms",
	// market reads an exchange's public surface and holds no repo of its own yet.
	// The pin says so on purpose: it is unextracted, not forgotten, and it comes
	// off when the functionality moves to hanzoai/market or proves it belongs here.
	"market",
	// library is the one index and store every product files what a person made
	// into (Studio, Chat, Dev, workflows). No hanzoai/library exists to mount yet.
	"library",
	"code", "company", "content",
	"crawl", "crm", "dataset", "graph",
	"destination",
	"entitlement",
	// environment keeps a codebase's install script, start command and the KMS
	// refs of its secrets, which a coding run applies before its agent starts. No
	// hanzoai/environment exists to mount; the store is a per-org table beside
	// the coding runs that read it, so the decision it owes is likelier the second
	// branch: cloud's own machinery for its sandbox, not a product with a daemon.
	"environment",
	"exec",
	"explorer", "guide",
	"help", "index", "knowledge",
	// kv is the key-value endpoint. The STORE is hanzoai/pubsub's — one embedded
	// JetStream node, reached through apps/pubsub — so nothing here duplicates a
	// product; what lives here is the tenant-scoped endpoint onto it, and no
	// hanzoai/kv exists to mount. Of the two branches this bucket names, the
	// second is the likelier: an endpoint that qualifies bucket names by org and
	// translates the plane's refusals is cloud's own machinery, not a forkable
	// product with a daemon of its own.
	"kv",
	"label",
	"legal", "marketplace", "meet",
	// patrol watches an estate — sites, units, tours, incidents. It owns no store:
	// every document is a framework DocType in module "patrol", and what lives here
	// is the operational surface that generic plane cannot serve. No hanzoai/patrol
	// exists to mount. The decision it owes is the first branch — guarding an
	// estate is a product somebody would run on its own, not cloud's machinery.
	"patrol",
	"plugin",
	// principals holds an org as an economic principal: who it is, what it may pay
	// and which agents answer to it, each decision on cloud's audit trail. It
	// imports only hanzoai/cloud, and no hanzoai/principals exists to mount, so the
	// functionality lives here and nowhere else.
	"principals",
	"projects", "prompt", "provider", "provisioning", "reference",
	"referral", "registry", "s3", "sandbox", "search", "security", "space",
	"settings",
	"sites",
	"sync",
	// tax holds each org's tax profile and W-9 file: identity, consent, the signed
	// certification (through legal) and payee match results. It imports only
	// hanzoai/cloud, and no hanzoai/tax exists to mount, so the functionality lives
	// here and nowhere else.
	"tax",
	"task", "tools",
	// train schedules jobs onto an org's linked machines and relays clients to the
	// engine. No hanzoai/train exists to mount; the trainers it drives live in
	// hanzo-inc/kai and hanzoai/engine.
	"train",
	"translate", "transport",
	// triage turns this platform's own error stream into issues, runs and merges
	// through the event, provider and agents planes. It has no standalone daemon to be.
	"triage",
	"treasury", "validator", "wallet", "webhook", "websearch", "workflow",
	// web3 is the chain-access surface. It REPLACES the api/ half of
	// hanzoai/bootnode rather than extracting from it — that half was Python
	// serving four routes, and this is the richer router bootnode's own api-go/
	// already sketched, finished here. So bootnode is not an upstream to mount:
	// what it held is retired, and no hanzoai/web3 exists. The decision this pin
	// owes is the one this bucket names — become hanzoai/web3, or show the chain
	// surface is cloud's own machinery and belongs below apps/.
	// worlds relays the private Sekai alpha runtime through Cloud identity
	// (#467). It holds no weights and no training code, and the runtime it calls
	// is private, so no hanzoai/worlds exists to mount.
	"x402",
}

func TestEveryAppMountsItsProduct(t *testing.T) {
	files := appFiles(t)

	pinned := map[string]string{}
	pin := func(name, list string) {
		if prev, dup := pinned[name]; dup {
			t.Errorf("apps/%s is pinned twice (%s and %s) — one app, one pin", name, prev, list)
			return
		}
		pinned[name] = list
	}
	for _, n := range unwired {
		pin(n, "unwired")
	}
	for _, n := range unextracted {
		pin(n, "unextracted")
	}
	for n := range mismatched {
		pin(n, "mismatched")
	}

	tally := map[string]int{}
	for name, ff := range files {
		imports := map[string]bool{}
		for _, f := range ff {
			for _, imp := range fileImports(t, f) {
				imports[imp] = true
			}
		}
		mountsSelf := mountsProduct(imports, name)
		list, isPinned := pinned[name]

		switch {
		case mountsSelf && isPinned:
			t.Errorf("apps/%s mounts hanzoai/%s — remove it from %s so the pins keep describing "+
				"the code that exists; this list only ratchets down", name, name, list)
		case mountsSelf:
			tally["mounted"]++
		case !isPinned:
			t.Errorf("apps/%s mounts no product and holds no pin.\n"+
				"cloud/apps/<name> is plugin-mode wiring for github.com/hanzoai/<name>: build the "+
				"functionality in the product repo — which keeps its own standalone daemon, so the OSS "+
				"product stays forkable — and mount it here. If the product repo does not exist yet, "+
				"create it; pinning the app instead (unwired / unextracted / mismatched, whichever is "+
				"true) is a decision made on purpose, and the migration owes its removal.", name)
		case list == "mismatched":
			product := mismatched[name]
			if !mountsProduct(imports, product) {
				t.Errorf("apps/%s is pinned as mounting hanzoai/%s and does not import it — "+
					"fix the pin or the app", name, product)
			} else {
				tally[list]++
			}
		default:
			tally[list]++
		}
	}

	for name := range pinned {
		if _, exists := files[name]; !exists {
			t.Errorf("pin for apps/%s, which does not exist — delete the entry", name)
		}
	}

	var parts []string
	for _, k := range []string{"mounted", "mismatched", "unwired", "unextracted"} {
		parts = append(parts, k+" "+strconv.Itoa(tally[k]))
	}
	t.Logf("apps %d: %s", len(files), strings.Join(parts, ", "))
}

// mountsProduct reports whether the import set reaches the product's module:
// hanzo.ai/<product>, or its repository's own path, github.com/hanzoai/<product> for
// an open product and github.com/hanzo-inc/<product> for a private one (zen). The org says who may read the product, not whether
// the app mounts it.
func mountsProduct(imports map[string]bool, product string) bool {
	for _, org := range []string{"hanzo.ai/", "github.com/hanzoai/", "github.com/hanzo-inc/"} {
		root := org + product
		if imports[root] {
			return true
		}
		for imp := range imports {
			if strings.HasPrefix(imp, root+"/") && !shared[imp] {
				return true
			}
		}
	}
	return false
}

// shared are modules that live inside a product's repository and are not the
// product: a protocol's own type definitions, imported by both ends so there is
// one definition rather than a server copy and a client copy that drift.
// Importing one says the app SPEAKS the protocol, which is the opposite of
// mounting the implementation behind it.
var shared = map[string]bool{
	// The runner protocol: the values a runner daemon and a control plane
	// exchange. A stdlib-only leaf with its own go.mod, imported by the runner
	// client and by both servers that answer it.
}

// appFiles maps each app (immediate directory of apps/) to its non-test Go
// files, recursively, skipping testdata and hidden/underscore directories.
func appFiles(t *testing.T) map[string][]string {
	t.Helper()
	entries, err := os.ReadDir("apps")
	if err != nil {
		t.Fatalf("read apps/: %v", err)
	}
	files := map[string][]string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		files[name] = nil
		err := filepath.WalkDir(filepath.Join("apps", name), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") || strings.HasPrefix(d.Name(), "_") {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
				files[name] = append(files[name], filepath.ToSlash(path))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk apps/%s: %v", name, err)
		}
		sort.Strings(files[name])
	}
	return files
}

// fileImports parses just the import block of one file.
func fileImports(t *testing.T, path string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
	if err != nil {
		t.Errorf("parse %s: %v", path, err)
		return nil
	}
	var out []string
	for _, spec := range f.Imports {
		imp, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Errorf("%s: import %s: %v", path, spec.Path.Value, err)
			continue
		}
		out = append(out, imp)
	}
	return out
}
