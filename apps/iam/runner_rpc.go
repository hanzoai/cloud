// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	sdkiam "hanzo.ai/cloud/sdk/iam"
	"hanzo.ai/iam/pkg/mint"
	"zap-proto.io/zip"
)

// exposeRunner publishes the credential one CI job's runner signs in with. Mount calls it.
func exposeRunner() {
	cloud.Plane().Post("/iam/runner",
		runner,
		zip.WithOperationID(client.IAMRunner),
		zip.WithSummary("The credential one CI job's runner signs in with, for the caller's org"))
}

// runner signs for the org the caller acts for and no other: the input names none. The
// credential lasts as long as the job may, and neither this process nor KMS keeps it.
func runner(ctx context.Context, in *client.RunnerIn) (*client.RunnerOut, error) {
	org := cloud.Who(ctx).Org
	if org == "" {
		return nil, zip.ErrForbidden("runner: no org")
	}
	db := DB()
	if db == nil {
		return nil, fmt.Errorf("runner: identity store not open in the process that owns it")
	}
	// The runner exchanges it at this deployment's issuer, so that is the issuer it names.
	issuer, err := url.Parse(sdkiam.Issuer())
	if err != nil {
		return nil, fmt.Errorf("runner: %w", err)
	}
	credential, err := mint.Runner(ctx, db, org, issuer.Host, time.Duration(in.Seconds)*time.Second)
	if errors.Is(err, mint.ErrNoRunner) {
		return nil, zip.ErrForbidden("runner: " + err.Error())
	}
	if err != nil {
		return nil, fmt.Errorf("runner: %w", err)
	}
	return &client.RunnerOut{Credential: credential}, nil
}
