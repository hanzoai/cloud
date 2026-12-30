package network

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	luxlog "lux.network/log"
	_ "hanzo.ai/sqlite"
)

func asHanzoMember(user string) meshCaller {
	return meshCaller{org: HanzoOrg, user: user, owner: HanzoOrg}
}

func asAdminOrgOwnerIn(org string, orgAdmin bool) meshCaller {
	return meshCaller{org: org, user: "admin/owner", owner: "admin", super: true, orgAdmin: orgAdmin}
}

// TestMeshRBACHanzoMemberOSSFreeOptInAndOwnership verifies that validated
// non-admin members of the "hanzo" org can opt in, heartbeat, and remove
// strictly their own community / oss-free nodes, while being prevented from
// hijacking or deleting another member's node or org-admin nodes.
func TestMeshRBACHanzoMemberOSSFreeOptInAndOwnership(t *testing.T) {
	clk := newMeshClock(time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC))
	app, _ := mountMeshApp(t, t.TempDir(), clk)

	alice := asHanzoMember("hanzo/alice")
	bob := asHanzoMember("hanzo/bob")
	hanzoAdmin := asOrgAdmin(HanzoOrg)

	// 1. Alice registers a node omitting trustTier & workloadTier -> defaults to community + oss-free.
	view := registerNode(t, app, alice, "alice-mac-1", map[string]any{
		"failureDomain":        "us-west-1/home-isp",
		"executionClasses":     []string{ExecClassDesktop, ExecClassServer},
		"storageGB":            120,
		"availableHoursPerDay": 18,
		"status":               NodeStatusOnline,
		"displayName":          "Alice Mac Studio",
	})
	if view.Org != HanzoOrg || view.OwnerSubject != "hanzo/alice" ||
		view.TrustTier != TrustTierCommunity || view.WorkloadTier != WorkloadTierOSSFree ||
		!view.Healthy {
		t.Fatalf("unexpected default hanzo member node view: %+v", view)
	}

	// 2. Alice can explicitly heartbeat/update her own node with community + oss-free + oss role/network.
	updated := registerNode(t, app, alice, "alice-mac-1", map[string]any{
		"failureDomain":        "us-west-1/home-isp",
		"executionClasses":     []string{ExecClassDesktop, ExecClassGPU},
		"storageGB":            150,
		"availableHoursPerDay": 20,
		"trustTier":            TrustTierCommunity,
		"workloadTier":         WorkloadTierOSSFree,
		"nodeRole":             NodeRoleOSS,
		"network":              MeshNetworkOSS,
		"status":               NodeStatusDegraded,
	})
	if updated.OwnerSubject != "hanzo/alice" || updated.StorageGB != 150 ||
		updated.NodeRole != NodeRoleOSS || updated.Network != MeshNetworkOSS ||
		updated.Status != NodeStatusDegraded {
		t.Fatalf("unexpected updated alice node view: %+v", updated)
	}

	// 3. Bob (another hanzo member) CANNOT overwrite or delete Alice's node (403).
	code, body := meshReq(t, app, http.MethodPut, "/v1/network/mesh/nodes/alice-mac-1", bob, map[string]any{
		"failureDomain":        "eu-west-1/isp",
		"executionClasses":     []string{ExecClassDesktop},
		"storageGB":            50,
		"availableHoursPerDay": 12,
		"trustTier":            TrustTierCommunity,
		"workloadTier":         WorkloadTierOSSFree,
	})
	if code != http.StatusForbidden {
		t.Fatalf("bob overwrite alice node = %d (%s), want 403", code, body)
	}
	code, body = meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/alice-mac-1", bob, nil)
	if code != http.StatusForbidden {
		t.Fatalf("bob delete alice node = %d (%s), want 403", code, body)
	}

	// 4. Bob CAN register, heartbeat, and delete his own oss-free community node.
	bobView := registerNode(t, app, bob, "bob-rig-1", map[string]any{
		"failureDomain":        "eu-central-1/isp",
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            200,
		"availableHoursPerDay": 24,
		"nodeRole":             NodeRoleCompute,
	})
	if bobView.OwnerSubject != "hanzo/bob" || bobView.TrustTier != TrustTierCommunity || bobView.WorkloadTier != WorkloadTierOSSFree {
		t.Fatalf("unexpected bob node view: %+v", bobView)
	}
	if code, body := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/bob-rig-1", bob, nil); code != http.StatusNoContent {
		t.Fatalf("bob delete own node = %d (%s), want 204", code, body)
	}

	// 5. Hanzo org admin registers an org-tier node; Alice CANNOT update or delete it (403).
	registerNode(t, app, hanzoAdmin, "hanzo-org-srv-1", map[string]any{
		"failureDomain":        "us-east-1/dc",
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            500,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierOrg,
		"workloadTier":         WorkloadTierOrg,
	})
	if code, body := meshReq(t, app, http.MethodPut, "/v1/network/mesh/nodes/hanzo-org-srv-1", alice, map[string]any{
		"failureDomain":        "us-east-1/dc",
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            100,
		"availableHoursPerDay": 10,
	}); code != http.StatusForbidden {
		t.Fatalf("alice overwrite org-admin node = %d (%s), want 403", code, body)
	}
	if code, body := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/hanzo-org-srv-1", alice, nil); code != http.StatusForbidden {
		t.Fatalf("alice delete org-admin node = %d (%s), want 403", code, body)
	}

	// 6. Alice still CANNOT publish or reconcile org apps (requires orgAdmin).
	if code, body := meshReq(t, app, http.MethodPut, "/v1/network/publish/oss-app", alice, map[string]any{
		"policy": map[string]any{
			"mode": PublishModeCommunityMesh,
			"data": map[string]any{"credentials": CredentialsNeverReplicate, "privateRecords": PrivateRecordsLocalOnly},
		},
	}); code != http.StatusForbidden {
		t.Fatalf("hanzo member PUT publish = %d (%s), want 403", code, body)
	}

	// 7. Alice CAN delete her own node (204), and a second delete returns 404.
	if code, body := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/alice-mac-1", alice, nil); code != http.StatusNoContent {
		t.Fatalf("alice delete own node = %d (%s), want 204", code, body)
	}
	if code, body := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/alice-mac-1", alice, nil); code != http.StatusNotFound {
		t.Fatalf("alice delete missing node = %d (%s), want 404", code, body)
	}
}

