// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

// Package pqpki implements a native 3-tier Pure-PQ (ML-DSA-65 / FIPS 204)
// internal network PKI & CA using Go 1.27.5's native crypto/mldsa and
// crypto/x509 ML-DSA X.509 certificate support:
//
//   - Tier 0 (Root CA): Hardware/Cloud KMS-resident PQ_SIGN_ML_DSA_65 key
//     exposed via crypto.Signer (GCPRootSigner). Private key material NEVER
//     leaves Google Cloud KMS. Signs the self-signed Root CA cert (MaxPathLen: 1,
//     10y) and Tier 1 Intermediate CA certs (MaxPathLen: 0, 30d-90d).
//   - Tier 1 (Intermediate CA): Fresh ML-DSA-65 keypair sealed at rest under a
//     32-byte Google Cloud HSM KEK via AES-256-GCM with AAD binding
//     ("hanzo-pqpki-intermediate-v1" + serial + notAfter). Unwrapped into RAM
//     only and zeroized on Close.
//   - Tier 2 (Workload Leaf Issuer): Short-lived ML-DSA-65 workload certs
//     (default 24h TTL, max 72h, IsCA: false, ServerAuth + ClientAuth) with
//     strict SPIFFE URIs and scoped DNS SANs, refusing wildcard and cross-service
//     SANs, plus lock-free atomic HotReloadSource for zero-downtime rotation.
package pqpki

import (
	"bytes"
	"context"
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCloudKMSEndpoint  = "https://cloudkms.googleapis.com/v1"
	defaultGCPSTSTokenURL    = "https://sts.googleapis.com/v1/token"
	defaultGCPOAuth2TokenURL = "https://oauth2.googleapis.com/token"
	defaultGCPMetadataURL    = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	cloudKMSScope            = "https://www.googleapis.com/auth/cloudkms"
	cloudPlatformScope       = "https://www.googleapis.com/auth/cloud-platform"
	gcpAlgPQSignMLDSA65      = "PQ_SIGN_ML_DSA_65"
	maxGCPResponseBytes      = 1 << 20

	// DefaultRootCN is the canonical Tier 0 Root CA Common Name.
	DefaultRootCN = "Hanzo Root Pure-PQ ML-DSA-65 CA"
	// DefaultIntermediateCN is the canonical Tier 1 Intermediate CA Common Name.
	DefaultIntermediateCN = "Hanzo Cluster Pure-PQ Intermediate CA"
	// DefaultOrg is the canonical X.509 Organization name.
	DefaultOrg = "Hanzo AI, Inc."

	// DefaultRootTTL is 10 years.
	DefaultRootTTL = 10 * 365 * 24 * time.Hour
	// MinIntermediateTTL is the minimum Tier 1 Intermediate CA lifetime (30d).
	MinIntermediateTTL = 30 * 24 * time.Hour
	// DefaultIntermediateTTL is the default Tier 1 Intermediate CA lifetime (60d).
	DefaultIntermediateTTL = 60 * 24 * time.Hour
	// MaxIntermediateTTL is the maximum Tier 1 Intermediate CA lifetime (90d).
	MaxIntermediateTTL = 90 * 24 * time.Hour
)

