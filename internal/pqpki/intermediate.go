// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package pqpki

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"sync"
	"time"
)

const (
	// IntermediateEnvelopeVersion is the canonical AAD domain separator for
	// Tier 1 Intermediate CA private-key envelopes.
	IntermediateEnvelopeVersion = "hanzo-pqpki-intermediate-v1"
	kekLen                      = 32
	gcmNonceLen                 = 12
)

var (
	// ErrInvalidKEK is returned when the HSM KEK is not exactly 32 bytes.
	ErrInvalidKEK = errors.New("pqpki: intermediate KEK must be exactly 32 bytes")
	// ErrIntermediateClosed is returned when operations are attempted on a
	// closed (zeroized) IntermediateCA.
	ErrIntermediateClosed = errors.New("pqpki: intermediate CA is closed")
	// ErrIntermediateTampered is returned when envelope metadata or AES-256-GCM
	// authentication fails during unwrap.
	ErrIntermediateTampered = errors.New("pqpki: sealed intermediate CA failed integrity verification")
)

// SealedIntermediate is the persistable, HSM-KEK-wrapped representation of a
// Tier 1 Pure-PQ ML-DSA-65 Intermediate CA. Private key bytes are encrypted
// with AES-256-GCM using an AAD bound to IntermediateEnvelopeVersion, the
// certificate serial number, and NotAfter.
type SealedIntermediate struct {
	Version       string `json:"version"`
	SerialHex     string `json:"serial_hex"`
	NotAfter      string `json:"not_after"`
	CertPEM       string `json:"cert_pem"`
	RootCertPEM   string `json:"root_cert_pem,omitempty"`
	NonceB64      string `json:"nonce_b64"`
	CiphertextB64 string `json:"ciphertext_b64"`
}

// IntermediateCA holds an unwrapped Tier 1 Pure-PQ ML-DSA-65 Intermediate CA
// strictly in RAM. Call Close() on shutdown or rotation to zeroize key buffers
// and fail closed on any subsequent signing calls.
type IntermediateCA struct {
	mu       sync.RWMutex
	closed   bool
	cert     *x509.Certificate
	certPEM  []byte
	rootCert *x509.Certificate
	priv     *mldsa.PrivateKey
	seedBuf  []byte // explicit 32-byte seed copy zeroized on Close
}

// GenerateAndSealIntermediate executes the Tier 1 ceremony:
//  1. Generates a fresh ML-DSA-65 Intermediate CA keypair.
//  2. Signs the Tier 1 Intermediate CA certificate (MaxPathLen: 0, 30d-90d)
//     using the Tier 0 Root CA signer.
//  3. Wraps the ML-DSA-65 private key seed under the 32-byte HSM KEK using
//     AES-256-GCM with AAD binding ("hanzo-pqpki-intermediate-v1" + serial +
//     notAfter).
//  4. Returns both the live RAM-only *IntermediateCA and the persistable
//     *SealedIntermediate bundle.
func GenerateAndSealIntermediate(
	rootSigner crypto.Signer,
	rootCert *x509.Certificate,
	kek []byte,
	cfg IntermediateCertConfig,
) (*IntermediateCA, *SealedIntermediate, error) {
	if len(kek) != kekLen {
		return nil, nil, ErrInvalidKEK
	}
	priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return nil, nil, fmt.Errorf("pqpki: generate intermediate ML-DSA-65 key: %w", err)
	}
	cert, certPEM, err := SignIntermediateCertificate(rootSigner, rootCert, priv.PublicKey(), cfg)
	if err != nil {
		return nil, nil, err
	}
	sealed, err := SealIntermediateKey(kek, priv, cert, rootCert)
	if err != nil {
		return nil, nil, err
	}
	seedCopy := append([]byte(nil), priv.Bytes()...)
	ca := &IntermediateCA{
		cert:     cert,
		certPEM:  certPEM,
		rootCert: rootCert,
		priv:     priv,
		seedBuf:  seedCopy,
	}
	return ca, sealed, nil
}

