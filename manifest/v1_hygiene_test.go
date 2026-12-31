package manifest

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Edition classifies every capability registered in manifest.Apps as OSS
// (open-source Hanzo Cloud) or Enterprise (self-service SaaS / operator /
// proprietary hanzo-inc boundary).
type Edition string

const (
	EditionOSS        Edition = "oss"
	EditionEnterprise Edition = "enterprise"
)

// capabilityEdition is the closed OSS vs Enterprise classification for every
// row in manifest.Apps. Adding a capability to manifest.Apps requires an
// explicit classification here; removing one requires deleting its entry here.
var capabilityEdition = map[string]Edition{
	"account":      EditionOSS,
	"ad":           EditionEnterprise,
	"affiliate":    EditionEnterprise,
	"agent":        EditionOSS,
	"ai":           EditionOSS,
	"allowance":    EditionEnterprise,
	"analytics":    EditionOSS,
	"audit":        EditionOSS,
	"author":       EditionEnterprise,
	"authz":        EditionOSS,
	"auto":         EditionOSS,
	"base":         EditionOSS,
	"billing":      EditionEnterprise,
	"blueprint":    EditionOSS,
	"bot":          EditionOSS,
	"campaign":     EditionEnterprise,
	"captable":     EditionOSS,
	"cd":           EditionOSS,
	"ci":           EditionOSS,
	"code":         EditionOSS,
	"commerce":     EditionOSS,
	"company":      EditionOSS,
	"compute":      EditionOSS,
	"content":      EditionOSS,
	"crawl":        EditionOSS,
	"dataroom":     EditionOSS,
	"dataset":      EditionEnterprise,
	"destination":  EditionOSS,
	"dns":          EditionOSS,
	"edge":         EditionOSS,
	"engine":       EditionOSS,
	"entitlement":  EditionEnterprise,
	"environment":  EditionOSS,
	"event":        EditionOSS,
	"exec":         EditionOSS,
	"explorer":     EditionOSS,
	"flag":         EditionOSS,
	"form":         EditionOSS,
	"framework":    EditionOSS,
	"function":     EditionOSS,
	"git":          EditionOSS,
	"graph":        EditionOSS,
	"guide":        EditionOSS,
	"help":         EditionOSS,
	"iam":          EditionOSS,
	"index":        EditionOSS,
	"kms":          EditionOSS,
	"knowledge":    EditionOSS,
	"kv":           EditionOSS,
	"label":        EditionEnterprise,
	"legal":        EditionOSS,
	"library":      EditionOSS,
	"market":       EditionOSS,
	"marketplace":  EditionEnterprise,
	"meet":         EditionOSS,
	"metrics":      EditionOSS,
	"ml":           EditionOSS,
	"network":      EditionOSS,
	"notify":       EditionOSS,
	"o11y":         EditionOSS,
	"patrol":       EditionOSS,
	"platform":     EditionOSS,
	"plugins":      EditionEnterprise,
	"principal":    EditionOSS,
	"project":      EditionOSS,
	"prompt":       EditionOSS,
	"provider":     EditionOSS,
	"provisioning": EditionEnterprise,
	"pubsub":       EditionOSS,
	"reference":    EditionEnterprise,
	"referral":     EditionEnterprise,
	"registry":     EditionOSS,
	"research":     EditionOSS,
	"resp":         EditionOSS,
	"reward":       EditionEnterprise,
	"rlvr":         EditionOSS,
	"s3":           EditionOSS,
	"sandbox":      EditionOSS,
	"science":      EditionEnterprise,
	"search":       EditionOSS,
	"security":     EditionOSS,
	"settings":     EditionOSS,
	"skills":       EditionOSS,
	"social":       EditionOSS,
	"post":         EditionOSS,
	"space":        EditionOSS,
	"studio":       EditionOSS,
	"sync":         EditionOSS,
	"task":         EditionOSS,
	"tax":          EditionOSS,
	"team":         EditionOSS,
	"template":     EditionOSS,
	"tool":         EditionOSS,
	"train":        EditionOSS,
	"translate":    EditionOSS,
	"transport":    EditionOSS,
	"treasury":     EditionOSS,
	"triage":       EditionEnterprise,
	"usage":        EditionEnterprise,
	"validator":    EditionOSS,
	"wallet":       EditionOSS,
	"webhook":      EditionOSS,
	"websearch":    EditionOSS,
	"flow":         EditionOSS,
	"world":        EditionOSS,
	"x402":         EditionOSS,
}