var (
	// ErrInvalidCryptoKeyVersion indicates a malformed Cloud KMS key version name.
	ErrInvalidCryptoKeyVersion = errors.New("pqpki: invalid gcp kms cryptoKeyVersion name")
	// ErrUnsupportedAlgorithm indicates a key whose algorithm is not PQ_SIGN_ML_DSA_65.
	ErrUnsupportedAlgorithm = errors.New("pqpki: unsupported algorithm (must be PQ_SIGN_ML_DSA_65)")
	// ErrProtectionLevelNotHSM indicates a Cloud KMS key version that is not HSM-backed.
	ErrProtectionLevelNotHSM = errors.New("pqpki: gcp kms protectionLevel is not HSM")
	// ErrCRC32CMismatch indicates a failed CRC32C checksum check.
	ErrCRC32CMismatch = errors.New("pqpki: crc32c integrity check failed")
	// ErrInvalidValidity indicates a certificate TTL outside allowed policy bounds.
	ErrInvalidValidity = errors.New("pqpki: certificate validity out of allowed bounds")
	// ErrBlockedURL indicates an auth or Cloud KMS URL rejected by the strict
	// Google HTTPS host allowlist or forbidden credential_source.url.
	ErrBlockedURL = errors.New("pqpki: gcp url blocked by host allowlist")
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

// GCPRootSignerConfig configures a Tier 0 Root CA crypto.Signer backed by a
// Google Cloud KMS PQ_SIGN_ML_DSA_65 CryptoKeyVersion.
type GCPRootSignerConfig struct {
	// CryptoKeyVersion is the full Cloud KMS CryptoKeyVersion resource name:
	// projects/{p}/locations/{l}/keyRings/{kr}/cryptoKeys/{ck}/cryptoKeyVersions/{v}
	CryptoKeyVersion string

	// CredentialsJSON optionally supplies raw Google Cloud credentials JSON
	// ("external_account" or "service_account").
	CredentialsJSON []byte

	// CredentialsFile optionally points to a credentials JSON file on disk
	// (falls back to GOOGLE_APPLICATION_CREDENTIALS).
	CredentialsFile string

	// Endpoint overrides the Cloud KMS REST base URL (default:
	// https://cloudkms.googleapis.com/v1).
	Endpoint string

	// MetadataURL overrides the GCE metadata token endpoint.
	MetadataURL string

	// HTTPClient optionally overrides the HTTP client (default 15s timeout).
	HTTPClient *http.Client

	// TokenFunc optionally overrides OAuth2 access token acquisition.
	TokenFunc func(ctx context.Context) (string, error)

	// SignTimeout bounds each individual AsymmetricSign RPC (default 10s).
	SignTimeout time.Duration

	// RequireHSM, when true, rejects any Cloud KMS GetPublicKey or AsymmetricSign
	// response whose protectionLevel is not "HSM".
	RequireHSM bool

	// allowTestEndpoints relaxes the strict Google host allowlist ONLY for
	// in-package Go unit tests talking to loopback httptest servers. It is
	// unexported and can never be enabled via JSON or environment variables.
	allowTestEndpoints bool
}

// GCPRootSigner implements crypto.Signer directly over Google Cloud KMS
// AsymmetricSign for PQ_SIGN_ML_DSA_65. The Root CA private key NEVER leaves
// Google Cloud KMS.
type GCPRootSigner struct {
	keyVersion         string
	endpoint           string
	metadataURL        string
	credJSON           []byte
	credFile           string
	hc                 *http.Client
	tokenFunc          func(ctx context.Context) (string, error)
	signTimeout        time.Duration
	requireHSM         bool
	allowTestEndpoints bool
	protectionLevel    string
	pub                *mldsa.PublicKey

	tokMu     sync.Mutex
	cachedTok string
	tokExp    time.Time
}

var _ crypto.Signer = (*GCPRootSigner)(nil)

// NewGCPRootSigner fetches and validates the ML-DSA-65 public key from Google
// Cloud KMS (`GetPublicKey`), enforcing PQ_SIGN_ML_DSA_65 and CRC32C integrity,
// and returns a crypto.Signer ready for Go 1.27.5 x509.CreateCertificate.
func NewGCPRootSigner(ctx context.Context, cfg GCPRootSignerConfig) (*GCPRootSigner, error) {
	kv, err := validateCryptoKeyVersion(cfg.CryptoKeyVersion)
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = defaultCloudKMSEndpoint
	}
	endpoint, err = validateGoogleHTTPSURL(endpoint, cfg.allowTestEndpoints, isGCPKMSHost)
	if err != nil {
		return nil, fmt.Errorf("pqpki: endpoint: %w", err)
	}
	endpoint = strings.TrimRight(endpoint, "/")

	hc := noRedirectHTTPClient(cfg.HTTPClient)
	signTimeout := cfg.SignTimeout
	if signTimeout <= 0 {
		signTimeout = 10 * time.Second
	}
	credFile := strings.TrimSpace(cfg.CredentialsFile)
	if credFile == "" && len(cfg.CredentialsJSON) == 0 && cfg.TokenFunc == nil {
		credFile = strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))
	}

	s := &GCPRootSigner{
		keyVersion:         kv,
		endpoint:           endpoint,
		metadataURL:        strings.TrimSpace(cfg.MetadataURL),
		credJSON:           cfg.CredentialsJSON,
		credFile:           credFile,
		hc:                 hc,
		tokenFunc:          cfg.TokenFunc,
		signTimeout:        signTimeout,
		requireHSM:         cfg.RequireHSM,
		allowTestEndpoints: cfg.allowTestEndpoints,
	}
	pub, protLevel, err := s.fetchPublicKey(ctx)
	if err != nil {
		return nil, err
	}
	s.pub = pub
	s.protectionLevel = protLevel
	return s, nil
}

// ProtectionLevel returns the Cloud KMS protectionLevel reported by GetPublicKey
// (for example "HSM").
func (s *GCPRootSigner) ProtectionLevel() string {
	return s.protectionLevel
}

// Public returns the Tier 0 ML-DSA-65 *mldsa.PublicKey.
func (s *GCPRootSigner) Public() crypto.PublicKey {
	return s.pub
}

