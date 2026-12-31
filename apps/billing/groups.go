// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"hanzo.ai/account"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/finance"
	credit "hanzo.ai/cloud/money"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/principal"
	"hanzo.ai/namespace"
	"zap-proto.io/zip"
)

// MaxBillingGroupDepth bounds the nested parent_org billing hierarchy depth
// (root = 0, direct child = 1, ..., max depth = 8).
const (
	MaxBillingGroupDepth = 8

	BillingKindGroup  = "group"
	BillingKindOrg    = "org"
	BillingKindMirror = "mirror"

	maxBillingGroupUsageRows       = 10000
	maxBillingGroupDisplayNameLen  = 128
	maxBillingGroupPayerAccountLen = 128
	maxBillingGroupPaymentRefLen   = 128
)

// BillingGroupOrgSpec configures one child organization or sub-group attached
// under a billing group node.
type BillingGroupOrgSpec struct {
	// Org is the child organization or sub-group slug.
	Org string `json:"org"`
	// Kind is "org" (default), "mirror", or "group" (for nested departments).
	Kind string `json:"kind,omitempty"`
	// DisplayName is an optional display name for the child node.
	DisplayName string `json:"displayName,omitempty"`
	// MonthlyCapCents is the child's monthly spend cap in USD cents (0 = uncapped).
	MonthlyCapCents int64 `json:"monthlyCapCents,omitempty"`
}

// PutBillingGroupIn is the request payload for PUT /v1/billing/groups/:group.
type PutBillingGroupIn struct {
	// Group is the target org/group slug from the path.
	Group string `json:"group" path:"group"`
	// Kind is "group" (default), "org", or "mirror".
	Kind string `json:"kind,omitempty"`
	// ParentOrg optionally attaches this node under an existing parent group/org.
	ParentOrg string `json:"parentOrg,omitempty"`
	// DisplayName is an optional human-readable display name.
	DisplayName string `json:"displayName,omitempty"`
	// PayerAccountID is the unified billing payer account configured on this node.
	PayerAccountID string `json:"payerAccountId,omitempty"`
	// PaymentMethodRef is the payment method reference configured on this node.
	PaymentMethodRef string `json:"paymentMethodRef,omitempty"`
	// SharedCreditCents is the shared credit pool in USD cents configured on this node.
	SharedCreditCents int64 `json:"sharedCreditCents,omitempty"`
	// MonthlyCapCents is this node's monthly spend cap in USD cents (0 = uncapped).
	MonthlyCapCents int64 `json:"monthlyCapCents,omitempty"`
	// Orgs attaches or updates child organizations/sub-groups under this node.
	Orgs []BillingGroupOrgSpec `json:"orgs,omitempty"`
}

// BillingGroupNode is one persisted node in the unified billing_groups tree.
type BillingGroupNode struct {
	// Group is the node slug (1:1 with the Org slug).
	Group string `json:"group"`
	// Kind is "group", "org", or "mirror".
	Kind string `json:"kind"`
	// ParentOrg is the parent group/org slug; empty for a root node.
	ParentOrg string `json:"parentOrg,omitempty"`
	// DisplayName is the node's display name.
	DisplayName string `json:"displayName,omitempty"`
	// PayerAccountID is the payer account configured directly on this node.
	PayerAccountID string `json:"payerAccountId,omitempty"`
	// PaymentMethodRef is the payment method reference configured on this node.
	PaymentMethodRef string `json:"paymentMethodRef,omitempty"`
	// SharedCreditCents is the shared credit pool in USD cents.
	SharedCreditCents int64 `json:"sharedCreditCents"`
	// MonthlyCapCents is the monthly spend cap in USD cents (0 = uncapped).
	MonthlyCapCents int64 `json:"monthlyCapCents"`
	// OwnerSubject is the subject that owns this billing group configuration.
	OwnerSubject string `json:"ownerSubject,omitempty"`
	// UpdatedAt is the RFC3339 last-update timestamp.
	UpdatedAt string `json:"updatedAt"`
	// Orgs lists direct child organizations attached to this node.
	Orgs []BillingGroupOrgSpec `json:"orgs"`
}

// BillingGroupRef identifies one billing group node by path parameter.
type BillingGroupRef struct {
	// Group is the target billing group/org slug from the path.
	Group string `json:"group" path:"group"`
}

// BillingGroupNodeSummary is one node's line-item rollup inside a billing group summary.
type BillingGroupNodeSummary struct {
	// Org is this node's slug.
	Org string `json:"org"`
	// Kind is "group", "org", or "mirror".
	Kind string `json:"kind"`
	// ParentOrg is this node's parent slug (empty for a tree root).
	ParentOrg string `json:"parentOrg,omitempty"`
	// Depth is this node's depth relative to the queried group (queried node = 0).
	Depth int `json:"depth"`
	// SelfSpendCents is usage metered directly on this org in whole USD cents.
	SelfSpendCents int64 `json:"selfSpendCents"`
	// SpendCents is the rolled-up spend across this node and all its descendants in USD cents.
	SpendCents int64 `json:"spendCents"`
	// SpendUSD is the exact rolled-up decimal USD spend across this node and its descendants.
	SpendUSD string `json:"spendUsd"`
	// MonthlyCapCents is this node's monthly spend cap in USD cents (0 = uncapped).
	MonthlyCapCents int64 `json:"monthlyCapCents"`
	// CapExceeded is true when MonthlyCapCents > 0 and exact rolled-up USD spend exceeds MonthlyCapCents.
	CapExceeded bool `json:"capExceeded"`
	// SelfReceiptCount is the count of exact-once usage rows metered directly on this org.
	SelfReceiptCount int `json:"selfReceiptCount"`
	// ReceiptCount is the total exact-once usage count across this node and its descendants.
	ReceiptCount int `json:"receiptCount"`
}

