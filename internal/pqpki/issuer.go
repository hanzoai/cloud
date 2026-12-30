// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package pqpki

import (
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// DefaultLeafTTL is the default Tier 2 workload leaf lifetime (24h).
	DefaultLeafTTL = 24 * time.Hour
	// MaxLeafTTL is the hard maximum Tier 2 workload leaf lifetime (72h).
	MaxLeafTTL = 72 * time.Hour
	// DefaultTrustDomain is the canonical Hanzo internal SPIFFE trust domain
	// (spiffe://hanzo.internal/ns/<ns>/sa/<sa>).
	DefaultTrustDomain = "hanzo.internal"
	// TransitionSANHanzoPQZAP is the sole temporary transition DNS SAN permitted
	// during staged edge cutover so INGRESS_ZAP_TLS_SERVER_NAME can be retired
	// with zero downtime.
	TransitionSANHanzoPQZAP = "hanzo-pq-zap.internal"
	defaultClockSkew        = 30 * time.Second
)

var (
	// ErrWildcardSANForbidden is returned whenever a request attempts to include
	// a wildcard ('*') DNS SAN or label.
	ErrWildcardSANForbidden = errors.New("pqpki: wildcard SANs are strictly forbidden")
	// ErrCrossServiceSANForbidden is returned whenever a request attempts to
	// include a DNS SAN outside the requesting service's strict scope.
	ErrCrossServiceSANForbidden = errors.New("pqpki: cross-service DNS SAN is strictly forbidden")
	// ErrInvalidWorkloadIdentity is returned when service, namespace,
	// service_account, or trust_domain fails strict DNS/SPIFFE validation.
	ErrInvalidWorkloadIdentity = errors.New("pqpki: invalid workload identity")
	// ErrLeafTTLOutOfBounds is returned when a requested leaf TTL exceeds
	// MaxLeafTTL (72h) or is negative.
	ErrLeafTTLOutOfBounds = errors.New("pqpki: leaf TTL out of allowed bounds (max 72h)")
	// ErrNotPurePQChain is returned by VerifyChain if any certificate in the
	// verified chain is not ML-DSA-65.
	ErrNotPurePQChain = errors.New("pqpki: certificate chain is not pure ML-DSA-65")
	// ErrNoCertificateLoaded is returned by HotReloadSource if no certificate is set.
	ErrNoCertificateLoaded = errors.New("pqpki: no TLS certificate loaded in HotReloadSource")
)

// WorkloadRequest identifies a single internal service workload requesting a
// short-lived Tier 2 Pure-PQ ML-DSA-65 leaf certificate.
type WorkloadRequest struct {
	// Service is the RFC 1123 service name (e.g. "kms", "cloud", "iam"). Required.
	Service string
	// Namespace is the Kubernetes namespace (e.g. "hanzo"). Required.
	Namespace string
	// ServiceAccount is the Kubernetes ServiceAccount name. Defaults to Service.
	ServiceAccount string
	// TrustDomain is the SPIFFE trust domain. Defaults to "hanzo.internal".
	TrustDomain string
	// ExtraDNSNames optionally adds additional strictly scoped DNS SANs
	// belonging exclusively to this service (e.g. "<pod>.<svc>.zt" or
	// "<pod>.<svc>.<ns>.svc.cluster.local"). Wildcards and cross-service names
	// are refused.
	ExtraDNSNames []string
	// TransitionSAN optionally includes the staged edge-cutover transition DNS
	// SAN (TransitionSANHanzoPQZAP = "hanzo-pq-zap.internal") so legacy
	// INGRESS_ZAP_TLS_SERVER_NAME callers verify cleanly during zero-downtime
	// migration. Any other value (including wildcards) is refused.
	TransitionSAN string
	// TTL is the requested certificate lifetime. Defaults to 24h; max 72h.
	TTL time.Duration
}

// IssuedLeaf holds a newly minted Tier 2 Pure-PQ ML-DSA-65 workload leaf
// certificate, its private key, and fullchain PEM bundle.
type IssuedLeaf struct {
	Cert            *x509.Certificate
	Intermediate    *x509.Certificate
	CertPEM         []byte
	IntermediatePEM []byte
	ChainPEM        []byte // Leaf PEM followed by Intermediate PEM
	KeyPEM          []byte // PKCS#8 PEM of ML-DSA-65 leaf private key
	PrivateKey      *mldsa.PrivateKey
	SPIFFEID        string
	DNSNames        []string
}

