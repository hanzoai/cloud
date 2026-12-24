package provenance

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func fixtureSpec(now time.Time) DeliverableSpec {
	return DeliverableSpec{
		ArtifactName:   "agent-deliverable-release.tar.gz",
		SourceRepoURI:  "https://git.hanzo.ai/acme/agent-service",
		SourceRef:      "refs/heads/main",
		SourceRevision: "2776234d64642febfe7dfa6efe2dd9c94fbfc065",
		ToolchainName:  "go1.27.3-linux-amd64",
		ToolchainDig:   "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		RuntimeURI:     "visor://hanzo.ai/sandboxes/agent-runner:v1.4.2",
		RuntimeDigest:  "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		BuilderID:      "https://git.hanzo.ai/hanzo/forge-runner/v1",
		InvocationID:   "inv-20261223-0001",
		TenantID:       "org_acme_prod",
		ProjectID:      "proj_billing_v2",
		TaskID:         "task_01JFK9X2A8B3C4D5E6F7",
		ForgeOrigin:    "https://git.hanzo.ai",
		IAMIssuer:      "https://hanzo.id",
		IAMAudience:    "https://git.hanzo.ai",
		StartedOn:      now.Add(-15 * time.Second),
		FinishedOn:     now,
	}
}

func fixturePolicy(ca *FulcioCA, tlog *TransparencyLog, spec DeliverableSpec) VerifyPolicy {
	return VerifyPolicy{
		FulcioRootPool:         ca.RootPool,
		RequireTlog:            true,
		TlogPubKey:             tlog.PublicKey(),
		TlogID:                 tlog.LogID(),
		AllowedBuilders:        map[string]bool{spec.BuilderID: true},
		ExpectedTenantID:       spec.TenantID,
		ExpectedIAMIssuer:      spec.IAMIssuer,
		ExpectedIAMAudience:    spec.IAMAudience,
		ExpectedSourceRevision: spec.SourceRevision,
		AllowedToolchains:      map[string]bool{spec.ToolchainDig: true},
		AllowedRuntimes:        map[string]bool{spec.RuntimeDigest: true},
	}
}

func TestKeylessSignAndVerifyRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	ca, err := NewFulcioCA(now)
	if err != nil {
		t.Fatalf("NewFulcioCA: %v", err)
	}
	tlog, err := NewTransparencyLog()
	if err != nil {
		t.Fatalf("NewTransparencyLog: %v", err)
	}
	artifact := []byte("compiled agent deliverable binary payload v1.0.0")
	spec := fixtureSpec(now)

	// Add prior entries so Merkle inclusion proof exercises multi-leaf tree paths.
	for i := 0; i < 5; i++ {
		if _, err := tlog.Append(DSSEEnvelope{PayloadType: DSSEPayloadTypeInToto, Payload: base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("seed-%d", i)))}, now); err != nil {
			t.Fatalf("seed tlog: %v", err)
		}
	}

	bundle, err := SignBundleKeyless(artifact, spec, ca, tlog, now)
	if err != nil {
		t.Fatalf("SignBundleKeyless: %v", err)
	}
	res, err := VerifyBundle(artifact, bundle, fixturePolicy(ca, tlog, spec))
	if err != nil {
		t.Fatalf("VerifyBundle failed on valid keyless bundle: %v", err)
	}
	if res.VerifiedSigner != spec.BuilderID {
		t.Fatalf("VerifiedSigner = %q, want %q", res.VerifiedSigner, spec.BuilderID)
	}
	if res.Statement.Predicate.BuildDefinition.ExternalParameters.SourceRevision != spec.SourceRevision {
		t.Fatalf("source_revision mismatch")
	}
}

