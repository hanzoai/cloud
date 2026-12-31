// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package iam

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	haccount "hanzo.ai/account"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/dialect"
	"hanzo.ai/cloud/sdk/principal"
	iamstore "hanzo.ai/iam/pkg/store"
	"hanzo.ai/namespace"
	"zap-proto.io/zip"
)

// Organization group node kinds and admin roles.
//
// A Group is 1:1 an Org: it is a unique parent Org node (kind="group",
// allows_repos=false) in a bounded single-parent tree (parent_org), supporting
// nested departments, subsidiaries, and autonomous agent fleets.
const (
	// MaxGroupDepth is the maximum allowed depth from a root node (depth 0) to
	// any descendant node in the parent_org tree.
	MaxGroupDepth = 8

	// GroupKindGroup is an umbrella/department node that cannot host bare repos.
	GroupKindGroup = "group"
	// GroupKindOrg is a canonical organization node that may host repos/workloads.
	GroupKindOrg = "org"
	// GroupKindMirror is a backwards-compat mirror organization node.
	GroupKindMirror = "mirror"

	// GroupRoleOwner has full administrative authority over a group node.
	GroupRoleOwner = "group_owner"
	// GroupRoleBillingAdmin may update billing policy and spend caps on a group.
	GroupRoleBillingAdmin = "group_billing_admin"
	// GroupRoleSecurityAdmin may manage security/SSO policy on a group.
	GroupRoleSecurityAdmin = "group_security_admin"

	// MembershipRoleCanonical marks a canonical child organization.
	MembershipRoleCanonical = "canonical"
	// MembershipRoleMirror marks a backwards-compat mirror child organization.
	MembershipRoleMirror = "mirror"
	// MembershipRoleGroup marks a nested child group/department node.
	MembershipRoleGroup = "group"

	maxGroupDisplayNameLen      = 128
	maxGroupBillingAccountIDLen = 128
	maxGroupPaymentMethodRefLen = 128
	maxGroupSSOPolicyJSONLen    = 16384
)

// OrgGroup is one node in the unified 1:1 Org/Group hierarchy.
type OrgGroup struct {
	// Slug is the unique lowercase identifier of this org/group node.
	Slug string `json:"slug"`
	// Kind is "group" (umbrella/department, allowsRepos=false), "org", or "mirror".
	Kind string `json:"kind"`
	// AllowsRepos is always false for kind="group" and true for "org"/"mirror".
	AllowsRepos bool `json:"allowsRepos"`
	// ParentOrg is the parent group/org slug; empty for a root node.
	ParentOrg string `json:"parentOrg,omitempty"`
	// DisplayName is the human-readable name of this node.
	DisplayName string `json:"displayName,omitempty"`
	// BillingAccountID is the unified payer account configured on this node.
	BillingAccountID string `json:"billingAccountId,omitempty"`
	// PaymentMethodRef references the payment method attached to this node.
	PaymentMethodRef string `json:"paymentMethodRef,omitempty"`
	// SharedCreditCents is the shared credit pool in USD cents.
	SharedCreditCents int64 `json:"sharedCreditCents"`
	// MonthlyCapCents is the optional monthly spend cap in USD cents (0 = uncapped).
	MonthlyCapCents int64 `json:"monthlyCapCents"`
	// SSOPolicyJSON is the JSON-encoded SSO policy for this node.
	SSOPolicyJSON string `json:"ssoPolicyJson"`
	// CreatedBy is the subject who created this node.
	CreatedBy string `json:"createdBy,omitempty"`
	// CreatedAt is the RFC3339 creation timestamp.
	CreatedAt string `json:"createdAt"`
	// UpdatedAt is the RFC3339 last-update timestamp.
	UpdatedAt string `json:"updatedAt"`
}

// GroupChild describes one direct child org or nested sub-group attached to a parent.
type GroupChild struct {
	// Org is the child org/group slug.
	Org string `json:"org"`
	// Kind is "group", "org", or "mirror".
	Kind string `json:"kind"`
	// AllowsRepos is false for "group" and true for "org"/"mirror".
	AllowsRepos bool `json:"allowsRepos"`
	// Role is the membership role ("canonical", "mirror", or "group").
	Role string `json:"role"`
	// MonthlyCapCents is the child's monthly spend cap in USD cents.
	MonthlyCapCents int64 `json:"monthlyCapCents"`
	// AttachedBy is the subject who attached this child.
	AttachedBy string `json:"attachedBy,omitempty"`
	// AttachedAt is the RFC3339 attachment timestamp.
	AttachedAt string `json:"attachedAt"`
}

// GroupDescendant describes one node in the descendant subtree of a group.
type GroupDescendant struct {
	// Slug is the descendant org/group slug.
	Slug string `json:"slug"`
	// ParentOrg is the immediate parent slug of this descendant.
	ParentOrg string `json:"parentOrg"`
	// Depth is the distance below the queried group (direct child = 1).
	Depth int `json:"depth"`
	// Kind is "group", "org", or "mirror".
	Kind string `json:"kind"`
	// AllowsRepos is false for "group" and true for "org"/"mirror".
	AllowsRepos bool `json:"allowsRepos"`
	// MonthlyCapCents is the descendant's monthly spend cap in USD cents.
	MonthlyCapCents int64 `json:"monthlyCapCents"`
}

// GroupAdmin describes an administrator assignment on a group node.
type GroupAdmin struct {
	// Subject is the IAM subject identifier of the administrator.
	Subject string `json:"subject"`
	// Role is "group_owner", "group_billing_admin", or "group_security_admin".
	Role string `json:"role"`
}

// GroupDetail is the full view of one org/group node, its direct children, full
// descendant subtree, admins, and resolved effective billing payer.
type GroupDetail struct {
	OrgGroup
	// Depth is this node's distance from the tree root (0 for a root node).
	Depth int `json:"depth"`
	// EffectiveBillingOrg is the nearest self-or-ancestor slug with a billing policy.
	EffectiveBillingOrg string `json:"effectiveBillingOrg,omitempty"`
	// EffectiveBillingAccountID is the billingAccountId inherited from EffectiveBillingOrg.
	EffectiveBillingAccountID string `json:"effectiveBillingAccountId,omitempty"`
	// Children lists direct children attached to this node.
	Children []GroupChild `json:"children"`
	// Descendants lists every node in the descendant subtree in deterministic BFS order.
	Descendants []GroupDescendant `json:"descendants"`
	// Admins lists administrator assignments on this node.
	Admins []GroupAdmin `json:"admins"`
}

// GroupListOut is the response of GET /v1/iam/groups.
type GroupListOut struct {
	// Groups are the org/group nodes visible to the caller.
	Groups []OrgGroup `json:"groups"`
	// Count is len(Groups).
	Count int `json:"count"`
}

// CreateGroupIn is the request body for POST /v1/iam/groups.
type CreateGroupIn struct {
	// Slug is the unique lowercase node slug (3..40 chars, [a-z0-9-]).
	Slug string `json:"slug"`
	// Kind is "group" (default), "org", or "mirror". Groups always have allowsRepos=false.
	Kind string `json:"kind,omitempty"`
	// ParentOrg optionally attaches the new node under an existing parent group/org.
	ParentOrg string `json:"parentOrg,omitempty"`
	// DisplayName is an optional human-readable display name.
	DisplayName string `json:"displayName,omitempty"`
	// BillingAccountID is an optional unified payer account identifier.
	BillingAccountID string `json:"billingAccountId,omitempty"`
	// PaymentMethodRef is an optional payment method reference.
	PaymentMethodRef string `json:"paymentMethodRef,omitempty"`
	// SharedCreditCents is an optional shared credit pool in USD cents.
	SharedCreditCents int64 `json:"sharedCreditCents,omitempty"`
	// MonthlyCapCents is an optional monthly spend cap in USD cents.
	MonthlyCapCents int64 `json:"monthlyCapCents,omitempty"`
	// SSOPolicyJSON is an optional JSON-encoded SSO policy (default "{}").
	SSOPolicyJSON string `json:"ssoPolicyJson,omitempty"`
}

