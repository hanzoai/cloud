// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package billing

import (
	"fmt"
	"testing"
	"time"
)

func BenchmarkReplayReceipts100(b *testing.B) {
	sk, err := GenerateReceiptSignerKey()
	if err != nil {
		b.Fatalf("GenerateReceiptSignerKey: %v", err)
	}
	pub := sk.PublicKey()
	kinds := []ReceiptServiceKind{ServiceCompute, ServiceInference, ServicePlacement, ServiceFailover}
	baseTime := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC)

	stream := make([]ReceiptEnvelopeV1, 0, 100)
	for i := 0; i < 90; i++ {
		kind := kinds[i%len(kinds)]
		var pl *PlacementEvidence
		if kind == ServicePlacement {
			pl = &PlacementEvidence{
				App:            fmt.Sprintf("app-%d", i%5),
				Revision:       int64(i/5 + 1),
				ManifestDigest: SHA3Commitment([]byte(fmt.Sprintf("manifest-%d", i%5))),
				NodeID:         fmt.Sprintf("node-%d", i%8),
				FailureDomain:  fmt.Sprintf("zone-%d", i%3),
				Seq:            int64(i + 1),
			}
		} else if kind == ServiceFailover {
			pl = &PlacementEvidence{
				App:             fmt.Sprintf("app-%d", i%5),
				Revision:        int64(i/5 + 1),
				EvictedNode:     fmt.Sprintf("node-%d", (i+1)%8),
				ReplacementNode: fmt.Sprintf("node-%d", (i+2)%8),
				FailureDomain:   fmt.Sprintf("zone-%d", i%3),
				Seq:             int64(i + 1),
			}
		}
		env := ReceiptEnvelopeV1{
			ProtocolVersion:    ReceiptProtocolVersionV1,
			ServiceKind:        kind,
			NetworkID:          "hanzo-mainnet",
			OrgID:              "acme",
			ProviderID:         "provider-dgx",
			WorkerID:           fmt.Sprintf("worker-dgx-%02d", i%4),
			DeviceID:           "dev_0123456789abcdef0123456789abcdef",
			JobID:              fmt.Sprintf("job-%03d", i),
			AttemptID:          "attempt-1",
			LeaseID:            fmt.Sprintf("res-%03d", i),
			LeaseKey:           fmt.Sprintf("/hanzo/ha/compute/leases/dev-%02d", i%8),
			FencingToken:       uint64(i + 1),
			InputCommitment:    SHA3Commitment([]byte(fmt.Sprintf("input:%d", i))),
			OutputCommitment:   SHA3Commitment([]byte(fmt.Sprintf("output:%d", i))),
			WorkloadCommitment: SHA3Commitment([]byte(fmt.Sprintf("workload:%s", kind))),
			Consumption: ReceiptConsumption{
				DurationMS: 12500,
				GPUSeconds: 12.5,
				Units:      1,
				UnitName:   "job",
			},
			Outcome: OutcomeSucceeded,
			Pricing: ReceiptPricing{
				Currency:         "usd",
				AmountDecimal:    "1.25",
				UnitPriceDecimal: "1.25",
				PayerAccount:     "acme",
				PayeeAccount:     "provider:dgx",
				Model:            "nvidia-gb10",
				Project:          "default",
			},
			Verification: ReceiptVerification{
				Method:      "quasar-fenced-mldsa65",
				QuasarEpoch: uint64(i + 1),
				VerifierID:  "quasar-v1",
				Placement:   pl,
			},
			Finality: FinalityRecorded,
			IssuedAt: baseTime.Add(time.Duration(i) * time.Second),
		}
		if err := env.SignMLDSA65(sk, "key-worker-1"); err != nil {
			b.Fatalf("SignMLDSA65(%d): %v", i, err)
		}
		stream = append(stream, env)
	}
	for i := 0; i < 10; i++ {
		stream = append(stream, stream[i*9])
	}

	b.Run("ReplayReceipts", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			st, err := ReplayReceipts(stream)
			if err != nil {
				b.Fatalf("ReplayReceipts: %v", err)
			}
			if st.UniqueReceipts != 90 || st.DuplicatesSkipped != 10 {
				b.Fatalf("unexpected counts: unique=%d dup=%d", st.UniqueReceipts, st.DuplicatesSkipped)
			}
		}
	})

	b.Run("ReplayVerifiedReceipts", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			st, err := ReplayVerifiedReceipts(stream, pub)
			if err != nil {
				b.Fatalf("ReplayVerifiedReceipts: %v", err)
			}
			if st.UniqueReceipts != 90 || st.DuplicatesSkipped != 10 {
				b.Fatalf("unexpected counts: unique=%d dup=%d", st.UniqueReceipts, st.DuplicatesSkipped)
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
