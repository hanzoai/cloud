package provenance

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// Sigstore Fulcio OIDs for OIDC identity binding in X.509 certificates.
var (
	OIDFulcioIssuerV1  = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 1}
	OIDFulcioIssuerV2  = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 8}
	OIDHanzoAudience   = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 21}
	OIDHanzoTenantBind = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, 22}
)

// PAE encodes the canonical DSSE v1 Pre-Authentication Encoding:
// "DSSEv1 " + LEN(payloadType) + " " + payloadType + " " + LEN(payload) + " " + payload.
func PAE(payloadType string, payload []byte) []byte {
	prefix := "DSSEv1 " + strconv.Itoa(len(payloadType)) + " " + payloadType + " " + strconv.Itoa(len(payload)) + " "
	out := make([]byte, 0, len(prefix)+len(payload))
	out = append(out, prefix...)
	out = append(out, payload...)
	return out
}

// BuildStatement constructs a canonical in-toto v1 / SLSA v1.2 provenance statement
// for the given artifact bytes and DeliverableSpec.
func BuildStatement(artifact []byte, spec DeliverableSpec) InTotoStatement {
	sum := sha256.Sum256(artifact)
	artHex := hex.EncodeToString(sum[:])

	deps := []ResourceDescriptor{
		{
			URI:    spec.SourceRepoURI + "@" + spec.SourceRef,
			Name:   "source_revision",
			Digest: map[string]string{"gitCommit": spec.SourceRevision},
		},
		{
			URI:    "toolchain://" + spec.ToolchainName,
			Name:   "toolchain",
			Digest: map[string]string{"sha256": spec.ToolchainDig},
		},
		{
			URI:    spec.RuntimeURI,
			Name:   "runtime",
			Digest: map[string]string{"sha256": spec.RuntimeDigest},
		},
	}

	return InTotoStatement{
		Type: InTotoStatementTypeV1,
		Subject: []Subject{
			{
				Name:   spec.ArtifactName,
				Digest: map[string]string{"sha256": artHex},
			},
		},
		PredicateType: SLSAProvenancePredicateV1,
		Predicate: SLSAProvenanceV1{
			BuildDefinition: BuildDefinition{
				BuildType: HanzoAgentBuildTypeV1,
				ExternalParameters: ExternalParameters{
					SourceRepoURI:  spec.SourceRepoURI,
					SourceRef:      spec.SourceRef,
					SourceRevision: spec.SourceRevision,
					ToolchainName:  spec.ToolchainName,
					ToolchainDig:   spec.ToolchainDig,
					TaskID:         spec.TaskID,
				},
				InternalParameters: InternalParameters{
					TenantID:      spec.TenantID,
					ProjectID:     spec.ProjectID,
					RuntimeURI:    spec.RuntimeURI,
					RuntimeDigest: spec.RuntimeDigest,
					ForgeOrigin:   spec.ForgeOrigin,
					IAMIssuer:     spec.IAMIssuer,
					IAMAudience:   spec.IAMAudience,
				},
				ResolvedDependencies: deps,
			},
			RunDetails: RunDetails{
				Builder: Builder{
					ID:      spec.BuilderID,
					Version: map[string]string{"slsa": "1.2", "hanzo-cloud": "v1"},
				},
				Metadata: BuildMetadata{
					InvocationID: spec.InvocationID,
					StartedOn:    spec.StartedOn.UTC(),
					FinishedOn:   spec.FinishedOn.UTC(),
				},
			},
		},
	}
}

// SignDSSE wraps a payload in a DSSE v1 envelope signed with ECDSA P-256 or Ed25519.
func SignDSSE(payloadType string, payload []byte, signer crypto.Signer, keyID string) (DSSEEnvelope, string, error) {
	pae := PAE(payloadType, payload)
	var (
		sig []byte
		alg string
		err error
	)
	switch k := signer.(type) {
	case *ecdsa.PrivateKey:
		digest := sha256.Sum256(pae)
		sig, err = ecdsa.SignASN1(rand.Reader, k, digest[:])
		alg = "ecdsa-p256-sha256"
	case ed25519.PrivateKey:
		sig = ed25519.Sign(k, pae)
		alg = "ed25519"
	default:
		return DSSEEnvelope{}, "", fmt.Errorf("unsupported signer type %T", signer)
	}
	if err != nil {
		return DSSEEnvelope{}, "", err
	}
	return DSSEEnvelope{
		PayloadType: payloadType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
		Signatures: []DSSESignature{
			{
				KeyID: keyID,
				Sig:   base64.StdEncoding.EncodeToString(sig),
			},
		},
	}, alg, nil
}