// TestMeshRBACHanzoMemberPrivilegeEscalationRefused verifies every forbidden
// field combination for non-admin hanzo members, non-hanzo plain members, and
// un-assumed SuperAdmins targeting hanzo.
func TestMeshRBACHanzoMemberPrivilegeEscalationRefused(t *testing.T) {
	app, _ := mountMeshApp(t, t.TempDir(), newMeshClock(time.Now()))
	alice := asHanzoMember("hanzo/alice")
	acmeMember := asMember("acme")
	unassumedSuperHanzo := asUnassumedSuper(HanzoOrg)

	base := func(overrides map[string]any) map[string]any {
		m := map[string]any{
			"failureDomain":        "us-west-1/home",
			"executionClasses":     []string{ExecClassServer},
			"storageGB":            100,
			"availableHoursPerDay": 24,
		}
		for k, v := range overrides {
			m[k] = v
		}
		return m
	}

	forbiddenCases := []struct {
		name string
		body map[string]any
	}{
		{"trustTier cloud", base(map[string]any{"trustTier": TrustTierCloud})},
		{"trustTier org", base(map[string]any{"trustTier": TrustTierOrg})},
		{"trustTier personal", base(map[string]any{"trustTier": TrustTierPersonal})},
		{"workloadTier production", base(map[string]any{"workloadTier": WorkloadTierProduction})},
		{"workloadTier paid", base(map[string]any{"workloadTier": WorkloadTierPaid})},
		{"workloadTier org", base(map[string]any{"workloadTier": WorkloadTierOrg})},
		{"workloadTier mixed-case Production", base(map[string]any{"workloadTier": "Production"})},
		{"executionClass trusted-enterprise", base(map[string]any{"executionClasses": []string{ExecClassServer, ExecClassTrustedEnterprise}})},
		{"executionClass mixed-case Trusted-Enterprise", base(map[string]any{"executionClasses": []string{"Trusted-Enterprise"}})},
		{"nodeRole validator", base(map[string]any{"nodeRole": NodeRoleValidator})},
		{"nodeRole hanzod", base(map[string]any{"nodeRole": NodeRoleHanzod})},
		{"nodeRole mixed-case VALIDATOR", base(map[string]any{"nodeRole": "VALIDATOR"})},
		{"network mainnet", base(map[string]any{"network": MeshNetworkMainnet})},
		{"network testnet", base(map[string]any{"network": MeshNetworkTestnet})},
		{"network devnet", base(map[string]any{"network": MeshNetworkDevnet})},
		{"network mixed-case Mainnet", base(map[string]any{"network": "Mainnet"})},
	}

	for _, tc := range forbiddenCases {
		t.Run("hanzo member refused: "+tc.name, func(t *testing.T) {
			code, body := meshReq(t, app, http.MethodPut, "/v1/network/mesh/nodes/escalate-1", alice, tc.body)
			if code != http.StatusForbidden {
				t.Fatalf("PUT %s = %d (%s), want 403", tc.name, code, body)
			}
		})
	}

	// Non-hanzo plain member CANNOT register even a community / oss-free node (403).
	if code, body := meshReq(t, app, http.MethodPut, "/v1/network/mesh/nodes/acme-oss", acmeMember, base(map[string]any{
		"trustTier":    TrustTierCommunity,
		"workloadTier": WorkloadTierOSSFree,
	})); code != http.StatusForbidden {
		t.Fatalf("acme plain member PUT node = %d (%s), want 403", code, body)
	}
	if code, body := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/acme-oss", acmeMember, nil); code != http.StatusForbidden {
		t.Fatalf("acme plain member DELETE node = %d (%s), want 403", code, body)
	}

	// Un-assumed SuperAdmin targeting hanzo org is refused 403 (HIP-0527 §2).
	if code, body := meshReq(t, app, http.MethodPut, "/v1/network/mesh/nodes/unassumed-1", unassumedSuperHanzo, base(nil)); code != http.StatusForbidden {
		t.Fatalf("un-assumed SuperAdmin targeting hanzo PUT = %d (%s), want 403", code, body)
	}
}