// TLSCertificate returns a Go tls.Certificate presenting the full Leaf +
// Intermediate chain ready for TLS 1.3 mTLS handshakes.
func (l *IssuedLeaf) TLSCertificate() (*tls.Certificate, error) {
	if l == nil || l.Cert == nil || l.PrivateKey == nil {
		return nil, errors.New("pqpki: incomplete issued leaf")
	}
	chain := [][]byte{l.Cert.Raw}
	if l.Intermediate != nil {
		chain = append(chain, l.Intermediate.Raw)
	}
	return &tls.Certificate{
		Certificate: chain,
		PrivateKey:  l.PrivateKey,
		Leaf:        l.Cert,
	}, nil
}

// Issuer mints Tier 2 short-lived Pure-PQ ML-DSA-65 workload leaf certificates
// from an unwrapped RAM-only Tier 1 IntermediateCA.
type Issuer struct {
	ca        *IntermediateCA
	now       func() time.Time
	clockSkew time.Duration
}

// IssuerOption configures an Issuer.
type IssuerOption func(*Issuer)

// WithClock overrides the clock used for certificate validity checks and
// NotBefore/NotAfter timestamps.
func WithClock(now func() time.Time) IssuerOption {
	return func(i *Issuer) {
		if now != nil {
			i.now = now
		}
	}
}

// WithClockSkew overrides the NotBefore backdate grace (default 30s).
func WithClockSkew(d time.Duration) IssuerOption {
	return func(i *Issuer) {
		if d >= 0 {
			i.clockSkew = d
		}
	}
}

// NewIssuer constructs a Tier 2 workload leaf issuer backed by ca.
func NewIssuer(ca *IntermediateCA, opts ...IssuerOption) (*Issuer, error) {
	if ca == nil {
		return nil, errors.New("pqpki: nil intermediate CA")
	}
	iss := &Issuer{
		ca:        ca,
		now:       time.Now,
		clockSkew: defaultClockSkew,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(iss)
		}
	}
	return iss, nil
}

