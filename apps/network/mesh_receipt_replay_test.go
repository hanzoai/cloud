package network

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "hanzo.ai/sqlite"
)

func TestMeshStoreReceiptEnvelopeDeterministicReplay(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mesh.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	st, err := openMeshStore(db)
	if err != nil {
		t.Fatalf("openMeshStore: %v", err)
	}
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	now := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)

	for _, n := range []meshNodeRow{
		{NodeID: "node-a", Org: "acme", FailureDomain: "us-west-1", ExecutionClasses: []string{ExecClassServer}, StorageGB: 100, AvailableHoursPerDay: 24, TrustTier: TrustTierOrg, Status: NodeStatusOnline, LastHeartbeatAt: now, CreatedAt: now, UpdatedAt: now},
		{NodeID: "node-b", Org: "acme", FailureDomain: "us-east-1", ExecutionClasses: []string{ExecClassServer}, StorageGB: 100, AvailableHoursPerDay: 24, TrustTier: TrustTierOrg, Status: NodeStatusOnline, LastHeartbeatAt: now, CreatedAt: now, UpdatedAt: now},
		{NodeID: "node-c", Org: "acme", FailureDomain: "eu-west-1", ExecutionClasses: []string{ExecClassServer}, StorageGB: 100, AvailableHoursPerDay: 24, TrustTier: TrustTierOrg, Status: NodeStatusOnline, LastHeartbeatAt: now, CreatedAt: now, UpdatedAt: now},
	} {
		if _, err := st.UpsertNode(ctx, n); err != nil {
			t.Fatalf("UpsertNode(%s): %v", n.NodeID, err)
		}
	}

	manifest, digest, err := normalizeManifest(MeshApplicationManifest{
		App:     "ledger-ui",
		Version: "1.0.0",
		Policy: MeshPublishPolicy{
			Mode: PublishModePrivateMesh,
			Replication: MeshReplicationPolicy{
				Min:            2,
				FailureDomains: FailureDomainsIndependent,
			},
			Execution: MeshExecutionPolicy{
				Classes:        []string{ExecClassServer},
				Checkpointable: true,
				Migratable:     true,
			},
			Data: MeshDataPolicy{
				PublicArtifacts: PublicArtifactsPermitted,
				PrivateRecords:  PrivateRecordsAuthorizedNodesOnly,
				Credentials:     CredentialsNeverReplicate,
			},
		},
	})
	if err != nil {
		t.Fatalf("normalizeManifest: %v", err)
	}

	_, placements, _, err := st.PublishAndPlace(ctx, "acme", manifest, digest, now, defaultHeartbeatTTL)
	if err != nil {
		t.Fatalf("PublishAndPlace: %v", err)
	}
	if len(placements) != 2 {
		t.Fatalf("initial placements = %d, want 2", len(placements))
	}

	// Pick one initially placed node as victim and identify the third spare node.
	victim := placements[0]
	placedSet := map[string]bool{}
	for _, p := range placements {
		placedSet[p.NodeID] = true
	}
	var spare string
	for _, cand := range []string{"node-a", "node-b", "node-c"} {
		if !placedSet[cand] {
			spare = cand
			break
		}
	}
	if spare == "" {
		t.Fatalf("expected 1 spare node out of 3, placements=%+v", placements)
	}

	// Mark victim offline and reconcile -> spare replaces victim with a canonical failover receipt.
	if _, err := st.UpsertNode(ctx, meshNodeRow{
		NodeID: victim.NodeID, Org: "acme", FailureDomain: victim.FailureDomain,
		ExecutionClasses: []string{ExecClassServer}, StorageGB: 100, AvailableHoursPerDay: 24,
		TrustTier: TrustTierOrg, Status: NodeStatusOffline,
		LastHeartbeatAt: now.Add(time.Minute), UpdatedAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("mark %s offline: %v", victim.NodeID, err)
	}
	_, plan, failoverReceipts, err := st.Reconcile(ctx, "ledger-ui", now.Add(time.Minute), defaultHeartbeatTTL)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(failoverReceipts) != 1 || failoverReceipts[0].EvictedNode != victim.NodeID || failoverReceipts[0].ReplacementNode != spare {
		t.Fatalf("unexpected failover receipts: %+v (want evicted=%s replacement=%s)", failoverReceipts, victim.NodeID, spare)
	}

	// Deterministic replay from ML-DSA-65 signed mesh_receipt_envelopes must match SQL placements exactly.
	envelopes, err := st.ListReceiptEnvelopes(ctx, "ledger-ui")
	if err != nil {
		t.Fatalf("ListReceiptEnvelopes: %v", err)
	}
	for i, env := range envelopes {
		if err := env.VerifyMLDSA65(st.PublicKey()); err != nil {
			t.Fatalf("envelope[%d] ML-DSA-65 verify failed: %v", i, err)
		}
	}
	replay1, err := st.ReplayFromReceipts(ctx, "ledger-ui")
	if err != nil {
		t.Fatalf("ReplayFromReceipts #1: %v", err)
	}
	replay2, err := st.ReplayVerifiedFromReceipts(ctx, "ledger-ui", st.PublicKey(), "acme")
	if err != nil {
		t.Fatalf("ReplayVerifiedFromReceipts #2: %v", err)
	}
	if replay1.StateHash == "" || replay1.StateHash != replay2.StateHash {
		t.Fatalf("replay hashes diverged: %q vs %q", replay1.StateHash, replay2.StateHash)
	}
	pl := replay1.Placements["acme/ledger-ui"]
	if pl == nil {
		t.Fatal("missing replayed placement for acme/ledger-ui")
	}
	if len(pl.ActiveNodes) != len(plan.active) {
		t.Fatalf("replayed active nodes = %d, want %d", len(pl.ActiveNodes), len(plan.active))
	}
	for _, want := range plan.active {
		if _, ok := pl.ActiveNodes[want.NodeID]; !ok {
			t.Errorf("SQL active node %q missing from replayed placements %+v", want.NodeID, pl.ActiveNodes)
		}
	}
	if _, stillThere := pl.ActiveNodes[victim.NodeID]; stillThere {
		t.Fatalf("evicted %s still in replayed placements", victim.NodeID)
	}
}