// VerifyDSSE verifies a DSSE envelope signature against the given public key.
func VerifyDSSE(env DSSEEnvelope, pub crypto.PublicKey) ([]byte, error) {
	if env.PayloadType != DSSEPayloadTypeInToto {
		return nil, fmt.Errorf("unexpected DSSE payloadType %q", env.PayloadType)
	}
	if len(env.Signatures) == 0 {
		return nil, errors.New("DSSE envelope has no signatures")
	}
	payload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 DSSE payload: %w", err)
	}
	sig, err := base64.StdEncoding.DecodeString(env.Signatures[0].Sig)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 DSSE signature: %w", err)
	}
	pae := PAE(env.PayloadType, payload)

	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		digest := sha256.Sum256(pae)
		if !ecdsa.VerifyASN1(k, digest[:], sig) {
			return nil, errors.New("ECDSA P-256 DSSE signature verification failed")
		}
		return payload, nil
	case ed25519.PublicKey:
		if !ed25519.Verify(k, pae, sig) {
			return nil, errors.New("Ed25519 DSSE signature verification failed")
		}
		return payload, nil
	default:
		return nil, fmt.Errorf("unsupported public key type %T", pub)
	}
}

// FulcioCA is an in-process Fulcio-compatible short-lived OIDC certificate authority
// for keyless Cosign signing (10-minute default cert lifetime bound to IAM OIDC claims).
type FulcioCA struct {
	RootCert *x509.Certificate
	RootKey  *ecdsa.PrivateKey
	RootPool *x509.CertPool
}

// NewFulcioCA creates a fresh ECDSA P-256 root CA for reproducible keyless tests/harnesses.
func NewFulcioCA(now time.Time) (*FulcioCA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Hanzo Fulcio Root CA", Organization: []string{"Hanzo AI"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &FulcioCA{RootCert: cert, RootKey: key, RootPool: pool}, nil
}

// IssueEphemeralCert mints a short-lived (10m) code-signing X.509 certificate binding
// the ephemeral P-256 public key to an OIDC subject URI, IAM issuer, audience, and tenant.
func (ca *FulcioCA) IssueEphemeralCert(pub *ecdsa.PublicKey, subjectURI, issuer, audience, tenantID string, now time.Time, ttl time.Duration) (string, error) {
	u, err := url.Parse(subjectURI)
	if err != nil {
		return "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return "", err
	}
	issuerASN1, err := asn1.Marshal(issuer)
	if err != nil {
		return "", err
	}
	audASN1, err := asn1.Marshal(audience)
	if err != nil {
		return "", err
	}
	tenantASN1, err := asn1.Marshal(tenantID)
	if err != nil {
		return "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: subjectURI},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(ttl),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		URIs:         []*url.URL{u},
		ExtraExtensions: []pkix.Extension{
			{Id: OIDFulcioIssuerV1, Value: []byte(issuer)},
			{Id: OIDFulcioIssuerV2, Value: issuerASN1},
			{Id: OIDHanzoAudience, Value: audASN1},
			{Id: OIDHanzoTenantBind, Value: tenantASN1},
		},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.RootCert, pub, ca.RootKey)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), nil
}

// TransparencyLog is an in-process RFC 6962 SHA-256 Merkle transparency log
// (Rekor-compatible) issuing signed checkpoints and verifiable inclusion proofs.
type TransparencyLog struct {
	mu     sync.Mutex
	leaves [][]byte
	pub    ed25519.PublicKey
	priv   ed25519.PrivateKey
	logID  string
}

// NewTransparencyLog initializes a fresh RFC 6962 Merkle transparency log.
func NewTransparencyLog() (*TransparencyLog, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	id := sha256.Sum256(pub)
	return &TransparencyLog{
		pub:   pub,
		priv:  priv,
		logID: hex.EncodeToString(id[:]),
	}, nil
}

// PublicKey returns the log's Ed25519 checkpoint signing public key.
func (l *TransparencyLog) PublicKey() ed25519.PublicKey { return l.pub }

// LogID returns the SHA-256 hex identifier of the log's public key.
func (l *TransparencyLog) LogID() string { return l.logID }

func merkleLeafHash(data []byte) []byte {
	h := sha256.New()
	h.Write([]byte{0x00})
	h.Write(data)
	return h.Sum(nil)
}

func merkleNodeHash(left, right []byte) []byte {
	h := sha256.New()
	h.Write([]byte{0x01})
	h.Write(left)
	h.Write(right)
	return h.Sum(nil)
}

func largestPowerOf2LessThan(n int) int {
	p := 1
	for p<<1 < n {
		p <<= 1
	}
	return p
}

func merkleRoot(leaves [][]byte) []byte {
	n := len(leaves)
	if n == 0 {
		h := sha256.Sum256(nil)
		return h[:]
	}
	if n == 1 {
		return leaves[0]
	}
	k := largestPowerOf2LessThan(n)
	return merkleNodeHash(merkleRoot(leaves[:k]), merkleRoot(leaves[k:]))
}

func inclusionProof(leaves [][]byte, idx int) [][]byte {
	n := len(leaves)
	if n <= 1 {
		return nil
	}
	k := largestPowerOf2LessThan(n)
	if idx < k {
		p := inclusionProof(leaves[:k], idx)
		return append(p, merkleRoot(leaves[k:]))
	}
	p := inclusionProof(leaves[k:], idx-k)
	return append(p, merkleRoot(leaves[:k]))
}

