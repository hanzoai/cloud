// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package kms

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Environment variables controlling native Google Cloud HSM auto-unseal.
//
// When EnvGCPHSMKey is set, Cloud HSM unwrap takes strict precedence over
// CLOUD_KMS_MASTER_KEY_REF and fails closed if unwrap fails — never falling
// back to a plaintext master key. When EnvGCPHSMKey is unset, existing
// CLOUD_KMS_MASTER_KEY_REF behavior is preserved unchanged for zero-downtime
// migration.
const (
	EnvGCPHSMKey             = "CLOUD_KMS_GCP_HSM_KEY"
	EnvMasterKeyCiphertext   = "CLOUD_KMS_MASTER_KEY_CIPHERTEXT"
	EnvGCPHSMAAD             = "CLOUD_KMS_GCP_HSM_AAD"
	EnvGCPCredentialsFile    = "CLOUD_KMS_GCP_CREDENTIALS_FILE"
	EnvGCPCredentialsJSON    = "CLOUD_KMS_GCP_CREDENTIALS_JSON"
	EnvGCPEndpoint           = "CLOUD_KMS_GCP_ENDPOINT"
	EnvGCPMetadataURL        = "CLOUD_KMS_GCP_METADATA_URL"
	defaultCloudKMSEndpoint  = "https://cloudkms.googleapis.com/v1"
	defaultGCPSTSTokenURL    = "https://sts.googleapis.com/v1/token"
	defaultGCPOAuth2TokenURL = "https://oauth2.googleapis.com/token"
	defaultGCPMetadataURL    = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	cloudKMSScope            = "https://www.googleapis.com/auth/cloudkms"
	cloudPlatformScope       = "https://www.googleapis.com/auth/cloud-platform"
	defaultGCPHTTPTimeout    = 10 * time.Second
	maxGCPResponseBytes      = 1 << 20 // 1 MiB safety cap on HTTP responses
)

var (
	// ErrGCPHSMUnsealFailed is wrapped by every Cloud HSM unseal failure.
	ErrGCPHSMUnsealFailed = errors.New("kms: gcp hsm unseal failed")
	// ErrGCPHSMSealFailed is wrapped by every Cloud HSM seal failure.
	ErrGCPHSMSealFailed = errors.New("kms: gcp hsm seal failed")
	// ErrGCPHSMCRC32CMismatch is returned when a request or response fails
	// CRC32C (Castagnoli) integrity verification.
	ErrGCPHSMCRC32CMismatch = errors.New("kms: gcp hsm crc32c integrity check failed")
	// ErrGCPHSMInvalidKeyName is returned when CLOUD_KMS_GCP_HSM_KEY does not
	// match a valid Google Cloud KMS CryptoKey resource name.
	ErrGCPHSMInvalidKeyName = errors.New("kms: invalid gcp hsm key resource name")
	// ErrGCPHSMProtectionLevel is returned when Google Cloud KMS reports a
	// protectionLevel other than "HSM" (e.g. "SOFTWARE").
	ErrGCPHSMProtectionLevel = errors.New("kms: gcp hsm key protectionLevel must be HSM")
	// ErrGCPHSMAADRequired is returned when mandatory deployment/cluster AAD is missing.
	ErrGCPHSMAADRequired = errors.New("kms: gcp hsm AAD (CLOUD_KMS_GCP_HSM_AAD) is mandatory")
	// ErrGCPHSMBlockedURL is returned when an auth or KMS endpoint violates the
	// strict HTTPS Google host allowlist or attempts credential_source.url SSRF.
	ErrGCPHSMBlockedURL = errors.New("kms: gcp url blocked by host allowlist")
)

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