// IssueLeaf mints a fresh ML-DSA-65 short-lived leaf certificate strictly
// scoped to req.Service and req.Namespace.
func (i *Issuer) IssueLeaf(req WorkloadRequest) (*IssuedLeaf, error) {
	svc, ns, sa, td, dnsNames, spiffeURI, ttl, err := validateWorkloadRequest(req)
	if err != nil {
		return nil, err
	}

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return nil, fmt.Errorf("pqpki: generate leaf ML-DSA-65 key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}

	now := i.now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   svc + "." + ns + "." + td,
			Organization: []string{DefaultOrg},
		},
		NotBefore:             now.Add(-i.clockSkew),
		NotAfter:              now.Add(ttl),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		SubjectKeyId:          subjectKeyID(leafKey.PublicKey()),
		DNSNames:              dnsNames,
		URIs:                  []*url.URL{spiffeURI},
		SignatureAlgorithm:    x509.MLDSA65,
	}

	leafDER, interCert, err := i.ca.createLeafCertificate(tmpl, leafKey.PublicKey(), now)
	if err != nil {
		return nil, err
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return nil, fmt.Errorf("pqpki: parse issued leaf certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		return nil, fmt.Errorf("pqpki: marshal leaf PKCS#8 private key: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	interPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: interCert.Raw})
	chainPEM := append(append([]byte(nil), certPEM...), interPEM...)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	zeroSlice(keyDER)

	_ = sa // already encoded in spiffeURI
	return &IssuedLeaf{
		Cert:            leafCert,
		Intermediate:    interCert,
		CertPEM:         certPEM,
		IntermediatePEM: interPEM,
		ChainPEM:        chainPEM,
		KeyPEM:          keyPEM,
		PrivateKey:      leafKey,
		SPIFFEID:        spiffeURI.String(),
		DNSNames:        dnsNames,
	}, nil
}

// VerifyChain validates a full 3-tier Pure-PQ certificate chain
// (Leaf -> Intermediate -> Root) using Go 1.27.5 x509.Certificate.Verify and
// enforces that every certificate in the verified chain is pure ML-DSA-65.
func VerifyChain(
	leaf *x509.Certificate,
	intermediates []*x509.Certificate,
	root *x509.Certificate,
	dnsName string,
	at time.Time,
) ([][]*x509.Certificate, error) {
	if leaf == nil || root == nil {
		return nil, errors.New("pqpki: leaf and root certificates are required")
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	interPool := x509.NewCertPool()
	for _, ic := range intermediates {
		if ic != nil {
			interPool.AddCert(ic)
		}
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}

	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: interPool,
		DNSName:       dnsName,
		CurrentTime:   at,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		return nil, err
	}
	for _, chain := range chains {
		for _, c := range chain {
			if c.SignatureAlgorithm != x509.MLDSA65 || c.PublicKeyAlgorithm != x509.MLDSA {
				return nil, fmt.Errorf("%w: cert %q uses %s/%s", ErrNotPurePQChain, c.Subject.CommonName, c.PublicKeyAlgorithm, c.SignatureAlgorithm)
			}
			pub, ok := c.PublicKey.(*mldsa.PublicKey)
			if !ok || pub.Parameters() != mldsa.MLDSA65() {
				return nil, fmt.Errorf("%w: cert %q is not ML-DSA-65", ErrNotPurePQChain, c.Subject.CommonName)
			}
		}
	}
	return chains, nil
}

// ── Strict Workload Identity & SAN Validation ───────────────────────────────

func validateWorkloadRequest(req WorkloadRequest) (svc, ns, sa, td string, dnsNames []string, spiffeURI *url.URL, ttl time.Duration, err error) {
	svc = strings.TrimSpace(req.Service)
	ns = strings.TrimSpace(req.Namespace)
	sa = strings.TrimSpace(req.ServiceAccount)
	if sa == "" {
		sa = svc
	}
	td = strings.TrimSpace(req.TrustDomain)
	if td == "" {
		td = DefaultTrustDomain
	}

	if strings.Contains(svc, "*") || strings.Contains(ns, "*") || strings.Contains(sa, "*") || strings.Contains(td, "*") {
		return "", "", "", "", nil, nil, 0, ErrWildcardSANForbidden
	}
	if !isValidDNSLabel(svc) {
		return "", "", "", "", nil, nil, 0, fmt.Errorf("%w: invalid service %q", ErrInvalidWorkloadIdentity, svc)
	}
	if !isValidDNSLabel(ns) {
		return "", "", "", "", nil, nil, 0, fmt.Errorf("%w: invalid namespace %q", ErrInvalidWorkloadIdentity, ns)
	}
	if !isValidDNSLabel(sa) {
		return "", "", "", "", nil, nil, 0, fmt.Errorf("%w: invalid service_account %q", ErrInvalidWorkloadIdentity, sa)
	}
	if !isValidTrustDomain(td) {
		return "", "", "", "", nil, nil, 0, fmt.Errorf("%w: invalid trust_domain %q", ErrInvalidWorkloadIdentity, td)
	}

	ttl = req.TTL
	if ttl == 0 {
		ttl = DefaultLeafTTL
	}
	if ttl < 0 || ttl > MaxLeafTTL {
		return "", "", "", "", nil, nil, 0, fmt.Errorf("%w: requested %s", ErrLeafTTLOutOfBounds, ttl)
	}

	baseCluster := svc + "." + ns + ".svc.cluster.local"
	baseZT := svc + ".zt"
	dnsNames = []string{baseCluster, baseZT}

	for _, raw := range req.ExtraDNSNames {
		d := strings.ToLower(strings.TrimSpace(raw))
		if d == "" {
			continue
		}
		if strings.Contains(d, "*") {
			return "", "", "", "", nil, nil, 0, fmt.Errorf("%w: %q", ErrWildcardSANForbidden, raw)
		}
		if !isScopedServiceDNS(d, svc, ns) {
			return "", "", "", "", nil, nil, 0, fmt.Errorf("%w: %q is outside scope of service %q in namespace %q", ErrCrossServiceSANForbidden, raw, svc, ns)
		}
		if !slices.Contains(dnsNames, d) {
			dnsNames = append(dnsNames, d)
		}
	}

	if ts := strings.ToLower(strings.TrimSpace(req.TransitionSAN)); ts != "" {
		if strings.Contains(ts, "*") {
			return "", "", "", "", nil, nil, 0, fmt.Errorf("%w: transition SAN %q", ErrWildcardSANForbidden, req.TransitionSAN)
		}
		if ts != TransitionSANHanzoPQZAP {
			return "", "", "", "", nil, nil, 0, fmt.Errorf("%w: transition SAN %q (only %q is permitted)", ErrCrossServiceSANForbidden, req.TransitionSAN, TransitionSANHanzoPQZAP)
		}
		if !slices.Contains(dnsNames, ts) {
			dnsNames = append(dnsNames, ts)
		}
	}

	spiffeURI = &url.URL{
		Scheme: "spiffe",
		Host:   td,
		Path:   "/ns/" + ns + "/sa/" + sa,
	}
	return svc, ns, sa, td, dnsNames, spiffeURI, ttl, nil
}

// isScopedServiceDNS permits only exact or single-pod-subdomain DNS names
// belonging strictly to (svc, ns):
//   - <svc>.zt  |  <pod>.<svc>.zt
//   - <svc>.<ns>.zt  |  <pod>.<svc>.<ns>.zt
//   - <svc>.<ns>.svc  |  <pod>.<svc>.<ns>.svc
//   - <svc>.<ns>.svc.cluster.local  |  <pod>.<svc>.<ns>.svc.cluster.local
func isScopedServiceDNS(name, svc, ns string) bool {
	allowedExact := []string{
		svc + ".zt",
		svc + "." + ns + ".zt",
		svc + "." + ns + ".svc",
		svc + "." + ns + ".svc.cluster.local",
	}
	if slices.Contains(allowedExact, name) {
		return true
	}
	for _, suffix := range allowedExact {
		if prefix, ok := strings.CutSuffix(name, "."+suffix); ok {
			if isValidDNSLabel(prefix) {
				return true
			}
		}
	}
	return false
}

func isValidDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		alnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !alnum && c != '-' {
			return false
		}
		if (i == 0 || i == len(s)-1) && c == '-' {
			return false
		}
	}
	return true
}