// TestMeshRBACProductionNetworksAdminOrgOwnerOnly verifies that ONLY admin org
// owners (principal.SuperFrom) may register, update, or delete mainnet,
// testnet, devnet, validator, or hanzod core nodes; all non-admin-owner org
// admins (including hanzo org admins, customer org admins, and audited assume
// sessions without admin-owner authority) fail closed with 403.
func TestMeshRBACProductionNetworksAdminOrgOwnerOnly(t *testing.T) {
	app, _ := mountMeshApp(t, t.TempDir(), newMeshClock(time.Now()))

	nonAdminOwners := []struct {
		name   string
		caller meshCaller
	}{
		{"acme org admin", asOrgAdmin("acme")},
		{"hanzo org admin", asOrgAdmin(HanzoOrg)},
		{"hanzo plain member", asHanzoMember("hanzo/dev")},
		{"assumed session in acme", asAssumedSuper("acme")},
	}

	prodSpecs := []struct {
		name string
		role string
		net  string
	}{
		{"mainnet hanzod", NodeRoleHanzod, MeshNetworkMainnet},
		{"testnet validator", NodeRoleValidator, MeshNetworkTestnet},
		{"devnet hanzod", NodeRoleHanzod, MeshNetworkDevnet},
		{"mainnet only", "", MeshNetworkMainnet},
		{"testnet only", "", MeshNetworkTestnet},
		{"devnet only", "", MeshNetworkDevnet},
		{"validator role only", NodeRoleValidator, ""},
		{"hanzod role only", NodeRoleHanzod, ""},
	}

	for _, actor := range nonAdminOwners {
		for _, spec := range prodSpecs {
			t.Run(actor.name+" refused "+spec.name, func(t *testing.T) {
				code, body := meshReq(t, app, http.MethodPut, "/v1/network/mesh/nodes/prod-denied", actor.caller, map[string]any{
					"failureDomain":        "us-west-1/dc",
					"executionClasses":     []string{ExecClassServer},
					"storageGB":            1000,
					"availableHoursPerDay": 24,
					"trustTier":            TrustTierCloud,
					"workloadTier":         WorkloadTierProduction,
					"nodeRole":             spec.role,
					"network":              spec.net,
				})
				if code != http.StatusForbidden {
					t.Fatalf("%s PUT %s = %d (%s), want 403", actor.name, spec.name, code, body)
				}
			})
		}
	}

	// Admin org owner acting in admin org CAN register, update, and delete mainnet/testnet/devnet hanzod/validator nodes.
	adminOwner := asSuper() // org="admin", owner="admin", super=true, orgAdmin=true
	for _, tc := range []struct {
		id   string
		role string
		net  string
	}{
		{"hanzod-mainnet-1", NodeRoleHanzod, MeshNetworkMainnet},
		{"hanzod-testnet-1", NodeRoleValidator, MeshNetworkTestnet},
		{"hanzod-devnet-1", NodeRoleHanzod, MeshNetworkDevnet},
	} {
		v := registerNode(t, app, adminOwner, tc.id, map[string]any{
			"failureDomain":        "us-west-1/dc-core",
			"executionClasses":     []string{ExecClassServer, ExecClassTrustedEnterprise},
			"storageGB":            2000,
			"availableHoursPerDay": 24,
			"trustTier":            TrustTierCloud,
			"workloadTier":         WorkloadTierProduction,
			"nodeRole":             tc.role,
			"network":              tc.net,
			"status":               NodeStatusOnline,
		})
		if v.Org != "admin" || v.NodeRole != tc.role || v.Network != tc.net || v.WorkloadTier != WorkloadTierProduction {
			t.Fatalf("unexpected admin prod node view for %s: %+v", tc.id, v)
		}
		if code, body := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/"+tc.id, adminOwner, nil); code != http.StatusNoContent {
			t.Fatalf("admin DELETE %s = %d (%s), want 204", tc.id, code, body)
		}
	}

	// Admin org owner acting in hanzo org (with orgAdmin=true) registers a mainnet hanzod node;
	// a non-owner hanzo org admin MUST NOT be able to overwrite, downgrade, or delete it (403).
	adminInHanzo := asAdminOrgOwnerIn(HanzoOrg, true)
	hanzoAdmin := asOrgAdmin(HanzoOrg)
	registerNode(t, app, adminInHanzo, "hanzo-mainnet-core-1", map[string]any{
		"failureDomain":        "us-east-1/core",
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            2000,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierCloud,
		"workloadTier":         WorkloadTierProduction,
		"nodeRole":             NodeRoleHanzod,
		"network":              MeshNetworkMainnet,
	})
	if code, body := meshReq(t, app, http.MethodPut, "/v1/network/mesh/nodes/hanzo-mainnet-core-1", hanzoAdmin, map[string]any{
		"failureDomain":        "us-east-1/core",
		"executionClasses":     []string{ExecClassServer},
		"storageGB":            100,
		"availableHoursPerDay": 24,
		"trustTier":            TrustTierOrg,
		"nodeRole":             NodeRoleCompute,
		"network":              MeshNetworkOSS,
	}); code != http.StatusForbidden {
		t.Fatalf("hanzo non-owner admin overwrite mainnet node = %d (%s), want 403", code, body)
	}
	if code, body := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/hanzo-mainnet-core-1", hanzoAdmin, nil); code != http.StatusForbidden {
		t.Fatalf("hanzo non-owner admin delete mainnet node = %d (%s), want 403", code, body)
	}
	if code, body := meshReq(t, app, http.MethodDelete, "/v1/network/mesh/nodes/hanzo-mainnet-core-1", adminInHanzo, nil); code != http.StatusNoContent {
		t.Fatalf("admin org owner delete mainnet node = %d (%s), want 204", code, body)
	}
}