// GCPHSMConfig configures native Google Cloud HSM master-key auto-unseal and
// operator seal ceremonies using pure Go stdlib HTTP and cryptography.
type GCPHSMConfig struct {
	// KeyName is the full Cloud KMS CryptoKey resource name:
	// projects/{project}/locations/{location}/keyRings/{keyRing}/cryptoKeys/{cryptoKey}
	KeyName string

	// CiphertextB64 is the base64-encoded Cloud HSM-wrapped 32-byte master key
	// (CLOUD_KMS_MASTER_KEY_CIPHERTEXT).
	CiphertextB64 string

	// AAD is mandatory Additional Authenticated Data bound to the deployment or
	// cluster ID (CLOUD_KMS_GCP_HSM_AAD). Must match what was supplied to
	// SealMasterKey during the migration ceremony.
	AAD string

	// CredentialsJSON optionally supplies raw Google Cloud credentials JSON
	// ("external_account" for WIF or "service_account" for SA JWT).
	CredentialsJSON []byte

	// CredentialsFile optionally points to a credentials JSON file on disk
	// (falls back to GOOGLE_APPLICATION_CREDENTIALS if unset).
	CredentialsFile string

	// Endpoint overrides the Cloud KMS REST base URL (default:
	// https://cloudkms.googleapis.com/v1). Primarily for testing or PSC endpoints.
	Endpoint string

	// MetadataURL overrides the GCE metadata token endpoint (default:
	// http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token).
	MetadataURL string

	// HTTPClient optionally overrides the HTTP client used for auth and KMS API
	// calls. Defaults to a client with a 10s timeout.
	HTTPClient *http.Client

	// TokenFunc optionally overrides Google Cloud OAuth2 access token acquisition.
	// When set, credentials files and metadata are bypassed.
	TokenFunc func(ctx context.Context) (string, error)

	// allowTestEndpoints relaxes the strict Google host allowlist ONLY for
	// in-package Go unit tests talking to loopback httptest servers. It is
	// unexported and can never be enabled via JSON or environment variables.
	allowTestEndpoints bool
}

// Enabled reports whether Google Cloud HSM auto-unseal is configured.
func (c GCPHSMConfig) Enabled() bool {
	return strings.TrimSpace(c.KeyName) != ""
}

// GCPHSMConfigFromEnv reads Google Cloud HSM auto-unseal settings from the
// process environment.
func GCPHSMConfigFromEnv() GCPHSMConfig {
	credFile := strings.TrimSpace(os.Getenv(EnvGCPCredentialsFile))
	if credFile == "" {
		credFile = strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"))
	}
	var credJSON []byte
	if raw := strings.TrimSpace(os.Getenv(EnvGCPCredentialsJSON)); raw != "" {
		credJSON = []byte(raw)
	}
	return GCPHSMConfig{
		KeyName:         strings.TrimSpace(os.Getenv(EnvGCPHSMKey)),
		CiphertextB64:   strings.TrimSpace(os.Getenv(EnvMasterKeyCiphertext)),
		AAD:             strings.TrimSpace(os.Getenv(EnvGCPHSMAAD)),
		CredentialsJSON: credJSON,
		CredentialsFile: credFile,
		Endpoint:        strings.TrimSpace(os.Getenv(EnvGCPEndpoint)),
		MetadataURL:     strings.TrimSpace(os.Getenv(EnvGCPMetadataURL)),
	}
}