func TestKeyedSignAndVerifyEd25519AndP256(t *testing.T) {
	now := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	tlog, err := NewTransparencyLog()
	if err != nil {
		t.Fatalf("NewTransparencyLog: %v", err)
	}
	artifact := []byte("ed25519 and p256 keyed artifact payload")
	spec := fixtureSpec(now)

	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	p256Priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}

	for _, tc := range []struct {
		name   string
		signer crypto.Signer
		pub    crypto.PublicKey
		keyID  string
	}{
		{"ed25519", edPriv, edPub, "hanzo-forge-ed25519-1"},
		{"ecdsa-p256", p256Priv, &p256Priv.PublicKey, "hanzo-forge-p256-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle, err := SignBundleKeyed(artifact, spec, tc.signer, tc.keyID, tlog, now)
			if err != nil {
				t.Fatalf("SignBundleKeyed: %v", err)
			}
			pol := VerifyPolicy{
				TrustedKeys:            map[string]crypto.PublicKey{tc.keyID: tc.pub},
				RequireTlog:            true,
				TlogPubKey:             tlog.PublicKey(),
				TlogID:                 tlog.LogID(),
				AllowedBuilders:        map[string]bool{spec.BuilderID: true},
				ExpectedTenantID:       spec.TenantID,
				ExpectedIAMIssuer:      spec.IAMIssuer,
				ExpectedIAMAudience:    spec.IAMAudience,
				ExpectedSourceRevision: spec.SourceRevision,
				AllowedToolchains:      map[string]bool{spec.ToolchainDig: true},
				AllowedRuntimes:        map[string]bool{spec.RuntimeDigest: true},
			}
			if _, err := VerifyBundle(artifact, bundle, pol); err != nil {
				t.Fatalf("VerifyBundle(%s): %v", tc.name, err)
			}
		})
	}
}