// SealIntermediateKey encrypts an ML-DSA-65 Intermediate CA private key seed
// under a 32-byte HSM KEK using AES-256-GCM with AAD binding
// ("hanzo-pqpki-intermediate-v1" + serial + notAfter).
func SealIntermediateKey(kek []byte, priv *mldsa.PrivateKey, cert *x509.Certificate, rootCert *x509.Certificate) (*SealedIntermediate, error) {
	if len(kek) != kekLen {
		return nil, ErrInvalidKEK
	}
	if priv == nil || cert == nil {
		return nil, errors.New("pqpki: priv and cert are required")
	}
	if !cert.IsCA || !cert.BasicConstraintsValid || !cert.MaxPathLenZero || cert.MaxPathLen != 0 {
		return nil, errors.New("pqpki: intermediate certificate must have IsCA=true and MaxPathLen=0")
	}
	certPub, ok := cert.PublicKey.(*mldsa.PublicKey)
	if !ok || !certPub.Equal(priv.PublicKey()) {
		return nil, errors.New("pqpki: intermediate private key does not match certificate public key")
	}

	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, fmt.Errorf("pqpki: aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("pqpki: aes-gcm: %w", err)
	}
	nonce := make([]byte, gcmNonceLen)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("pqpki: generate nonce: %w", err)
	}

	seed := append([]byte(nil), priv.Bytes()...)
	defer zeroSlice(seed)

	aad := intermediateAAD(cert.SerialNumber, cert.NotAfter)
	ct := gcm.Seal(nil, nonce, seed, aad)

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	var rootPEM string
	if rootCert != nil {
		rootPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootCert.Raw}))
	}

	return &SealedIntermediate{
		Version:       IntermediateEnvelopeVersion,
		SerialHex:     cert.SerialNumber.Text(16),
		NotAfter:      cert.NotAfter.UTC().Format(time.RFC3339Nano),
		CertPEM:       string(certPEM),
		RootCertPEM:   rootPEM,
		NonceB64:      base64.StdEncoding.EncodeToString(nonce),
		CiphertextB64: base64.StdEncoding.EncodeToString(ct),
	}, nil
}

// OpenIntermediateCA unwraps a SealedIntermediate into RAM using the 32-byte
// HSM KEK. Validates envelope version, serial/NotAfter AAD bindings, Root CA
// signature (when rootCert is provided), and public-key consistency.
func OpenIntermediateCA(kek []byte, sealed *SealedIntermediate, rootCert *x509.Certificate) (*IntermediateCA, error) {
	if len(kek) != kekLen {
		return nil, ErrInvalidKEK
	}
	if sealed == nil {
		return nil, errors.New("pqpki: nil sealed intermediate")
	}
	if sealed.Version != IntermediateEnvelopeVersion {
		return nil, fmt.Errorf("%w: unexpected envelope version %q", ErrIntermediateTampered, sealed.Version)
	}

	cert, certPEM, err := parseCertPEM([]byte(sealed.CertPEM))
	if err != nil {
		return nil, fmt.Errorf("%w: parse intermediate cert: %w", ErrIntermediateTampered, err)
	}
	if !cert.IsCA || !cert.BasicConstraintsValid || !cert.MaxPathLenZero || cert.MaxPathLen != 0 {
		return nil, fmt.Errorf("%w: certificate lacks IsCA=true with MaxPathLen=0", ErrIntermediateTampered)
	}
	if cert.SignatureAlgorithm != x509.MLDSA65 {
		return nil, fmt.Errorf("%w: intermediate certificate must use ML-DSA-65", ErrUnsupportedAlgorithm)
	}
	if !strings.EqualFold(strings.TrimSpace(sealed.SerialHex), cert.SerialNumber.Text(16)) {
		return nil, fmt.Errorf("%w: envelope serial_hex does not match certificate", ErrIntermediateTampered)
	}
	envNotAfter, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(sealed.NotAfter))
	if err != nil || !envNotAfter.UTC().Equal(cert.NotAfter.UTC()) {
		return nil, fmt.Errorf("%w: envelope not_after does not match certificate", ErrIntermediateTampered)
	}

	if rootCert == nil && strings.TrimSpace(sealed.RootCertPEM) != "" {
		rc, _, err := parseCertPEM([]byte(sealed.RootCertPEM))
		if err != nil {
			return nil, fmt.Errorf("%w: parse embedded root cert: %w", ErrIntermediateTampered, err)
		}
		rootCert = rc
	}
	if rootCert != nil {
		if err := cert.CheckSignatureFrom(rootCert); err != nil {
			return nil, fmt.Errorf("%w: intermediate signature from root invalid: %w", ErrIntermediateTampered, err)
		}
	}

	nonce, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sealed.NonceB64))
	if err != nil || len(nonce) != gcmNonceLen {
		return nil, fmt.Errorf("%w: invalid nonce", ErrIntermediateTampered)
	}
	ct, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sealed.CiphertextB64))
	if err != nil || len(ct) == 0 {
		return nil, fmt.Errorf("%w: invalid ciphertext", ErrIntermediateTampered)
	}

	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, fmt.Errorf("pqpki: aes cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("pqpki: aes-gcm: %w", err)
	}

	aad := intermediateAAD(cert.SerialNumber, cert.NotAfter)
	seed, err := gcm.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, fmt.Errorf("%w: aes-gcm open failed: %w", ErrIntermediateTampered, err)
	}
	if len(seed) != mldsa.PrivateKeySize {
		zeroSlice(seed)
		return nil, fmt.Errorf("%w: unwrapped seed length %d != %d", ErrIntermediateTampered, len(seed), mldsa.PrivateKeySize)
	}

	priv, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		zeroSlice(seed)
		return nil, fmt.Errorf("pqpki: reconstruct ML-DSA-65 private key: %w", err)
	}
	certPub, ok := cert.PublicKey.(*mldsa.PublicKey)
	if !ok || !certPub.Equal(priv.PublicKey()) {
		zeroSlice(seed)
		return nil, fmt.Errorf("%w: unwrapped private key does not match certificate public key", ErrIntermediateTampered)
	}

	return &IntermediateCA{
		cert:     cert,
		certPEM:  certPEM,
		rootCert: rootCert,
		priv:     priv,
		seedBuf:  seed,
	}, nil
}