// GroupRef addresses a single org/group node by path parameter.
type GroupRef struct {
	// Group is the target group/org slug from the path.
	Group string `json:"group" path:"group"`
}

// AttachGroupOrgIn is the input for POST /v1/iam/groups/:group/orgs.
type AttachGroupOrgIn struct {
	// Group is the parent group/org slug from the path.
	Group string `json:"group" path:"group"`
	// Org is the child organization or sub-group slug to attach.
	Org string `json:"org"`
	// Kind is "org" (default), "mirror", or "group" (to nest a sub-group).
	Kind string `json:"kind,omitempty"`
	// Role is "canonical" (default), "mirror", or "group".
	Role string `json:"role,omitempty"`
	// DisplayName is an optional human-readable display name for a newly attached org.
	DisplayName string `json:"displayName,omitempty"`
	// MonthlyCapCents is an optional monthly spend cap in USD cents for the child.
	MonthlyCapCents int64 `json:"monthlyCapCents,omitempty"`
}

// DetachGroupOrgIn is the input for DELETE /v1/iam/groups/:group/orgs/:org.
type DetachGroupOrgIn struct {
	// Group is the parent group/org slug from the path.
	Group string `json:"group" path:"group"`
	// Org is the child org/group slug to detach from the path.
	Org string `json:"org" path:"org"`
}

// DetachGroupOrgOut is the response of DELETE /v1/iam/groups/:group/orgs/:org.
type DetachGroupOrgOut struct {
	// Group is the parent group/org slug.
	Group string `json:"group"`
	// Org is the detached child slug.
	Org string `json:"org"`
	// Detached is true when the child was detached.
	Detached bool `json:"detached"`
}

// UpdateGroupBillingPolicyIn is the input for PUT /v1/iam/groups/:group/billing-policy.
type UpdateGroupBillingPolicyIn struct {
	// Group is the target group/org slug from the path.
	Group string `json:"group" path:"group"`
	// BillingAccountID sets the unified billing account when non-nil.
	BillingAccountID *string `json:"billingAccountId,omitempty"`
	// PaymentMethodRef sets the payment method reference when non-nil.
	PaymentMethodRef *string `json:"paymentMethodRef,omitempty"`
	// SharedCreditCents sets the shared credit pool in USD cents when non-nil.
	SharedCreditCents *int64 `json:"sharedCreditCents,omitempty"`
	// MonthlyCapCents sets this node's monthly spend cap in USD cents when non-nil.
	MonthlyCapCents *int64 `json:"monthlyCapCents,omitempty"`
	// SSOPolicyJSON sets the JSON-encoded SSO policy when non-nil.
	SSOPolicyJSON *string `json:"ssoPolicyJson,omitempty"`
	// OrgCaps optionally updates monthlyCapCents for descendant orgs in this subtree.
	OrgCaps map[string]int64 `json:"orgCaps,omitempty"`
}

// groupStore manages persistent SQLite storage for the IAM Org/Group tree.
type groupStore struct {
	dir string
	mu  sync.Mutex
	db  *sql.DB
}

var (
	groupStoresMu sync.Mutex
	groupStores   []*groupStore
)

func newGroupStore(dir string) *groupStore {
	st := &groupStore{dir: dir}
	groupStoresMu.Lock()
	groupStores = append(groupStores, st)
	groupStoresMu.Unlock()
	return st
}

func closeAllGroupStores() {
	groupStoresMu.Lock()
	stores := groupStores
	groupStores = nil
	groupStoresMu.Unlock()
	for _, st := range stores {
		_ = st.Close()
	}
}

func (s *groupStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

func (s *groupStore) open() (*sql.DB, error) {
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
		return nil, errors.New("iam groups: data directory not configured")
	}
	db, err := cloud.OrgDB(dir, namespace.System(), "iam-groups")
	if err != nil {
		return nil, err
	}
	if err := migrateGroupSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.db = db
	return s.db, nil
}

func migrateGroupSchema(db *sql.DB) error {
	d := dialect.Of(db)
	schema := `
CREATE TABLE IF NOT EXISTS org_groups (
	slug                TEXT PRIMARY KEY,
	kind                TEXT NOT NULL DEFAULT 'group',
	allows_repos        INTEGER NOT NULL DEFAULT 0,
	parent_org          TEXT NOT NULL DEFAULT '',
	display_name        TEXT NOT NULL DEFAULT '',
	billing_account_id  TEXT NOT NULL DEFAULT '',
	payment_method_ref  TEXT NOT NULL DEFAULT '',
	shared_credit_cents BIGINT NOT NULL DEFAULT 0,
	monthly_cap_cents   BIGINT NOT NULL DEFAULT 0,
	sso_policy_json     TEXT NOT NULL DEFAULT '{}',
	created_by          TEXT NOT NULL DEFAULT '',
	created_at          TEXT NOT NULL,
	updated_at          TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_org_groups_parent ON org_groups(parent_org);
CREATE INDEX IF NOT EXISTS idx_org_groups_parent_slug ON org_groups(parent_org, slug);

CREATE TABLE IF NOT EXISTS org_group_memberships (
	org_slug          TEXT PRIMARY KEY,
	group_slug        TEXT NOT NULL,
	role              TEXT NOT NULL DEFAULT 'canonical',
	monthly_cap_cents BIGINT NOT NULL DEFAULT 0,
	attached_by       TEXT NOT NULL DEFAULT '',
	attached_at       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_org_group_memberships_group ON org_group_memberships(group_slug);

CREATE TABLE IF NOT EXISTS org_group_admins (
	group_slug TEXT NOT NULL,
	subject    TEXT NOT NULL,
	role       TEXT NOT NULL,
	PRIMARY KEY (group_slug, subject)
);
CREATE INDEX IF NOT EXISTS idx_org_group_admins_subject ON org_group_admins(subject);
`
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return d.Migrate(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, schema)
		return err
	})
}

type groupService struct {
	store *groupStore
}

// mountGroups registers the /v1/iam/groups nested org/group endpoints on host.
func mountGroups(host cloud.Router, dir string) {
	svc := &groupService{store: newGroupStore(dir)}
	g := host.Group("/v1/iam")
	g.Post("/groups", svc.createGroup,
		zip.WithOperationID("iamCreateGroup"),
		zip.WithSummary("Create an organization group node in the nested org tree"),
		zip.WithTags("iam"),
		zip.WithStatus(http.StatusCreated))
	g.Get("/groups", svc.listGroups,
		zip.WithOperationID("iamListGroups"),
		zip.WithSummary("List organization groups visible to the caller"),
		zip.WithTags("iam"))
	g.Get("/groups/:group", svc.getGroup,
		zip.WithOperationID("iamGetGroup"),
		zip.WithSummary("Get organization group details, descendant tree, admins, and effective billing org"),
		zip.WithTags("iam"))
	g.Post("/groups/:group/orgs", svc.attachGroupOrg,
		zip.WithOperationID("iamAttachGroupOrg"),
		zip.WithSummary("Attach an organization or sub-group under a parent group"),
		zip.WithTags("iam"))
	g.Delete("/groups/:group/orgs/:org", svc.detachGroupOrg,
		zip.WithOperationID("iamDetachGroupOrg"),
		zip.WithSummary("Detach an organization or sub-group from its parent group"),
		zip.WithTags("iam"))
	g.Put("/groups/:group/billing-policy", svc.updateGroupBillingPolicy,
		zip.WithOperationID("iamUpdateGroupBillingPolicy"),
		zip.WithSummary("Update unified billing policy and spend caps on an organization group"),
		zip.WithTags("iam"))
}