// PublicKey returns the typed *mldsa.PublicKey for callers that need it directly.
func (s *GCPRootSigner) PublicKey() *mldsa.PublicKey {
	return s.pub
}

// KeyVersion returns the validated Cloud KMS CryptoKeyVersion resource path.
func (s *GCPRootSigner) KeyVersion() string {
	return s.keyVersion
}

// Sign calls Google Cloud KMS AsymmetricSign with raw `data`, `dataCrc32c`,
// and verifies both `verifiedDataCrc32c` and `signatureCrc32c`, plus locally
// verifies the ML-DSA-65 signature against the cached public key.
//
// Per FIPS 204 and Go 1.27.5 crypto/x509, ML-DSA signs the raw message with
// opts.HashFunc() == crypto.Hash(0) (no pre-hashing).
func (s *GCPRootSigner) Sign(_ io.Reader, message []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts != nil && opts.HashFunc() != crypto.Hash(0) {
		return nil, fmt.Errorf("pqpki: ML-DSA-65 requires unhashed message (HashFunc == 0), got %v", opts.HashFunc())
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.signTimeout)
	defer cancel()
	return s.SignContext(ctx, message)
}

// SignContext performs a context-aware AsymmetricSign RPC against Google Cloud KMS.
func (s *GCPRootSigner) SignContext(ctx context.Context, message []byte) ([]byte, error) {
	token, err := s.accessToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("pqpki: gcp auth: %w", err)
	}

	reqBody := gcpAsymmetricSignRequest{
		Data:       base64.StdEncoding.EncodeToString(message),
		DataCrc32c: formatCRC32C(message),
	}
	targetURL := s.endpoint + "/" + s.keyVersion + ":asymmetricSign"

	var respBody gcpAsymmetricSignResponse
	if _, err := doGCPJSON(ctx, s.hc, http.MethodPost, targetURL, token, reqBody, &respBody); err != nil {
		return nil, fmt.Errorf("pqpki: gcp asymmetricSign: %w", err)
	}
	if respBody.Name != s.keyVersion {
		return nil, fmt.Errorf("pqpki: gcp asymmetricSign returned unexpected key version %q (want %q)", respBody.Name, s.keyVersion)
	}
	if s.requireHSM && respBody.ProtectionLevel != "HSM" {
		return nil, fmt.Errorf("%w: got %q", ErrProtectionLevelNotHSM, respBody.ProtectionLevel)
	}
	if !respBody.VerifiedDataCrc32c {
		return nil, fmt.Errorf("%w: server did not verify dataCrc32c", ErrCRC32CMismatch)
	}
	if !respBody.SignatureCrc32c.set {
		return nil, fmt.Errorf("%w: missing signatureCrc32c in response", ErrCRC32CMismatch)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(respBody.Signature))
	if err != nil || len(sig) == 0 {
		return nil, errors.New("pqpki: invalid base64 signature from gcp kms")
	}
	if crc32cSum(sig) != respBody.SignatureCrc32c.val {
		return nil, fmt.Errorf("%w: signature checksum mismatch", ErrCRC32CMismatch)
	}
	if err := mldsa.Verify(s.pub, message, sig, nil); err != nil {
		return nil, fmt.Errorf("pqpki: gcp kms signature failed local ML-DSA-65 verification: %w", err)
	}
	return sig, nil
}

