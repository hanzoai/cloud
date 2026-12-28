// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package zap

import (
	"net/http"
	"os"
	"strings"

	"hanzo.ai/cloud/sdk/bus"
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

	// TopicAnalyticsEvents is the canonical org/SuperAdmin-authorized real-time
	// analytics KPI snapshot/delta event topic.
	TopicAnalyticsEvents = "analytics.events"

	// TopicWorldEvents is the canonical org-authorized real-time World news
	// refresh event topic.
	TopicWorldEvents = "world.events"

	// TopicTeamEvents is the canonical org-authorized Team live activity event topic.
	TopicTeamEvents = "team.events"

	// TopicWorkflowEvents is the canonical org-authorized Workflow & Flow run
	// lifecycle event topic.
	TopicWorkflowEvents = "workflow.events"

	// TopicWorkflowGPU is the canonical org-authorized Workflow GPU worker wake topic.
	TopicWorkflowGPU = "workflow.gpu"

	// TopicDeployEvents is the canonical org/SuperAdmin-authorized CD application
	// and resource-tree event topic.
	TopicDeployEvents = "deploy.events"

	// TopicAgentsEvents is the canonical org-authorized Agent session and turn
	// event topic.
	TopicAgentsEvents = "agents.events"

	// TopicStudioEvents is the canonical org-authorized Studio run and step
	// event topic.
	TopicStudioEvents = "studio.events"

	// TopicPubsubEvents is the canonical org-authorized Pubsub live message topic.
	TopicPubsubEvents = "pubsub.events"
)

// CanonicalTopicPrefixes enumerates the registered internal Cloud app live
// event topic prefixes served over /v1/zap and /v1/ws.
var CanonicalTopicPrefixes = []string{
	"zoo.",
	"analytics.",
	"world.",
	"team.",
	"workflow.",
	"deploy.",
	"agents.",
	"studio.",
	"pubsub.",
}

// Realtime advertises the unified binary ZAP primary endpoint (/v1/zap) and
// binary WebSocket fallback (/v1/ws) for live event subscriptions.
type Realtime struct {
	// Protocol is always "zap".
	Protocol string `json:"protocol"`
	// Endpoint is the primary binary ZAP HTTP/2 and QUIC WebTransport endpoint ("/v1/zap").
	Endpoint string `json:"endpoint"`
	// WSEndpoint is the binary ZAP WebSocket fallback endpoint ("/v1/ws").
	WSEndpoint string `json:"ws_endpoint"`
	// Subject is the canonical tenant-scoped sdk/bus and ZAP subject ("t-<org>-<topic>").
	Subject string `json:"subject"`
}

// Descriptor returns the canonical Realtime subscription metadata for (org, topic).
func Descriptor(org, topic string) Realtime {
	return Realtime{
		Protocol:   "zap",
		Endpoint:   Path,
		WSEndpoint: WSPath,
		Subject:    bus.Phys(org, topic),
	}
}

// PublishEvent publishes one compact payload onto BOTH the shared sdk/bus
// (bus.Phys(org, topic)) and the default ZAP multiplexer (org, topic).
func PublishEvent(org, topic string, payload []byte) uint64 {
	return Default().PublishEvent(org, topic, payload)
}

// PublishEvent publishes one compact payload onto BOTH sdk/bus (bus.Phys(org, topic))
// and m (org, topic) so /v1/zap, /v1/ws, /v1/sse, and NATS consumers receive the
// exact same event without per-app SSE hubs.
func (m *Mux) PublishEvent(org, topic string, payload []byte) uint64 {
	if org == "" || topic == "" {
		return 0
	}
	_ = bus.Publish(bus.Phys(org, topic), payload)
	return m.Publish(org, topic, payload)
}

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

func hasCanonicalTopicPrefix(topic string) bool {
	for _, p := range CanonicalTopicPrefixes {
		if strings.HasPrefix(topic, p) && len(topic) > len(p) {
			return true
		}
	}
	return false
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
	if !strings.HasPrefix(t, bus.TenantPrefix) {
		return "", "", false, false
	}
	if strings.HasSuffix(t, "-"+TopicZooPublic) {
		candidate := t[len(bus.TenantPrefix) : len(t)-1-len(TopicZooPublic)]
		if isCleanOrgToken(candidate) {
			return candidate, TopicZooPublic, true, true
		}
	}
	if strings.HasSuffix(t, "-"+TopicZooPrivate) {
		candidate := t[len(bus.TenantPrefix) : len(t)-1-len(TopicZooPrivate)]
		if isCleanOrgToken(candidate) {
			return candidate, TopicZooPrivate, false, true
		}
	}
	return "", "", false, false
}

// parsePhysicalTopic recognizes physical sdk/bus subjects ("t-<org>-<topic>")
// whose <topic> starts with a registered canonical internal Cloud app prefix.
// Org tokens contain no dots, so locating the last '-' before the first '.'
// unambiguously splits hyphenated org slugs from canonical topics and subtopics.
func parsePhysicalTopic(raw string) (org, topic string, ok bool) {
	t := strings.TrimSpace(raw)
	if !strings.HasPrefix(t, bus.TenantPrefix) {
		return "", "", false
	}
	rest := t[len(bus.TenantPrefix):]
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 {
		return "", "", false
	}
	sep := strings.LastIndexByte(rest[:dot], '-')
	if sep <= 0 {
		return "", "", false
	}
	candidateOrg := rest[:sep]
	candidateTopic := rest[sep+1:]
	if !isCleanOrgToken(candidateOrg) || !hasCanonicalTopicPrefix(candidateTopic) {
		return "", "", false
	}
	return candidateOrg, candidateTopic, true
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

	// Physical bus subject for any registered canonical internal app topic:
	// "t-<org>-<app>.<subtopic>" strictly enforces Session.AllowsOrg(targetOrg).
	if pOrg, pTopic, ok := parsePhysicalTopic(rawTopic); ok {
		if sess == nil || sess.PublicOnly {
			return "", "", http.StatusUnauthorized, "IAM bearer required for private topic"
		}
		if !sess.AllowsOrg(pOrg) {
			return "", "", http.StatusForbidden, "cannot subscribe to private topic for another organization"
		}
		return pOrg, pTopic, http.StatusOK, ""
	}

	// Bare canonical private topics (e.g. "analytics.events", "team.events") bind to sess.Org.
	trimmed := strings.TrimSpace(rawTopic)
	if hasCanonicalTopicPrefix(trimmed) {
		if sess == nil || sess.PublicOnly {
			return "", "", http.StatusUnauthorized, "IAM bearer required for private topic"
		}
		if !sess.AllowsOrg(sess.Org) {
			return "", "", http.StatusForbidden, "cannot subscribe to private topic for another organization"
		}
		return sess.Org, trimmed, http.StatusOK, ""
	}

	if sess == nil || sess.PublicOnly {
		return "", "", http.StatusForbidden, "topic requires authentication"
	}
	return sess.Org, rawTopic, http.StatusOK, ""
}