type iamActor struct {
	subject    string
	org        string
	isSuper    bool
	isOrgAdmin bool
}

func resolveIAMActor(ctx context.Context) (iamActor, error) {
	c, ok := cloud.Request(ctx)
	if !ok {
		return iamActor{}, zip.ErrUnauthorized("sign in to manage organization groups")
	}
	auth := cloud.AuthorityIn(ctx)
	if !auth.Validated {
		return iamActor{}, zip.ErrUnauthorized("sign in to manage organization groups")
	}
	if principal.IsApp(c) || principal.AppFrom(ctx) {
		return iamActor{}, zip.ErrForbidden("machine/application tokens cannot manage organization groups")
	}
	var sub string
	if p, minted := principal.Minted(c); minted {
		if p.Kind == principal.App {
			return iamActor{}, zip.ErrForbidden("machine/application tokens cannot manage organization groups")
		}
		if !p.Stable || strings.TrimSpace(p.User) == "" {
			return iamActor{}, zip.ErrUnauthorized("a stable validated subject is required to manage organization groups")
		}
		sub = strings.TrimSpace(p.User)
	} else {
		sub = strings.TrimSpace(c.User())
		if sub == "" {
			return iamActor{}, zip.ErrUnauthorized("sign in to manage organization groups")
		}
	}
	org := strings.TrimSpace(c.Org())
	if acting, hasActing := principal.OrgFrom(ctx); hasActing && acting != "" {
		org = strings.TrimSpace(acting)
	}
	// Refuse haccount.SignupOrg ("hanzo") org-admin elevation.
	isOrgAdmin := auth.OrgAdmin && !strings.EqualFold(org, haccount.SignupOrg)
	isSuper := auth.Super
	if isSuper {
		if strings.TrimSpace(principal.ActFrom(ctx).Sub) != "" ||
			strings.TrimSpace(cloud.Who(ctx).ActedBy) != "" ||
			strings.TrimSpace(c.Header(zip.HeaderActedBy)) != "" {
			return iamActor{}, zip.ErrForbidden("HIP-0527 §2: impersonated sessions cannot exercise SuperAdmin group authority")
		}
		if !isOrgAdmin && !strings.EqualFold(org, authz.AdminOrg) {
			return iamActor{}, zip.ErrForbidden("HIP-0527 §2: superadmin must enter /v1/iam/assume before operating on tenant orgs")
		}
	}
	return iamActor{
		subject:    sub,
		org:        org,
		isSuper:    isSuper,
		isOrgAdmin: isOrgAdmin,
	}, nil
}

func isReservedOrgSlug(slug string) bool {
	return strings.EqualFold(slug, authz.AdminOrg) ||
		authz.IsHeldOrg(slug) ||
		strings.EqualFold(slug, haccount.SignupOrg)
}

func canAdministerOrgSlug(actor iamActor, slug string) bool {
	if actor.isSuper {
		return true
	}
	return actor.isOrgAdmin && actor.org != "" && actor.org == slug && !strings.EqualFold(actor.org, haccount.SignupOrg)
}

func isLiveIAMOrg(ctx context.Context, slug string) (bool, error) {
	db := DB()
	if db == nil {
		return false, nil
	}
	o, err := iamstore.GetOrganizationByName(ctx, db, slug)
	if err != nil {
		return false, err
	}
	return o != nil && !o.Deleted, nil
}

func validGroupSlug(s string) bool {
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

func normalizeNodeKind(kind string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" {
		return GroupKindGroup, nil
	}
	switch k {
	case GroupKindGroup, GroupKindOrg, GroupKindMirror:
		return k, nil
	default:
		return "", fmt.Errorf("invalid kind %q: must be group, org, or mirror", kind)
	}
}

func resolveAttachKindAndRole(kind, role string) (string, string, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	r := strings.ToLower(strings.TrimSpace(role))

	if k == "" {
		switch r {
		case "", MembershipRoleCanonical, GroupKindOrg:
			k = GroupKindOrg
		case MembershipRoleMirror:
			k = GroupKindMirror
		case MembershipRoleGroup:
			k = GroupKindGroup
		default:
			return "", "", fmt.Errorf("invalid role %q: must be canonical, mirror, or group", role)
		}
	} else {
		switch k {
		case GroupKindGroup, GroupKindOrg, GroupKindMirror:
		default:
			return "", "", fmt.Errorf("invalid kind %q: must be group, org, or mirror", kind)
		}
	}

	if r == "" {
		switch k {
		case GroupKindGroup:
			r = MembershipRoleGroup
		case GroupKindMirror:
			r = MembershipRoleMirror
		default:
			r = MembershipRoleCanonical
		}
	} else {
		switch r {
		case MembershipRoleCanonical, MembershipRoleMirror, MembershipRoleGroup:
		default:
			return "", "", fmt.Errorf("invalid role %q: must be canonical, mirror, or group", role)
		}
		if k == GroupKindGroup && r != MembershipRoleGroup {
			return "", "", errors.New("group nodes must use role \"group\"")
		}
		if k != GroupKindGroup && r == MembershipRoleGroup {
			return "", "", errors.New("non-group org nodes cannot use role \"group\"")
		}
	}
	return k, r, nil
}

