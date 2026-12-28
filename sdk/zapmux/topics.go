// Copyright © 2026 Hanzo AI. MIT License.

package zapmux

import (
	"net/http"
	"os"
	"strings"
)

const (
	// TopicZooPublic is the canonical public-safe Zoo live event topic (sanitized,
	// zero private/Zen 8 records, zero internal hostnames). Readable over /v1/zap
	// and /v1/ws without authentication, or via bus-qualified "t-<org>-zoo.public".
	TopicZooPublic = "zoo.public"

	// TopicZooPrivate is the canonical org/SuperAdmin-authorized Zoo live event
	// topic carrying full internal detail (Zen 8, node names, agent heartbeats).
	// Strictly requires a validated IAM bearer for the target org or SuperAdmin.
	TopicZooPrivate = "zoo.private"
)

func defaultZooPublicOrg() string {
	if v := strings.TrimSpace(os.Getenv("ZOO_PUBLIC_ORG")); v != "" {
		return v
	}
	return "hanzo"
}

// AllowsOrg reports whether an authenticated session may subscribe to private
// events for targetOrg (SuperAdmin owner=="admin", home org, or org membership).
func (s *Session) AllowsOrg(targetOrg string) bool {
	if s == nil || s.PublicOnly || targetOrg == "" {
		return false
	}
	if s.Who.Super || strings.EqualFold(s.Org, targetOrg) {
		return true
	}
	for _, m := range s.Who.Orgs {
		if strings.EqualFold(strings.TrimSpace(m.Org), targetOrg) {
			return true
		}
	}
	return false
}

func isCleanOrgToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// parseZooSubject recognizes both bare Zoo topics ("zoo.public", "zoo.private")
// and physical sdk/bus subjects ("t-<org>-zoo.public", "t-<org>-zoo.private").
func parseZooSubject(raw string) (org, canonical string, isPublic, ok bool) {
	t := strings.TrimSpace(raw)
	switch t {
	case TopicZooPublic:
		return "", TopicZooPublic, true, true
	case TopicZooPrivate:
		return "", TopicZooPrivate, false, true
	}
	if !strings.HasPrefix(t, "t-") {
		return "", "", false, false
	}
	if strings.HasSuffix(t, "-"+TopicZooPublic) {
		candidate := t[2 : len(t)-1-len(TopicZooPublic)]
		if isCleanOrgToken(candidate) {
			return candidate, TopicZooPublic, true, true
		}
	}
	if strings.HasSuffix(t, "-"+TopicZooPrivate) {
		candidate := t[2 : len(t)-1-len(TopicZooPrivate)]
		if isCleanOrgToken(candidate) {
			return candidate, TopicZooPrivate, false, true
		}
	}
	return "", "", false, false
}

// resolveSubscribeTarget maps a client-requested topic/subject into a canonical
// (org, topic) subscription key and enforces public vs org-private capability rules.
func resolveSubscribeTarget(sess *Session, rawTopic string) (org, topic string, status uint32, errMsg string) {
	parsedOrg, canonical, isPublic, isZoo := parseZooSubject(rawTopic)
	if isZoo {
		if isPublic {
			switch {
			case parsedOrg != "":
				org = parsedOrg
			case sess != nil && !sess.PublicOnly && !sess.Who.Super && sess.Org != "":
				org = sess.Org
			default:
				org = defaultZooPublicOrg()
			}
			return org, canonical, http.StatusOK, ""
		}
		// Private Zoo topic strictly requires an authenticated org/SuperAdmin session.
		if sess == nil || sess.PublicOnly {
			return "", "", http.StatusUnauthorized, "IAM bearer required for private topic"
		}
		targetOrg := parsedOrg
		if targetOrg == "" {
			if sess.Who.Super && strings.EqualFold(sess.Org, "admin") {
				targetOrg = defaultZooPublicOrg()
			} else {
				targetOrg = sess.Org
			}
		}
		if !sess.AllowsOrg(targetOrg) {
			return "", "", http.StatusForbidden, "cannot subscribe to private topic for another organization"
		}
		return targetOrg, canonical, http.StatusOK, ""
	}
	if sess == nil || sess.PublicOnly {
		return "", "", http.StatusForbidden, "topic requires authentication"
	}
	return sess.Org, rawTopic, http.StatusOK, ""
}