// TestTamperAndSubstitutionMatrix verifies all 12 tampering and unauthorized
// substitution vectors are rejected with typed errors.
func TestTamperAndSubstitutionMatrix(t *testing.T) {
	now := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	ca, err := NewFulcioCA(now)
	if err != nil {
		t.Fatalf("NewFulcioCA: %v", err)
	}
	rogueCA, err := NewFulcioCA(now)
	if err != nil {
		t.Fatalf("rogue NewFulcioCA: %v", err)
	}
	tlog, err := NewTransparencyLog()
	if err != nil {
		t.Fatalf("NewTransparencyLog: %v", err)
	}
	// Seed tlog so Merkle proof has multiple sibling hashes.
	for i := 0; i < 7; i++ {
		_, _ = tlog.Append(DSSEEnvelope{PayloadType: DSSEPayloadTypeInToto, Payload: base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("entry-%d", i)))}, now)
	}

	artifact := []byte("legitimate agent output artifact v1.0.0 — deterministic build")
	spec := fixtureSpec(now)
	validBundle, err := SignBundleKeyless(artifact, spec, ca, tlog, now)
	if err != nil {
		t.Fatalf("SignBundleKeyless: %v", err)
	}
	basePolicy := fixturePolicy(ca, tlog, spec)

	cloneBundle := func(b SigstoreBundle) SigstoreBundle {
		raw, _ := json.Marshal(b)
		var out SigstoreBundle
		_ = json.Unmarshal(raw, &out)
		return out
	}

	type vector struct {
		id      string
		wantErr error
		run     func() error
	}

	vectors := []vector{
		{
			id:      "V01_artifact_single_bit_flip",
			wantErr: ErrArtifactDigestMismatch,
			run: func() error {
				tampered := append([]byte(nil), artifact...)
				tampered[len(tampered)-1] ^= 0x01
				_, err := VerifyBundle(tampered, validBundle, basePolicy)
				return err
			},
		},
		{
			id:      "V02_unauthorized_artifact_substitution",
			wantErr: ErrArtifactDigestMismatch,
			run: func() error {
				substituted := []byte("maliciously substituted deliverable binary")
				_, err := VerifyBundle(substituted, validBundle, basePolicy)
				return err
			},
		},
		{
			id:      "V03_source_revision_tamper",
			wantErr: ErrSourceRevisionMismatch,
			run: func() error {
				badSpec := spec
				badSpec.SourceRevision = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
				b, err := SignBundleKeyless(artifact, badSpec, ca, tlog, now)
				if err != nil {
					return err
				}
				_, err = VerifyBundle(artifact, b, basePolicy)
				return err
			},
		},
		{
			id:      "V04_toolchain_digest_tamper",
			wantErr: ErrToolchainDigestMismatch,
			run: func() error {
				badSpec := spec
				badSpec.ToolchainDig = "0000000000000000000000000000000000000000000000000000000000000000"
				b, err := SignBundleKeyless(artifact, badSpec, ca, tlog, now)
				if err != nil {
					return err
				}
				_, err = VerifyBundle(artifact, b, basePolicy)
				return err
			},
		},
		{
			id:      "V05_runtime_digest_tamper",
			wantErr: ErrRuntimeDigestMismatch,
			run: func() error {
				badSpec := spec
				badSpec.RuntimeDigest = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
				b, err := SignBundleKeyless(artifact, badSpec, ca, tlog, now)
				if err != nil {
					return err
				}
				_, err = VerifyBundle(artifact, b, basePolicy)
				return err
			},
		},
		{
			id:      "V06_dsse_signature_bit_flip",
			wantErr: ErrSignatureInvalid,
			run: func() error {
				b := cloneBundle(validBundle)
				sigBytes, _ := base64.StdEncoding.DecodeString(b.DSSEEnvelope.Signatures[0].Sig)
				sigBytes[len(sigBytes)/2] ^= 0x80
				b.DSSEEnvelope.Signatures[0].Sig = base64.StdEncoding.EncodeToString(sigBytes)
				pol := basePolicy
				pol.RequireTlog = false // isolate DSSE signature check
				pol.VerifyAt = now
				_, err := VerifyBundle(artifact, b, pol)
				return err
			},
		},
		{
			id:      "V07_dsse_payload_type_confusion",
			wantErr: ErrSignatureInvalid,
			run: func() error {
				b := cloneBundle(validBundle)
				b.DSSEEnvelope.PayloadType = "application/json"
				pol := basePolicy
				pol.RequireTlog = false
				pol.VerifyAt = now
				_, err := VerifyBundle(artifact, b, pol)
				return err
			},
		},
		{
			id:      "V08_rogue_ca_untrusted_signer",
			wantErr: ErrCertificateInvalid,
			run: func() error {
				b, err := SignBundleKeyless(artifact, spec, rogueCA, tlog, now)
				if err != nil {
					return err
				}
				_, err = VerifyBundle(artifact, b, basePolicy)
				return err
			},
		},
		{
			id:      "V09_expired_ephemeral_certificate",
			wantErr: ErrCertificateInvalid,
			run: func() error {
				// Cert signed 2 hours earlier (TTL 10m), logged at now -> expired at integratedAt.
				ephKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
				certPEM, err := ca.IssueEphemeralCert(&ephKey.PublicKey, spec.BuilderID, spec.IAMIssuer, spec.IAMAudience, spec.TenantID, now.Add(-2*time.Hour), 10*time.Minute)
				if err != nil {
					return err
				}
				payload, _ := json.Marshal(BuildStatement(artifact, spec))
				env, alg, _ := SignDSSE(DSSEPayloadTypeInToto, payload, ephKey, "")
				entry, _ := tlog.Append(env, now)
				b := SigstoreBundle{
					MediaType: SigstoreBundleMediaTypeV03,
					VerificationMaterial: VerificationMaterial{
						CertificatePEM: certPEM,
						Algorithm:      alg,
						TlogEntries:    []TransparencyLogEntry{entry},
					},
					DSSEEnvelope: env,
				}
				_, err = VerifyBundle(artifact, b, basePolicy)
				return err
			},
		},
		{
			id:      "V10_cross_tenant_provenance_replay",
			wantErr: ErrTenantIsolationViolation,
			run: func() error {
				tenantBSpec := spec
				tenantBSpec.TenantID = "org_other_tenant"
				b, err := SignBundleKeyless(artifact, tenantBSpec, ca, tlog, now)
				if err != nil {
					return err
				}
				_, err = VerifyBundle(artifact, b, basePolicy)
				return err
			},
		},
		{
			id:      "V11_merkle_inclusion_proof_tamper",
			wantErr: ErrTlogProofInvalid,
			run: func() error {
				b := cloneBundle(validBundle)
				if len(b.VerificationMaterial.TlogEntries[0].Hashes) > 0 {
					h := b.VerificationMaterial.TlogEntries[0].Hashes[0]
					if h[0] == 'a' {
						b.VerificationMaterial.TlogEntries[0].Hashes[0] = "b" + h[1:]
					} else {
						b.VerificationMaterial.TlogEntries[0].Hashes[0] = "a" + h[1:]
					}
				}
				_, err := VerifyBundle(artifact, b, basePolicy)
				return err
			},
		},
		{
			id:      "V12_unauthorized_builder_downgrade",
			wantErr: ErrBuilderUnauthorized,
			run: func() error {
				badSpec := spec
				badSpec.BuilderID = "https://untrusted-ci.example/runner"
				b, err := SignBundleKeyless(artifact, badSpec, ca, tlog, now)
				if err != nil {
					return err
				}
				_, err = VerifyBundle(artifact, b, basePolicy)
				return err
			},
		},
	}

	for _, v := range vectors {
		t.Run(v.id, func(t *testing.T) {
			err := v.run()
			if err == nil {
				t.Fatalf("vector %s was ACCEPTED, expected error %v", v.id, v.wantErr)
			}
			if !errors.Is(err, v.wantErr) {
				t.Fatalf("vector %s returned %v, want errors.Is(_, %v)", v.id, err, v.wantErr)
			}
		})
	}
}