// CreateGroup creates a new organization group node in the nested org tree.
// The caller becomes group_owner of the new node. When parentOrg is set, the
// caller must be group_owner of parentOrg (or SuperAdmin), and tree invariants
// (no cycles, depth <= MaxGroupDepth) are enforced fail-closed.
func (s *groupService) createGroup(ctx context.Context, in *CreateGroupIn) (*GroupDetail, error) {
	if err := cloud.CSRF(ctx); err != nil {
		return nil, err
	}
	actor, err := resolveIAMActor(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("request body is required")
	}
	slug := in.Slug
	if !validGroupSlug(slug) {
		return nil, zip.ErrBadRequest("slug must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
	}
	kind, err := normalizeNodeKind(in.Kind)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}
	if in.SharedCreditCents < 0 || in.MonthlyCapCents < 0 {
		return nil, zip.ErrBadRequest("sharedCreditCents and monthlyCapCents must be non-negative")
	}
	displayName := strings.TrimSpace(in.DisplayName)
	if len(displayName) > maxGroupDisplayNameLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("displayName exceeds maximum length of %d", maxGroupDisplayNameLen))
	}
	billingAccountID := strings.TrimSpace(in.BillingAccountID)
	if len(billingAccountID) > maxGroupBillingAccountIDLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("billingAccountId exceeds maximum length of %d", maxGroupBillingAccountIDLen))
	}
	paymentMethodRef := strings.TrimSpace(in.PaymentMethodRef)
	if len(paymentMethodRef) > maxGroupPaymentMethodRefLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("paymentMethodRef exceeds maximum length of %d", maxGroupPaymentMethodRefLen))
	}
	ssoJSON := strings.TrimSpace(in.SSOPolicyJSON)
	if ssoJSON == "" {
		ssoJSON = "{}"
	}
	if len(ssoJSON) > maxGroupSSOPolicyJSONLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("ssoPolicyJson exceeds maximum length of %d", maxGroupSSOPolicyJSONLen))
	}
	if !json.Valid([]byte(ssoJSON)) {
		return nil, zip.ErrBadRequest("ssoPolicyJson must be valid JSON")
	}
	parentOrg := in.ParentOrg
	if parentOrg != "" {
		if !validGroupSlug(parentOrg) {
			return nil, zip.ErrBadRequest("parentOrg must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
		}
		if parentOrg == slug {
			return nil, zip.ErrConflict("group cannot be its own parent")
		}
	}

	// Reserved admin org must never be reparented under any parent, even by SuperAdmin.
	if strings.EqualFold(slug, authz.AdminOrg) && parentOrg != "" {
		return nil, zip.ErrConflict("reserved admin org cannot be reparented")
	}
	if !actor.isSuper {
		if isReservedOrgSlug(slug) || (parentOrg != "" && isReservedOrgSlug(parentOrg)) {
			return nil, zip.ErrForbidden("reserved or held organization slug requires SuperAdmin")
		}
	}

	liveOrg, err := isLiveIAMOrg(ctx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "check iam organization: %v", err)
	}
	if liveOrg && !canAdministerOrgSlug(actor, slug) {
		return nil, zip.ErrForbidden("must be authenticated as admin/owner of existing org " + slug + " or SuperAdmin")
	}
	if kind != GroupKindGroup && !canAdministerOrgSlug(actor, slug) {
		return nil, zip.ErrForbidden("must be authenticated as admin/owner of org " + slug + " or SuperAdmin")
	}
	if parentOrg == "" && kind == GroupKindGroup && !actor.isSuper {
		if !actor.isOrgAdmin || strings.EqualFold(actor.org, haccount.SignupOrg) {
			return nil, zip.ErrForbidden("verified organization admin authority or SuperAdmin is required to create a root group")
		}
	}

	db, err := s.store.open()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "iam groups store unavailable")
	}

	now := time.Now().UTC().Format(time.RFC3339)
	allowsRepos := 0
	if kind != GroupKindGroup {
		allowsRepos = 1
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, exists, err := loadGroupNodeTx(ctx, tx, slug); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup group: %v", err)
	} else if exists {
		return nil, zip.ErrConflict("group " + slug + " already exists")
	}

	if parentOrg != "" {
		parentNode, exists, err := loadGroupNodeTx(ctx, tx, parentOrg)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "lookup parent group: %v", err)
		}
		if !exists {
			return nil, zip.ErrNotFound("parent group " + parentOrg + " not found")
		}
		allowed, err := canAdministerParentTx(ctx, tx, parentNode, actor)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "check parent authority: %v", err)
		}
		if !allowed {
			return nil, zip.ErrForbidden("must be group_owner of parent " + parentOrg + " or SuperAdmin")
		}
		ancDepth, cycle, err := ancestorDepthTx(ctx, tx, parentOrg, slug)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "walk parent ancestors: %v", err)
		}
		if cycle {
			return nil, zip.ErrConflict("cycle detected in group hierarchy")
		}
		if ancDepth+1 > MaxGroupDepth {
			return nil, zip.ErrBadRequest(fmt.Sprintf("group hierarchy depth exceeds maximum of %d", MaxGroupDepth))
		}
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO org_groups (
	slug, kind, allows_repos, parent_org, display_name,
	billing_account_id, payment_method_ref, shared_credit_cents,
	monthly_cap_cents, sso_policy_json, created_by, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		slug, kind, allowsRepos, parentOrg, displayName,
		billingAccountID, paymentMethodRef,
		in.SharedCreditCents, in.MonthlyCapCents, ssoJSON, actor.subject, now, now,
	); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "insert group: %v", err)
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO org_group_admins (group_slug, subject, role) VALUES (?, ?, ?)`,
		slug, actor.subject, GroupRoleOwner,
	); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "insert group owner: %v", err)
	}

	if parentOrg != "" {
		mRole := MembershipRoleGroup
		if kind == GroupKindOrg {
			mRole = MembershipRoleCanonical
		} else if kind == GroupKindMirror {
			mRole = MembershipRoleMirror
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO org_group_memberships (org_slug, group_slug, role, monthly_cap_cents, attached_by, attached_at)
VALUES (?, ?, ?, ?, ?, ?)`,
			slug, parentOrg, mRole, in.MonthlyCapCents, actor.subject, now,
		); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "insert group membership: %v", err)
		}
	}

	detail, err := buildGroupDetailTx(ctx, tx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load group detail: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "commit group: %v", err)
	}
	return detail, nil
}

// ListGroups lists organization groups the caller administers (or belongs to),
// or all organization groups for a SuperAdmin.
func (s *groupService) listGroups(ctx context.Context, _ *cloud.Unit) (*GroupListOut, error) {
	actor, err := resolveIAMActor(ctx)
	if err != nil {
		return nil, err
	}
	db, err := s.store.open()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "iam groups store unavailable")
	}

	var rows *sql.Rows
	if actor.isSuper {
		rows, err = db.QueryContext(ctx, `
SELECT slug, kind, allows_repos, parent_org, display_name,
       billing_account_id, payment_method_ref, shared_credit_cents,
       monthly_cap_cents, sso_policy_json, created_by, created_at, updated_at
FROM org_groups ORDER BY slug`)
	} else if actor.isOrgAdmin && actor.org != "" && !strings.EqualFold(actor.org, haccount.SignupOrg) {
		rows, err = db.QueryContext(ctx, `
SELECT DISTINCT g.slug, g.kind, g.allows_repos, g.parent_org, g.display_name,
       g.billing_account_id, g.payment_method_ref, g.shared_credit_cents,
       g.monthly_cap_cents, g.sso_policy_json, g.created_by, g.created_at, g.updated_at
FROM org_groups g
LEFT JOIN org_group_admins a ON a.group_slug = g.slug AND a.subject = ?
WHERE a.subject IS NOT NULL OR (g.slug = ? AND g.kind != ?)
ORDER BY g.slug`, actor.subject, actor.org, GroupKindGroup)
	} else {
		rows, err = db.QueryContext(ctx, `
SELECT DISTINCT g.slug, g.kind, g.allows_repos, g.parent_org, g.display_name,
       g.billing_account_id, g.payment_method_ref, g.shared_credit_cents,
       g.monthly_cap_cents, g.sso_policy_json, g.created_by, g.created_at, g.updated_at
FROM org_groups g
INNER JOIN org_group_admins a ON a.group_slug = g.slug AND a.subject = ?
ORDER BY g.slug`, actor.subject)
	}
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "list groups: %v", err)
	}
	defer rows.Close()

	groups := []OrgGroup{}
	for rows.Next() {
		g, err := scanOrgGroup(rows)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "scan group: %v", err)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "iterate groups: %v", err)
	}
	return &GroupListOut{Groups: groups, Count: len(groups)}, nil
}

// GetGroup returns node metadata, direct children, the full descendant subtree,
// administrator assignments, and the resolved effective billing organization.
// Fail-closed 403 for callers who are neither SuperAdmin nor an admin/member of
// the group or its ancestors, and 404 when the group does not exist.
func (s *groupService) getGroup(ctx context.Context, in *GroupRef) (*GroupDetail, error) {
	actor, err := resolveIAMActor(ctx)
	if err != nil {
		return nil, err
	}
	slug := ""
	if in != nil {
		slug = in.Group
	}
	if !validGroupSlug(slug) {
		return nil, zip.ErrBadRequest("group slug must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
	}
	db, err := s.store.open()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "iam groups store unavailable")
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "begin read tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	rootNode, exists, err := loadGroupNodeTx(ctx, tx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup group: %v", err)
	}
	if !exists {
		return nil, zip.ErrNotFound("group " + slug + " not found")
	}

	chain, err := loadGroupAncestorChainTx(ctx, tx, rootNode)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "walk group ancestors: %v", err)
	}

	allowed, err := canReadGroupWithChainTx(ctx, tx, chain, actor)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "authorize group read: %v", err)
	}
	if !allowed {
		return nil, zip.ErrForbidden("not authorized to view group " + slug)
	}

	detail, err := buildGroupDetailWithChainTx(ctx, tx, chain)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load group detail: %v", err)
	}
	return detail, nil
}