func (s *GCPRootSigner) fetchPublicKey(ctx context.Context) (*mldsa.PublicKey, string, error) {
	token, err := s.accessToken(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("pqpki: gcp auth: %w", err)
	}

	// Google Cloud KMS requires ?publicKeyFormat=NIST_PQC for PQ_SIGN_ML_DSA_65 keys.
	// If a legacy endpoint rejects the query parameter with HTTP 400, automatically
	// retry the default PEM endpoint once.
	nistURL := s.endpoint + "/" + s.keyVersion + "/publicKey?publicKeyFormat=NIST_PQC"
	var respBody gcpPublicKeyResponse
	status, err := doGCPJSON(ctx, s.hc, http.MethodGet, nistURL, token, nil, &respBody)
	if err != nil && status == http.StatusBadRequest {
		pemURL := s.endpoint + "/" + s.keyVersion + "/publicKey"
		respBody = gcpPublicKeyResponse{}
		_, err = doGCPJSON(ctx, s.hc, http.MethodGet, pemURL, token, nil, &respBody)
	}
	if err != nil {
		return nil, "", fmt.Errorf("pqpki: gcp getPublicKey: %w", err)
	}
	if respBody.Algorithm != gcpAlgPQSignMLDSA65 {
		return nil, "", fmt.Errorf("%w: got %q", ErrUnsupportedAlgorithm, respBody.Algorithm)
	}
	if respBody.Name != s.keyVersion {
		return nil, "", fmt.Errorf("pqpki: gcp getPublicKey returned unexpected key version %q (want %q)", respBody.Name, s.keyVersion)
	}
	if s.requireHSM && respBody.ProtectionLevel != "HSM" {
		return nil, "", fmt.Errorf("%w: got %q", ErrProtectionLevelNotHSM, respBody.ProtectionLevel)
	}

	// Primary NIST_PQC path: ChecksummedData (publicKey.data + publicKey.crc32cChecksum).
	if strings.TrimSpace(respBody.PublicKey.Data) != "" {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(respBody.PublicKey.Data))
		if err != nil {
			return nil, "", fmt.Errorf("pqpki: decode publicKey.data: %w", err)
		}
		if !respBody.PublicKey.Crc32cChecksum.set {
			return nil, "", fmt.Errorf("%w: missing publicKey.crc32cChecksum in getPublicKey response", ErrCRC32CMismatch)
		}
		if crc32cSum(raw) != respBody.PublicKey.Crc32cChecksum.val {
			return nil, "", fmt.Errorf("%w: publicKey.data checksum mismatch", ErrCRC32CMismatch)
		}
		if pub, err := parseMLDSA65SPKIDER(raw); err == nil {
			return pub, respBody.ProtectionLevel, nil
		}
		pub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), raw)
		return pub, respBody.ProtectionLevel, err
	}

	// Automatic PEM fallback: RFC 9881 SPKI public key (pem + pemCrc32c).
	if strings.TrimSpace(respBody.PEM) != "" {
		if !respBody.PEMCrc32c.set {
			return nil, "", fmt.Errorf("%w: missing pemCrc32c in getPublicKey response", ErrCRC32CMismatch)
		}
		if crc32cSum([]byte(respBody.PEM)) != respBody.PEMCrc32c.val {
			return nil, "", fmt.Errorf("%w: pem checksum mismatch", ErrCRC32CMismatch)
		}
		pub, err := parseMLDSA65SPKIPEM([]byte(respBody.PEM))
		return pub, respBody.ProtectionLevel, err
	}

	return nil, "", errors.New("pqpki: gcp getPublicKey response contained neither publicKey.data nor pem")
}

func parseMLDSA65SPKIPEM(pemData []byte) (*mldsa.PublicKey, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, errors.New("pqpki: failed to decode public key PEM")
	}
	return parseMLDSA65SPKIDER(block.Bytes)
}

func parseMLDSA65SPKIDER(der []byte) (*mldsa.PublicKey, error) {
	pubAny, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("pqpki: parse SPKI public key: %w", err)
	}
	pub, ok := pubAny.(*mldsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("pqpki: expected *mldsa.PublicKey, got %T", pubAny)
	}
	if pub.Parameters() != mldsa.MLDSA65() {
		return nil, fmt.Errorf("%w: got ML-DSA parameters %s", ErrUnsupportedAlgorithm, pub.Parameters())
	}
	return pub, nil
}

// ── Tier 0 Certificate Minting (Root CA & Intermediate CA) ──────────────────

// RootCertConfig controls Tier 0 Root CA certificate generation.
type RootCertConfig struct {
	CommonName   string
	Organization string
	Validity     time.Duration // default 10y
	Now          func() time.Time
}