// BillingGroupSummaryOut is the consolidated real-time billing rollup across a
// group node and its entire descendant subtree.
type BillingGroupSummaryOut struct {
	// Group is the queried billing group/org slug.
	Group string `json:"group"`
	// Kind is "group", "org", or "mirror".
	Kind string `json:"kind"`
	// ParentOrg is the immediate parent slug; empty when this node is a root.
	ParentOrg string `json:"parentOrg,omitempty"`
	// DisplayName is this node's display name.
	DisplayName string `json:"displayName,omitempty"`
	// PayerAccountID is the effective payer account id resolved for this node.
	PayerAccountID string `json:"payerAccountId,omitempty"`
	// EffectivePayerOrg is the nearest self-or-ancestor slug with a payer configured.
	EffectivePayerOrg string `json:"effectivePayerOrg,omitempty"`
	// EffectivePayerAccountID is the payerAccountId inherited from EffectivePayerOrg.
	EffectivePayerAccountID string `json:"effectivePayerAccountId,omitempty"`
	// PaymentMethodRef is the effective payment method reference.
	PaymentMethodRef string `json:"paymentMethodRef,omitempty"`
	// SharedCreditCents is the shared credit pool in USD cents (local or inherited).
	SharedCreditCents int64 `json:"sharedCreditCents"`
	// RemainingCreditCents is max(0, SharedCreditCents - TotalSpendCents).
	RemainingCreditCents int64 `json:"remainingCreditCents"`
	// MonthlyCapCents is this node's monthly spend cap in USD cents.
	MonthlyCapCents int64 `json:"monthlyCapCents"`
	// CapExceeded is true when this node's own monthly cap is exceeded.
	CapExceeded bool `json:"capExceeded"`
	// AnyCapExceeded is true when this node or any descendant exceeded its monthly cap.
	AnyCapExceeded bool `json:"anyCapExceeded"`
	// TotalSpendCents is the exact rolled-up spend across self and all descendants in USD cents.
	TotalSpendCents int64 `json:"totalSpendCents"`
	// TotalSpendUSD is the exact rolled-up decimal USD spend across self and all descendants.
	TotalSpendUSD string `json:"totalSpendUsd"`
	// TotalReceiptCount is the total exact-once receipt/usage count across self and all descendants.
	TotalReceiptCount int `json:"totalReceiptCount"`
	// Orgs is the deterministic line-item breakdown across self and every descendant node.
	Orgs []BillingGroupNodeSummary `json:"orgs"`
}

// billingGroupStore manages persistent SQLite storage for billing_groups.
type billingGroupStore struct {
	dir string
	mu  sync.Mutex
	db  *sql.DB
}

var (
	billingGroupStoresMu sync.Mutex
	billingGroupStores   []*billingGroupStore
)

func newBillingGroupStore(dir string) *billingGroupStore {
	st := &billingGroupStore{dir: dir}
	billingGroupStoresMu.Lock()
	billingGroupStores = append(billingGroupStores, st)
	billingGroupStoresMu.Unlock()
	return st
}

func closeAllBillingGroupStores() {
	billingGroupStoresMu.Lock()
	stores := billingGroupStores
	billingGroupStores = nil
	billingGroupStoresMu.Unlock()
	for _, st := range stores {
		_ = st.Close()
	}
}

func (s *billingGroupStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

func (s *billingGroupStore) open() (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db, nil
	}
	dir := strings.TrimSpace(s.dir)
	if dir == "" {
		dir = cloud.DataDir()
	}
	if dir == "" {
		return nil, errors.New("billing groups: data directory not configured")
	}
	db, err := cloud.OrgDB(dir, namespace.System(), "billing-groups")
	if err != nil {
		return nil, err
	}
	if err := migrateBillingGroupSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.db = db
	return s.db, nil
}

func migrateBillingGroupSchema(db *sql.DB) error {
	d := dialect.Of(db)
	schema := `
CREATE TABLE IF NOT EXISTS billing_groups (
	group_slug          TEXT PRIMARY KEY,
	kind                TEXT NOT NULL DEFAULT 'group',
	parent_org          TEXT NOT NULL DEFAULT '',
	display_name        TEXT NOT NULL DEFAULT '',
	payer_account_id    TEXT NOT NULL DEFAULT '',
	payment_method_ref  TEXT NOT NULL DEFAULT '',
	shared_credit_cents BIGINT NOT NULL DEFAULT 0,
	monthly_cap_cents   BIGINT NOT NULL DEFAULT 0,
	owner_subject       TEXT NOT NULL DEFAULT '',
	updated_at          TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_billing_groups_parent ON billing_groups(parent_org);
CREATE INDEX IF NOT EXISTS idx_billing_groups_parent_slug ON billing_groups(parent_org, group_slug);
`
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return d.Migrate(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, schema)
		return err
	})
}

// mountGroups registers the unified billing group routes on /v1/billing.
func mountGroups(app cloud.Router, o ops) {
	g := app.Group("/v1/billing")
	g.Put("/groups/:group", o.putBillingGroup,
		zip.WithOperationID("putBillingGroup"),
		zip.WithSummary("Create or update a unified billing group node and its child organizations"),
		zip.WithTags("billing"))
	g.Get("/groups/:group/summary", o.getBillingGroupSummary,
		zip.WithOperationID("getBillingGroupSummary"),
		zip.WithSummary("Get consolidated real-time billing rollup across a group and its entire descendant subtree"),
		zip.WithTags("billing"))
}

type billingActor struct {
	sub        string
	org        string
	isSuper    bool
	isOrgAdmin bool
}