// AttachGroupOrg attaches an existing organization or sub-group as a child of
// the target group node. Enforces dual-authority (group_owner of parent AND
// owner/admin of target child org, or SuperAdmin), single parent per org (409),
// cycle rejection (409), repo-coordinate protection on group nodes, and
// MaxGroupDepth (400).
func (s *groupService) attachGroupOrg(ctx context.Context, in *AttachGroupOrgIn) (*GroupDetail, error) {
	if err := cloud.CSRF(ctx); err != nil {
		return nil, err
	}
	actor, err := resolveIAMActor(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("request body is required")
	}
	parentSlug := in.Group
	childSlug := in.Org
	if !validGroupSlug(parentSlug) || !validGroupSlug(childSlug) {
		return nil, zip.ErrBadRequest("group and org must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
	}
	if parentSlug == childSlug {
		return nil, zip.ErrConflict("cannot attach a group to itself")
	}
	if in.MonthlyCapCents < 0 {
		return nil, zip.ErrBadRequest("monthlyCapCents must be non-negative")
	}
	displayName := strings.TrimSpace(in.DisplayName)
	if len(displayName) > maxGroupDisplayNameLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("displayName exceeds maximum length of %d", maxGroupDisplayNameLen))
	}
	kind, role, err := resolveAttachKindAndRole(in.Kind, in.Role)
	if err != nil {
		return nil, zip.ErrBadRequest(err.Error())
	}

	// Reserved admin org must never be attached under any parent, even by SuperAdmin.
	if strings.EqualFold(childSlug, authz.AdminOrg) {
		return nil, zip.ErrConflict("reserved admin org cannot be reparented")
	}
	if !actor.isSuper && (isReservedOrgSlug(parentSlug) || isReservedOrgSlug(childSlug)) {
		return nil, zip.ErrForbidden("reserved or held organization slug requires SuperAdmin")
	}

	childLiveOrg, err := isLiveIAMOrg(ctx, childSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "check iam organization: %v", err)
	}

	db, err := s.store.open()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "iam groups store unavailable")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	parentNode, exists, err := loadGroupNodeTx(ctx, tx, parentSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup parent group: %v", err)
	}
	if !exists {
		return nil, zip.ErrNotFound("group " + parentSlug + " not found")
	}

	parentOK, err := canAdministerParentTx(ctx, tx, parentNode, actor)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "check parent authority: %v", err)
	}
	if !parentOK {
		return nil, zip.ErrForbidden("must be group_owner of " + parentSlug + " or SuperAdmin")
	}

	existingChild, childExists, err := loadGroupNodeTx(ctx, tx, childSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup child node: %v", err)
	}
	if childExists {
		// Enforce immutable kind across the group <-> org/mirror boundary.
		if existingChild.Kind == GroupKindGroup && kind != GroupKindGroup {
			return nil, zip.ErrConflict("cannot attach group slug " + childSlug + " as a repo org; pass kind=\"group\" to nest a sub-group")
		}
		if existingChild.Kind != GroupKindGroup && kind == GroupKindGroup {
			return nil, zip.ErrConflict("cannot change existing " + existingChild.Kind + " node " + childSlug + " kind to group")
		}
		if existingChild.ParentOrg != "" {
			return nil, zip.ErrConflict("org " + childSlug + " already belongs to group " + existingChild.ParentOrg + "; detach first")
		}
	}

	var existingMembershipGroup string
	err = tx.QueryRowContext(ctx, `SELECT group_slug FROM org_group_memberships WHERE org_slug = ?`, childSlug).Scan(&existingMembershipGroup)
	if err == nil {
		return nil, zip.ErrConflict("org " + childSlug + " already belongs to group " + existingMembershipGroup + "; detach first")
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, zip.Errorf(http.StatusInternalServerError, "check existing membership: %v", err)
	}

	// Dual-authority check on target child org/sub-group to prevent unilateral cross-tenant hijacking.
	if !actor.isSuper {
		if childExists && existingChild.Kind == GroupKindGroup {
			childOwner, err := hasGroupRoleTx(ctx, tx, childSlug, actor.subject, GroupRoleOwner)
			if err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "check child group authority: %v", err)
			}
			if !childOwner {
				return nil, zip.ErrForbidden("dual-authority required: must also be group_owner of child group " + childSlug)
			}
			if childLiveOrg && !canAdministerOrgSlug(actor, childSlug) {
				return nil, zip.ErrForbidden("dual-authority required: must also be authenticated as admin/owner of org " + childSlug)
			}
		} else if kind == GroupKindGroup && !childExists {
			if childLiveOrg && !canAdministerOrgSlug(actor, childSlug) {
				return nil, zip.ErrForbidden("dual-authority required: cannot squat existing IAM org " + childSlug + " as a sub-group")
			}
			if !actor.isOrgAdmin || strings.EqualFold(actor.org, haccount.SignupOrg) {
				return nil, zip.ErrForbidden("verified organization admin authority or SuperAdmin is required to create a sub-group")
			}
		} else {
			if !canAdministerOrgSlug(actor, childSlug) {
				return nil, zip.ErrForbidden("dual-authority required: must be authenticated as admin/owner of org " + childSlug + " or SuperAdmin")
			}
		}
	}

	// Cycle detection: walk ancestors of parentSlug; reject if childSlug appears.
	parentDepth, cycle, err := ancestorDepthTx(ctx, tx, parentSlug, childSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "cycle check: %v", err)
	}
	if cycle {
		return nil, zip.ErrConflict("cycle detected: " + childSlug + " is an ancestor of " + parentSlug)
	}

	// Depth check: ancestorDepth(parent) + 1 + maxSubtreeHeight(child) <= MaxGroupDepth.
	childHeight := 0
	if childExists {
		childHeight, err = maxSubtreeHeightTx(ctx, tx, childSlug)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "subtree depth check: %v", err)
		}
	}
	if parentDepth+1+childHeight > MaxGroupDepth {
		return nil, zip.ErrBadRequest(fmt.Sprintf("group hierarchy depth %d exceeds maximum of %d", parentDepth+1+childHeight, MaxGroupDepth))
	}

	now := time.Now().UTC().Format(time.RFC3339)
	allowsRepos := 0
	if kind != GroupKindGroup {
		allowsRepos = 1
	}

	if childExists {
		if _, err := tx.ExecContext(ctx, `
UPDATE org_groups
SET parent_org = ?, kind = ?, allows_repos = ?, monthly_cap_cents = ?, updated_at = ?
WHERE slug = ?`,
			parentSlug, kind, allowsRepos, in.MonthlyCapCents, now, childSlug,
		); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "update child node: %v", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO org_groups (
	slug, kind, allows_repos, parent_org, display_name,
	billing_account_id, payment_method_ref, shared_credit_cents,
	monthly_cap_cents, sso_policy_json, created_by, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, '', '', 0, ?, '{}', ?, ?, ?)`,
			childSlug, kind, allowsRepos, parentSlug, displayName,
			in.MonthlyCapCents, actor.subject, now, now,
		); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "insert child node: %v", err)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO org_group_admins (group_slug, subject, role) VALUES (?, ?, ?)`,
			childSlug, actor.subject, GroupRoleOwner,
		); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "seed child owner: %v", err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO org_group_memberships (org_slug, group_slug, role, monthly_cap_cents, attached_by, attached_at)
