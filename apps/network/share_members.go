package network

// members.go — whether a person holds a seat in an org, asked of IAM over the plane.
// It is its own file because it names the generated IAM peer (client/iam), whose
// package name is the one sdk/iam also takes, and an import name is per file.

import (
	"context"
	"errors"

	cloudclient "hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/iam"
	"hanzo.ai/cloud/sdk"
)

func memberOfOrg(parent context.Context, org string, subjects []string) bool {
	for _, u := range subjects {
		pctx, cancel := planeCtx(parent, org)
		out, err := iam.IAMMembers(pctx, &cloudclient.Scope{User: u, Any: true})
		cancel()
		if errors.Is(err, cloud.ErrNoPeer) {
			return false
		}
		if err == nil && out != nil && len(out.Memberships) > 0 {
			return true
		}
	}
	return false
}