// MintRootCertificate mints a self-signed Tier 0 Pure-PQ ML-DSA-65 Root CA
// certificate (`IsCA: true`, `MaxPathLen: 1`, 10y default) using rootSigner
// (such as *GCPRootSigner). The private key never leaves the signer boundary.
func MintRootCertificate(rootSigner crypto.Signer, cfg RootCertConfig) (*x509.Certificate, []byte, error) {
	if rootSigner == nil {
		return nil, nil, errors.New("pqpki: nil root signer")
	}
	pub, ok := rootSigner.Public().(*mldsa.PublicKey)
	if !ok || pub.Parameters() != mldsa.MLDSA65() {
		return nil, nil, fmt.Errorf("%w: root signer public key must be ML-DSA-65", ErrUnsupportedAlgorithm)
	}

	cn := strings.TrimSpace(cfg.CommonName)
	if cn == "" {
		cn = DefaultRootCN
	}
	org := strings.TrimSpace(cfg.Organization)
	if org == "" {
		org = DefaultOrg
	}
	validity := cfg.Validity
	if validity == 0 {
		validity = DefaultRootTTL
	}
	if validity <= 0 {
		return nil, nil, fmt.Errorf("%w: root validity must be positive", ErrInvalidValidity)
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   cn,
			Organization: []string{org},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(validity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            1,
		MaxPathLenZero:        false,
		SubjectKeyId:          subjectKeyID(pub),
		SignatureAlgorithm:    x509.MLDSA65,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, rootSigner)
	if err != nil {
		return nil, nil, fmt.Errorf("pqpki: create root certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("pqpki: parse minted root certificate: %w", err)
	}
	if err := cert.CheckSignatureFrom(cert); err != nil {
		return nil, nil, fmt.Errorf("pqpki: verify self-signed root certificate: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return cert, certPEM, nil
}

// IntermediateCertConfig controls Tier 1 Intermediate CA certificate minting.
type IntermediateCertConfig struct {
	CommonName   string
	Organization string
	Validity     time.Duration // must be in [30d, 90d]; default 60d
	Now          func() time.Time
}

// SignIntermediateCertificate mints a Tier 1 Pure-PQ ML-DSA-65 Intermediate CA
// certificate (`IsCA: true`, `MaxPathLen: 0` with `MaxPathLenZero: true`,
// 30d-90d validity) signed by the Tier 0 Root CA signer.
func SignIntermediateCertificate(
	rootSigner crypto.Signer,
	rootCert *x509.Certificate,
	intermediatePub *mldsa.PublicKey,
	cfg IntermediateCertConfig,
) (*x509.Certificate, []byte, error) {
	if rootSigner == nil || rootCert == nil || intermediatePub == nil {
		return nil, nil, errors.New("pqpki: rootSigner, rootCert, and intermediatePub are required")
	}
	if !rootCert.IsCA || !rootCert.BasicConstraintsValid {
		return nil, nil, errors.New("pqpki: rootCert is not a valid CA certificate")
	}
	if rootCert.MaxPathLenZero {
		return nil, nil, errors.New("pqpki: parent CA has MaxPathLen=0 and cannot sign an intermediate CA")
	}
	if intermediatePub.Parameters() != mldsa.MLDSA65() {
		return nil, nil, fmt.Errorf("%w: intermediate public key must be ML-DSA-65", ErrUnsupportedAlgorithm)
	}

	cn := strings.TrimSpace(cfg.CommonName)
	if cn == "" {
		cn = DefaultIntermediateCN
	}
	org := strings.TrimSpace(cfg.Organization)
	if org == "" {
		org = DefaultOrg
	}
	validity := cfg.Validity
	if validity == 0 {
		validity = DefaultIntermediateTTL
	}
	if validity < MinIntermediateTTL || validity > MaxIntermediateTTL {
		return nil, nil, fmt.Errorf("%w: intermediate validity %s must be between %s and %s", ErrInvalidValidity, validity, MinIntermediateTTL, MaxIntermediateTTL)
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	notAfter := now.Add(validity)
	if notAfter.After(rootCert.NotAfter) {
		notAfter = rootCert.NotAfter
	}

	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   cn,
			Organization: []string{org},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		SubjectKeyId:          subjectKeyID(intermediatePub),
		AuthorityKeyId:        rootCert.SubjectKeyId,
		SignatureAlgorithm:    x509.MLDSA65,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, rootCert, intermediatePub, rootSigner)
	if err != nil {
		return nil, nil, fmt.Errorf("pqpki: create intermediate certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("pqpki: parse intermediate certificate: %w", err)
	}
	if err := cert.CheckSignatureFrom(rootCert); err != nil {
		return nil, nil, fmt.Errorf("pqpki: verify intermediate signature from root: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return cert, certPEM, nil
}

// ── Wire structs, CRC32C, validation, and stdlib GCP Auth ───────────────────

type gcpPublicKeyResponse struct {
	Name            string      `json:"name"`
	PEM             string      `json:"pem"`
	PEMCrc32c       crc32cField `json:"pemCrc32c"`
	Algorithm       string      `json:"algorithm"`
	ProtectionLevel string      `json:"protectionLevel"`
	PublicKey       struct {
		Data           string      `json:"data"`
		Crc32cChecksum crc32cField `json:"crc32cChecksum"`
	} `json:"publicKey"`
}

type gcpAsymmetricSignRequest struct {
	Data       string `json:"data"`
	DataCrc32c string `json:"dataCrc32c"`
}

type gcpAsymmetricSignResponse struct {
	Name               string      `json:"name"`
	Signature          string      `json:"signature"`
	SignatureCrc32c    crc32cField `json:"signatureCrc32c"`
	VerifiedDataCrc32c bool        `json:"verifiedDataCrc32c"`
	ProtectionLevel    string      `json:"protectionLevel"`
}

type crc32cField struct {
	val uint32
	set bool
}

func (f *crc32cField) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		f.set = false
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unquoted string
		if err := json.Unmarshal(data, &unquoted); err != nil {
			return err
		}
		s = strings.TrimSpace(unquoted)
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v > math.MaxUint32 {
		return fmt.Errorf("invalid crc32c value %q", s)
	}
	f.val = uint32(v)
	f.set = true
	return nil
}

func crc32cSum(b []byte) uint32 {
	return crc32.Checksum(b, crc32cTable)
}

func formatCRC32C(b []byte) string {
	return strconv.FormatUint(uint64(crc32cSum(b)), 10)
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("pqpki: generate serial: %w", err)
	}
	if n.Sign() <= 0 {
		n.SetInt64(1)
	}
	return n, nil
}

func subjectKeyID(pub *mldsa.PublicKey) []byte {
	sum := sha256.Sum256(pub.Bytes())
	return sum[:20]
}

func validateCryptoKeyVersion(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	parts := strings.Split(name, "/")
	if len(parts) != 10 ||
		parts[0] != "projects" ||
		parts[2] != "locations" ||
		parts[4] != "keyRings" ||
		parts[6] != "cryptoKeys" ||
		parts[8] != "cryptoKeyVersions" {
		return "", fmt.Errorf("%w: expected projects/{p}/locations/{l}/keyRings/{kr}/cryptoKeys/{ck}/cryptoKeyVersions/{v}", ErrInvalidCryptoKeyVersion)
	}
	for _, idx := range []int{1, 3, 5, 7, 9} {
		if !validGCPPathSegment(parts[idx]) {
			return "", fmt.Errorf("%w: invalid segment %q", ErrInvalidCryptoKeyVersion, parts[idx])
		}
	}
	return name, nil
}

func validGCPPathSegment(s string) bool {
	if s == "" || s == "." || strings.Contains(s, "..") || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

func noRedirectHTTPClient(base *http.Client) *http.Client {
	var cp http.Client
	if base != nil {
		cp = *base
	} else {
		cp.Timeout = 10 * time.Second
	}
	// Never follow HTTP redirects on auth or Cloud KMS requests (SSRF / bearer leak defense).
	cp.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cp
}

func validateGoogleHTTPSURL(raw string, allowTest bool, matchHost func(string) bool) (string, error) {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: malformed url", ErrBlockedURL)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: url userinfo is forbidden", ErrBlockedURL)
	}
	if allowTest {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("%w: invalid scheme %q", ErrBlockedURL, u.Scheme)
		}
		return s, nil
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("%w: scheme %q must be https", ErrBlockedURL, u.Scheme)
	}
	if port := u.Port(); port != "" && port != "443" {
		return "", fmt.Errorf("%w: non-standard port %q is forbidden", ErrBlockedURL, port)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.HasSuffix(host, ".") || !matchHost(host) {
		return "", fmt.Errorf("%w: host %q is not allowlisted", ErrBlockedURL, host)
	}
	return s, nil
}

func validateMetadataURL(raw string, allowTest bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		s = defaultGCPMetadataURL
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: malformed metadata url", ErrBlockedURL)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: url userinfo is forbidden", ErrBlockedURL)
	}
	if allowTest {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("%w: invalid scheme %q", ErrBlockedURL, u.Scheme)
		}
		return s, nil
	}
	if !strings.EqualFold(u.Scheme, "http") {
		return "", fmt.Errorf("%w: metadata scheme %q must be http", ErrBlockedURL, u.Scheme)
	}
	if port := u.Port(); port != "" && port != "80" {
		return "", fmt.Errorf("%w: metadata port %q is forbidden", ErrBlockedURL, port)
	}
	host := strings.ToLower(u.Hostname())
	if (host != "metadata.google.internal" && host != "169.254.169.254") || !strings.HasPrefix(u.Path, "/computeMetadata/v1/") {
		return "", fmt.Errorf("%w: metadata url %q is not allowlisted", ErrBlockedURL, host)
	}
	return s, nil
}

func isGCPSTSHost(host string) bool {
	if host == "sts.googleapis.com" {
		return true
	}
	if prefix, ok := strings.CutSuffix(host, ".sts.googleapis.com"); ok {
		return isValidSubdomainPrefix(prefix)
	}
	return false
}

func isGCPIAMCredentialsHost(host string) bool {
	return host == "iamcredentials.googleapis.com"
}

func isGCPOAuth2Host(host string) bool {
	return host == "oauth2.googleapis.com"
}

func isGCPKMSHost(host string) bool {
	if host == "cloudkms.googleapis.com" {
		return true
	}
	if prefix, ok := strings.CutSuffix(host, ".cloudkms.googleapis.com"); ok {
		return isValidSubdomainPrefix(prefix)
	}
	return false
}

func isValidSubdomainPrefix(prefix string) bool {
	if prefix == "" || len(prefix) > 128 {
		return false
	}
	for _, label := range strings.Split(prefix, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			alnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
			if !alnum && c != '-' {
				return false
			}
			if (i == 0 || i == len(label)-1) && c == '-' {
				return false
			}
		}
	}
	return true
}

