// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"
	"testing"

	"hanzo.ai/cloud/client"
	"zap-proto.io/zip"
)

// A RUNNER'S CREDENTIAL IS SIGNED FOR THE CALLER'S ORG AND NO OTHER: a caller that acts for
// none, for a reserved org or for one IAM does not hold gets nothing, and so does a job of
// no length.
func TestARunnerIsSignedForNoOrgButTheCallers(t *testing.T) {
	rolesStore(t)
	for _, org := range []string{"", "admin", "built-in", "nobody"} {
		ctx := zip.WithCaller(context.Background(), zip.Caller{Org: org})
		if out, err := runner(ctx, &client.RunnerIn{Seconds: 60}); err == nil || out != nil {
			t.Errorf("a caller in %q was signed a runner credential", org)
		}
	}
	ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "agency"})
	if out, err := runner(ctx, &client.RunnerIn{}); err == nil || out != nil {
		t.Error("a job of no length was signed a credential")
	}
}