// legacyCompoundCapabilities is a shrink-only ledger of pre-existing compound
// capability names. New capabilities must be single-word, non-compound nouns.
var legacyCompoundCapabilities = map[string]bool{
	"captable":    true,
	"dataroom":    true,
	"marketplace": true,
	"pubsub":      true,
	"websearch":   true,
}

// forbiddenCompoundSuffixes blocks new compound capability names such as
// "gatewaysvc", "userservice", "taskmanager", or "docstore".
var forbiddenCompoundSuffixes = []string{
	"svc", "service", "manager", "handler", "controller",
	"server", "client", "worker", "room", "table", "place",
	"store", "db",
}

// verifiedNonPasswordLoginPaths is the closed allowlist of /login paths outside
// /v1/iam/ that have been audited and confirmed to hold zero bespoke password
// or session handling:
//   - /v1/cd/login:       IAM OAuth 2.0 PKCE authorize redirect for cd.hanzo.ai
//   - /v1/kms/auth/login: stateless client_credentials relay to IAM /v1/iam/oauth/token
//   - /v1/o11y/login:     GET 401 JSON error landing page for failed IAM OAuth callbacks
var verifiedNonPasswordLoginPaths = map[string]string{
	"/v1/cd/login":       "cd",
	"/v1/kms/auth/login": "kms",
	"/v1/o11y/login":     "o11y",
}

var (
	cleanSegmentRE = regexp.MustCompile(`^[a-z][a-z0-9]*$`)
	loginSegmentRE = regexp.MustCompile(`(^|/)login($|/)`)
)

type hygieneSpecDoc struct {
	Paths map[string]json.RawMessage `json:"paths"`
}

func loadPluginOpenAPIPaths(t *testing.T) map[string][]string {
	t.Helper()
	out := make(map[string][]string, len(Apps))
	loaded := 0
	for _, a := range Apps {
		if a.Coresident {
			continue
		}
		p := filepath.Join("..", "plugin", a.Name, "openapi.json")
		raw, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && a.Wire != 0 {
				continue // wire-only protocol adapter with no HTTP OpenAPI subset
			}
			t.Fatalf("read %s: %v", p, err)
		}
		var doc hygieneSpecDoc
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		paths := make([]string, 0, len(doc.Paths))
		for k := range doc.Paths {
			paths = append(paths, k)
		}
		sort.Strings(paths)
		out[a.Name] = paths
		loaded++
	}
	if loaded < 90 {
		t.Fatalf("loaded only %d plugin OpenAPI specs — hygiene gate cannot pass vacuously", loaded)
	}
	return out
}

func hasForbiddenPrefix(path string) bool {
	low := strings.ToLower(path)
	return low == "/api" || strings.HasPrefix(low, "/api/") ||
		low == "/ext" || strings.HasPrefix(low, "/ext/") ||
		strings.Contains(low, "/api/") || strings.Contains(low, "/ext/")
}

// TestV1HygieneNoForbiddenPrefixes enforces the Hanzo endpoint law: zero /api/
// or /ext/ route prefixes anywhere in manifest.Apps or registered OpenAPI specs.
func TestV1HygieneNoForbiddenPrefixes(t *testing.T) {
	for _, a := range Apps {
		for _, p := range a.Prefixes {
			if hasForbiddenPrefix(p) {
				t.Errorf("manifest app %q declares forbidden /api/ or /ext/ prefix %q", a.Name, p)
			}
		}
	}
	for app, paths := range loadPluginOpenAPIPaths(t) {
		for _, p := range paths {
			if hasForbiddenPrefix(p) {
				t.Errorf("plugin/%s publishes forbidden /api/ or /ext/ path %q", app, p)
			}
		}
	}
}