func (s *GCPRootSigner) accessToken(ctx context.Context) (string, error) {
	if s.tokenFunc != nil {
		tok, err := s.tokenFunc(ctx)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(tok) == "" {
			return "", errors.New("empty access token from TokenFunc")
		}
		return tok, nil
	}

	s.tokMu.Lock()
	if s.cachedTok != "" && time.Now().Add(60*time.Second).Before(s.tokExp) {
		tok := s.cachedTok
		s.tokMu.Unlock()
		return tok, nil
	}
	s.tokMu.Unlock()

	raw := s.credJSON
	if len(raw) == 0 && s.credFile != "" {
		b, err := os.ReadFile(s.credFile)
		if err != nil {
			return "", fmt.Errorf("read gcp credentials file: %w", err)
		}
		raw = b
	}

	var (
		tok string
		ttl time.Duration
		err error
	)
	if len(raw) > 0 {
		tok, ttl, err = gcpTokenFromCredentialsJSON(ctx, s.hc, raw, s.allowTestEndpoints)
	} else {
		tok, ttl, err = gcpTokenFromMetadata(ctx, s.hc, s.metadataURL, s.allowTestEndpoints)
	}
	if err != nil {
		return "", err
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	s.tokMu.Lock()
	s.cachedTok = tok
	s.tokExp = time.Now().Add(ttl)
	s.tokMu.Unlock()
	return tok, nil
}

func gcpTokenFromCredentialsJSON(ctx context.Context, hc *http.Client, raw []byte, allowTest bool) (string, time.Duration, error) {
	var hdr struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return "", 0, fmt.Errorf("parse gcp credentials json: %w", err)
	}
	switch hdr.Type {
	case "external_account":
		return gcpTokenFromWIF(ctx, hc, raw, allowTest)
	case "service_account":
		return gcpTokenFromServiceAccount(ctx, hc, raw, allowTest)
	default:
		return "", 0, fmt.Errorf("unsupported gcp credentials type %q", hdr.Type)
	}
}

