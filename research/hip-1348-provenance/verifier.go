package provenance

import (
	"crypto"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"time"
)

// Typed verification errors so callers and audit logs can distinguish
// tampering, substitution, trust-root, and multi-tenant isolation failures.
var (
	ErrInvalidMediaType        = errors.New("provenance: invalid Sigstore bundle mediaType")
	ErrSignatureInvalid        = errors.New("provenance: DSSE signature verification failed")
	ErrCertificateInvalid      = errors.New("provenance: X.509 certificate verification failed")
	ErrTlogProofInvalid        = errors.New("provenance: transparency log inclusion proof failed")
	ErrArtifactDigestMismatch  = errors.New("provenance: artifact SHA-256 digest mismatch (tamper or substitution)")
	ErrBuilderUnauthorized     = errors.New("provenance: builder ID not in allowed policy")
	ErrSourceRevisionMismatch  = errors.New("provenance: source_revision does not match expected commit")
	ErrToolchainDigestMismatch = errors.New("provenance: toolchain digest does not match policy")
	ErrRuntimeDigestMismatch   = errors.New("provenance: runtime digest does not match policy")
	ErrTenantIsolationViolation = errors.New("provenance: cross-tenant provenance substitution rejected")
	ErrIAMBindingMismatch      = errors.New("provenance: IAM issuer or audience mismatch")
	ErrMissingRequiredField    = errors.New("provenance: required SLSA v1.2 provenance field missing")
)

// VerifyPolicy declares the trust roots and SLSA v1.2 constraints required for acceptance.
type VerifyPolicy struct {
	// Trust roots (provide FulcioRootPool for keyless, or TrustedKeys for keyed).
	FulcioRootPool *x509.CertPool
	TrustedKeys    map[string]crypto.PublicKey

	// Transparency log verification (required when RequireTlog is true).
	RequireTlog bool
	VerifyAt    time.Time // optional clock override when RequireTlog is false
	TlogPubKey  ed25519.PublicKey
	TlogID      string

	// SLSA v1.2 + Hanzo Cloud/Forge policy constraints.
	AllowedBuilders        map[string]bool
	ExpectedTenantID       string
	ExpectedIAMIssuer      string
	ExpectedIAMAudience    string
	ExpectedSourceRevision string // optional exact pin; non-empty always required in statement
	AllowedToolchains      map[string]bool
	AllowedRuntimes        map[string]bool
}

// VerifyResult contains the verified SLSA v1.2 statement and identity metadata.
type VerifyResult struct {
	Statement      InTotoStatement
	VerifiedSigner string
	IntegratedTime time.Time
}