func resolveBillingActor(ctx context.Context) (billingActor, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return billingActor{}, zip.ErrUnauthorized("sign in to access billing groups")
	}
	auth := cloud.AuthorityIn(ctx)
	if !auth.Validated {
		return billingActor{}, zip.ErrUnauthorized("sign in to access billing groups")
	}
	if principal.IsApp(c) || principal.AppFrom(ctx) {
		return billingActor{}, zip.ErrForbidden("machine/application tokens cannot manage organization groups")
	}
	var sub string
	if p, minted := principal.Minted(c); minted {
		if p.Kind == principal.App {
			return billingActor{}, zip.ErrForbidden("machine/application tokens cannot manage organization groups")
		}
		if !p.Stable || strings.TrimSpace(p.User) == "" {
			return billingActor{}, zip.ErrUnauthorized("a stable validated subject is required to access billing groups")
		}
		sub = strings.TrimSpace(p.User)
	} else {
		sub = strings.TrimSpace(c.User())
		if sub == "" {
			return billingActor{}, zip.ErrUnauthorized("sign in to access billing groups")
		}
	}
	org := strings.TrimSpace(c.Org())
	if acting, hasActing := principal.OrgFrom(ctx); hasActing && acting != "" {
		org = strings.TrimSpace(acting)
	}
	// Refuse account.SignupOrg ("hanzo") org-admin elevation.
	isOrgAdmin := auth.OrgAdmin && !strings.EqualFold(org, account.SignupOrg)
	isSuper := auth.Super
	if isSuper {
		if strings.TrimSpace(principal.ActFrom(ctx).Sub) != "" ||
			strings.TrimSpace(cloud.Who(ctx).ActedBy) != "" ||
			strings.TrimSpace(c.Header(zip.HeaderActedBy)) != "" {
			return billingActor{}, zip.ErrForbidden("HIP-0527 §2: impersonated sessions cannot exercise SuperAdmin group authority")
		}
		if !isOrgAdmin && !strings.EqualFold(org, authz.AdminOrg) {
			return billingActor{}, zip.ErrForbidden("HIP-0527 §2: superadmin must enter /v1/iam/assume before operating on tenant orgs")
		}
	}
	return billingActor{
		sub:        sub,
		org:        org,
		isSuper:    isSuper,
		isOrgAdmin: isOrgAdmin,
	}, nil
}

func isReservedBillingSlug(slug string) bool {
	return strings.EqualFold(slug, authz.AdminOrg) ||
		authz.IsHeldOrg(slug) ||
		strings.EqualFold(slug, account.SignupOrg)
}

func validBillingGroupSlug(s string) bool {
	n := len(s)
	if n < 3 || n > 40 {
		return false
	}
	c0, cn := s[0], s[n-1]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= '0' && c0 <= '9')) {
		return false
	}
	if !((cn >= 'a' && cn <= 'z') || (cn >= '0' && cn <= '9')) {
		return false
	}
	for i := 1; i < n-1; i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

func normalizeBillingKind(raw, def string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(raw))
	if k == "" {
		return def, nil
	}
	switch k {
	case BillingKindGroup, BillingKindOrg, BillingKindMirror:
		return k, nil
	default:
		return "", fmt.Errorf("invalid kind %q: must be group, org, or mirror", raw)
	}
}