type gcpWIFCreds struct {
	Audience                       string `json:"audience"`
	SubjectTokenType               string `json:"subject_token_type"`
	TokenURL                       string `json:"token_url"`
	ServiceAccountImpersonationURL string `json:"service_account_impersonation_url"`
	CredentialSource               struct {
		File    string            `json:"file"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
		Format  struct {
			Type                  string `json:"type"`
			SubjectTokenFieldName string `json:"subject_token_field_name"`
		} `json:"format"`
	} `json:"credential_source"`
}

func gcpTokenFromWIF(ctx context.Context, hc *http.Client, raw []byte, allowTest bool) (string, time.Duration, error) {
	var creds gcpWIFCreds
	if err := json.Unmarshal(raw, &creds); err != nil {
		return "", 0, err
	}
	if strings.TrimSpace(creds.Audience) == "" {
		return "", 0, errors.New("external_account missing audience")
	}
	if strings.TrimSpace(creds.SubjectTokenType) == "" {
		creds.SubjectTokenType = "urn:ietf:params:oauth:token-type:jwt"
	}
	tokenURL := strings.TrimSpace(creds.TokenURL)
	if tokenURL == "" {
		tokenURL = defaultGCPSTSTokenURL
	}
	tokenURL, err := validateGoogleHTTPSURL(tokenURL, allowTest, isGCPSTSHost)
	if err != nil {
		return "", 0, fmt.Errorf("external_account token_url: %w", err)
	}
	impURL := strings.TrimSpace(creds.ServiceAccountImpersonationURL)
	if impURL != "" {
		impURL, err = validateGoogleHTTPSURL(impURL, allowTest, isGCPIAMCredentialsHost)
		if err != nil {
			return "", 0, fmt.Errorf("external_account service_account_impersonation_url: %w", err)
		}
	}

	subjectToken, err := readWIFSubjectToken(creds)
	if err != nil {
		return "", 0, err
	}

	var stsResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if _, err := doGCPJSON(ctx, hc, http.MethodPost, tokenURL, "", map[string]string{
		"grant_type":           "urn:ietf:params:oauth:grant-type:token-exchange",
		"audience":             creds.Audience,
		"scope":                cloudPlatformScope,
		"requested_token_type": "urn:ietf:params:oauth:token-type:access_token",
		"subject_token":        subjectToken,
		"subject_token_type":   creds.SubjectTokenType,
	}, &stsResp); err != nil {
		return "", 0, fmt.Errorf("sts token exchange: %w", err)
	}
	if strings.TrimSpace(stsResp.AccessToken) == "" {
		return "", 0, errors.New("sts returned empty access_token")
	}
	if impURL == "" {
		return stsResp.AccessToken, time.Duration(stsResp.ExpiresIn) * time.Second, nil
	}

	var impResp struct {
		AccessToken string `json:"accessToken"`
		ExpireTime  string `json:"expireTime"`
	}
	if _, err := doGCPJSON(ctx, hc, http.MethodPost, impURL, stsResp.AccessToken, map[string]any{
		"scope": []string{cloudKMSScope},
	}, &impResp); err != nil {
		return "", 0, fmt.Errorf("service account impersonation: %w", err)
	}
	if strings.TrimSpace(impResp.AccessToken) == "" {
		return "", 0, errors.New("impersonation returned empty accessToken")
	}
	var ttl time.Duration
	if t, err := time.Parse(time.RFC3339, impResp.ExpireTime); err == nil {
		ttl = time.Until(t)
	}
	return impResp.AccessToken, ttl, nil
}

func readWIFSubjectToken(creds gcpWIFCreds) (string, error) {
	if strings.TrimSpace(creds.CredentialSource.URL) != "" {
		return "", fmt.Errorf("%w: external_account credential_source.url is forbidden (use projected credential_source.file)", ErrBlockedURL)
	}
	file := strings.TrimSpace(creds.CredentialSource.File)
	if file == "" {
		return "", errors.New("external_account missing credential_source.file")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(creds.CredentialSource.Format.Type, "json") {
		field := strings.TrimSpace(creds.CredentialSource.Format.SubjectTokenFieldName)
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return "", err
		}
		val, _ := doc[field].(string)
		if strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("wif subject token field %q empty", field)
		}
		return strings.TrimSpace(val), nil
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", errors.New("wif subject token empty")
	}
	return tok, nil
}

func gcpTokenFromServiceAccount(ctx context.Context, hc *http.Client, raw []byte, allowTest bool) (string, time.Duration, error) {
	var creds struct {
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
		TokenURI    string `json:"token_uri"`
	}
	if err := json.Unmarshal(raw, &creds); err != nil {
		return "", 0, err
	}
	tokenURI := strings.TrimSpace(creds.TokenURI)
	if tokenURI == "" {
		tokenURI = defaultGCPOAuth2TokenURL
	}
	tokenURI, err := validateGoogleHTTPSURL(tokenURI, allowTest, isGCPOAuth2Host)
	if err != nil {
		return "", 0, fmt.Errorf("service_account token_uri: %w", err)
	}
	block, _ := pem.Decode([]byte(creds.PrivateKey))
	if block == nil {
		return "", 0, errors.New("invalid service_account private_key PEM")
	}
	var privKey *rsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		var ok bool
		privKey, ok = k.(*rsa.PrivateKey)
		if !ok {
			return "", 0, fmt.Errorf("service_account key is %T, want *rsa.PrivateKey", k)
		}
	} else {
		privKey, err = x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return "", 0, err
		}
	}

	now := time.Now().UTC()
	hdrBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimBytes, _ := json.Marshal(map[string]any{
		"iss":   creds.ClientEmail,
		"sub":   creds.ClientEmail,
		"aud":   tokenURI,
		"scope": cloudKMSScope,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(claimBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, privKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", 0, err
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)

	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGCPResponseBytes))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("service_account token exchange HTTP %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", 0, err
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return "", 0, errors.New("empty access_token")
	}
	return out.AccessToken, time.Duration(out.ExpiresIn) * time.Second, nil
}

func gcpTokenFromMetadata(ctx context.Context, hc *http.Client, metadataURL string, allowTest bool) (string, time.Duration, error) {
	u, err := validateMetadataURL(metadataURL, allowTest)
	if err != nil {
		return "", 0, fmt.Errorf("gce metadata url: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGCPResponseBytes))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("gce metadata HTTP %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", 0, err
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return "", 0, errors.New("gce metadata empty access_token")
	}
	return out.AccessToken, time.Duration(out.ExpiresIn) * time.Second, nil
}

func doGCPJSON(ctx context.Context, hc *http.Client, method, targetURL, bearer string, reqBody, respOut any) (int, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return 0, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGCPResponseBytes))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("gcp kms HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if respOut != nil {
		return resp.StatusCode, json.Unmarshal(body, respOut)
	}
	return resp.StatusCode, nil
}