VALUES (?, ?, ?, ?, ?, ?)`,
		childSlug, parentSlug, role, in.MonthlyCapCents, actor.subject, now,
	); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "insert membership: %v", err)
	}

	detail, err := buildGroupDetailTx(ctx, tx, parentSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load group detail: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "commit attach: %v", err)
	}
	return detail, nil
}

// DetachGroupOrg removes the parent link between a group and one of its direct
// child orgs or sub-groups. Allowed for group_owner of the parent, admin/owner
// of the child org, or SuperAdmin.
func (s *groupService) detachGroupOrg(ctx context.Context, in *DetachGroupOrgIn) (*DetachGroupOrgOut, error) {
	if err := cloud.CSRF(ctx); err != nil {
		return nil, err
	}
	actor, err := resolveIAMActor(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("group and org are required")
	}
	parentSlug := in.Group
	childSlug := in.Org
	if !validGroupSlug(parentSlug) || !validGroupSlug(childSlug) {
		return nil, zip.ErrBadRequest("group and org must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
	}

	db, err := s.store.open()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "iam groups store unavailable")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	parentNode, exists, err := loadGroupNodeTx(ctx, tx, parentSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup parent group: %v", err)
	}
	if !exists {
		return nil, zip.ErrNotFound("group " + parentSlug + " not found")
	}

	childNode, childExists, err := loadGroupNodeTx(ctx, tx, childSlug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup child node: %v", err)
	}
	if !childExists || childNode.ParentOrg != parentSlug {
		return nil, zip.ErrNotFound("org " + childSlug + " is not attached to group " + parentSlug)
	}

	allowed := actor.isSuper
	if !allowed {
		allowed, err = canAdministerParentTx(ctx, tx, parentNode, actor)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "check parent authority: %v", err)
		}
	}
	if !allowed && childNode.Kind != GroupKindGroup && canAdministerOrgSlug(actor, childSlug) {
		allowed = true
	}
	if !allowed && childNode.Kind == GroupKindGroup {
		allowed, err = hasGroupRoleTx(ctx, tx, childSlug, actor.subject, GroupRoleOwner)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "check child authority: %v", err)
		}
	}
	if !allowed {
		return nil, zip.ErrForbidden("must be group_owner of " + parentSlug + ", admin/owner of " + childSlug + ", or SuperAdmin")
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := tx.ExecContext(ctx, `UPDATE org_groups SET parent_org = '', updated_at = ? WHERE slug = ? AND parent_org = ?`, now, childSlug, parentSlug); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "clear parent_org: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM org_group_memberships WHERE org_slug = ? AND group_slug = ?`, childSlug, parentSlug); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "delete membership: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "commit detach: %v", err)
	}
	return &DetachGroupOrgOut{Group: parentSlug, Org: childSlug, Detached: true}, nil
}

// UpdateGroupBillingPolicy updates the unified billing account, payment method
// reference, shared credit pool, spend caps, and optional SSO policy on a group
// node (inheritable by all descendants). Requires group_owner,
// group_billing_admin, or SuperAdmin.
func (s *groupService) updateGroupBillingPolicy(ctx context.Context, in *UpdateGroupBillingPolicyIn) (*GroupDetail, error) {
	if err := cloud.CSRF(ctx); err != nil {
		return nil, err
	}
	actor, err := resolveIAMActor(ctx)
	if err != nil {
		return nil, err
	}
	if in == nil {
		return nil, zip.ErrBadRequest("request body is required")
	}
	slug := in.Group
	if !validGroupSlug(slug) {
		return nil, zip.ErrBadRequest("group slug must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
	}
	if in.BillingAccountID != nil && len(strings.TrimSpace(*in.BillingAccountID)) > maxGroupBillingAccountIDLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("billingAccountId exceeds maximum length of %d", maxGroupBillingAccountIDLen))
	}
	if in.PaymentMethodRef != nil && len(strings.TrimSpace(*in.PaymentMethodRef)) > maxGroupPaymentMethodRefLen {
		return nil, zip.ErrBadRequest(fmt.Sprintf("paymentMethodRef exceeds maximum length of %d", maxGroupPaymentMethodRefLen))
	}
	if in.SharedCreditCents != nil && *in.SharedCreditCents < 0 {
		return nil, zip.ErrBadRequest("sharedCreditCents must be non-negative")
	}
	if in.MonthlyCapCents != nil && *in.MonthlyCapCents < 0 {
		return nil, zip.ErrBadRequest("monthlyCapCents must be non-negative")
	}
	if in.SSOPolicyJSON != nil {
		raw := strings.TrimSpace(*in.SSOPolicyJSON)
		if len(raw) > maxGroupSSOPolicyJSONLen {
			return nil, zip.ErrBadRequest(fmt.Sprintf("ssoPolicyJson exceeds maximum length of %d", maxGroupSSOPolicyJSONLen))
		}
		if raw == "" || !json.Valid([]byte(raw)) {
			return nil, zip.ErrBadRequest("ssoPolicyJson must be valid JSON")
		}
	}
	for orgSlug := range in.OrgCaps {
		if !validGroupSlug(orgSlug) {
			return nil, zip.ErrBadRequest("orgCap key must match ^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$")
		}
	}

	db, err := s.store.open()
	if err != nil {
		return nil, zip.Errorf(http.StatusServiceUnavailable, "iam groups store unavailable")
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	node, exists, err := loadGroupNodeTx(ctx, tx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "lookup group: %v", err)
	}
	if !exists {
		return nil, zip.ErrNotFound("group " + slug + " not found")
	}

	hasSSO := in.SSOPolicyJSON != nil
	hasBillingFields := in.BillingAccountID != nil || in.PaymentMethodRef != nil ||
		in.SharedCreditCents != nil || in.MonthlyCapCents != nil || len(in.OrgCaps) > 0

	if !actor.isSuper {
		if hasSSO {
			ssoOK, err := hasGroupRoleTx(ctx, tx, slug, actor.subject, GroupRoleOwner, GroupRoleSecurityAdmin)
			if err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "check sso policy authority: %v", err)
			}
			if !ssoOK {
				return nil, zip.ErrForbidden("must be group_owner, group_security_admin, or SuperAdmin to modify ssoPolicyJson")
			}
		}
		if hasBillingFields || !hasSSO {
			billingOK, err := hasGroupRoleTx(ctx, tx, slug, actor.subject, GroupRoleOwner, GroupRoleBillingAdmin)
			if err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "check billing policy authority: %v", err)
			}
			if !billingOK {
				return nil, zip.ErrForbidden("must be group_owner, group_billing_admin, or SuperAdmin")
			}
		}
	}

	if in.BillingAccountID != nil {
		node.BillingAccountID = strings.TrimSpace(*in.BillingAccountID)
	}
	if in.PaymentMethodRef != nil {
		node.PaymentMethodRef = strings.TrimSpace(*in.PaymentMethodRef)
	}
	if in.SharedCreditCents != nil {
		node.SharedCreditCents = *in.SharedCreditCents
	}
	if in.MonthlyCapCents != nil {
		node.MonthlyCapCents = *in.MonthlyCapCents
	}
	if in.SSOPolicyJSON != nil {
		node.SSOPolicyJSON = strings.TrimSpace(*in.SSOPolicyJSON)
	}
	now := time.Now().UTC().Format(time.RFC3339)

	if _, err := tx.ExecContext(ctx, `
UPDATE org_groups
SET billing_account_id = ?, payment_method_ref = ?, shared_credit_cents = ?,
    monthly_cap_cents = ?, sso_policy_json = ?, updated_at = ?
WHERE slug = ?`,
		node.BillingAccountID, node.PaymentMethodRef, node.SharedCreditCents,
		node.MonthlyCapCents, node.SSOPolicyJSON, now, slug,
	); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "update billing policy: %v", err)
	}

	if in.MonthlyCapCents != nil && node.ParentOrg != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE org_group_memberships SET monthly_cap_cents = ? WHERE org_slug = ?`, node.MonthlyCapCents, slug); err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "sync membership cap: %v", err)
		}
	}

	if len(in.OrgCaps) > 0 {
		descendants, err := listDescendantsTx(ctx, tx, slug)
		if err != nil {
			return nil, zip.Errorf(http.StatusInternalServerError, "load descendants: %v", err)
		}
		inSubtree := make(map[string]bool, len(descendants))
		for _, d := range descendants {
			inSubtree[d.Slug] = true
		}
		for orgSlug, capCents := range in.OrgCaps {
			if capCents < 0 {
				return nil, zip.ErrBadRequest("orgCap for " + orgSlug + " must be non-negative")
			}
			if !inSubtree[orgSlug] {
				return nil, zip.ErrBadRequest("org " + orgSlug + " is not in the subtree of " + slug)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE org_groups SET monthly_cap_cents = ?, updated_at = ? WHERE slug = ?`, capCents, now, orgSlug); err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "update org cap: %v", err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE org_group_memberships SET monthly_cap_cents = ? WHERE org_slug = ?`, capCents, orgSlug); err != nil {
				return nil, zip.Errorf(http.StatusInternalServerError, "update membership cap: %v", err)
			}
		}
	}

	detail, err := buildGroupDetailTx(ctx, tx, slug)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "load group detail: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "commit billing policy: %v", err)
	}
	return detail, nil
}

// ---- SQLite tree helpers ---------------------------------------------------

type rowScanner interface {
	Scan(dest ...any) error
}

func scanOrgGroup(sc rowScanner) (OrgGroup, error) {
	var g OrgGroup
	var allows int
	err := sc.Scan(
		&g.Slug, &g.Kind, &allows, &g.ParentOrg, &g.DisplayName,
		&g.BillingAccountID, &g.PaymentMethodRef, &g.SharedCreditCents,
		&g.MonthlyCapCents, &g.SSOPolicyJSON, &g.CreatedBy, &g.CreatedAt, &g.UpdatedAt,
	)
	if err != nil {
		return OrgGroup{}, err
	}
	g.AllowsRepos = allows != 0 && g.Kind != GroupKindGroup
	return g, nil
}

func loadGroupNodeTx(ctx context.Context, tx *sql.Tx, slug string) (OrgGroup, bool, error) {
	row := tx.QueryRowContext(ctx, `
