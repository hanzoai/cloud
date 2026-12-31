package iam

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"zap-proto.io/zip"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/iam/pkg/schema"
	"hanzo.ai/orm"
)

// exposeOrigins publishes an org's application origins. Mount calls it.
func exposeOrigins() {
	cloud.Plane().Post("/iam/app-origins", appOrigins,
		zip.WithOperationID(client.IAMAppOrigins),
		zip.WithSummary("The web origins the caller's org's applications are registered at"))
}

// appOrigins answers for the caller's org alone.
func appOrigins(ctx context.Context, _ *client.AppOriginsIn) (*client.AppOrigins, error) {
	org := cloud.Who(ctx).Org
	if org == "" {
		return nil, zip.ErrForbidden("app origins: org required")
	}
	db := DB()
	if db == nil {
		return nil, fmt.Errorf("app origins: identity store not open in the process that owns it")
	}
	apps, err := orm.TypedQuery[schema.Application](db).Filter("Organization=", org).GetAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("app origins: %w", err)
	}
	var redirects []string
	for _, a := range apps {
		redirects = append(redirects, a.RedirectUris...)
	}
	return &client.AppOrigins{Origins: originsOf(redirects)}, nil
}

// originsOf is the web origin of each redirect address: https anywhere, http on
// this machine alone. An app's own scheme has no web origin.
func originsOf(redirects []string) []string {
	out := []string{}
	for _, r := range redirects {
		u, err := url.Parse(r)
		if err != nil || u.Host == "" || strings.Contains(u.Host, "*") {
			continue
		}
		local := u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"
		if u.Scheme != "https" && !(u.Scheme == "http" && local) {
			continue
		}
		if o := u.Scheme + "://" + u.Host; !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out
}