// UnsealMasterKey unwraps the Cloud HSM-encrypted 32-byte KEK into RAM only.
//
// It requires mandatory deployment/cluster AAD, sends ciphertext + AAD with
// CRC32C checksums to Google Cloud KMS `:decrypt`, strictly asserts
// `protectionLevel == "HSM"`, checks `verifiedCiphertextCrc32c` (when present)
// and `plaintextCrc32c` before accepting any bytes, validates that the
// unwrapped KEK is exactly 32 bytes, and never logs key material. Any error fails
// closed and zeroizes temporary buffers.
func UnsealMasterKey(ctx context.Context, cfg GCPHSMConfig) ([]byte, error) {
	keyName, err := validateGCPCryptoKeyName(cfg.KeyName)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGCPHSMUnsealFailed, err)
	}
	aadStr := strings.TrimSpace(cfg.AAD)
	if aadStr == "" {
		return nil, fmt.Errorf("%w: %w", ErrGCPHSMUnsealFailed, ErrGCPHSMAADRequired)
	}
	ctB64 := strings.TrimSpace(cfg.CiphertextB64)
	if ctB64 == "" {
		return nil, fmt.Errorf("%w: %s is empty", ErrGCPHSMUnsealFailed, EnvMasterKeyCiphertext)
	}
	ciphertext, err := base64.StdEncoding.DecodeString(ctB64)
	if err != nil || len(ciphertext) == 0 {
		return nil, fmt.Errorf("%w: master key ciphertext is not valid base64", ErrGCPHSMUnsealFailed)
	}

	aad := []byte(aadStr)
	reqBody := gcpDecryptRequest{
		Ciphertext:                        base64.StdEncoding.EncodeToString(ciphertext),
		CiphertextCrc32c:                  formatCRC32C(ciphertext),
		AdditionalAuthenticatedData:       base64.StdEncoding.EncodeToString(aad),
		AdditionalAuthenticatedDataCrc32c: formatCRC32C(aad),
	}

	token, err := cfg.accessToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: auth: %w", ErrGCPHSMUnsealFailed, err)
	}

	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = defaultCloudKMSEndpoint
	}
	endpoint, err = validateGoogleHTTPSURL(endpoint, cfg.allowTestEndpoints, isGCPKMSHost)
	if err != nil {
		return nil, fmt.Errorf("%w: endpoint: %w", ErrGCPHSMUnsealFailed, err)
	}
	targetURL := strings.TrimRight(endpoint, "/") + "/" + keyName + ":decrypt"

	var respBody gcpDecryptResponse
	if err := doGCPJSON(ctx, cfg.httpClient(), http.MethodPost, targetURL, token, reqBody, &respBody); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGCPHSMUnsealFailed, err)
	}
	if respBody.ProtectionLevel != "HSM" {
		return nil, fmt.Errorf("%w: %w: got %q", ErrGCPHSMUnsealFailed, ErrGCPHSMProtectionLevel, respBody.ProtectionLevel)
	}
	if respBody.VerifiedCiphertextCrc32c != nil && !*respBody.VerifiedCiphertextCrc32c {
		return nil, fmt.Errorf("%w: %w: server did not verify ciphertextCrc32c", ErrGCPHSMUnsealFailed, ErrGCPHSMCRC32CMismatch)
	}
	if !respBody.PlaintextCrc32c.set {
		return nil, fmt.Errorf("%w: %w: missing plaintextCrc32c in response", ErrGCPHSMUnsealFailed, ErrGCPHSMCRC32CMismatch)
	}

	plaintext, err := base64.StdEncoding.DecodeString(strings.TrimSpace(respBody.Plaintext))
	if err != nil {
		return nil, fmt.Errorf("%w: response plaintext is not valid base64", ErrGCPHSMUnsealFailed)
	}
	if got := crc32cSum(plaintext); got != respBody.PlaintextCrc32c.val {
		zeroBytes(plaintext)
		return nil, fmt.Errorf("%w: %w: plaintext checksum mismatch", ErrGCPHSMUnsealFailed, ErrGCPHSMCRC32CMismatch)
	}
	if len(plaintext) != masterKeyLen {
		n := len(plaintext)
		zeroBytes(plaintext)
		return nil, fmt.Errorf("%w: unwrapped master key must be %d bytes, got %d", ErrGCPHSMUnsealFailed, masterKeyLen, n)
	}
	return plaintext, nil
}