// TestMeshStoreLegacySchemaMigrationBackwardCompatible proves that opening
// meshStore on a pre-existing database lacking owner_subject, workload_tier,
// node_role, and network columns migrates cleanly without losing existing rows.
func TestMeshStoreLegacySchemaMigrationBackwardCompatible(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-mesh.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	nowMs := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).UnixMilli()
	_, err = db.Exec(`
CREATE TABLE mesh_nodes (
  node_id                 TEXT NOT NULL PRIMARY KEY,
  org                     TEXT NOT NULL,
  failure_domain          TEXT NOT NULL,
  execution_classes_json  TEXT NOT NULL,
  storage_gb              DOUBLE PRECISION NOT NULL DEFAULT 0,
  available_hours_per_day DOUBLE PRECISION NOT NULL DEFAULT 0,
  trust_tier              TEXT NOT NULL,
  status                  TEXT NOT NULL,
  display_name            TEXT NOT NULL DEFAULT '',
  platform                TEXT NOT NULL DEFAULT '',
  version                 TEXT NOT NULL DEFAULT '',
  last_heartbeat_at       BIGINT NOT NULL,
  created_at              BIGINT NOT NULL,
  updated_at              BIGINT NOT NULL
);
INSERT INTO mesh_nodes (
  node_id, org, failure_domain, execution_classes_json,
  storage_gb, available_hours_per_day, trust_tier, status,
  last_heartbeat_at, created_at, updated_at
) VALUES ('legacy-1', 'acme', 'us-west-1', '["server"]', 100, 24, 'org', 'online', ?, ?, ?)`, nowMs, nowMs, nowMs)
	if err != nil {
		t.Fatalf("seed legacy table: %v", err)
	}

	st, err := openMeshStore(db)
	if err != nil {
		t.Fatalf("openMeshStore on legacy DB: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	rows, err := st.ListNodes(ctx)
	if err != nil {
		t.Fatalf("ListNodes after migration: %v", err)
	}
	if len(rows) != 1 || rows[0].NodeID != "legacy-1" || rows[0].OwnerSubject != "" || rows[0].WorkloadTier != "" || rows[0].NodeRole != "" || rows[0].Network != "" {
		t.Fatalf("unexpected migrated legacy row: %+v", rows)
	}

	now := time.Date(2026, 12, 29, 18, 0, 0, 0, time.UTC)
	saved, err := st.UpsertNode(ctx, meshNodeRow{
		NodeID:               "new-oss-1",
		Org:                  HanzoOrg,
		OwnerSubject:         "hanzo/alice",
		FailureDomain:        "us-west-1/home",
		ExecutionClasses:     []string{ExecClassDesktop},
		StorageGB:            50,
		AvailableHoursPerDay: 16,
		TrustTier:            TrustTierCommunity,
		WorkloadTier:         WorkloadTierOSSFree,
		NodeRole:             NodeRoleOSS,
		Network:              MeshNetworkOSS,
		Status:               NodeStatusOnline,
		LastHeartbeatAt:      now,
		CreatedAt:            now,
		UpdatedAt:            now,
	})
	if err != nil {
		t.Fatalf("UpsertNode after migration: %v", err)
	}
	if saved.OwnerSubject != "hanzo/alice" || saved.WorkloadTier != WorkloadTierOSSFree || saved.NodeRole != NodeRoleOSS || saved.Network != MeshNetworkOSS {
		t.Fatalf("unexpected saved node after migration: %+v", saved)
	}
}

// TestCommunityRegisterProductionValidatorAndHanzoOSSRBAC verifies that
// POST /v1/network/nodes/register also rejects non-admin claims to
// mainnet/testnet/devnet or validator/hanzod authority and enforces oss-free
// policy and subject ownership for hanzo org members.
func TestCommunityRegisterProductionValidatorAndHanzoOSSRBAC(t *testing.T) {
	clk := newMeshClock(time.Date(2026, 12, 29, 19, 0, 0, 0, time.UTC))
	app, _ := mountCommunityApp(t, t.TempDir(), clk)

	kpAlice := newCommunityKeypair(t)
	kpBob := newCommunityKeypair(t)
	kpSuper := newCommunityKeypair(t)

	alice := asHanzoMember("hanzo/alice")
	bob := asHanzoMember("hanzo/bob")
	hanzoAdmin := asOrgAdmin(HanzoOrg)
	acmeAdmin := asOrgAdmin("acme")

	// 1. Non-admin callers cannot claim mainnet/testnet/devnet or validator/hanzod/trusted-enterprise.
	for _, tc := range []struct {
		name string
		who  meshCaller
		in   CommunityNodeRegisterIn
	}{
		{
			name: "hanzo member mainnet",
			who:  alice,
			in:   CommunityNodeRegisterIn{DeviceID: "d-bad-1", ShareScope: "network", PublicKey: kpAlice.pubB64, Backend: "metal", MemoryGB: 32, Network: MeshNetworkMainnet},
		},
		{
			name: "hanzo org admin validator",
			who:  hanzoAdmin,
			in:   CommunityNodeRegisterIn{DeviceID: "d-bad-2", ShareScope: "network", PublicKey: kpAlice.pubB64, Backend: "cuda", MemoryGB: 64, NodeRole: NodeRoleValidator},
		},
		{
			name: "acme org admin hanzod testnet",
			who:  acmeAdmin,
			in:   CommunityNodeRegisterIn{DeviceID: "d-bad-3", ShareScope: "network", PublicKey: kpAlice.pubB64, Backend: "cuda", MemoryGB: 64, NodeRole: NodeRoleHanzod, Network: MeshNetworkTestnet},
		},
		{
			name: "hanzo member devnet via workload_classes",
			who:  alice,
			in:   CommunityNodeRegisterIn{DeviceID: "d-bad-4", ShareScope: "network", PublicKey: kpAlice.pubB64, Backend: "metal", MemoryGB: 32, WorkloadClasses: []string{"devnet"}},
		},
		{
			name: "hanzo member trusted-enterprise via workload_classes",
			who:  alice,
			in:   CommunityNodeRegisterIn{DeviceID: "d-bad-5", ShareScope: "network", PublicKey: kpAlice.pubB64, Backend: "metal", MemoryGB: 32, WorkloadClasses: []string{ExecClassTrustedEnterprise}},
		},
		{
			name: "hanzo member workload_tier production",
			who:  alice,
			in:   CommunityNodeRegisterIn{DeviceID: "d-bad-6", ShareScope: "network", PublicKey: kpAlice.pubB64, Backend: "metal", MemoryGB: 32, WorkloadTier: WorkloadTierProduction},
		},
		{
			name: "hanzo member workload_tier org",
			who:  alice,
			in:   CommunityNodeRegisterIn{DeviceID: "d-bad-7", ShareScope: "network", PublicKey: kpAlice.pubB64, Backend: "metal", MemoryGB: 32, WorkloadTier: WorkloadTierOrg},
		},
		{
			name: "hanzo member spoofed owner_subject",
			who:  alice,
			in:   CommunityNodeRegisterIn{DeviceID: "d-bad-8", OwnerSubject: "hanzo/bob", ShareScope: "network", PublicKey: kpAlice.pubB64, Backend: "metal", MemoryGB: 32},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", tc.who, tc.in)
			if code != http.StatusForbidden {
				t.Fatalf("POST register (%s) = %d (%s), want 403", tc.name, code, raw)
			}
		})
	}

	// 2. Hanzo member registers own OSS/free-tier node -> 201 Created with workload_tier=oss-free.
	code, raw := meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", alice, CommunityNodeRegisterIn{
		DeviceID: "hanzo-oss-alice-1", ShareScope: "network", PublicKey: kpAlice.pubB64,
		Backend: "metal", MemoryGB: 32, OptedIn: true, ConsentSigned: true,
	})
	if code != http.StatusCreated {
		t.Fatalf("alice register community node = %d (%s), want 201", code, raw)
	}
	var aliceView CommunityNodeView
	if err := json.Unmarshal(raw, &aliceView); err != nil {
		t.Fatalf("decode alice community view: %v", err)
	}
	if aliceView.OrgID != HanzoOrg || aliceView.OwnerSubject != "hanzo/alice" || aliceView.WorkloadTier != WorkloadTierOSSFree {
		t.Fatalf("unexpected alice community view: %+v", aliceView)
	}

	// 3. Another hanzo member (bob) CANNOT overwrite alice's community node (403).
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", bob, CommunityNodeRegisterIn{
		DeviceID: "hanzo-oss-alice-1", ShareScope: "network", PublicKey: kpBob.pubB64,
		Backend: "metal", MemoryGB: 32, OptedIn: true, ConsentSigned: true,
	})
	if code != http.StatusForbidden {
		t.Fatalf("bob overwrite alice community node = %d (%s), want 403", code, raw)
	}

	// 4. Admin org owner CAN register a mainnet hanzod node -> 201 Created.
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asSuper(), CommunityNodeRegisterIn{
		DeviceID: "admin-mainnet-hanzod-1", ShareScope: "network", PublicKey: kpSuper.pubB64,
		Backend: "cuda", MemoryGB: 80, OptedIn: true, ConsentSigned: true,
		WorkloadTier: WorkloadTierProduction, NodeRole: NodeRoleHanzod, Network: MeshNetworkMainnet,
	})
	if code != http.StatusCreated {
		t.Fatalf("admin register mainnet hanzod community node = %d (%s), want 201", code, raw)
	}
	var superView CommunityNodeView
	if err := json.Unmarshal(raw, &superView); err != nil {
		t.Fatalf("decode super community view: %v", err)
	}
	if superView.NodeRole != NodeRoleHanzod || superView.Network != MeshNetworkMainnet || superView.WorkloadTier != WorkloadTierProduction {
		t.Fatalf("unexpected admin community view: %+v", superView)
	}
}