// TestV1HygieneNoDocDBOrMongo enforces "No mongo/docdb" and ensures retired
// /v1/git/keys* tombstones never reappear in registered specs or manifest rows.
func TestV1HygieneNoDocDBOrMongo(t *testing.T) {
	for _, a := range Apps {
		lowName := strings.ToLower(a.Name)
		if strings.Contains(lowName, "docdb") || strings.Contains(lowName, "mongo") {
			t.Errorf("manifest app %q violates no-mongo/docdb rule", a.Name)
		}
		for _, p := range a.Prefixes {
			low := strings.ToLower(p)
			if strings.Contains(low, "docdb") || strings.Contains(low, "mongo") {
				t.Errorf("manifest app %q declares forbidden mongo/docdb prefix %q", a.Name, p)
			}
		}
	}
	for app, paths := range loadPluginOpenAPIPaths(t) {
		for _, p := range paths {
			low := strings.ToLower(p)
			if strings.Contains(low, "docdb") || strings.Contains(low, "mongo") {
				t.Errorf("plugin/%s publishes forbidden mongo/docdb route %q", app, p)
			}
			if low == "/v1/git/keys" || strings.HasPrefix(low, "/v1/git/keys/") {
				t.Errorf("plugin/%s publishes retired /v1/git/keys zombie route %q (use /v1/iam/ssh/ca)", app, p)
			}
		}
	}
}

// TestV1HygieneNoBespokeLoginOutsideIAM enforces that Hanzo IAM owns all
// authentication: no bespoke /login password or session auth routes may exist
// outside /v1/iam/.
func TestV1HygieneNoBespokeLoginOutsideIAM(t *testing.T) {
	seenAllowed := make(map[string]bool, len(verifiedNonPasswordLoginPaths))
	for app, paths := range loadPluginOpenAPIPaths(t) {
		for _, p := range paths {
			if strings.HasPrefix(p, "/v1/iam/") || p == "/v1/iam" {
				continue
			}
			if !loginSegmentRE.MatchString(strings.ToLower(p)) {
				continue
			}
			if owner, ok := verifiedNonPasswordLoginPaths[p]; ok && owner == app {
				seenAllowed[p] = true
				continue
			}
			t.Errorf("plugin/%s publishes unauthorized /login route %q outside /v1/iam/ — IAM owns all auth", app, p)
		}
	}
	for p := range verifiedNonPasswordLoginPaths {
		if !seenAllowed[p] {
			t.Errorf("verifiedNonPasswordLoginPaths names %q which is no longer published — delete it to shrink the allowlist", p)
		}
	}
}

// TestV1HygieneCapabilityNamingAndEdition enforces that every non-compat
// /v1/<ns> capability in manifest.Apps uses clean lowercase non-compound naming
// and carries an explicit OSS vs Enterprise classification.
func TestV1HygieneCapabilityNamingAndEdition(t *testing.T) {
	have := make(map[string]bool, len(Apps))
	for _, a := range Apps {
		have[a.Name] = true
		if !cleanSegmentRE.MatchString(a.Name) {
			t.Errorf("manifest app %q must be clean lowercase alphanumeric (^[a-z][a-z0-9]*$)", a.Name)
		}
		if !legacyCompoundCapabilities[a.Name] {
			for _, suffix := range forbiddenCompoundSuffixes {
				if len(a.Name) > len(suffix) && strings.HasSuffix(a.Name, suffix) {
					t.Errorf("manifest app %q uses compound suffix %q — use a single-word noun", a.Name, suffix)
				}
			}
		}
		ed, ok := capabilityEdition[a.Name]
		if !ok {
			t.Errorf("manifest app %q missing from capabilityEdition — classify explicitly as EditionOSS or EditionEnterprise", a.Name)
		} else if ed != EditionOSS && ed != EditionEnterprise {
			t.Errorf("manifest app %q has invalid edition %q", a.Name, ed)
		}
		for _, p := range a.Prefixes {
			if !strings.HasPrefix(p, "/v1/") {
				continue
			}
			rest := strings.TrimPrefix(p, "/v1/")
			ns, _, _ := strings.Cut(rest, "/")
			if !cleanSegmentRE.MatchString(ns) {
				t.Errorf("manifest app %q prefix %q has non-clean /v1 namespace %q", a.Name, p, ns)
			}
		}
	}
	for name := range capabilityEdition {
		if !have[name] {
			t.Errorf("capabilityEdition names %q which is not in manifest.Apps — remove stale entry", name)
		}
	}
	for name := range legacyCompoundCapabilities {
		if !have[name] {
			t.Errorf("legacyCompoundCapabilities names %q which is gone from manifest.Apps — remove to ratchet down", name)
		}
	}
}