SELECT slug, kind, allows_repos, parent_org, display_name,
       billing_account_id, payment_method_ref, shared_credit_cents,
       monthly_cap_cents, sso_policy_json, created_by, created_at, updated_at
FROM org_groups WHERE slug = ?`, slug)
	g, err := scanOrgGroup(row)
	if errors.Is(err, sql.ErrNoRows) {
		return OrgGroup{}, false, nil
	}
	if err != nil {
		return OrgGroup{}, false, err
	}
	return g, true, nil
}

func hasGroupRoleTx(ctx context.Context, tx *sql.Tx, groupSlug, subject string, roles ...string) (bool, error) {
	var role string
	err := tx.QueryRowContext(ctx, `SELECT role FROM org_group_admins WHERE group_slug = ? AND subject = ?`, groupSlug, subject).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(roles) == 0 {
		return true, nil
	}
	return slices.Contains(roles, role), nil
}

func canAdministerParentTx(ctx context.Context, tx *sql.Tx, parent OrgGroup, actor iamActor) (bool, error) {
	if actor.isSuper {
		return true, nil
	}
	isOwner, err := hasGroupRoleTx(ctx, tx, parent.Slug, actor.subject, GroupRoleOwner)
	if err != nil || isOwner {
		return isOwner, err
	}
	// Non-group org nodes may also be administered by their own authenticated org admin.
	if parent.Kind != GroupKindGroup && canAdministerOrgSlug(actor, parent.Slug) {
		return true, nil
	}
	return false, nil
}

func loadGroupAncestorChainTx(ctx context.Context, tx *sql.Tx, start OrgGroup) ([]OrgGroup, error) {
	if start.ParentOrg == "" {
		return []OrgGroup{start}, nil
	}
	rows, err := tx.QueryContext(ctx, `
WITH RECURSIVE anc(slug, kind, allows_repos, parent_org, display_name,
                   billing_account_id, payment_method_ref, shared_credit_cents,
                   monthly_cap_cents, sso_policy_json, created_by, created_at, updated_at, step, path) AS (
	SELECT slug, kind, allows_repos, parent_org, display_name,
	       billing_account_id, payment_method_ref, shared_credit_cents,
	       monthly_cap_cents, sso_policy_json, created_by, created_at, updated_at, 1, ',' || slug || ','
	FROM org_groups
	WHERE slug = ?
	UNION ALL
	SELECT g.slug, g.kind, g.allows_repos, g.parent_org, g.display_name,
	       g.billing_account_id, g.payment_method_ref, g.shared_credit_cents,
	       g.monthly_cap_cents, g.sso_policy_json, g.created_by, g.created_at, g.updated_at, a.step + 1, a.path || g.slug || ','
	FROM org_groups g
	JOIN anc a ON g.slug = a.parent_org
	WHERE a.parent_org != '' AND a.step < ? AND a.path NOT LIKE '%,' || g.slug || ',%'
)
SELECT slug, kind, allows_repos, parent_org, display_name,
       billing_account_id, payment_method_ref, shared_credit_cents,
       monthly_cap_cents, sso_policy_json, created_by, created_at, updated_at
FROM anc
ORDER BY step`, start.ParentOrg, MaxGroupDepth+2)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chain := make([]OrgGroup, 1, 4)
	chain[0] = start
	visited := make(map[string]struct{}, 4)
	visited[start.Slug] = struct{}{}
	for rows.Next() {
		g, err := scanOrgGroup(rows)
		if err != nil {
			return nil, err
		}
		if _, seen := visited[g.Slug]; seen {
			break
		}
		visited[g.Slug] = struct{}{}
		chain = append(chain, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return chain, nil
}

func canReadGroupWithChainTx(ctx context.Context, tx *sql.Tx, chain []OrgGroup, actor iamActor) (bool, error) {
	if actor.isSuper {
		return true, nil
	}
	if len(chain) == 0 {
		return false, nil
	}
	// Check verified non-signup org-admin authority on a non-group org node first (zero SQL).
	if chain[0].Kind != GroupKindGroup && canAdministerOrgSlug(actor, chain[0].Slug) {
		return true, nil
	}
	// Single indexed query across all slugs in the ancestor chain (subject + group_slug PK).
	if len(chain) == 1 {
		return hasGroupRoleTx(ctx, tx, chain[0].Slug, actor.subject)
	}
	var sb strings.Builder
	sb.Grow(64 + len(chain)*3)
	sb.WriteString(`SELECT 1 FROM org_group_admins WHERE subject = ? AND group_slug IN (`)
	args := make([]any, 0, len(chain)+1)
	args = append(args, actor.subject)
	for i := range chain {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('?')
		args = append(args, chain[i].Slug)
	}
	sb.WriteString(`) LIMIT 1`)
	var one int
	err := tx.QueryRowContext(ctx, sb.String(), args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func canReadGroupTx(ctx context.Context, tx *sql.Tx, slug string, actor iamActor) (bool, error) {
	if actor.isSuper {
		return true, nil
	}
	node, exists, err := loadGroupNodeTx(ctx, tx, slug)
	if err != nil || !exists {
		return false, err
	}
	chain, err := loadGroupAncestorChainTx(ctx, tx, node)
	if err != nil {
		return false, err
	}
	return canReadGroupWithChainTx(ctx, tx, chain, actor)
}

// ancestorDepthTx walks parent_org upwards from startSlug, returning the depth
// of startSlug from its root (root=0) and whether targetSlug appeared along the
// ancestor chain (cycle detection).
func ancestorDepthTx(ctx context.Context, tx *sql.Tx, startSlug, targetSlug string) (int, bool, error) {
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
		err := tx.QueryRowContext(ctx, `SELECT parent_org FROM org_groups WHERE slug = ?`, cur).Scan(&parent)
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
		if depth > MaxGroupDepth+2 {
			return depth, true, nil
		}
		cur = parent
	}
	return depth, false, nil
}

// maxSubtreeHeightTx returns the maximum edge distance from rootSlug to any
// descendant leaf (0 if rootSlug has no children).
func maxSubtreeHeightTx(ctx context.Context, tx *sql.Tx, rootSlug string) (int, error) {
	descendants, err := listDescendantsTx(ctx, tx, rootSlug)
	if err != nil {
		return 0, err
	}
	maxD := 0
	for i := range descendants {
		if descendants[i].Depth > maxD {
			maxD = descendants[i].Depth
		}
	}
	return maxD, nil
}

func listDescendantsTx(ctx context.Context, tx *sql.Tx, rootSlug string) ([]GroupDescendant, error) {
	rows, err := tx.QueryContext(ctx, `