// TestRed2SameOrgCommunityNodeHijackAndSlashBlocked proves that within the
// shared "hanzo" org, hanzo/bob CANNOT re-register, heartbeat, lease tasks, or
// submit forged/malformed receipts (to slash stake) on hanzo/alice's community
// node, and CANNOT hijack a legacy node with empty OwnerSubject == "" (fail
// closed), while hanzo/alice retains full lifecycle control of her own node.
func TestRed2SameOrgCommunityNodeHijackAndSlashBlocked(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	now := t0.Add(49 * time.Hour)
	clk := newMeshClock(now)
	dir := t.TempDir()
	app, closeApp1 := mountCommunityApp(t, dir, clk)

	kpAlice := newCommunityKeypair(t)
	kpBob := newCommunityKeypair(t)
	kpLegacy := newCommunityKeypair(t)

	alice := asHanzoMember("hanzo/alice")
	bob := asHanzoMember("hanzo/bob")
	hanzoAdmin := asOrgAdmin(HanzoOrg)

	// 1. Alice registers her own oss-free community node with stake and 48h+ heartbeats.
	code, raw := meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", alice, CommunityNodeRegisterIn{
		DeviceID:         "hanzo-alice-dev-1",
		ShareScope:       "network",
		PublicKey:        kpAlice.pubB64,
		Backend:          "metal",
		MemoryGB:         128,
		OptedIn:          true,
		ConsentSigned:    true,
		BaseComputeScore: 10,
		StakeAmount:      1000,
		Heartbeats:       makeHeartbeatRange("hanzo-alice-dev-1", t0, now, 60*time.Second),
	})
	if code != http.StatusCreated {
		t.Fatalf("alice register = %d (%s), want 201", code, raw)
	}

	// SuperAdmin enqueues a matching task for Alice's device tier/backend.
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/enqueue", asSuper(), CommunityTaskEnqueueIn{
		TaskID:           "task-red2-alice-1",
		Kind:             "verifier_eval",
		ModelID:          "zen7-35b-a3b",
		ModelParamsB:     35,
		RequiredMemoryGB: 24,
		MinTier:          "tier2_gpu",
		AllowedBackends:  []string{"metal"},
		PayloadHash:      "sha256:red2task1",
		Priority:         10,
	})
	if code != http.StatusCreated {
		t.Fatalf("enqueue task = %d (%s), want 201", code, raw)
	}

	// 2. Same-org peer hanzo/bob CANNOT re-register, heartbeat, or lease tasks on Alice's device (403).
	if code, raw = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", bob, CommunityNodeRegisterIn{
		DeviceID:      "hanzo-alice-dev-1",
		ShareScope:    "network",
		PublicKey:     kpBob.pubB64,
		Backend:       "metal",
		MemoryGB:      128,
		OptedIn:       true,
		ConsentSigned: true,
	}); code != http.StatusForbidden {
		t.Fatalf("bob re-register alice node = %d (%s), want 403", code, raw)
	}
	if code, raw = meshReq(t, app, http.MethodPost, "/v1/network/nodes/heartbeat", bob, CommunityHeartbeatBatchIn{
		Heartbeats: []CommunityHeartbeatSample{{
			DeviceID: "hanzo-alice-dev-1", Timestamp: now.Add(time.Minute), OptedIn: true, Idle: true, Signed: true,
		}},
	}); code != http.StatusForbidden {
		t.Fatalf("bob heartbeat alice node = %d (%s), want 403", code, raw)
	}
	if code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/lease", bob, CommunityTaskLeaseIn{
		DeviceID: "hanzo-alice-dev-1",
	}); code != http.StatusForbidden {
		t.Fatalf("bob lease on alice node = %d (%s), want 403", code, raw)
	}

	// 3. Alice heartbeats and leases her own task legitimately -> 200 OK.
	if code, raw = meshReq(t, app, http.MethodPost, "/v1/network/nodes/heartbeat", alice, CommunityHeartbeatBatchIn{
		Heartbeats: []CommunityHeartbeatSample{{
			DeviceID: "hanzo-alice-dev-1", Timestamp: now.Add(time.Minute), OptedIn: true, Idle: true, Signed: true,
		}},
	}); code != http.StatusOK {
		t.Fatalf("alice own heartbeat = %d (%s), want 200", code, raw)
	}
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/lease", alice, CommunityTaskLeaseIn{
		DeviceID: "hanzo-alice-dev-1",
	})
	if code != http.StatusOK {
		t.Fatalf("alice own lease = %d (%s), want 200", code, raw)
	}
	var lease CommunityTaskLeaseView
	if err := json.Unmarshal(raw, &lease); err != nil {
		t.Fatalf("decode alice lease: %v", err)
	}

	// 4. Bob tries to submit a malformed/forged receipt against Alice's lease/device to slash her stake -> 403!
	forgedPayload := CommunityReceiptPayloadIn{
		LeaseID:          lease.LeaseID,
		TaskID:           lease.TaskID,
		TaskKind:         lease.TaskKind,
		DeviceID:         "hanzo-alice-dev-1",
		EpochDate:        lease.EpochDate,
		Nonce:            lease.Nonce,
		OutputDigest:     "sha256:bobforged",
		VerifierPassed:   false,
		VerifierPassRate: 0.0,
		FrobeniusNorm:    999.0,
		CosineSimilarity: 0.01,
		IssuedAt:         now.Add(2 * time.Minute),
	}
	forgedID, forgedSig := signCommunityReceipt(t, kpBob.priv, forgedPayload)
	if code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/submit", bob, CommunityTaskSubmitIn{
		ReceiptID: forgedID,
		Payload:   forgedPayload,
		Signature: forgedSig,
	}); code != http.StatusForbidden {
		t.Fatalf("bob forged submit on alice node = %d (%s), want 403", code, raw)
	}

	// Verify Alice's stake was NOT slashed by Bob's rejected attempt, and Alice's valid receipt succeeds!
	validPayload := CommunityReceiptPayloadIn{
		LeaseID:          lease.LeaseID,
		TaskID:           lease.TaskID,
		TaskKind:         lease.TaskKind,
		DeviceID:         "hanzo-alice-dev-1",
		EpochDate:        lease.EpochDate,
		Nonce:            lease.Nonce,
		OutputDigest:     "sha256:alicevalid",
		VerifierPassed:   true,
		VerifierPassRate: 1.0,
		FrobeniusNorm:    1.2,
		CosineSimilarity: 0.95,
		IssuedAt:         now.Add(2 * time.Minute),
	}
	validID, validSig := signCommunityReceipt(t, kpAlice.priv, validPayload)
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/tasks/submit", alice, CommunityTaskSubmitIn{
		ReceiptID: validID,
		Payload:   validPayload,
		Signature: validSig,
	})
	if code != http.StatusOK {
		t.Fatalf("alice valid submit = %d (%s), want 200", code, raw)
	}
	var submitOut CommunityTaskSubmitOut
	if err := json.Unmarshal(raw, &submitOut); err != nil {
		t.Fatalf("decode alice submitOut: %v", err)
	}
	if !submitOut.Accepted || submitOut.Slashed {
		t.Fatalf("alice valid submit should be accepted and unslashed, got %+v", submitOut)
	}

	// 5. Legacy node with empty OwnerSubject == "" MUST fail closed (403) for plain member hanzo/bob!
	//    Seed a hanzo node via SuperAdmin, simulate a pre-ownership legacy row in SQLite
	//    (owner_subject = ''), and remount the app against the same dataDir.
	code, raw = meshReq(t, app, http.MethodPost, "/v1/network/nodes/register", asSuper(), CommunityNodeRegisterIn{
		DeviceID:         "hanzo-legacy-no-owner",
		OrgID:            HanzoOrg,
		ShareScope:       "network",
		PublicKey:        kpLegacy.pubB64,
		Backend:          "metal",
		MemoryGB:         64,
		OptedIn:          true,
		ConsentSigned:    true,
		BaseComputeScore: 5,
		Heartbeats:       makeHeartbeatRange("hanzo-legacy-no-owner", t0, now, 60*time.Second),
	})
	if code != http.StatusCreated {
		t.Fatalf("seed legacy empty-owner node = %d (%s), want 201", code, raw)
	}
	closeApp1()

	holder := newCommunityHolder(dir, luxlog.New("test"), clk.Now)
	cs, err := holder.Get()
	if err != nil {
		t.Fatalf("open community store for legacy row setup: %v", err)
	}
	if _, err := cs.db.ExecContext(context.Background(), `UPDATE community_nodes SET owner_subject = '' WHERE device_id = 'hanzo-legacy-no-owner'`); err != nil {
		t.Fatalf("clear owner_subject on legacy node: %v", err)
	}
	_ = holder.Close()

	app2, _ := mountCommunityApp(t, dir, clk)

	// Bob MUST be refused 403 on register, heartbeat, lease, and submit for legacy OwnerSubject == "" node.
	if code, raw = meshReq(t, app2, http.MethodPost, "/v1/network/nodes/register", bob, CommunityNodeRegisterIn{
		DeviceID: "hanzo-legacy-no-owner", ShareScope: "network", PublicKey: kpBob.pubB64, Backend: "metal", MemoryGB: 64,
	}); code != http.StatusForbidden {
		t.Fatalf("bob hijack legacy empty-owner register = %d (%s), want 403", code, raw)
	}
	if code, raw = meshReq(t, app2, http.MethodPost, "/v1/network/nodes/heartbeat", bob, CommunityHeartbeatBatchIn{
		Heartbeats: []CommunityHeartbeatSample{{
			DeviceID: "hanzo-legacy-no-owner", Timestamp: now.Add(time.Minute), OptedIn: true, Idle: true, Signed: true,
		}},
	}); code != http.StatusForbidden {
		t.Fatalf("bob hijack legacy empty-owner heartbeat = %d (%s), want 403", code, raw)
	}
	if code, raw = meshReq(t, app2, http.MethodPost, "/v1/network/tasks/lease", bob, CommunityTaskLeaseIn{
		DeviceID: "hanzo-legacy-no-owner",
	}); code != http.StatusForbidden {
		t.Fatalf("bob hijack legacy empty-owner lease = %d (%s), want 403", code, raw)
	}
	if code, raw = meshReq(t, app2, http.MethodPost, "/v1/network/tasks/submit", bob, CommunityTaskSubmitIn{
		ReceiptID: "rcpt-legacy-bob",
		Payload:   CommunityReceiptPayloadIn{DeviceID: "hanzo-legacy-no-owner"},
	}); code != http.StatusForbidden {
		t.Fatalf("bob hijack legacy empty-owner submit = %d (%s), want 403", code, raw)
	}

	// Hanzo org admin CAN still manage the org's legacy node.
	if code, raw = meshReq(t, app2, http.MethodPost, "/v1/network/nodes/heartbeat", hanzoAdmin, CommunityHeartbeatBatchIn{
		Heartbeats: []CommunityHeartbeatSample{{
			DeviceID: "hanzo-legacy-no-owner", Timestamp: now.Add(time.Minute), OptedIn: true, Idle: true, Signed: true,
		}},
	}); code != http.StatusOK {
		t.Fatalf("hanzo org admin heartbeat legacy node = %d (%s), want 200", code, raw)
	}
}
