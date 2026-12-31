// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package settings

import (
	"context"
	"strings"

	"hanzo.ai/authz"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/principal"
)

// personal names the products whose document is one person's: each member reads
// and writes their own. Every product not named here is the organization's, which
// an owner or admin writes. A product whose side is unclear stays off this list.
var personal = map[string]bool{
	"feedback": true, // what one person thinks of a surface
	"profile":  true, // one person's full and preferred name
}

// ownDocument is the stored name of the caller's own document for a personal
// product. It holds a "/", which productRE refuses, so no request names another
// person's.
//
// The person is IAM's `<owner>/<name>`, so a session and that person's API key
// reach one document. A key's user id already is that pair; a token's is its
// `sub`, which never holds a "/", beside the owner and name headers.
func ownDocument(ctx context.Context, product string) (string, error) {
	req, ok := cloud.Request(ctx)
	if !ok || !principal.Validated(req) {
		return "", principal.RefusedFrom(ctx)
	}
	person := req.User()
	if !strings.Contains(person, "/") {
		if owner, name := principal.Owner(req), req.Header(authz.HeaderUserName); owner != "" && name != "" {
			person = owner + "/" + name
		}
	}
	return product + "/" + person, nil
}
