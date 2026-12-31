// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package network

import (
	"fmt"
	"testing"
	"time"
)

func BenchmarkMeshReceiptReplay100(b *testing.B) {
	signer, err := NewMeshReceiptSigner(nil, "bench-mesh-key")
	if err != nil {
		b.Fatalf("NewMeshReceiptSigner: %v", err)
	}
	pub := signer.PublicKey()
	baseTime := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)

	stream := make([]MeshReceiptEnvelope, 0, 100)
	for i := 0; i < 90; i++ {
		appIdx := i % 5
		appName := fmt.Sprintf("mesh-app-%d", appIdx)
		kind := MeshReceiptKindPlacement
		outcome := MeshReceiptOutcomePlaced
		pl := &MeshPlacementEvidence{
			App:            appName,
			Revision:       int64(i/5 + 1),
			ManifestDigest: MeshSHA3Commitment([]byte(fmt.Sprintf("manifest-%d", appIdx))),
			NodeID:         fmt.Sprintf("node-%d", i%8),
			FailureDomain:  fmt.Sprintf("zone-%d", i%3),
			ExecutionClass: ExecClassServer,
			TrustTier:      TrustTierOrg,
			Seq:            int64(i + 1),
		}
		if i%3 == 1 {
			kind = MeshReceiptKindFailover
			outcome = MeshReceiptOutcomeReplaced
			pl.EvictedNode = fmt.Sprintf("node-%d", (i-1)%8)
			pl.ReplacementNode = fmt.Sprintf("node-%d", (i+1)%8)
			pl.Reason = "heartbeat_expired"
		}
		env := MeshReceiptEnvelope{
			ProtocolVersion:    MeshReceiptProtocolVersionV1,
			ServiceKind:        kind,
			NetworkID:          meshReceiptNetworkID,
			OrgID:              "acme",
			ProviderID:         meshReceiptProviderID,
			WorkerID:           pl.NodeID,
			LeaseID:            fmt.Sprintf("lease-%03d", i),
			LeaseKey:           fmt.Sprintf("/hanzo/ha/mesh/acme/%s", appName),
			FencingToken:       uint64(i + 1),
			InputCommitment:    MeshSHA3Commitment([]byte(fmt.Sprintf("in:%d", i))),
			OutputCommitment:   MeshSHA3Commitment([]byte(fmt.Sprintf("out:%d", i))),
			WorkloadCommitment: pl.ManifestDigest,
			Outcome:            outcome,
			Verification: MeshReceiptVerification{
				Method:      "quasar-fenced-mldsa65",
				QuasarEpoch: uint64(i + 1),
				VerifierID:  "quasar-v1",
				Placement:   pl,
			},
			Finality: MeshReceiptFinalityRecorded,
			IssuedAt: baseTime.Add(time.Duration(i) * time.Second),
		}
		if err := signer.Sign(&env); err != nil {
			b.Fatalf("Sign(%d): %v", i, err)
		}
		stream = append(stream, env)
	}
	// Append 10 exact duplicates to exercise idempotent duplicate skipping.
	for i := 0; i < 10; i++ {
		stream = append(stream, stream[i*9])
	}

	b.Run("ReplayMeshReceipts", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			st, err := ReplayMeshReceipts(stream, pub, "acme")
			if err != nil {
				b.Fatalf("ReplayMeshReceipts: %v", err)
			}
			if st.UniqueReceipts != 90 || st.DuplicatesSkipped != 10 {
				b.Fatalf("unexpected counts: unique=%d dup=%d", st.UniqueReceipts, st.DuplicatesSkipped)
			}
		}
	})

	b.Run("ValidateAndCanonical", func(b *testing.B) {
		env := stream[0]
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := env.Validate(); err != nil {
				b.Fatalf("Validate: %v", err)
			}
			if _, err := env.canonicalBodyBytes(); err != nil {
				b.Fatalf("canonicalBodyBytes: %v", err)
			}
		}
	})

	b.Run("VerifyMLDSA65", func(b *testing.B) {
		env := stream[0]
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if err := env.VerifyMLDSA65(pub); err != nil {
				b.Fatalf("VerifyMLDSA65: %v", err)
			}
		}
	})
}