// PutBillingGroup creates or updates a unified billing group node in the nested
// parent_org billing tree, including optional payer/credit policy and child org
// attachments. Enforces fail-closed RBAC, cycle rejection (409), single-parent
// org uniqueness (409), bare-group protection (409), and MaxBillingGroupDepth
// (400).
func (o ops) putBillingGroup(ctx context.Context, in *PutBillingGroupIn) (*BillingGroupNode, error) {
	if err := cloud.CSRF(ctx); err != nil {
		return nil, err
	}
	actor, err := resolveBillingActor(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("request body is required")
	}
	groupSlug := in.Group
	if !validBillingGroupSlug(groupSlug) {
		return nil, zip.ErrBadRequest("group slug must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
	}
	rawKind := strings.TrimSpace(in.Kind)
	kind, err := normalizeBillingKind(rawKind, BillingKindGroup)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if in.SharedCreditCents < 0 || in.MonthlyCapCents < 0 {
		return nil, zip.ErrBadRequest("sharedCreditCents and monthlyCapCents must be non-negative")
	}
	displayName := strings.TrimSpace(in.DisplayName)
	if len(displayName) > maxBillingGroupDisplayNameLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("displayName exceeds maximum length of %d", maxBillingGroupDisplayNameLen))
	}
	payerAccountID := strings.TrimSpace(in.PayerAccountID)
	if len(payerAccountID) > maxBillingGroupPayerAccountLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("payerAccountId exceeds maximum length of %d", maxBillingGroupPayerAccountLen))
	}
	paymentMethodRef := strings.TrimSpace(in.PaymentMethodRef)
	if len(paymentMethodRef) > maxBillingGroupPaymentRefLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("paymentMethodRef exceeds maximum length of %d", maxBillingGroupPaymentRefLen))
	}
	parentOrg := in.ParentOrg
	if parentOrg != "" {
		if !validBillingGroupSlug(parentOrg) {
			return nil, zip.ErrBadRequest("parentOrg must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
		}
		if parentOrg == groupSlug {
			return nil, zip.ErrConflict("billing group cannot be its own parent")
		}
	}

	// Reserved admin org must never be reparented under any parent, even by SuperAdmin.
	if strings.EqualFold(groupSlug, authz.AdminOrg) && parentOrg != "" {
		return nil, zip.ErrConflict("reserved admin org cannot be reparented")
	}
	if !actor.isSuper {
		if isReservedBillingSlug(groupSlug) || (parentOrg != "" && isReservedBillingSlug(parentOrg)) {
			return nil, zip.ErrForbidden("reserved or held organization slug requires SuperAdmin")
		}
	}

	// Validate child specs up front.
	seenChildren := make(map[string]bool, len(in.Orgs))
	cleanOrgs := make([]BillingGroupOrgSpec, 0, len(in.Orgs))
	for _, spec := range in.Orgs {
		orgSlug := spec.Org
		if !validBillingGroupSlug(orgSlug) {
			return nil, zip.ErrBadRequest("child org slug must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
		}
		if orgSlug == groupSlug {
			return nil, zip.ErrConflict("bare group slug " + groupSlug + " cannot be attached as its own child org")
		}
		if strings.EqualFold(orgSlug, authz.AdminOrg) {
			return nil, zip.ErrConflict("reserved admin org cannot be attached as a child org")
		}
		if !actor.isSuper && isReservedBillingSlug(orgSlug) {
			return nil, zip.ErrForbidden("reserved or held organization slug requires SuperAdmin")
		}
		if seenChildren[orgSlug] {
			return nil, zip.ErrBadRequest("duplicate child org " + orgSlug)
		}
		seenChildren[orgSlug] = true
		if spec.MonthlyCapCents < 0 {
			return nil, zip.ErrBadRequest("monthlyCapCents for " + orgSlug + " must be non-negative")
		}
		cDisplayName := strings.TrimSpace(spec.DisplayName)
		if len(cDisplayName) > maxBillingGroupDisplayNameLen {
			return nil, zip.ErrBadRequest(fmt.Sprintf("displayName for %s exceeds maximum length of %d", orgSlug, maxBillingGroupDisplayNameLen))
		}
		ckind, kerr := normalizeBillingKind(spec.Kind, BillingKindOrg)
		if kerr != nil {
			return nil, zip.ErrBadRequest(kerr.Error())
		}
		cleanOrgs = append(cleanOrgs, BillingGroupOrgSpec{
			Org:             orgSlug,
			Kind:            ckind,
			DisplayName:     cDisplayName,
			MonthlyCapCents: spec.MonthlyCapCents,
		})
	}

	if o.s.State.groups == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "billing groups store unavailable")
	}
	db, err := o.s.State.groups.open()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "billing groups store unavailable")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, exists, err := loadBillingNodeTx(ctx, tx, groupSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup billing group: %v", err)
	}
	ownOrgAdmin := actor.isOrgAdmin && actor.org != "" && !strings.EqualFold(actor.org, account.SignupOrg)
	if !actor.isSuper {
		if exists {
			canUpdateExisting := (existing.OwnerSubject == actor.sub && existing.Kind == BillingKindGroup) ||
				(ownOrgAdmin && groupSlug == actor.org && existing.Kind != BillingKindGroup)
			if !canUpdateExisting {
				return nil, zip.ErrForbidden("not authorized to update billing group " + groupSlug)
			}
		} else {
			if !ownOrgAdmin || groupSlug != actor.org {
				return nil, zip.ErrForbidden("non-SuperAdmin callers may only configure their own authenticated org as org admin")
			}
			if rawKind == "" {
				kind = BillingKindOrg
			} else if kind == BillingKindGroup {
				return nil, zip.ErrForbidden("creating umbrella kind=\"group\" billing nodes requires SuperAdmin")
			}
		}
	}
	if exists {
		if rawKind == "" {
			kind = existing.Kind
		} else if (existing.Kind == BillingKindGroup) != (kind == BillingKindGroup) {
			return nil, zip.ErrConflict("cannot change billing node " + groupSlug + " kind between group and org/mirror")
		}
	}

	// Preserve existing parentOrg when omitted on update, or validate explicit parentOrg.
	effectiveParent := parentOrg
	if effectiveParent == "" && exists {
		effectiveParent = existing.ParentOrg
	}

	if parentOrg != "" {
		parentNode, pExists, err := loadBillingNodeTx(ctx, tx, parentOrg)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "lookup parent billing group: %v", err)
		}
		if !pExists {
			return nil, zip.ErrNotFound("parent billing group " + parentOrg + " not found")
		}
		if !actor.isSuper && parentNode.OwnerSubject != actor.sub {
			return nil, zip.ErrForbidden("not authorized to attach under parent billing group " + parentOrg)
		}
		ancDepth, cycle, err := billingAncestorDepthTx(ctx, tx, parentOrg, groupSlug)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "cycle check: %v", err)
		}
		if cycle {
			return nil, zip.ErrConflict("cycle detected in billing group hierarchy")
		}
		selfHeight := 0
		if exists {
			selfHeight, err = billingMaxSubtreeHeightTx(ctx, tx, groupSlug)
			if err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "subtree depth check: %v", err)
			}
		}
		if ancDepth+1+selfHeight > MaxBillingGroupDepth {
			return nil, zip.ErrBadRequest(fmt.Sprintf("billing group hierarchy depth exceeds maximum of %d", MaxBillingGroupDepth))
		}
	}

	// Compute group's resulting depth from root to validate child attachments.
	groupDepth := 0
	if effectiveParent != "" {
		ancDepth, cycle, err := billingAncestorDepthTx(ctx, tx, effectiveParent, groupSlug)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "compute group depth: %v", err)
		}
		if cycle {
			return nil, zip.ErrConflict("cycle detected in billing group hierarchy")
		}
		groupDepth = ancDepth + 1
	}

	// Validate every child org spec against RBAC, stealing, cycle, bare-group, and depth rules.
	distinctNonGroupOrgs := 0
	for _, spec := range cleanOrgs {
		childNode, cExists, err := loadBillingNodeTx(ctx, tx, spec.Org)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "lookup child billing org: %v", err)
		}
		if cExists {
			if childNode.ParentOrg != "" && childNode.ParentOrg != groupSlug {
				return nil, zip.ErrConflict("org " + spec.Org + " is already bound to billing group " + childNode.ParentOrg)
			}
			if childNode.Kind == BillingKindGroup && spec.Kind != BillingKindGroup {
				return nil, zip.ErrConflict("cannot bind group slug " + spec.Org + " as a repo org; pass kind=\"group\" to nest a sub-group")
			}
			if childNode.Kind != BillingKindGroup && spec.Kind == BillingKindGroup {
				return nil, zip.ErrConflict("cannot change existing " + childNode.Kind + " node " + spec.Org + " kind to group")
			}
		}
		if !actor.isSuper {
			if spec.Kind == BillingKindGroup {
				return nil, zip.ErrForbidden("non-SuperAdmin callers cannot attach kind=\"group\" child billing nodes")
			}
			distinctNonGroupOrgs++
			if distinctNonGroupOrgs > 1 || spec.Org != actor.org || !ownOrgAdmin {
				return nil, zip.ErrForbidden("non-SuperAdmin callers may only attach their own authenticated org as org admin")
			}
		}
		// Cycle check: spec.Org cannot be an ancestor of groupSlug (including effectiveParent).
		if effectiveParent != "" {
			if spec.Org == effectiveParent {
				return nil, zip.ErrConflict("cycle detected: " + spec.Org + " is the parent of " + groupSlug)
			}
			_, cycle, err := billingAncestorDepthTx(ctx, tx, effectiveParent, spec.Org)
			if err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "child cycle check: %v", err)
			}
			if cycle {
				return nil, zip.ErrConflict("cycle detected: " + spec.Org + " is an ancestor of " + groupSlug)
			}
		}
		// Depth check: groupDepth + 1 + maxSubtreeHeight(spec.Org) <= MaxBillingGroupDepth.
		childHeight := 0
		if cExists {
			childHeight, err = billingMaxSubtreeHeightTx(ctx, tx, spec.Org)
			if err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "child depth check: %v", err)
			}
		}
		if groupDepth+1+childHeight > MaxBillingGroupDepth {
			return nil, zip.ErrBadRequest(fmt.Sprintf("billing group hierarchy depth %d exceeds maximum of %d", groupDepth+1+childHeight, MaxBillingGroupDepth))
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	ownerSub := actor.sub
	if exists && existing.OwnerSubject != "" {
		ownerSub = existing.OwnerSubject
	}

	if exists {
		if _, err := tx.ExecContext(ctx, `
UPDATE billing_groups
SET kind = ?, parent_org = ?, display_name = ?, payer_account_id = ?,
    payment_method_ref = ?, shared_credit_cents = ?, monthly_cap_cents = ?,
    owner_subject = ?, updated_at = ?
WHERE group_slug = ?`,
			kind, effectiveParent, displayName,
			payerAccountID, paymentMethodRef,
			in.SharedCreditCents, in.MonthlyCapCents, ownerSub, now, groupSlug,
		); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "update billing group: %v", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO billing_groups (
	group_slug, kind, parent_org, display_name, payer_account_id,
	payment_method_ref, shared_credit_cents, monthly_cap_cents, owner_subject, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			groupSlug, kind, effectiveParent, displayName,
			payerAccountID, paymentMethodRef,
			in.SharedCreditCents, in.MonthlyCapCents, ownerSub, now,
		); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "insert billing group: %v", err)
		}
	}

	for _, spec := range cleanOrgs {
		childNode, cExists, err := loadBillingNodeTx(ctx, tx, spec.Org)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "reload child billing org: %v", err)
		}
		if cExists {
			disp := childNode.DisplayName
			if spec.DisplayName != "" {
				disp = spec.DisplayName
			}
			if _, err := tx.ExecContext(ctx, `
UPDATE billing_groups
SET kind = ?, parent_org = ?, display_name = ?, monthly_cap_cents = ?, updated_at = ?
WHERE group_slug = ?`,
				spec.Kind, groupSlug, disp, spec.MonthlyCapCents, now, spec.Org,
			); err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "update child billing org: %v", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
INSERT INTO billing_groups (
	group_slug, kind, parent_org, display_name, payer_account_id,
	payment_method_ref, shared_credit_cents, monthly_cap_cents, owner_subject, updated_at
) VALUES (?, ?, ?, ?, '', '', 0, ?, ?, ?)`,
				spec.Org, spec.Kind, groupSlug, spec.DisplayName, spec.MonthlyCapCents, ownerSub, now,
			); err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "insert child billing org: %v", err)
			}
		}
	}

	out, err := buildBillingGroupNodeTx(ctx, tx, groupSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load billing group: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "commit billing group: %v", err)
	}
	return out, nil
}

// GetBillingGroupSummary returns the consolidated real-time billing rollup
// across the queried group node and its entire descendant subtree, walking UP
// parent_org to resolve effective payer inheritance and evaluating monthly
// spend caps at every node in the subtree. Fail-closed 403 for callers who are
// neither SuperAdmin nor owner of the group or an ancestor.
func (o ops) getBillingGroupSummary(ctx context.Context, in *BillingGroupRef) (*BillingGroupSummaryOut, error) {
	actor, err := resolveBillingActor(ctx)
	if err != nil {
		return nil, err
	}
	groupSlug := ""
	if in != nil {
		groupSlug = in.Group
	}
	if !validBillingGroupSlug(groupSlug) {
		return nil, zip.ErrBadRequest("group slug must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
	}
	if o.s.State.groups == nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "billing groups store unavailable")
	}
	db, err := o.s.State.groups.open()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "billing groups store unavailable")
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "begin read tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	rootNode, exists, err := loadBillingNodeTx(ctx, tx, groupSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup billing group: %v", err)
	}
	if !exists {
		return nil, zip.ErrNotFound("billing group " + groupSlug + " not found")
	}

	// Load ancestor chain once when needed for authorization and/or payer inheritance.
	// When the caller is SuperAdmin and rootNode already configures payer fields,
	// zero ancestor queries are needed.
	needAncestors := !actor.isSuper ||
		(rootNode.PayerAccountID == "" && rootNode.PaymentMethodRef == "" && rootNode.SharedCreditCents <= 0)
	var chain []BillingGroupNode
	if needAncestors {
		chain, err = loadBillingAncestorChainTx(ctx, tx, rootNode)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "walk billing ancestors: %v", err)
		}
	} else {
		chain = []BillingGroupNode{rootNode}
	}

	if !canReadBillingChain(chain, actor) {
		return nil, zip.ErrForbidden("not authorized to view billing summary for group " + groupSlug)
	}

	// Collect subtree rooted at groupSlug (self + all descendants) with cycle guard & depth bound.
	subtree, err := collectBillingSubtreeFlatTx(ctx, tx, rootNode)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "walk billing subtree: %v", err)
	}

	// Resolve effective payer and shared credit pool from the cached ancestor chain.
	effPayerOrg, effPayerAcct, effPayMethod, effSharedCredit := resolveEffectivePayerFromChain(chain)
	_ = tx.Rollback()

	// Read real metered usage for the current UTC billing month for each
	// non-group org node in the subtree. Umbrella/department group nodes
	// (kind == "group") have allows_repos=false and zero direct org usage;
	// their spend is strictly the rolled-up sum of their org/mirror descendants.
	now := time.Now().UTC()
	startOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	startUnix := startOfMonth.Unix()

	selfAmt := make([]credit.Amount, len(subtree))
	selfCount := make([]int, len(subtree))

	fin := finance.Current()
	var finLister interface {
		ListUsage(context.Context, string, bool, int) ([]finance.UsageRow, error)
	}
	if fin != nil {
		finLister, _ = fin.(interface {
			ListUsage(context.Context, string, bool, int) ([]finance.UsageRow, error)
		})
	}
	if finLister != nil {
		for i := range subtree {
			if subtree[i].node.Kind == BillingKindGroup {
				continue
			}
			amt, cnt, uerr := readFinanceOrgUsageTotals(ctx, finLister, subtree[i].node.Group, startUnix)
			if uerr != nil {
				return nil, zip.Errorf(http.StatusBadGateway, "read usage for org %s: %v", subtree[i].node.Group, uerr)
			}
			selfAmt[i] = amt
			selfCount[i] = cnt
		}
	} else if o.s.State.receipts != nil {
		idxByOrg := make(map[string]int, len(subtree))
		for i := range subtree {
			if subtree[i].node.Kind != BillingKindGroup {
				idxByOrg[subtree[i].node.Group] = i
			}
		}
		if len(idxByOrg) > 0 {
			if uerr := o.s.State.receipts.accumulateUsageTotalsSince(idxByOrg, startUnix, selfAmt, selfCount); uerr != nil {
				return nil, zip.Errorf(http.StatusBadGateway, "read receipt usage for group %s: %v", groupSlug, uerr)
			}
		}
	}

	// Bottom-up subtree aggregation (post-order from deepest nodes to root) so
	// every intermediate department/org node gets its exact subtree total and
	// evaluates its own monthlyCapCents accurately without double-counting.
	// Because subtree is in BFS order, every child i > 0 has parentIdx < i.
	subAmt := make([]credit.Amount, len(subtree))
	subCount := make([]int, len(subtree))
	for i := len(subtree) - 1; i >= 0; i-- {
		subAmt[i] = subAmt[i].Add(selfAmt[i])
		subCount[i] += selfCount[i]
		if p := subtree[i].parentIdx; p >= 0 {
			subAmt[p] = subAmt[p].Add(subAmt[i])
			subCount[p] += subCount[i]
		}
	}

	totalAmt := subAmt[0]
	totalCents := totalAmt.Cents()
	totalCount := subCount[0]

	// Inherit all payer fields atomically from the nearest configured self/ancestor.
	payerAcct := effPayerAcct
	payMethod := effPayMethod
	sharedCredit := effSharedCredit

	// Compute remainingCreditCents safely using exact credit.Amount arithmetic,
	// clamping negative spend at zero and rounding conservatively down so credit
	// remaining is never overstated or subject to int64 overflow.
	spendForCredit := totalAmt
	if spendForCredit.IsNeg() {
		spendForCredit = credit.Zero()
	}
	remAmt := credit.FromCents(sharedCredit).Sub(spendForCredit)
	var remaining int64
	if remAmt.Sign() > 0 {
		remaining = remAmt.CentsDown()
	}

	anyCapExceeded := false
	items := make([]BillingGroupNodeSummary, 0, len(subtree))
	for i := range subtree {
		entry := &subtree[i]
		n := &entry.node
		rolledAmt := subAmt[i]
		rolledCents := rolledAmt.Cents()
		capExceeded := n.MonthlyCapCents > 0 && rolledAmt.Cmp(credit.FromCents(n.MonthlyCapCents)) > 0
		if capExceeded {
			anyCapExceeded = true
		}
		items = append(items, BillingGroupNodeSummary{
			Org:              n.Group,
			Kind:             n.Kind,
			ParentOrg:        n.ParentOrg,
			Depth:            entry.depth,
			SelfSpendCents:   selfAmt[i].Cents(),
			SpendCents:       rolledCents,
			SpendUSD:         rolledAmt.String(),
			MonthlyCapCents:  n.MonthlyCapCents,
			CapExceeded:      capExceeded,
			SelfReceiptCount: selfCount[i],
			ReceiptCount:     subCount[i],
		})
	}

	rootCapExceeded := rootNode.MonthlyCapCents > 0 && totalAmt.Cmp(credit.FromCents(rootNode.MonthlyCapCents)) > 0
	return &BillingGroupSummaryOut{
		Group:                   rootNode.Group,
		Kind:                    rootNode.Kind,
		ParentOrg:               rootNode.ParentOrg,
		DisplayName:             rootNode.DisplayName,
		PayerAccountID:          payerAcct,
		EffectivePayerOrg:       effPayerOrg,
		EffectivePayerAccountID: effPayerAcct,
		PaymentMethodRef:        payMethod,
		SharedCreditCents:       sharedCredit,
		RemainingCreditCents:    remaining,
		MonthlyCapCents:         rootNode.MonthlyCapCents,
		CapExceeded:             rootCapExceeded,
		AnyCapExceeded:          anyCapExceeded,
		TotalSpendCents:         totalCents,
		TotalSpendUSD:           totalAmt.String(),
		TotalReceiptCount:       totalCount,
		Orgs:                    items,
	}, nil
}

func readFinanceOrgUsageTotals(
	ctx context.Context,
	lister interface {
		ListUsage(context.Context, string, bool, int) ([]finance.UsageRow, error)
	},
	org string,
	sinceUnix int64,
) (credit.Amount, int, error) {
	rows, err := lister.ListUsage(ctx, org, false, maxBillingGroupUsageRows)
	if err != nil {
		return credit.Amount{}, 0, err
	}
	var total credit.Amount
	count := 0
	for i := range rows {
		r := &rows[i]
		if sinceUnix > 0 && r.CreatedAt < sinceUnix {
			continue
		}
		if !r.Amount.IsZero() {
			total = total.Add(r.Amount)
		} else if r.Cents != 0 {
			total = total.Add(credit.FromCents(r.Cents))
		}
		count++
	}
	return total, count, nil
}

// readOrgUsageTotals reads exact-once metered usage totals for one org within
// the current UTC billing month (>= sinceUnix) from the persistent co-resident
// finance ledger (bounded to maxBillingGroupUsageRows), falling back to the
// in-process ReceiptLog replay when finance is absent.
func (o ops) readOrgUsageTotals(ctx context.Context, org string, sinceUnix int64) (credit.Amount, int, error) {
	if fin := finance.Current(); fin != nil {
		if lister, ok := fin.(interface {
			ListUsage(context.Context, string, bool, int) ([]finance.UsageRow, error)
		}); ok {
			return readFinanceOrgUsageTotals(ctx, lister, org, sinceUnix)
		}
	}
	if o.s.State.receipts != nil {
		amts := make([]credit.Amount, 1)
		cnts := make([]int, 1)
		if err := o.s.State.receipts.accumulateUsageTotalsSince(map[string]int{org: 0}, sinceUnix, amts, cnts); err != nil {
			return credit.Amount{}, 0, err
		}
		return amts[0], cnts[0], nil
	}
	return credit.Amount{}, 0, nil
}

// ---- SQLite tree helpers ---------------------------------------------------

type billingSubtreeEntry struct {
	node      BillingGroupNode
	depth     int
	parentIdx int
}

func scanBillingNode(sc interface{ Scan(...any) error }) (BillingGroupNode, error) {
	var n BillingGroupNode
	err := sc.Scan(
		&n.Group, &n.Kind, &n.ParentOrg, &n.DisplayName,
		&n.PayerAccountID, &n.PaymentMethodRef, &n.SharedCreditCents,
		&n.MonthlyCapCents, &n.OwnerSubject, &n.UpdatedAt,
	)
	return n, err
}

func loadBillingNodeTx(ctx context.Context, tx *sql.Tx, slug string) (BillingGroupNode, bool, error) {
	row := tx.QueryRowContext(ctx, `
SELECT group_slug, kind, parent_org, display_name,
       payer_account_id, payment_method_ref, shared_credit_cents,
       monthly_cap_cents, owner_subject, updated_at
FROM billing_groups WHERE group_slug = ?`, slug)
	n, err := scanBillingNode(row)
	if errors.Is(err, sql.ErrNoRows) {
		return BillingGroupNode{}, false, nil
	}
	if err != nil {
		return BillingGroupNode{}, false, err
	}
	return n, true, nil
}

func buildBillingGroupNodeTx(ctx context.Context, tx *sql.Tx, slug string) (*BillingGroupNode, error) {
	n, exists, err := loadBillingNodeTx(ctx, tx, slug)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, sql.ErrNoRows
	}
	rows, err := tx.QueryContext(ctx, `
SELECT group_slug, kind, display_name, monthly_cap_cents
FROM billing_groups WHERE parent_org = ? ORDER BY group_slug`, slug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	n.Orgs = []BillingGroupOrgSpec{}
	for rows.Next() {
		var sp BillingGroupOrgSpec
		if err := rows.Scan(&sp.Org, &sp.Kind, &sp.DisplayName, &sp.MonthlyCapCents); err != nil {
			return nil, err
		}
		n.Orgs = append(n.Orgs, sp)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &n, nil
}

func loadBillingAncestorChainTx(ctx context.Context, tx *sql.Tx, start BillingGroupNode) ([]BillingGroupNode, error) {
	if start.ParentOrg == "" {
		return []BillingGroupNode{start}, nil
	}
	rows, err := tx.QueryContext(ctx, `
WITH RECURSIVE anc(group_slug, kind, parent_org, display_name, payer_account_id,
                   payment_method_ref, shared_credit_cents, monthly_cap_cents,
                   owner_subject, updated_at, step, path) AS (
	SELECT group_slug, kind, parent_org, display_name, payer_account_id,
	       payment_method_ref, shared_credit_cents, monthly_cap_cents,
	       owner_subject, updated_at, 1, ',' || group_slug || ','
	FROM billing_groups
	WHERE group_slug = ?
	UNION ALL
	SELECT g.group_slug, g.kind, g.parent_org, g.display_name, g.payer_account_id,
	       g.payment_method_ref, g.shared_credit_cents, g.monthly_cap_cents,
	       g.owner_subject, g.updated_at, a.step + 1, a.path || g.group_slug || ','
	FROM billing_groups g
	JOIN anc a ON g.group_slug = a.parent_org
	WHERE a.parent_org != '' AND a.step < ? AND a.path NOT LIKE '%,' || g.group_slug || ',%'
)
SELECT group_slug, kind, parent_org, display_name, payer_account_id,
       payment_method_ref, shared_credit_cents, monthly_cap_cents,
       owner_subject, updated_at
FROM anc
ORDER BY step`, start.ParentOrg, MaxBillingGroupDepth+2)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chain := make([]BillingGroupNode, 1, 4)
	chain[0] = start
	visited := make(map[string]struct{}, 4)
	visited[start.Group] = struct{}{}
	for rows.Next() {
		n, err := scanBillingNode(rows)
		if err != nil {
			return nil, err
		}
		if _, seen := visited[n.Group]; seen {
			break
		}
		visited[n.Group] = struct{}{}
		chain = append(chain, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return chain, nil
}

func canReadBillingChain(chain []BillingGroupNode, actor billingActor) bool {
	if actor.isSuper {
		return true
	}
	if len(chain) == 0 {
		return false
	}
	ownOrgAdmin := actor.isOrgAdmin && actor.org != "" && !strings.EqualFold(actor.org, account.SignupOrg)
	for i := range chain {
		n := &chain[i]
		if n.OwnerSubject != "" && n.OwnerSubject == actor.sub {
			return true
		}
		if i == 0 && n.Kind != BillingKindGroup && ownOrgAdmin && actor.org == n.Group {
			return true
		}
	}
	return false
}

func resolveEffectivePayerFromChain(chain []BillingGroupNode) (payerOrg, payerAcct, payMethod string, sharedCredit int64) {
	for i := range chain {
		n := &chain[i]
		if n.PayerAccountID != "" || n.PaymentMethodRef != "" || n.SharedCreditCents > 0 {
			return n.Group, n.PayerAccountID, n.PaymentMethodRef, n.SharedCreditCents
		}
	}
	return "", "", "", 0
}

func canReadBillingGroupTx(ctx context.Context, tx *sql.Tx, slug string, actor billingActor) (bool, error) {
	if actor.isSuper {
		return true, nil
	}
	start, exists, err := loadBillingNodeTx(ctx, tx, slug)
	if err != nil || !exists {
		return false, err
	}
	chain, err := loadBillingAncestorChainTx(ctx, tx, start)
	if err != nil {
		return false, err
	}
	return canReadBillingChain(chain, actor), nil
}

func billingAncestorDepthTx(ctx context.Context, tx *sql.Tx, startSlug, targetSlug string) (int, bool, error) {
	visited := make(map[string]struct{}, 4)
	cur := startSlug
	depth := 0
	for cur != "" {
		if targetSlug != "" && cur == targetSlug {
			return depth, true, nil
		}
		if _, seen := visited[cur]; seen {
			return depth, true, nil
		}
		visited[cur] = struct{}{}
		var parent string
		err := tx.QueryRowContext(ctx, `SELECT parent_org FROM billing_groups WHERE group_slug = ?`, cur).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return 0, false, err
		}
		if parent == "" {
			break
		}
		depth++
		if depth > MaxBillingGroupDepth+2 {
			return depth, true, nil
		}
		cur = parent
	}
	return depth, false, nil
}

func billingMaxSubtreeHeightTx(ctx context.Context, tx *sql.Tx, rootSlug string) (int, error) {
	node, exists, err := loadBillingNodeTx(ctx, tx, rootSlug)
	if err != nil || !exists {
		return 0, err
	}
	subtree, err := collectBillingSubtreeFlatTx(ctx, tx, node)
	if err != nil {
		return 0, err
	}
	maxD := 0
	for i := range subtree {
		if subtree[i].depth > maxD {
			maxD = subtree[i].depth
		}
	}
	return maxD, nil
}

func collectBillingSubtreeFlatTx(ctx context.Context, tx *sql.Tx, root BillingGroupNode) ([]billingSubtreeEntry, error) {
	rows, err := tx.QueryContext(ctx, `
WITH RECURSIVE sub(group_slug, kind, parent_org, display_name, payer_account_id,
                   payment_method_ref, shared_credit_cents, monthly_cap_cents,
                   owner_subject, updated_at, depth, path) AS (
	SELECT group_slug, kind, parent_org, display_name, payer_account_id,
	       payment_method_ref, shared_credit_cents, monthly_cap_cents,
	       owner_subject, updated_at, 1, ',' || parent_org || ',' || group_slug || ','
	FROM billing_groups
	WHERE parent_org = ?
	UNION ALL
	SELECT g.group_slug, g.kind, g.parent_org, g.display_name, g.payer_account_id,
	       g.payment_method_ref, g.shared_credit_cents, g.monthly_cap_cents,
	       g.owner_subject, g.updated_at, s.depth + 1, s.path || g.group_slug || ','
	FROM billing_groups g
	JOIN sub s ON g.parent_org = s.group_slug
	WHERE s.depth < ? AND s.path NOT LIKE '%,' || g.group_slug || ',%'
)
SELECT group_slug, kind, parent_org, display_name, payer_account_id,
       payment_method_ref, shared_credit_cents, monthly_cap_cents,
       owner_subject, updated_at
FROM sub
ORDER BY parent_org, group_slug`, root.Group, MaxBillingGroupDepth)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var byParent map[string][]BillingGroupNode
	total := 1
	for rows.Next() {
		n, err := scanBillingNode(rows)
		if err != nil {
			return nil, err
		}
		if byParent == nil {
			byParent = make(map[string][]BillingGroupNode, 8)
		}
		byParent[n.ParentOrg] = append(byParent[n.ParentOrg], n)
		total++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]billingSubtreeEntry, 0, total)
	out = append(out, billingSubtreeEntry{node: root, depth: 0, parentIdx: -1})
	if len(byParent) == 0 {
		return out, nil
	}

	visited := make(map[string]struct{}, total)
	visited[root.Group] = struct{}{}
	for head := 0; head < len(out); head++ {
		cur := out[head]
		if cur.depth >= MaxBillingGroupDepth {
			continue
		}
		for _, ch := range byParent[cur.node.Group] {
			if _, seen := visited[ch.Group]; seen {
				continue
			}
			visited[ch.Group] = struct{}{}
			out = append(out, billingSubtreeEntry{
				node:      ch,
				depth:     cur.depth + 1,
				parentIdx: head,
			})
		}
	}
	return out, nil
}

func collectBillingSubtreeTx(ctx context.Context, tx *sql.Tx, root BillingGroupNode) ([]billingSubtreeEntry, map[string][]string, error) {
	out, err := collectBillingSubtreeFlatTx(ctx, tx, root)
	if err != nil {
		return nil, nil, err
	}
	childrenByParent := make(map[string][]string, len(out))
	for i := 1; i < len(out); i++ {
		p := out[out[i].parentIdx].node.Group
		childrenByParent[p] = append(childrenByParent[p], out[i].node.Group)
	}
	return out, childrenByParent, nil
}

func resolveEffectivePayerTx(ctx context.Context, tx *sql.Tx, startSlug string) (payerOrg, payerAcct, payMethod string, sharedCredit int64, err error) {
	start, exists, err := loadBillingNodeTx(ctx, tx, startSlug)
	if err != nil || !exists {
		return "", "", "", 0, err
	}
	if start.PayerAccountID != "" || start.PaymentMethodRef != "" || start.SharedCreditCents > 0 {
		return start.Group, start.PayerAccountID, start.PaymentMethodRef, start.SharedCreditCents, nil
	}
	chain, err := loadBillingAncestorChainTx(ctx, tx, start)
	if err != nil {
		return "", "", "", 0, err
	}
	payerOrg, payerAcct, payMethod, sharedCredit = resolveEffectivePayerFromChain(chain)
	return payerOrg, payerAcct, payMethod, sharedCredit, nil
}