// SealMasterKey wraps a 32-byte plaintext master key under the configured
// Google Cloud HSM CryptoKey for the one-time operator migration ceremony
// (`cloud-master-key` -> `CLOUD_KMS_MASTER_KEY_CIPHERTEXT`).
//
// Enforces mandatory AAD, `protectionLevel == "HSM"`, and CRC32C verification
// on both request (`verifiedPlaintextCrc32c`,
// `verifiedAdditionalAuthenticatedDataCrc32c`) and response (`ciphertextCrc32c`).
func SealMasterKey(ctx context.Context, cfg GCPHSMConfig, plaintext []byte) (string, error) {
	keyName, err := validateGCPCryptoKeyName(cfg.KeyName)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrGCPHSMSealFailed, err)
	}
	aadStr := strings.TrimSpace(cfg.AAD)
	if aadStr == "" {
		return "", fmt.Errorf("%w: %w", ErrGCPHSMSealFailed, ErrGCPHSMAADRequired)
	}
	if len(plaintext) != masterKeyLen {
		return "", fmt.Errorf("%w: plaintext master key must be %d bytes, got %d", ErrGCPHSMSealFailed, masterKeyLen, len(plaintext))
	}

	aad := []byte(aadStr)
	reqBody := gcpEncryptRequest{
		Plaintext:                         base64.StdEncoding.EncodeToString(plaintext),
		PlaintextCrc32c:                   formatCRC32C(plaintext),
		AdditionalAuthenticatedData:       base64.StdEncoding.EncodeToString(aad),
		AdditionalAuthenticatedDataCrc32c: formatCRC32C(aad),
	}

	token, err := cfg.accessToken(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: auth: %w", ErrGCPHSMSealFailed, err)
	}

	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = defaultCloudKMSEndpoint
	}
	endpoint, err = validateGoogleHTTPSURL(endpoint, cfg.allowTestEndpoints, isGCPKMSHost)
	if err != nil {
		return "", fmt.Errorf("%w: endpoint: %w", ErrGCPHSMSealFailed, err)
	}
	targetURL := strings.TrimRight(endpoint, "/") + "/" + keyName + ":encrypt"

	var respBody gcpEncryptResponse
	if err := doGCPJSON(ctx, cfg.httpClient(), http.MethodPost, targetURL, token, reqBody, &respBody); err != nil {
		return "", fmt.Errorf("%w: %w", ErrGCPHSMSealFailed, err)
	}
	if respBody.ProtectionLevel != "HSM" {
		return "", fmt.Errorf("%w: %w: got %q", ErrGCPHSMSealFailed, ErrGCPHSMProtectionLevel, respBody.ProtectionLevel)
	}
	if !respBody.VerifiedPlaintextCrc32c {
		return "", fmt.Errorf("%w: %w: server did not verify plaintextCrc32c", ErrGCPHSMSealFailed, ErrGCPHSMCRC32CMismatch)
	}
	if !respBody.VerifiedAdditionalAuthenticatedDataCrc32c {
		return "", fmt.Errorf("%w: %w: server did not verify additionalAuthenticatedDataCrc32c", ErrGCPHSMSealFailed, ErrGCPHSMCRC32CMismatch)
	}
	if !respBody.CiphertextCrc32c.set {
		return "", fmt.Errorf("%w: %w: missing ciphertextCrc32c in response", ErrGCPHSMSealFailed, ErrGCPHSMCRC32CMismatch)
	}
	ctBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(respBody.Ciphertext))
	if err != nil || len(ctBytes) == 0 {
		return "", fmt.Errorf("%w: response ciphertext is not valid base64", ErrGCPHSMSealFailed)
	}
	if crc32cSum(ctBytes) != respBody.CiphertextCrc32c.val {
		return "", fmt.Errorf("%w: %w: ciphertext checksum mismatch", ErrGCPHSMSealFailed, ErrGCPHSMCRC32CMismatch)
	}
	return base64.StdEncoding.EncodeToString(ctBytes), nil
}

// ── Cloud KMS wire structs & CRC32C helpers ─────────────────────────────────

type gcpEncryptRequest struct {
	Plaintext                         string `json:"plaintext"`
	PlaintextCrc32c                   string `json:"plaintextCrc32c"`
	AdditionalAuthenticatedData       string `json:"additionalAuthenticatedData,omitempty"`
	AdditionalAuthenticatedDataCrc32c string `json:"additionalAuthenticatedDataCrc32c,omitempty"`
}

type gcpEncryptResponse struct {
	Name                                    string      `json:"name"`
	Ciphertext                              string      `json:"ciphertext"`
	CiphertextCrc32c                        crc32cField `json:"ciphertextCrc32c"`
	VerifiedPlaintextCrc32c                 bool        `json:"verifiedPlaintextCrc32c"`
	VerifiedAdditionalAuthenticatedDataCrc32c bool      `json:"verifiedAdditionalAuthenticatedDataCrc32c"`
	ProtectionLevel                         string      `json:"protectionLevel"`
}