WITH RECURSIVE sub(slug, parent_org, kind, allows_repos, monthly_cap_cents, depth, path) AS (
	SELECT slug, parent_org, kind, allows_repos, monthly_cap_cents, 1,
	       ',' || parent_org || ',' || slug || ','
	FROM org_groups
	WHERE parent_org = ?
	UNION ALL
	SELECT g.slug, g.parent_org, g.kind, g.allows_repos, g.monthly_cap_cents, s.depth + 1,
	       s.path || g.slug || ','
	FROM org_groups g
	JOIN sub s ON g.parent_org = s.slug
	WHERE s.depth < ? AND s.path NOT LIKE '%,' || g.slug || ',%'
)
SELECT slug, parent_org, kind, allows_repos, monthly_cap_cents
FROM sub
ORDER BY parent_org, slug`, rootSlug, MaxGroupDepth+2)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var byParent map[string][]GroupDescendant
	total := 0
	for rows.Next() {
		var d GroupDescendant
		var allows int
		if err := rows.Scan(&d.Slug, &d.ParentOrg, &d.Kind, &allows, &d.MonthlyCapCents); err != nil {
			return nil, err
		}
		d.AllowsRepos = allows != 0 && d.Kind != GroupKindGroup
		if byParent == nil {
			byParent = make(map[string][]GroupDescendant, 8)
		}
		byParent[d.ParentOrg] = append(byParent[d.ParentOrg], d)
		total++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if total == 0 {
		return []GroupDescendant{}, nil
	}

	// Emit in exact deterministic BFS order with cycle guard and depth bound.
	visited := make(map[string]struct{}, total+1)
	visited[rootSlug] = struct{}{}
	out := make([]GroupDescendant, 0, total)
	for _, ch := range byParent[rootSlug] {
		if _, seen := visited[ch.Slug]; seen {
			continue
		}
		visited[ch.Slug] = struct{}{}
		ch.Depth = 1
		out = append(out, ch)
	}
	for head := 0; head < len(out); head++ {
		cur := out[head]
		if cur.Depth >= MaxGroupDepth+2 {
			continue
		}
		for _, ch := range byParent[cur.Slug] {
			if _, seen := visited[ch.Slug]; seen {
				continue
			}
			visited[ch.Slug] = struct{}{}
			ch.Depth = cur.Depth + 1
			out = append(out, ch)
		}
	}
	return out, nil
}

func resolveEffectiveBillingFromChain(chain []OrgGroup) (orgSlug, billingAcctID string) {
	for i := range chain {
		n := &chain[i]
		if n.BillingAccountID != "" || n.PaymentMethodRef != "" || n.SharedCreditCents > 0 {
			return n.Slug, n.BillingAccountID
		}
	}
	return "", ""
}

func resolveEffectiveBillingTx(ctx context.Context, tx *sql.Tx, startSlug string) (orgSlug, billingAcctID string, err error) {
	node, exists, err := loadGroupNodeTx(ctx, tx, startSlug)
	if err != nil || !exists {
		return "", "", err
	}
	if node.BillingAccountID != "" || node.PaymentMethodRef != "" || node.SharedCreditCents > 0 {
		return node.Slug, node.BillingAccountID, nil
	}
	chain, err := loadGroupAncestorChainTx(ctx, tx, node)
	if err != nil {
		return "", "", err
	}
	orgSlug, billingAcctID = resolveEffectiveBillingFromChain(chain)
	return orgSlug, billingAcctID, nil
}

func buildGroupDetailWithChainTx(ctx context.Context, tx *sql.Tx, chain []OrgGroup) (*GroupDetail, error) {
	node := chain[0]
	slug := node.Slug
	depth := len(chain) - 1
	effOrg, effAcct := resolveEffectiveBillingFromChain(chain)

	// Direct children joined with org_group_memberships metadata.
	childRows, err := tx.QueryContext(ctx, `
SELECT g.slug, g.kind, g.allows_repos,
       COALESCE(m.role, CASE WHEN g.kind = 'group' THEN 'group' WHEN g.kind = 'mirror' THEN 'mirror' ELSE 'canonical' END),
       g.monthly_cap_cents,
       COALESCE(m.attached_by, ''), COALESCE(m.attached_at, g.created_at)
FROM org_groups g
LEFT JOIN org_group_memberships m ON m.org_slug = g.slug AND m.group_slug = g.parent_org
WHERE g.parent_org = ?
ORDER BY g.slug`, slug)
	if err != nil {
		return nil, err
	}
	children := []GroupChild{}
	for childRows.Next() {
		var ch GroupChild
		var allows int
		if err := childRows.Scan(&ch.Org, &ch.Kind, &allows, &ch.Role, &ch.MonthlyCapCents, &ch.AttachedBy, &ch.AttachedAt); err != nil {
			_ = childRows.Close()
			return nil, err
		}
		ch.AllowsRepos = allows != 0 && ch.Kind != GroupKindGroup
		children = append(children, ch)
	}
	if err := childRows.Close(); err != nil {
		return nil, err
	}

	var descendants []GroupDescendant
	if len(children) == 0 {
		descendants = []GroupDescendant{}
	} else {
		descendants, err = listDescendantsTx(ctx, tx, slug)
		if err != nil {
			return nil, err
		}
	}

	adminRows, err := tx.QueryContext(ctx, `SELECT subject, role FROM org_group_admins WHERE group_slug = ? ORDER BY subject`, slug)
	if err != nil {
		return nil, err
	}
	admins := []GroupAdmin{}
	for adminRows.Next() {
		var a GroupAdmin
		if err := adminRows.Scan(&a.Subject, &a.Role); err != nil {
			_ = adminRows.Close()
			return nil, err
		}
		admins = append(admins, a)
	}
	if err := adminRows.Close(); err != nil {
		return nil, err
	}

	return &GroupDetail{
		OrgGroup:                  node,
		Depth:                     depth,
		EffectiveBillingOrg:       effOrg,
		EffectiveBillingAccountID: effAcct,
		Children:                  children,
		Descendants:               descendants,
		Admins:                    admins,
	}, nil
}

func buildGroupDetailTx(ctx context.Context, tx *sql.Tx, slug string) (*GroupDetail, error) {
	node, exists, err := loadGroupNodeTx(ctx, tx, slug)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, sql.ErrNoRows
	}
	chain, err := loadGroupAncestorChainTx(ctx, tx, node)
	if err != nil {
		return nil, err
	}
	return buildGroupDetailWithChainTx(ctx, tx, chain)
}