func TestConcurrentMultiTenantVerification(t *testing.T) {
	now := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	ca, err := NewFulcioCA(now)
	if err != nil {
		t.Fatalf("NewFulcioCA: %v", err)
	}
	tlog, err := NewTransparencyLog()
	if err != nil {
		t.Fatalf("NewTransparencyLog: %v", err)
	}

	const tenants = 8
	const perTenant = 16
	artifacts := make([][]byte, tenants)
	bundles := make([]SigstoreBundle, tenants)
	policies := make([]VerifyPolicy, tenants)

	for i := 0; i < tenants; i++ {
		spec := fixtureSpec(now)
		spec.TenantID = fmt.Sprintf("org_tenant_%02d", i)
		spec.TaskID = fmt.Sprintf("task_%02d", i)
		art := []byte(fmt.Sprintf("deliverable-bytes-for-tenant-%02d", i))
		b, err := SignBundleKeyless(art, spec, ca, tlog, now)
		if err != nil {
			t.Fatalf("sign tenant %d: %v", i, err)
		}
		artifacts[i] = art
		bundles[i] = b
		policies[i] = fixturePolicy(ca, tlog, spec)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, tenants*perTenant*2)
	for i := 0; i < tenants; i++ {
		for j := 0; j < perTenant; j++ {
			wg.Add(1)
			go func(ti int) {
				defer wg.Done()
				if _, err := VerifyBundle(artifacts[ti], bundles[ti], policies[ti]); err != nil {
					errCh <- fmt.Errorf("valid tenant %d failed: %w", ti, err)
				}
				// Cross-tenant check must always fail.
				other := (ti + 1) % tenants
				if _, err := VerifyBundle(artifacts[ti], bundles[ti], policies[other]); !errors.Is(err, ErrTenantIsolationViolation) {
					errCh <- fmt.Errorf("cross-tenant %d->%d got %v, want ErrTenantIsolationViolation", ti, other, err)
				}
			}(i)
		}
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func BenchmarkUnsignedSHA256_64KB(b *testing.B) {
	art := make([]byte, 64*1024)
	_, _ = rand.Read(art)
	sum := sha256.Sum256(art)
	expected := hex.EncodeToString(sum[:])
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := VerifyUnsignedSHA256Baseline(art, expected); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSignKeylessP256_64KB(b *testing.B) {
	now := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	ca, _ := NewFulcioCA(now)
	tlog, _ := NewTransparencyLog()
	art := make([]byte, 64*1024)
	_, _ = rand.Read(art)
	spec := fixtureSpec(now)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := SignBundleKeyless(art, spec, ca, tlog, now); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVerifyKeylessP256_64KB(b *testing.B) {
	now := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	ca, _ := NewFulcioCA(now)
	tlog, _ := NewTransparencyLog()
	art := make([]byte, 64*1024)
	_, _ = rand.Read(art)
	spec := fixtureSpec(now)
	bundle, err := SignBundleKeyless(art, spec, ca, tlog, now)
	if err != nil {
		b.Fatal(err)
	}
	pol := fixturePolicy(ca, tlog, spec)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := VerifyBundle(art, bundle, pol); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVerifyKeyedEd25519_64KB(b *testing.B) {
	now := time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)
	tlog, _ := NewTransparencyLog()
	edPub, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	art := make([]byte, 64*1024)
	_, _ = rand.Read(art)
	spec := fixtureSpec(now)
	bundle, err := SignBundleKeyed(art, spec, edPriv, "hanzo-ed25519-1", tlog, now)
	if err != nil {
		b.Fatal(err)
	}
	pol := VerifyPolicy{
		TrustedKeys:            map[string]crypto.PublicKey{"hanzo-ed25519-1": edPub},
		RequireTlog:            true,
		TlogPubKey:             tlog.PublicKey(),
		TlogID:                 tlog.LogID(),
		AllowedBuilders:        map[string]bool{spec.BuilderID: true},
		ExpectedTenantID:       spec.TenantID,
		ExpectedIAMIssuer:      spec.IAMIssuer,
		ExpectedIAMAudience:    spec.IAMAudience,
		ExpectedSourceRevision: spec.SourceRevision,
		AllowedToolchains:      map[string]bool{spec.ToolchainDig: true},
		AllowedRuntimes:        map[string]bool{spec.RuntimeDigest: true},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := VerifyBundle(art, bundle, pol); err != nil {
			b.Fatal(err)
		}
	}
}