// VerifyBundle validates a Cosign/Sigstore Bundle v0.3 against actual artifact bytes
// and the caller's VerifyPolicy.
func VerifyBundle(artifact []byte, bundle SigstoreBundle, policy VerifyPolicy) (*VerifyResult, error) {
	if bundle.MediaType != SigstoreBundleMediaTypeV03 {
		return nil, fmt.Errorf("%w: got %q", ErrInvalidMediaType, bundle.MediaType)
	}

	// 1. Verify transparency log inclusion proof first (provides trusted integrated timestamp).
	var integratedAt time.Time
	if policy.RequireTlog {
		if len(bundle.VerificationMaterial.TlogEntries) == 0 {
			return nil, fmt.Errorf("%w: missing tlog entry", ErrTlogProofInvalid)
		}
		entry := bundle.VerificationMaterial.TlogEntries[0]
		if policy.TlogID != "" && entry.LogID != policy.TlogID {
			return nil, fmt.Errorf("%w: untrusted logId %q", ErrTlogProofInvalid, entry.LogID)
		}
		if len(policy.TlogPubKey) == 0 {
			return nil, fmt.Errorf("%w: missing tlog public key in policy", ErrTlogProofInvalid)
		}
		cpSig, err := base64.StdEncoding.DecodeString(entry.CheckpointSig)
		if err != nil || !ed25519.Verify(policy.TlogPubKey, checkpointPayload(entry.LogID, entry.TreeSize, entry.RootHash, entry.IntegratedTime), cpSig) {
			return nil, fmt.Errorf("%w: invalid checkpoint signature", ErrTlogProofInvalid)
		}
		rawEnv, err := json.Marshal(bundle.DSSEEnvelope)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrTlogProofInvalid, err)
		}
		computedLeaf := merkleLeafHash(rawEnv)
		if hex.EncodeToString(computedLeaf) != entry.LeafHash {
			return nil, fmt.Errorf("%w: envelope leaf hash mismatch", ErrTlogProofInvalid)
		}
		rootBytes, err := hex.DecodeString(entry.RootHash)
		if err != nil {
			return nil, fmt.Errorf("%w: bad rootHash hex", ErrTlogProofInvalid)
		}
		proofBytes := make([][]byte, len(entry.Hashes))
		for i, h := range entry.Hashes {
			b, err := hex.DecodeString(h)
			if err != nil {
				return nil, fmt.Errorf("%w: bad sibling hash hex", ErrTlogProofInvalid)
			}
			proofBytes[i] = b
		}
		if !VerifyInclusionProof(computedLeaf, entry.LogIndex, entry.TreeSize, proofBytes, rootBytes) {
			return nil, fmt.Errorf("%w: Merkle inclusion proof invalid", ErrTlogProofInvalid)
		}
		integratedAt = time.Unix(entry.IntegratedTime, 0).UTC()
	} else if !policy.VerifyAt.IsZero() {
		integratedAt = policy.VerifyAt.UTC()
	} else {
		integratedAt = time.Now().UTC()
	}

	// 2. Resolve and verify signer public key (keyless X.509 cert or keyed trust map).
	var (
		pubKey         crypto.PublicKey
		verifiedSigner string
		certIssuer     string
		certAudience   string
		certTenant     string
	)
	if bundle.VerificationMaterial.CertificatePEM != "" {
		if policy.FulcioRootPool == nil {
			return nil, fmt.Errorf("%w: no Fulcio root pool configured", ErrCertificateInvalid)
		}
		blk, _ := pem.Decode([]byte(bundle.VerificationMaterial.CertificatePEM))
		if blk == nil {
			return nil, fmt.Errorf("%w: invalid PEM", ErrCertificateInvalid)
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrCertificateInvalid, err)
		}
		if _, err := cert.Verify(x509.VerifyOptions{
			Roots:       policy.FulcioRootPool,
			CurrentTime: integratedAt,
			KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		}); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrCertificateInvalid, err)
		}
		pubKey = cert.PublicKey
		if len(cert.URIs) > 0 {
			verifiedSigner = cert.URIs[0].String()
		}
		for _, ext := range cert.Extensions {
			switch {
			case ext.Id.Equal(OIDFulcioIssuerV2):
				var s string
				if _, err := asn1.Unmarshal(ext.Value, &s); err == nil {
					certIssuer = s
				}
			case ext.Id.Equal(OIDHanzoAudience):
				var s string
				if _, err := asn1.Unmarshal(ext.Value, &s); err == nil {
					certAudience = s
				}
			case ext.Id.Equal(OIDHanzoTenantBind):
				var s string
				if _, err := asn1.Unmarshal(ext.Value, &s); err == nil {
					certTenant = s
				}
			}
		}
	} else {
		keyID := bundle.VerificationMaterial.PublicKeyID
		if keyID == "" && len(bundle.DSSEEnvelope.Signatures) > 0 {
			keyID = bundle.DSSEEnvelope.Signatures[0].KeyID
		}
		k, ok := policy.TrustedKeys[keyID]
		if !ok {
			return nil, fmt.Errorf("%w: unknown or untrusted keyID %q", ErrSignatureInvalid, keyID)
		}
		pubKey = k
		verifiedSigner = "key:" + keyID
	}

	// 3. Verify DSSE v1 envelope signature over PAE.
	payload, err := VerifyDSSE(bundle.DSSEEnvelope, pubKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSignatureInvalid, err)
	}

	// 4. Parse and validate in-toto v1 + SLSA v1.2 statement structure.
	var stmt InTotoStatement
	if err := json.Unmarshal(payload, &stmt); err != nil {
		return nil, fmt.Errorf("%w: invalid statement JSON: %v", ErrMissingRequiredField, err)
	}
	if stmt.Type != InTotoStatementTypeV1 || stmt.PredicateType != SLSAProvenancePredicateV1 {
		return nil, fmt.Errorf("%w: bad statement/predicate type", ErrMissingRequiredField)
	}
	if len(stmt.Subject) == 0 {
		return nil, fmt.Errorf("%w: empty subject list", ErrMissingRequiredField)
	}

	// 5. Constant-time artifact SHA-256 verification against actual deliverable bytes.
	actualSum := sha256.Sum256(artifact)
	actualHex := hex.EncodeToString(actualSum[:])
	expectedHex := stmt.Subject[0].Digest["sha256"]
	if expectedHex == "" || subtle.ConstantTimeCompare([]byte(actualHex), []byte(expectedHex)) != 1 {
		return nil, fmt.Errorf("%w: actual=%s attested=%s", ErrArtifactDigestMismatch, actualHex, expectedHex)
	}

	// 6. Enforce required Hanzo Cloud / Forge fields and policy constraints.
	ext := stmt.Predicate.BuildDefinition.ExternalParameters
	intl := stmt.Predicate.BuildDefinition.InternalParameters
	builderID := stmt.Predicate.RunDetails.Builder.ID

	if ext.SourceRevision == "" || ext.ToolchainDig == "" || intl.RuntimeDigest == "" || intl.TenantID == "" {
		return nil, fmt.Errorf("%w: source_revision, toolchain_digest, runtime_digest, and tenant_id are mandatory", ErrMissingRequiredField)
	}
	if len(policy.AllowedBuilders) > 0 && !policy.AllowedBuilders[builderID] {
		return nil, fmt.Errorf("%w: builder=%q", ErrBuilderUnauthorized, builderID)
	}
	if certIssuer != "" && verifiedSigner != "" && verifiedSigner != builderID {
		return nil, fmt.Errorf("%w: cert SAN %q != builder %q", ErrBuilderUnauthorized, verifiedSigner, builderID)
	}
	if policy.ExpectedSourceRevision != "" && ext.SourceRevision != policy.ExpectedSourceRevision {
		return nil, fmt.Errorf("%w: got %q want %q", ErrSourceRevisionMismatch, ext.SourceRevision, policy.ExpectedSourceRevision)
	}
	if len(policy.AllowedToolchains) > 0 && !policy.AllowedToolchains[ext.ToolchainDig] {
		return nil, fmt.Errorf("%w: digest=%q", ErrToolchainDigestMismatch, ext.ToolchainDig)
	}
	if len(policy.AllowedRuntimes) > 0 && !policy.AllowedRuntimes[intl.RuntimeDigest] {
		return nil, fmt.Errorf("%w: digest=%q", ErrRuntimeDigestMismatch, intl.RuntimeDigest)
	}
	if policy.ExpectedTenantID != "" {
		if intl.TenantID != policy.ExpectedTenantID {
			return nil, fmt.Errorf("%w: statement tenant %q != expected %q", ErrTenantIsolationViolation, intl.TenantID, policy.ExpectedTenantID)
		}
		if certTenant != "" && certTenant != policy.ExpectedTenantID {
			return nil, fmt.Errorf("%w: cert tenant %q != expected %q", ErrTenantIsolationViolation, certTenant, policy.ExpectedTenantID)
		}
	}
	if policy.ExpectedIAMIssuer != "" {
		if intl.IAMIssuer != policy.ExpectedIAMIssuer || (certIssuer != "" && certIssuer != policy.ExpectedIAMIssuer) {
			return nil, fmt.Errorf("%w: issuer mismatch", ErrIAMBindingMismatch)
		}
	}
	if policy.ExpectedIAMAudience != "" {
		if intl.IAMAudience != policy.ExpectedIAMAudience || (certAudience != "" && certAudience != policy.ExpectedIAMAudience) {
			return nil, fmt.Errorf("%w: audience mismatch", ErrIAMBindingMismatch)
		}
	}

	return &VerifyResult{
		Statement:      stmt,
		VerifiedSigner: verifiedSigner,
		IntegratedTime: integratedAt,
	}, nil
}

// VerifyUnsignedSHA256Baseline represents the pre-SLSA baseline (plain checksum sidecar)
// used in matched baseline experiments to contrast tamper/substitution detection rates.
func VerifyUnsignedSHA256Baseline(artifact []byte, expectedSHA256Hex string) error {
	sum := sha256.Sum256(artifact)
	actual := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expectedSHA256Hex)) != 1 {
		return ErrArtifactDigestMismatch
	}
	return nil
}