// VerifyInclusionProof verifies an RFC 6962 Merkle inclusion proof offline.
func VerifyInclusionProof(leafHash []byte, idx, treeSize int64, proof [][]byte, expectedRoot []byte) bool {
	if idx < 0 || treeSize <= 0 || idx >= treeSize {
		return false
	}
	fn := uint64(idx)
	sn := uint64(treeSize - 1)
	r := leafHash
	for _, sibling := range proof {
		if sn == 0 {
			return false
		}
		if fn&1 == 1 || fn == sn {
			r = merkleNodeHash(sibling, r)
			for fn&1 == 0 && fn != 0 {
				fn >>= 1
				sn >>= 1
			}
		} else {
			r = merkleNodeHash(r, sibling)
		}
		fn >>= 1
		sn >>= 1
	}
	if sn != 0 {
		return false
	}
	return hex.EncodeToString(r) == hex.EncodeToString(expectedRoot)
}

func checkpointPayload(logID string, treeSize int64, rootHex string, integratedTime int64) []byte {
	return []byte(fmt.Sprintf("hanzo-rekor-v1\n%s\n%d\n%s\n%d", logID, treeSize, rootHex, integratedTime))
}

// Append records a DSSE envelope in the Merkle log and returns its signed inclusion proof.
func (l *TransparencyLog) Append(env DSSEEnvelope, now time.Time) (TransparencyLogEntry, error) {
	raw, err := json.Marshal(env)
	if err != nil {
		return TransparencyLogEntry{}, err
	}
	leaf := merkleLeafHash(raw)

	l.mu.Lock()
	idx := len(l.leaves)
	l.leaves = append(l.leaves, leaf)
	treeSize := len(l.leaves)
	root := merkleRoot(l.leaves)
	proof := inclusionProof(l.leaves, idx)
	l.mu.Unlock()

	rootHex := hex.EncodeToString(root)
	hashes := make([]string, len(proof))
	for i, p := range proof {
		hashes[i] = hex.EncodeToString(p)
	}
	ts := now.UTC().Unix()
	cpSig := ed25519.Sign(l.priv, checkpointPayload(l.logID, int64(treeSize), rootHex, ts))

	return TransparencyLogEntry{
		LogIndex:       int64(idx),
		LogID:          l.logID,
		IntegratedTime: ts,
		TreeSize:       int64(treeSize),
		RootHash:       rootHex,
		LeafHash:       hex.EncodeToString(leaf),
		Hashes:         hashes,
		CheckpointSig:  base64.StdEncoding.EncodeToString(cpSig),
	}, nil
}

// SignBundleKeyless signs an artifact's SLSA v1.2 provenance using an ephemeral
// ECDSA P-256 key, Fulcio-style OIDC X.509 cert, and RFC 6962 transparency log.
func SignBundleKeyless(artifact []byte, spec DeliverableSpec, ca *FulcioCA, tlog *TransparencyLog, now time.Time) (SigstoreBundle, error) {
	ephKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return SigstoreBundle{}, err
	}
	certPEM, err := ca.IssueEphemeralCert(&ephKey.PublicKey, spec.BuilderID, spec.IAMIssuer, spec.IAMAudience, spec.TenantID, now, 10*time.Minute)
	if err != nil {
		return SigstoreBundle{}, err
	}
	stmt := BuildStatement(artifact, spec)
	payload, err := json.Marshal(stmt)
	if err != nil {
		return SigstoreBundle{}, err
	}
	env, alg, err := SignDSSE(DSSEPayloadTypeInToto, payload, ephKey, "")
	if err != nil {
		return SigstoreBundle{}, err
	}
	entry, err := tlog.Append(env, now)
	if err != nil {
		return SigstoreBundle{}, err
	}
	return SigstoreBundle{
		MediaType: SigstoreBundleMediaTypeV03,
		VerificationMaterial: VerificationMaterial{
			CertificatePEM: certPEM,
			Algorithm:      alg,
			TlogEntries:    []TransparencyLogEntry{entry},
		},
		DSSEEnvelope: env,
	}, nil
}

// SignBundleKeyed signs an artifact's SLSA v1.2 provenance with a static keypair
// (ECDSA P-256 or Ed25519) and optional transparency log entry.
func SignBundleKeyed(artifact []byte, spec DeliverableSpec, signer crypto.Signer, keyID string, tlog *TransparencyLog, now time.Time) (SigstoreBundle, error) {
	stmt := BuildStatement(artifact, spec)
	payload, err := json.Marshal(stmt)
	if err != nil {
		return SigstoreBundle{}, err
	}
	env, alg, err := SignDSSE(DSSEPayloadTypeInToto, payload, signer, keyID)
	if err != nil {
		return SigstoreBundle{}, err
	}
	var entries []TransparencyLogEntry
	if tlog != nil {
		entry, err := tlog.Append(env, now)
		if err != nil {
			return SigstoreBundle{}, err
		}
		entries = []TransparencyLogEntry{entry}
	}
	return SigstoreBundle{
		MediaType: SigstoreBundleMediaTypeV03,
		VerificationMaterial: VerificationMaterial{
			PublicKeyID: keyID,
			Algorithm:   alg,
			TlogEntries: entries,
		},
		DSSEEnvelope: env,
	}, nil
}