type gcpDecryptRequest struct {
	Ciphertext                        string `json:"ciphertext"`
	CiphertextCrc32c                  string `json:"ciphertextCrc32c"`
	AdditionalAuthenticatedData       string `json:"additionalAuthenticatedData,omitempty"`
	AdditionalAuthenticatedDataCrc32c string `json:"additionalAuthenticatedDataCrc32c,omitempty"`
}

type gcpDecryptResponse struct {
	Plaintext                string      `json:"plaintext"`
	PlaintextCrc32c          crc32cField `json:"plaintextCrc32c"`
	VerifiedCiphertextCrc32c *bool       `json:"verifiedCiphertextCrc32c,omitempty"`
	UsedPrimary              bool        `json:"usedPrimary"`
	ProtectionLevel          string      `json:"protectionLevel"`
}

// crc32cField parses Google proto3 JSON int64 checksums whether encoded as a
// canonical decimal string ("123456") or a JSON number (123456).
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

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// validateGCPCryptoKeyName enforces the exact Google Cloud KMS CryptoKey path:
// projects/{project}/locations/{location}/keyRings/{keyRing}/cryptoKeys/{cryptoKey}
func validateGCPCryptoKeyName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	parts := strings.Split(name, "/")
	if len(parts) != 8 ||
		parts[0] != "projects" ||
		parts[2] != "locations" ||
		parts[4] != "keyRings" ||
		parts[6] != "cryptoKeys" {
		return "", fmt.Errorf("%w: expected projects/{p}/locations/{l}/keyRings/{kr}/cryptoKeys/{ck}", ErrGCPHSMInvalidKeyName)
	}
	for _, idx := range []int{1, 3, 5, 7} {
		if !validGCPPathSegment(parts[idx]) {
			return "", fmt.Errorf("%w: invalid resource segment %q", ErrGCPHSMInvalidKeyName, parts[idx])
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

func validateGoogleHTTPSURL(raw string, allowTest bool, matchHost func(string) bool) (string, error) {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%w: malformed url", ErrGCPHSMBlockedURL)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: url userinfo is forbidden", ErrGCPHSMBlockedURL)
	}
	if allowTest {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("%w: invalid scheme %q", ErrGCPHSMBlockedURL, u.Scheme)
		}
		return s, nil
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("%w: scheme %q must be https", ErrGCPHSMBlockedURL, u.Scheme)
	}
	if port := u.Port(); port != "" && port != "443" {
		return "", fmt.Errorf("%w: non-standard port %q is forbidden", ErrGCPHSMBlockedURL, port)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.HasSuffix(host, ".") || !matchHost(host) {
		return "", fmt.Errorf("%w: host %q is not allowlisted", ErrGCPHSMBlockedURL, host)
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
		return "", fmt.Errorf("%w: malformed metadata url", ErrGCPHSMBlockedURL)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: url userinfo is forbidden", ErrGCPHSMBlockedURL)
	}
	if allowTest {
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			return "", fmt.Errorf("%w: invalid scheme %q", ErrGCPHSMBlockedURL, u.Scheme)
		}
		return s, nil
	}
	if !strings.EqualFold(u.Scheme, "http") {
		return "", fmt.Errorf("%w: metadata scheme %q must be http", ErrGCPHSMBlockedURL, u.Scheme)
	}
	if port := u.Port(); port != "" && port != "80" {
		return "", fmt.Errorf("%w: metadata port %q is forbidden", ErrGCPHSMBlockedURL, port)
	}
	host := strings.ToLower(u.Hostname())
	if (host != "metadata.google.internal" && host != "169.254.169.254") || !strings.HasPrefix(u.Path, "/computeMetadata/v1/") {
		return "", fmt.Errorf("%w: metadata url %q is not allowlisted", ErrGCPHSMBlockedURL, host)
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

// ── Pure-Go stdlib Google Cloud Auth (WIF + Service Account JWT + GCE) ──────

func (c GCPHSMConfig) httpClient() *http.Client {
	var cp http.Client
	if c.HTTPClient != nil {
		cp = *c.HTTPClient
	} else {
		cp.Timeout = defaultGCPHTTPTimeout
	}
	// Never follow HTTP redirects on auth or Cloud KMS requests (SSRF / bearer leak defense).
	cp.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cp
}

func (c GCPHSMConfig) accessToken(ctx context.Context) (string, error) {
	if c.TokenFunc != nil {
		tok, err := c.TokenFunc(ctx)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(tok) == "" {
			return "", errors.New("empty access token from TokenFunc")
		}
		return tok, nil
	}

	raw := c.CredentialsJSON
	if len(raw) == 0 && strings.TrimSpace(c.CredentialsFile) != "" {
		b, err := os.ReadFile(strings.TrimSpace(c.CredentialsFile))
		if err != nil {
			return "", fmt.Errorf("read gcp credentials file: %w", err)
		}
		raw = b
	}
	if len(raw) > 0 {
		return gcpTokenFromCredentialsJSON(ctx, c.httpClient(), raw, c.allowTestEndpoints)
	}
	return gcpTokenFromMetadata(ctx, c.httpClient(), c.MetadataURL, c.allowTestEndpoints)
}

type gcpCredHeader struct {
	Type string `json:"type"`
}

func gcpTokenFromCredentialsJSON(ctx context.Context, hc *http.Client, raw []byte, allowTest bool) (string, error) {
	var hdr gcpCredHeader
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return "", fmt.Errorf("parse gcp credentials json: %w", err)
	}
	switch hdr.Type {
	case "external_account":
		return gcpTokenFromWIF(ctx, hc, raw, allowTest)
	case "service_account":
		return gcpTokenFromServiceAccount(ctx, hc, raw, allowTest)
	default:
		return "", fmt.Errorf("unsupported gcp credentials type %q (supported: external_account, service_account)", hdr.Type)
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

func gcpTokenFromWIF(ctx context.Context, hc *http.Client, raw []byte, allowTest bool) (string, error) {
	var creds gcpWIFCreds
	if err := json.Unmarshal(raw, &creds); err != nil {
		return "", fmt.Errorf("parse external_account json: %w", err)
	}
	if strings.TrimSpace(creds.Audience) == "" {
		return "", errors.New("external_account missing audience")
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
		return "", fmt.Errorf("external_account token_url: %w", err)
	}

	impURL := strings.TrimSpace(creds.ServiceAccountImpersonationURL)
	if impURL != "" {
		impURL, err = validateGoogleHTTPSURL(impURL, allowTest, isGCPIAMCredentialsHost)
		if err != nil {
			return "", fmt.Errorf("external_account service_account_impersonation_url: %w", err)
		}
	}

	subjectToken, err := readWIFSubjectToken(creds)
	if err != nil {
		return "", err
	}

	stsPayload := map[string]string{
		"grant_type":           "urn:ietf:params:oauth:grant-type:token-exchange",
		"audience":             creds.Audience,
		"scope":                cloudPlatformScope,
		"requested_token_type": "urn:ietf:params:oauth:token-type:access_token",
		"subject_token":        subjectToken,
		"subject_token_type":   creds.SubjectTokenType,
	}
	var stsResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := doGCPJSON(ctx, hc, http.MethodPost, tokenURL, "", stsPayload, &stsResp); err != nil {
		return "", fmt.Errorf("sts token exchange: %w", err)
	}
	if strings.TrimSpace(stsResp.AccessToken) == "" {
		return "", errors.New("sts token exchange returned empty access_token")
	}

	if impURL == "" {
		return stsResp.AccessToken, nil
	}

	impPayload := map[string]any{
		"scope": []string{cloudKMSScope},
	}
	var impResp struct {
		AccessToken string `json:"accessToken"`
	}
	if err := doGCPJSON(ctx, hc, http.MethodPost, impURL, stsResp.AccessToken, impPayload, &impResp); err != nil {
		return "", fmt.Errorf("service account impersonation: %w", err)
	}
	if strings.TrimSpace(impResp.AccessToken) == "" {
		return "", errors.New("service account impersonation returned empty accessToken")
	}
	return impResp.AccessToken, nil
}

func readWIFSubjectToken(creds gcpWIFCreds) (string, error) {
	if strings.TrimSpace(creds.CredentialSource.URL) != "" {
		return "", fmt.Errorf("%w: external_account credential_source.url is forbidden (use projected credential_source.file)", ErrGCPHSMBlockedURL)
	}
	file := strings.TrimSpace(creds.CredentialSource.File)
	if file == "" {
		return "", errors.New("external_account missing credential_source.file")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("read wif subject token file: %w", err)
	}

	if strings.EqualFold(creds.CredentialSource.Format.Type, "json") {
		field := strings.TrimSpace(creds.CredentialSource.Format.SubjectTokenFieldName)
		if field == "" {
			return "", errors.New("external_account json format missing subject_token_field_name")
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return "", fmt.Errorf("parse wif subject token json: %w", err)
		}
		val, ok := doc[field].(string)
		if !ok || strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("wif subject token field %q missing or empty", field)
		}
		return strings.TrimSpace(val), nil
	}

	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", errors.New("wif subject token is empty")
	}
	return tok, nil
}

