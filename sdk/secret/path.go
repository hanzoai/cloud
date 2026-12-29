package secret

import (
	"errors"
	"strings"
	"unicode/utf8"

	"hanzo.ai/namespace"
)

// ErrMasterKeyMissing identifies an unconfigured KMS master key on either side of the store boundary.
var ErrMasterKeyMissing = errors.New("kms: master key not configured (operator must inject CLOUD_KMS_MASTER_KEY_REF)")

const maxSubpathLen = 253

// OrgPath renders the path an org's secrets live under — /orgs/<slug>, plus any
// sub-segments — and "" for an org that names nothing. It is the ONE spelling of
// that path; integrations, destinations and the reseal inventory ask here rather
// than each concatenating its own.
//
// The org SEGMENT IS DERIVED, not validated. namespace.Sanitize is this estate's
// fold from an identity's org to a name that can key storage, and its answer is
// always [a-z0-9-]: "../../etc/passwd" keys "etc-passwd-3754d6cb3a38e118", so no
// org can name a path outside its own subtree and the tenant boundary holds by
// construction. A clean lowercase label up to 32 characters is returned unchanged,
// which is every real org, so the path is the one it always was.
//
// The empty answer is the refusal, and it agrees with the identity boundary for
// free: OrgHasUnsafeRune is Sanitize's "" under another name, so an org that gets
// no scope at the edge names no store here. Stated as two predicates instead, the
// two drifted — the edge granted a scope to an org 64 characters long or bearing a
// '.', and four subsystems then answered it 403.
func OrgPath(org string, sub ...string) string {
	slug := namespace.Sanitize(org)
	if slug == "" {
		return ""
	}
	var p strings.Builder
	p.WriteString("/orgs/" + slug)
	for _, s := range sub {
		if s = strings.Trim(strings.TrimSpace(s), "/"); s != "" {
			p.WriteString("/" + s)
		}
	}
	return p.String()
}

// ValidSubpath reports whether p is a valid store subpath: '/'-separated
// non-empty segments, none of which is "." or ".." or contains a control char,
// within the length bound. An empty/"/"-only path is valid (the org/collection
// root). Exported so the HTTP subsystem reuses the exact same rule.
func ValidSubpath(p string) bool {
	if len(p) > maxSubpathLen || !utf8.ValidString(p) {
		return false
	}
	p = strings.Trim(p, "/")
	if p == "" {
		return true
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for _, r := range seg {
			if r == 0 || r < 0x20 || r == 0x7f {
				return false
			}
		}
	}
	return true
}
