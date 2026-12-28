// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package commerce

import (
	"context"
	"encoding/json"
	"strings"

	"hanzo.ai/cloud/apps/sites"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/commerce/agentic/seller"
	"hanzo.ai/commerce/models/organization"
)

const storefrontHostsEnv = "CLOUD_STOREFRONT_HOSTS"

// parseStorefrontHostsEnv parses an operator-attested storefront host->org map
// from CLOUD_STOREFRONT_HOSTS. Accepts either a JSON object
// (`{"carbondistrict.ie":"carbon","carbondistrict.co.uk":"carbon"}`) or
// comma-separated `host=org` pairs. Invalid entries are ignored (fail closed).
func parseStorefrontHostsEnv(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string]string{}
	add := func(host, org string) {
		canon := seller.Canonical(host)
		slug := strings.TrimSpace(org)
		if canon == "" || slug == "" || strings.ContainsAny(slug, " /\t\r\n") {
			return
		}
		out[canon] = slug
	}
	if strings.HasPrefix(raw, "{") {
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			for h, o := range m {
				add(h, o)
			}
			return out
		}
	}
	for _, entry := range strings.Split(raw, ",") {
		parts := strings.SplitN(strings.TrimSpace(entry), "=", 2)
		if len(parts) != 2 {
			continue
		}
		add(parts[0], parts[1])
	}
	return out
}

// resolvePublicStorefrontOrgSlug resolves a canonical public storefront host
// to its owning org slug from two strictly platform-verified sources:
//  1. Operator-attested CLOUD_STOREFRONT_HOSTS (if configured).
//  2. The live published-site store (sites.CurrentResolver): `<slug>.<apex>`
//     (e.g. carbon.hanzo.app) or a DNS-verified custom domain (e.g.
//     carbondistrict.ie, carbondistrict.co.uk), strictly requiring
//     site.Status == "live".
//
// Reserved/self API hosts (api.hanzo.ai, console.hanzo.ai, ...) and non-live
// sites never resolve.
func resolvePublicStorefrontOrgSlug(ctx context.Context, host string) (string, error) {
	canon := seller.Canonical(host)
	if canon == "" {
		return "", seller.ErrUnknownHost
	}

	if table := parseStorefrontHostsEnv(env.Or(storefrontHostsEnv, "")); len(table) > 0 {
		if slug, ok := table[canon]; ok && slug != "" {
			return slug, nil
		}
	}

	r := sites.CurrentResolver()
	if r == nil {
		return "", seller.ErrUnknownHost
	}

	brandApex := strings.ToLower(strings.TrimSpace(env.Or("CLOUD_SITES_FIRSTPARTY_APEX", "")))
	brandOrg := strings.ToLower(strings.TrimSpace(env.Or("CLOUD_SITES_FIRSTPARTY_ORG", "")))
	if brandApex != "" && brandOrg != "" {
		if label, under := strings.CutSuffix(canon, "."+brandApex); under {
			if label == "" || strings.Contains(label, ".") || sites.IsReserved(label) {
				return "", seller.ErrUnknownHost
			}
			site, found, err := r.ResolveOrg(ctx, brandOrg, label)
			if err != nil {
				return "", err
			}
			if !found || site.Status != "live" || strings.TrimSpace(site.Org) == "" {
				return "", seller.ErrUnknownHost
			}
			return strings.TrimSpace(site.Org), nil
		}
	}

	apex := strings.ToLower(strings.TrimSpace(env.Or("CLOUD_SITES_APEX", "hanzo.app")))
	if apex != "" {
		if label, under := strings.CutSuffix(canon, "."+apex); under {
			if label == "" || strings.Contains(label, ".") || sites.IsReserved(label) {
				return "", seller.ErrUnknownHost
			}
			site, found, err := r.Resolve(ctx, label)
			if err != nil {
				return "", err
			}
			if !found || site.Status != "live" || strings.TrimSpace(site.Org) == "" {
				return "", seller.ErrUnknownHost
			}
			return strings.TrimSpace(site.Org), nil
		}
	}

	if !strings.Contains(canon, ".") || sites.IsSelfHost(canon) {
		return "", seller.ErrUnknownHost
	}
	site, found, err := r.Resolve(ctx, canon)
	if err != nil {
		return "", err
	}
	if !found || site.Status != "live" || strings.TrimSpace(site.Org) == "" {
		return "", seller.ErrUnknownHost
	}
	return strings.TrimSpace(site.Org), nil
}

// resolvePublicStorefrontOrg maps a verified live storefront host to its
// existing Commerce organization (never auto-creating an org on an unverified
// probe).
func resolvePublicStorefrontOrg(ctx context.Context, host string) (*organization.Organization, error) {
	slug, err := resolvePublicStorefrontOrgSlug(ctx, host)
	if err != nil {
		return nil, err
	}
	org, err := lookupExistingOrg(ctx, slug)
	if err != nil {
		return nil, err
	}
	if org == nil {
		return nil, seller.ErrUnknownHost
	}
	return org, nil
}