type gcpServiceAccountCreds struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

func gcpTokenFromServiceAccount(ctx context.Context, hc *http.Client, raw []byte, allowTest bool) (string, error) {
	var creds gcpServiceAccountCreds
	if err := json.Unmarshal(raw, &creds); err != nil {
		return "", fmt.Errorf("parse service_account json: %w", err)
	}
	if strings.TrimSpace(creds.ClientEmail) == "" || strings.TrimSpace(creds.PrivateKey) == "" {
		return "", errors.New("service_account missing client_email or private_key")
	}
	tokenURI := strings.TrimSpace(creds.TokenURI)
	if tokenURI == "" {
		tokenURI = defaultGCPOAuth2TokenURL
	}
	tokenURI, err := validateGoogleHTTPSURL(tokenURI, allowTest, isGCPOAuth2Host)
	if err != nil {
		return "", fmt.Errorf("service_account token_uri: %w", err)
	}

	privKey, err := parseRSAPrivateKeyPEM([]byte(creds.PrivateKey))
	if err != nil {
		return "", fmt.Errorf("parse service_account private_key: %w", err)
	}

	now := time.Now().UTC()
	assertion, err := signRS256JWT(privKey, map[string]any{
		"iss":   creds.ClientEmail,
		"sub":   creds.ClientEmail,
		"aud":   tokenURI,
		"scope": cloudKMSScope,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("sign service_account jwt: %w", err)
	}

	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("service_account token exchange: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGCPResponseBytes))
	if err != nil {
		return "", fmt.Errorf("read service_account token response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("service_account token exchange HTTP %d: %s", resp.StatusCode, sanitizeGCPError(body))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("decode service_account token response: %w", err)
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return "", errors.New("service_account token exchange returned empty access_token")
	}
	return out.AccessToken, nil
}

func gcpTokenFromMetadata(ctx context.Context, hc *http.Client, metadataURL string, allowTest bool) (string, error) {
	u, err := validateMetadataURL(metadataURL, allowTest)
	if err != nil {
		return "", fmt.Errorf("gce metadata url: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")

	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("gce metadata token fetch: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGCPResponseBytes))
	if err != nil {
		return "", fmt.Errorf("read gce metadata response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("gce metadata returned HTTP %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("decode gce metadata response: %w", err)
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return "", errors.New("gce metadata returned empty access_token")
	}
	return out.AccessToken, nil
}

func parseRSAPrivateKeyPEM(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := key.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("pkcs8 key is %T, want *rsa.PrivateKey", key)
		}
		return rk, nil
	}
	return x509.ParsePKCS1PrivateKey(block.Bytes)
}

func signRS256JWT(priv *rsa.PrivateKey, claims map[string]any) (string, error) {
	hdrBytes, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	claimBytes, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(claimBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func doGCPJSON(ctx context.Context, hc *http.Client, method, targetURL, bearer string, reqBody, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGCPResponseBytes))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gcp api HTTP %d: %s", resp.StatusCode, sanitizeGCPError(body))
	}
	if respOut != nil {
		if err := json.Unmarshal(body, respOut); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func sanitizeGCPError(body []byte) string {
	var envelope struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && envelope.Error.Message != "" {
		if envelope.Error.Status != "" {
			return envelope.Error.Status + ": " + envelope.Error.Message
		}
		return envelope.Error.Message
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 256 {
		s = s[:256] + "..."
	}
	return s
}
