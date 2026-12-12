package auto

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// exposeApprovalConsume publishes auto_approval_consume.
func exposeApprovalConsume(o ops) {
	cloud.Plane().Post("/auto/approval/consume", o.consumeApproval,
		zip.WithOperationID(client.AutoApprovalConsume),
		zip.WithSummary("Spend one approved approval on the effect it was decided for, once"))
}

// consumeApproval is the plane op a service calls before it performs an effect an
// approval gates. The org is the validated caller's, never an argument, and an
// approval of another org is 404 exactly like one that does not exist.
//
// The decision is ConsumeApproval's one guarded update; the read before it only
// words the refusal. Refusals: 404 no such approval; 409 not yet approved or
// already consumed; 403 denied, or not bound to this operation, target and digest,
// or made under another policy version; 410 past its expiry.
func (o ops) consumeApproval(ctx context.Context, in *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
	org, ok := cloud.Tenant(ctx)
	if !ok || org == "" {
		return nil, zip.ErrForbidden("auto: no org on the call")
	}
	id, op, target, digest := strings.TrimSpace(in.Approval), strings.TrimSpace(in.Operation), strings.TrimSpace(in.Target), strings.TrimSpace(in.Digest)
	if id == "" || op == "" || target == "" || digest == "" {
		return nil, zip.ErrBadRequest("auto: approval, operation, target and digest are required")
	}
	st := o.s.State.store
	now := time.Now().UnixMilli()
	won, err := st.ConsumeApproval(ctx, org, id, op, target, digest, approvalPolicyVersion, now)
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "auto: the approval could not be spent: %v", err)
	}
	a, err := st.Approval(ctx, org, id)
	if errors.Is(err, errNotFound) {
		return nil, zip.ErrNotFound("auto: no such approval")
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "auto: the approval could not be read: %v", err)
	}
	if won {
		return &client.ApprovalConsumeOut{Approval: a.ID, Status: approvalConsumed, DecidedBy: a.DecidedBy}, nil
	}
	switch {
	case a.Status == approvalConsumed:
		return nil, zip.ErrConflict("auto: the approval was already spent")
	case a.Status == approvalDenied:
		return nil, zip.ErrForbidden("auto: the approval was denied")
	case a.Status == approvalExpired || (a.Status != approvalConsumed && now >= a.ExpiresAt):
		return nil, zip.Errorf(http.StatusGone, "auto: the approval has expired")
	case a.Status == approvalPending:
		return nil, zip.ErrConflict("auto: the approval is not decided yet")
	case a.Operation != op || a.Target != target || a.ParamsDigest != digest:
		return nil, zip.ErrForbidden("auto: the approval is not bound to this effect")
	case a.PolicyVersion != approvalPolicyVersion:
		return nil, zip.ErrForbidden("auto: the approval policy changed since it was requested")
	}
	return nil, zip.ErrConflict("auto: the approval cannot be spent")
}