func isValidTrustDomain(s string) bool {
	if len(s) == 0 || len(s) > 255 {
		return false
	}
	labels := strings.Split(s, ".")
	for _, l := range labels {
		if !isValidDNSLabel(l) {
			return false
		}
	}
	return true
}

// ── HotReloadSource (Zero-Downtime Atomic Cert Rotation) ────────────────────

// HotReloadSource serves a Pure-PQ TLS certificate for both server and client
// mTLS handshakes (`GetCertificate` / `GetClientCertificate`) using an atomic
// pointer swap so certificate rotation never drops or blocks in-flight
// connections.
type HotReloadSource struct {
	current atomic.Pointer[tls.Certificate]
}

// NewHotReloadSource initializes a HotReloadSource with an initial certificate.
func NewHotReloadSource(initial *tls.Certificate) (*HotReloadSource, error) {
	s := &HotReloadSource{}
	if initial != nil {
		if err := s.Swap(initial); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Swap atomically installs next as the active TLS certificate for all
// subsequent handshakes without disrupting active connections.
func (s *HotReloadSource) Swap(next *tls.Certificate) error {
	if next == nil || len(next.Certificate) == 0 || next.PrivateKey == nil {
		return errors.New("pqpki: invalid tls.Certificate for swap")
	}
	cp := *next
	if cp.Leaf == nil {
		leaf, err := x509.ParseCertificate(cp.Certificate[0])
		if err != nil {
			return fmt.Errorf("pqpki: parse leaf in tls.Certificate: %w", err)
		}
		cp.Leaf = leaf
	}
	s.current.Store(&cp)
	return nil
}

// SwapLeaf atomically swaps in a freshly issued *IssuedLeaf.
func (s *HotReloadSource) SwapLeaf(leaf *IssuedLeaf) error {
	cert, err := leaf.TLSCertificate()
	if err != nil {
		return err
	}
	return s.Swap(cert)
}

// SwapPEM parses a PEM chain and PKCS#8 private key and atomically installs it.
func (s *HotReloadSource) SwapPEM(chainPEM, keyPEM []byte) error {
	pair, err := tls.X509KeyPair(chainPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("pqpki: parse PEM keypair: %w", err)
	}
	return s.Swap(&pair)
}

// Current returns the currently active *tls.Certificate (or nil if unset).
func (s *HotReloadSource) Current() *tls.Certificate {
	return s.current.Load()
}

// GetCertificate satisfies tls.Config.GetCertificate for server handshakes.
func (s *HotReloadSource) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	cert := s.current.Load()
	if cert == nil {
		return nil, ErrNoCertificateLoaded
	}
	return cert, nil
}

// GetClientCertificate satisfies tls.Config.GetClientCertificate for mTLS
// client handshakes.
func (s *HotReloadSource) GetClientCertificate(_ *tls.CertificateRequestInfo) (*tls.Certificate, error) {
	cert := s.current.Load()
	if cert == nil {
		return nil, ErrNoCertificateLoaded
	}
	return cert, nil
}

// StartAutoRotate launches a background goroutine that renews and atomically
// swaps the workload certificate when remaining lifetime drops to renewBefore
// (or 1/3 of TTL if renewBefore <= 0). Stops cleanly when ctx is cancelled.
func (s *HotReloadSource) StartAutoRotate(
	ctx context.Context,
	issuer *Issuer,
	req WorkloadRequest,
	renewBefore time.Duration,
	onError func(error),
) {
	go func() {
		for {
			wait := time.Minute
			if cur := s.Current(); cur != nil && cur.Leaf != nil {
				lifetime := cur.Leaf.NotAfter.Sub(cur.Leaf.NotBefore)
				margin := renewBefore
				if margin <= 0 {
					margin = lifetime / 3
				}
				rem := time.Until(cur.Leaf.NotAfter) - margin
				if rem < time.Second {
					rem = time.Second
				}
				wait = rem
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				leaf, err := issuer.IssueLeaf(req)
				if err != nil {
					if onError != nil {
						onError(err)
					}
					continue
				}
				if err := s.SwapLeaf(leaf); err != nil && onError != nil {
					onError(err)
				}
			}
		}
	}()
}