// Certificate returns the Tier 1 Intermediate CA X.509 certificate.
func (ca *IntermediateCA) Certificate() *x509.Certificate {
	ca.mu.RLock()
	defer ca.mu.RUnlock()
	return ca.cert
}

// CertPEM returns a copy of the Tier 1 Intermediate CA certificate PEM bytes.
func (ca *IntermediateCA) CertPEM() []byte {
	ca.mu.RLock()
	defer ca.mu.RUnlock()
	return append([]byte(nil), ca.certPEM...)
}

// RootCertificate returns the associated Tier 0 Root CA certificate, if known.
func (ca *IntermediateCA) RootCertificate() *x509.Certificate {
	ca.mu.RLock()
	defer ca.mu.RUnlock()
	return ca.rootCert
}

// Closed reports whether Close has been called and key buffers zeroized.
func (ca *IntermediateCA) Closed() bool {
	ca.mu.RLock()
	defer ca.mu.RUnlock()
	return ca.closed
}

// Close zeroizes the in-memory private key seed buffer and disables all further
// certificate issuance from this IntermediateCA. Idempotent.
func (ca *IntermediateCA) Close() error {
	if ca == nil {
		return nil
	}
	ca.mu.Lock()
	defer ca.mu.Unlock()
	zeroSlice(ca.seedBuf)
	ca.seedBuf = nil
	ca.priv = nil
	ca.closed = true
	return nil
}

func (ca *IntermediateCA) createLeafCertificate(tmpl *x509.Certificate, pub *mldsa.PublicKey, now time.Time) ([]byte, *x509.Certificate, error) {
	ca.mu.RLock()
	defer ca.mu.RUnlock()
	if ca.closed || ca.priv == nil || ca.cert == nil {
		return nil, nil, ErrIntermediateClosed
	}
	if now.Before(ca.cert.NotBefore) || !now.Before(ca.cert.NotAfter) {
		return nil, nil, fmt.Errorf("%w: intermediate CA is not valid at %s (valid %s..%s)",
			ErrInvalidValidity, now.UTC().Format(time.RFC3339),
			ca.cert.NotBefore.UTC().Format(time.RFC3339),
			ca.cert.NotAfter.UTC().Format(time.RFC3339))
	}
	if tmpl.NotAfter.After(ca.cert.NotAfter) {
		tmpl.NotAfter = ca.cert.NotAfter
	}
	if !tmpl.NotAfter.After(tmpl.NotBefore) {
		return nil, nil, fmt.Errorf("%w: leaf validity window is empty", ErrInvalidValidity)
	}
	tmpl.AuthorityKeyId = ca.cert.SubjectKeyId
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, pub, ca.priv)
	if err != nil {
		return nil, nil, fmt.Errorf("pqpki: sign leaf certificate: %w", err)
	}
	return der, ca.cert, nil
}

func intermediateAAD(serial *big.Int, notAfter time.Time) []byte {
	return []byte(IntermediateEnvelopeVersion + "|" + serial.Text(16) + "|" + notAfter.UTC().Format(time.RFC3339Nano))
}

func parseCertPEM(pemBytes []byte) (*x509.Certificate, []byte, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, nil, errors.New("no CERTIFICATE PEM block found")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return cert, pem.EncodeToMemory(block), nil
}

func zeroSlice(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
