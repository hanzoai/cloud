package git

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"hanzo.ai/cloud/sdk"
	luxlog "lux.network/log"
)

// ssh.go embeds a native Git-only SSH server directly inside apps/git/.
//
// Network exposure: git.zt and ssh.zt are the canonical private Zero-Trust
// Git/SSH endpoints — Git/SSH is strictly private over Hanzo Zero Trust (no
// public ssh.hanzo.ai exposure). DefaultSSHListenAddr binds loopback/private
// pod interface (127.0.0.1:2222) behind the ZT router.
//
// Authentication (fail-closed):
//  1. Hanzo IAM SSH Certificates (/v1/iam/ssh/ca): verified via ssh.CertChecker
//     against configured IAM User CA public key(s), checking cert type,
//     non-empty principals, finite expiry, clock window, revocation callback,
//     signature, and org extraction.
//  2. Scoped per-run deploy keys: verified via an explicit DeployKeyLookup
//     callback returning {Org, Project, Repo, WriteAllowed} bound to one exact
//     repository (never reviving the retired /v1/git/keys bare-key store).
//
// Authorization & execution:
//   - Zero shell parsing; only exact `git-upload-pack` and `git-receive-pack`
//     exec requests targeting validated `<org>/<repo>` or
//     `<org>/<project>/<repo>` paths are accepted.
//   - Enforces tenant org boundary (for IAM certs) or exact repo + write grant
//     (for deploy keys) on every request.
//   - Enforces refpolicy (checkRefPolicy) on every git-receive-pack push before
//     a single command or pack byte reaches the packExecutor.
//   - Streams SSH channel stdin/stdout directly into packExecutor (either local
//     gitexec.go or on-demand hanzo-vm git-worker Pure-PQ ZAP), honoring context
//     cancellation and bounded stderr.

const (
	// DefaultSSHListenAddr binds the embedded Git SSH server on the private
	// loopback/ZT-fronted interface for git.zt / ssh.zt (never public).
	DefaultSSHListenAddr = "127.0.0.1:2222"

	defaultSSHMaxConcurrency = 128
	sshServerVersion         = "SSH-2.0-hanzo-git"
	sshHandshakeTimeout      = 15 * time.Second
)

// Internal server-assigned ssh.Permissions.Extensions keys (never trusted from
// client input; populated solely by our PublicKeyCallback after verification).
const (
	sshExtAuthKind    = "hanzo-git-auth-kind"
	sshExtPrincipal   = "hanzo-git-principal"
	sshExtOrgs        = "hanzo-git-orgs"
	sshExtExpiry      = "hanzo-git-expiry"
	sshExtDeployOrg   = "hanzo-git-deploy-org"
	sshExtDeployProj  = "hanzo-git-deploy-project"
	sshExtDeployRepo  = "hanzo-git-deploy-repo"
	sshExtDeployWrite = "hanzo-git-deploy-write"
	sshExtGrantedRef  = "hanzo-git-granted-ref"
	sshExtKeyID       = "hanzo-git-key-id"
)

const (
	sshAuthKindCert   = "iam-cert"
	sshAuthKindDeploy = "deploy-key"
)

// DeployKeyGrant scopes a single per-run deploy key to one exact repository.
type DeployKeyGrant struct {
	Org          string
	Project      string // optional; empty for org-level repository
	Repo         string
	WriteAllowed bool
	GrantedRef   string // optional; confines pushes to one ref (e.g. refs/heads/agent/<id>)
	KeyID        string // optional audit identifier
}

// DeployKeyLookup resolves a scoped per-run deploy key. Returning (nil, nil) or
// an error rejects authentication fail-closed.
type DeployKeyLookup func(ctx context.Context, pubKey ssh.PublicKey) (*DeployKeyGrant, error)

// RepoMeta supplies repository storage and policy inputs to SSHServer.
type RepoMeta struct {
	BareDir       string
	DefaultBranch string
	Public        bool
	RefsBlob      []byte
	PackManifest  []byte
}

// RepoResolver resolves repository metadata for an authorized (org, project, repo).
type RepoResolver func(ctx context.Context, org, project, repo string) (RepoMeta, error)

// SSHServerConfig configures the embedded native Git SSH server.
type SSHServerConfig struct {
	// Addr is the private ZT-fronted listen address (e.g. "127.0.0.1:2222" or
	// ":2222" on a private pod network behind git.zt / ssh.zt).
	Addr string
	// HostSigners are the server's SSH host keys. If empty, an ephemeral
	// Ed25519 host signer is generated at startup.
	HostSigners []ssh.Signer
	// UserCAs are the trusted Hanzo IAM SSH CA public keys for user certificates.
	UserCAs []ssh.PublicKey
	// IsCertRevoked optionally rejects revoked user certificates by serial/key.
	IsCertRevoked func(cert *ssh.Certificate) bool
	// Clock optionally overrides time.Now for certificate validity checks.
	Clock func() time.Time
	// DeployKeys optionally authenticates scoped per-run deploy keys.
	DeployKeys DeployKeyLookup
	// Executor runs git-upload-pack / git-receive-pack (defaults to localPackExecutor).
	Executor packExecutor
	// Resolver resolves repository storage/default branch for authorized requests.
	Resolver RepoResolver
	// RefStore optionally commits updated refs via Quasar :9182 lock-free CAS
	// after immutable S3 pack upload.
	RefStore *QuasarRefStore
	// S3Endpoint is forwarded to vmPackExecutor when configured.
	S3Endpoint string
	// MaxConcurrency caps concurrent SSH sessions (default 128).
	MaxConcurrency int
	Logger         luxlog.Logger
}

// SSHServer is an embedded native Git-only SSH server designed for private
// Zero-Trust endpoints (git.zt / ssh.zt).
type SSHServer struct {
	cfg     SSHServerConfig
	sshCfg  *ssh.ServerConfig
	exec    packExecutor
	sem     chan struct{}
	log     luxlog.Logger
	clock   func() time.Time
	closeCh chan struct{}

	mu     sync.Mutex
	ln     net.Listener
	closed bool
	wg     sync.WaitGroup
}

// sshCaller holds the verified identity attached to an authenticated SSH session.
type sshCaller struct {
	AuthKind     string
	Principal    string
	Orgs         []string
	Expiry       time.Time
	DeployOrg    string
	DeployProj   string
	DeployRepo   string
	WriteAllowed bool
	GrantedRef   string
	KeyID        string
}

// NewSSHServer builds an embedded Git SSH server with strong PQ-prioritized
// SSH KEX (mlkem768x25519-sha256, curve25519-sha256) and fail-closed auth.
func NewSSHServer(cfg SSHServerConfig) (*SSHServer, error) {
	if strings.TrimSpace(cfg.Addr) == "" {
		cfg.Addr = DefaultSSHListenAddr
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = defaultSSHMaxConcurrency
	}
	if cfg.Logger == nil {
		cfg.Logger = luxlog.New("git-ssh")
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	exec := cfg.Executor
	if exec == nil {
		exec = newLocalPackExecutor(cfg.Logger)
	}

	s := &SSHServer{
		cfg:     cfg,
		exec:    exec,
		sem:     make(chan struct{}, cfg.MaxConcurrency),
		log:     cfg.Logger,
		clock:   clock,
		closeCh: make(chan struct{}),
	}

	// Strong SSH cryptography: prioritize post-quantum hybrid ML-KEM-768 + X25519
	// with Curve25519 fallback, AEAD-only ciphers, and ETM MACs (no NIST P-256 or SHA-1).
	sc := &ssh.ServerConfig{
		Config: ssh.Config{
			KeyExchanges: []string{
				ssh.KeyExchangeMLKEM768X25519,
				ssh.KeyExchangeCurve25519,
			},
			Ciphers: []string{
				ssh.CipherChaCha20Poly1305,
				ssh.CipherAES256GCM,
				ssh.CipherAES128GCM,
			},
			MACs: []string{
				ssh.HMACSHA256ETM,
				ssh.HMACSHA512ETM,
			},
		},
		NoClientAuth:      false,
		MaxAuthTries:      3,
		ServerVersion:     sshServerVersion,
		PublicKeyCallback: s.authenticatePublicKey,
	}

	signers := cfg.HostSigners
	if len(signers) == 0 {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("git ssh: generate ed25519 host key: %w", err)
		}
		signer, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			return nil, fmt.Errorf("git ssh: build host signer: %w", err)
		}
		signers = []ssh.Signer{signer}
	}
	for _, signer := range signers {
		if signer == nil {
			return nil, errors.New("git ssh: nil host signer")
		}
		sc.AddHostKey(signer)
	}

	s.sshCfg = sc
	return s, nil
}

// NewServiceRepoResolver returns a RepoResolver backed by a mounted apps/git
// *cloud.Service[state], verifying the repository exists in the org store.
func NewServiceRepoResolver(s *cloud.Service[state]) RepoResolver {
	return func(ctx context.Context, org, project, repo string) (RepoMeta, error) {
		if s == nil {
			return RepoMeta{}, errors.New("git ssh: service not mounted")
		}
		store, err := storeFor(s, org)
		if err != nil {
			return RepoMeta{}, err
		}
		row, err := store.Get(ctx, org, project, repo)
		if err != nil {
			return RepoMeta{}, err
		}
		bareDir := s.State.storage.absRepoPath(org, project, repo)
		defBranch := row.DefaultBranch
		if defBranch == "" {
			defBranch = defaultBranchOf(ctx, bareDir)
		}
		if defBranch == "" {
			defBranch = defaultBranchName
		}
		return RepoMeta{
			BareDir:       bareDir,
			DefaultBranch: defBranch,
			Public:        row.Public,
		}, nil
	}
}

// Addr returns the listener's bound address once serving, or the configured Addr.
func (s *SSHServer) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		return s.ln.Addr().String()
	}
	return s.cfg.Addr
}

// ListenAndServe binds cfg.Addr and serves SSH connections until ctx is canceled
// or Close is called.
func (s *SSHServer) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("git ssh: listen %s: %w", s.cfg.Addr, err)
	}
	return s.Serve(ctx, ln)
}

func (s *SSHServer) trackGoroutine() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.wg.Add(1)
	return true
}

// Serve accepts SSH connections on ln until ctx is canceled or Close is called.
func (s *SSHServer) Serve(ctx context.Context, ln net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return net.ErrClosed
	}
	s.ln = ln
	s.mu.Unlock()

	srvCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		select {
		case <-srvCtx.Done():
			_ = s.Close()
		case <-s.closeCh:
			cancel()
		}
	}()

	for {
		rawConn, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || srvCtx.Err() != nil {
				s.wg.Wait()
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			s.wg.Wait()
			return err
		}

		select {
		case s.sem <- struct{}{}:
		default:
			_ = rawConn.Close()
			continue
		}

		if !s.trackGoroutine() {
			<-s.sem
			_ = rawConn.Close()
			s.wg.Wait()
			return nil
		}
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() { <-s.sem }()
			s.handleConn(srvCtx, c)
		}(rawConn)
	}
}

// Close stops accepting new connections and waits for active sessions to exit.
func (s *SSHServer) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.ln
	close(s.closeCh)
	s.mu.Unlock()

	var err error
	if ln != nil {
		err = ln.Close()
	}
	s.wg.Wait()
	return err
}

// ---- Authentication (Hanzo IAM SSH CA Certificates + Scoped Per-Run Deploy Keys) ----

type sshUserOverrideConn struct {
	ssh.ConnMetadata
	user string
}

func (c sshUserOverrideConn) User() string { return c.user }

func (s *SSHServer) isTrustedUserCA(auth ssh.PublicKey) bool {
	if auth == nil || len(s.cfg.UserCAs) == 0 {
		return false
	}
	want := auth.Marshal()
	for _, ca := range s.cfg.UserCAs {
		if ca != nil && bytes.Equal(ca.Marshal(), want) {
			return true
		}
	}
	return false
}

func (s *SSHServer) authenticatePublicKey(conn ssh.ConnMetadata, pubKey ssh.PublicKey) (*ssh.Permissions, error) {
	if pubKey == nil {
		return nil, errors.New("git ssh: nil public key")
	}

	checker := &ssh.CertChecker{
		IsUserAuthority: s.isTrustedUserCA,
		IsRevoked:       s.cfg.IsCertRevoked,
		Clock:           s.clock,
		UserKeyFallback: s.authenticateDeployKey,
	}

	cert, isCert := pubKey.(*ssh.Certificate)
	if !isCert {
		return checker.Authenticate(conn, pubKey)
	}

	// Fail closed on non-user certs, wildcard certs (empty ValidPrincipals),
	// or infinite/non-expiring certificates.
	if cert.CertType != ssh.UserCert {
		return nil, fmt.Errorf("git ssh: certificate type %d is not a user cert", cert.CertType)
	}
	if len(cert.ValidPrincipals) == 0 {
		return nil, errors.New("git ssh: certificate must name at least one principal")
	}
	if cert.ValidBefore == ssh.CertTimeInfinity || cert.ValidBefore <= cert.ValidAfter {
		return nil, errors.New("git ssh: certificate must have a finite expiry window")
	}

	// Standard Git SSH clients connect as user "git" (git@git.zt:org/repo.git)
	// while Hanzo IAM certs bind ValidPrincipals to the IAM subject.
	principal := conn.User()
	authConn := conn
	if principal == "git" {
		principal = strings.TrimSpace(cert.ValidPrincipals[0])
		if principal == "" {
			return nil, errors.New("git ssh: certificate principal is empty")
		}
		authConn = sshUserOverrideConn{ConnMetadata: conn, user: principal}
	}

	checkedPerms, err := checker.Authenticate(authConn, cert)
	if err != nil {
		return nil, err
	}

	orgs := extractCertOrgs(cert)
	if len(orgs) == 0 {
		return nil, errors.New("git ssh: IAM certificate carries no valid org claim")
	}

	// Construct fresh server-controlled Permissions, preserving CriticalOptions
	// (so x/crypto/ssh enforces source-address) without trusting raw extensions.
	critOpts := make(map[string]string, len(checkedPerms.CriticalOptions))
	for k, v := range checkedPerms.CriticalOptions {
		critOpts[k] = v
	}
	return &ssh.Permissions{
		CriticalOptions: critOpts,
		Extensions: map[string]string{
			sshExtAuthKind:  sshAuthKindCert,
			sshExtPrincipal: principal,
			sshExtOrgs:      strings.Join(orgs, ","),
			sshExtExpiry:    strconv.FormatUint(cert.ValidBefore, 10),
			sshExtKeyID:     cert.KeyId,
		},
	}, nil
}

func (s *SSHServer) authenticateDeployKey(_ ssh.ConnMetadata, pubKey ssh.PublicKey) (*ssh.Permissions, error) {
	if s.cfg.DeployKeys == nil {
		return nil, errors.New("git ssh: bare SSH keys are not accepted; present a Hanzo IAM SSH certificate")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	grant, err := s.cfg.DeployKeys(ctx, pubKey)
	if err != nil {
		return nil, fmt.Errorf("git ssh: deploy key lookup failed: %w", err)
	}
	if grant == nil {
		return nil, errors.New("git ssh: unknown deploy key")
	}
	if !orgRE.MatchString(grant.Org) {
		return nil, fmt.Errorf("git ssh: invalid deploy key org %q", grant.Org)
	}
	if grant.Project != "" && !projectRE.MatchString(grant.Project) {
		return nil, fmt.Errorf("git ssh: invalid deploy key project %q", grant.Project)
	}
	repo := normalizeName(grant.Repo)
	if !nameRE.MatchString(repo) {
		return nil, fmt.Errorf("git ssh: invalid deploy key repo %q", grant.Repo)
	}
	if grant.GrantedRef != "" && (!strings.HasPrefix(grant.GrantedRef, "refs/") || strings.Contains(grant.GrantedRef, "..")) {
		return nil, fmt.Errorf("git ssh: invalid deploy key granted ref %q", grant.GrantedRef)
	}

	writeFlag := "0"
	if grant.WriteAllowed {
		writeFlag = "1"
	}
	return &ssh.Permissions{
		Extensions: map[string]string{
			sshExtAuthKind:    sshAuthKindDeploy,
			sshExtPrincipal:   "deploy:" + grant.KeyID,
			sshExtDeployOrg:   grant.Org,
			sshExtDeployProj:  grant.Project,
			sshExtDeployRepo:  repo,
			sshExtDeployWrite: writeFlag,
			sshExtGrantedRef:  grant.GrantedRef,
			sshExtKeyID:       grant.KeyID,
		},
	}, nil
}

// extractCertOrgs extracts validated org slugs from a verified Hanzo IAM SSH
// certificate (matching hanzo.ai/iam/internal/sshca/sshca.go extensions and KeyId).
func extractCertOrgs(cert *ssh.Certificate) []string {
	if cert == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var orgs []string
	add := func(candidate string) {
		c := strings.TrimSpace(candidate)
		if c == "" || !orgRE.MatchString(c) {
			return
		}
		if _, dup := seen[c]; dup {
			return
		}
		seen[c] = struct{}{}
		orgs = append(orgs, c)
	}

	if exts := cert.Extensions; exts != nil {
		if raw := exts["orgs@hanzo.ai"]; raw != "" {
			for part := range strings.SplitSeq(raw, ",") {
				add(part)
			}
		}
		add(exts["home@hanzo.ai"])
		add(exts["owner@hanzo.ai"])
		add(exts["org@hanzo.ai"])
	}
	// Fallback: parse "hanzo:<org>/<user>:<subject>" KeyId minted by IAM sshca.
	if rest, ok := strings.CutPrefix(cert.KeyId, "hanzo:"); ok {
		if orgPart, _, ok := strings.Cut(rest, "/"); ok {
			add(orgPart)
		}
	}
	slices.Sort(orgs)
	return orgs
}

func callerFromPermissions(perms *ssh.Permissions) (sshCaller, error) {
	if perms == nil || perms.Extensions == nil {
		return sshCaller{}, errors.New("git ssh: missing verified session identity")
	}
	ext := perms.Extensions
	kind := ext[sshExtAuthKind]
	switch kind {
	case sshAuthKindCert:
		var orgs []string
		for o := range strings.SplitSeq(ext[sshExtOrgs], ",") {
			if o = strings.TrimSpace(o); o != "" && orgRE.MatchString(o) {
				orgs = append(orgs, o)
			}
		}
		if len(orgs) == 0 {
			return sshCaller{}, errors.New("git ssh: verified cert has no orgs")
		}
		expUnix, _ := strconv.ParseInt(ext[sshExtExpiry], 10, 64)
		return sshCaller{
			AuthKind:  kind,
			Principal: ext[sshExtPrincipal],
			Orgs:      orgs,
			Expiry:    time.Unix(expUnix, 0).UTC(),
			KeyID:     ext[sshExtKeyID],
		}, nil
	case sshAuthKindDeploy:
		return sshCaller{
			AuthKind:     kind,
			Principal:    ext[sshExtPrincipal],
			DeployOrg:    ext[sshExtDeployOrg],
			DeployProj:   ext[sshExtDeployProj],
			DeployRepo:   ext[sshExtDeployRepo],
			WriteAllowed: ext[sshExtDeployWrite] == "1",
			GrantedRef:   ext[sshExtGrantedRef],
			KeyID:        ext[sshExtKeyID],
		}, nil
	default:
		return sshCaller{}, fmt.Errorf("git ssh: unknown auth kind %q", kind)
	}
}

// ---- Strict Zero-Shell Exec Parser & Authorization ----

// parseSSHGitExec strictly parses an SSH "exec" command payload with zero shell
// interpretation. Accepted forms:
//
//	git-upload-pack 'org/repo.git'
//	git-upload-pack '/org/repo.git'
//	git-upload-pack 'org/project/repo.git'
//	git-receive-pack 'org/repo.git'
//	git-receive-pack 'org/project/repo.git'
//
// Double quotes or unquoted paths are accepted when free of shell metacharacters.
func parseSSHGitExec(raw string) (service, org, project, repo string, err error) {
	if raw == "" || len(raw) > 512 {
		return "", "", "", "", errors.New("invalid git exec command length")
	}
	if strings.ContainsAny(raw, "\x00\r\n\t;|&$`()<>\\*?[]!{}") {
		return "", "", "", "", errors.New("disallowed character in git exec command")
	}
	svc, arg, ok := strings.Cut(raw, " ")
	if !ok || arg == "" {
		return "", "", "", "", errors.New("malformed git exec command")
	}
	if svc != svcUploadPack && svc != svcReceivePack {
		return "", "", "", "", fmt.Errorf("unsupported ssh command %q", svc)
	}
	// Reject extra whitespace / additional flags or arguments.
	if strings.ContainsAny(arg, " \t") {
		return "", "", "", "", errors.New("unexpected arguments in git exec command")
	}

	// Unwrap matching single or double quotes; reject unbalanced or embedded quotes.
	switch {
	case strings.HasPrefix(arg, "'") && strings.HasSuffix(arg, "'") && len(arg) >= 2:
		arg = arg[1 : len(arg)-1]
	case strings.HasPrefix(arg, "\"") && strings.HasSuffix(arg, "\"") && len(arg) >= 2:
		arg = arg[1 : len(arg)-1]
	}
	if strings.ContainsAny(arg, "'\"") {
		return "", "", "", "", errors.New("invalid quotes in repository path")
	}

	// Strip at most one leading '/' (OpenSSH scp-style vs ssh:// URLs).
	arg = strings.TrimPrefix(arg, "/")
	if arg == "" || strings.HasPrefix(arg, "/") || strings.HasSuffix(arg, "/") || strings.Contains(arg, "//") || strings.Contains(arg, "..") {
		return "", "", "", "", errors.New("invalid repository path")
	}

	parts := strings.Split(arg, "/")
	switch len(parts) {
	case 2:
		org, repo = parts[0], parts[1]
	case 3:
		if parts[1] == "" {
			return "", "", "", "", errors.New("invalid project segment")
		}
		org, project, repo = parts[0], parts[1], parts[2]
	default:
		return "", "", "", "", errors.New("repository path must be <org>/<repo> or <org>/<project>/<repo>")
	}

	repo = normalizeName(repo)
	if !orgRE.MatchString(org) {
		return "", "", "", "", fmt.Errorf("invalid org %q", org)
	}
	if project != "" && !projectRE.MatchString(project) {
		return "", "", "", "", fmt.Errorf("invalid project %q", project)
	}
	if !nameRE.MatchString(repo) {
		return "", "", "", "", fmt.Errorf("invalid repo %q", repo)
	}
	return svc, org, project, repo, nil
}

func authorizeSSHExec(caller sshCaller, service, org, project, repo string, now time.Time) error {
	switch caller.AuthKind {
	case sshAuthKindCert:
		if !caller.Expiry.IsZero() && !now.Before(caller.Expiry) {
			return errors.New("IAM SSH certificate has expired")
		}
		if !slices.Contains(caller.Orgs, org) {
			return fmt.Errorf("tenant org %q not authorized by IAM certificate", org)
		}
		return nil
	case sshAuthKindDeploy:
		if caller.DeployOrg != org || caller.DeployProj != project || caller.DeployRepo != repo {
			return errors.New("deploy key is not authorized for this repository")
		}
		if service == svcReceivePack && !caller.WriteAllowed {
			return errors.New("deploy key is read-only; git-receive-pack denied")
		}
		return nil
	default:
		return errors.New("unauthorized ssh session")
	}
}

// ---- Connection & Channel Handling ----

func (s *SSHServer) handleConn(ctx context.Context, rawConn net.Conn) {
	defer func() { _ = rawConn.Close() }()

	_ = rawConn.SetDeadline(time.Now().Add(sshHandshakeTimeout))
	sconn, chans, reqs, err := ssh.NewServerConn(rawConn, s.sshCfg)
	if err != nil {
		return
	}
	_ = rawConn.SetDeadline(time.Time{})
	defer func() { _ = sconn.Close() }()

	caller, err := callerFromPermissions(sconn.Permissions)
	if err != nil {
		return
	}

	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(connCtx, func() { _ = sconn.Close() })
	defer stop()

	go ssh.DiscardRequests(reqs)

	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "only git session channels are supported")
			continue
		}
		ch, chReqs, err := newChan.Accept()
		if err != nil {
			continue
		}
		if !s.trackGoroutine() {
			_ = ch.Close()
			return
		}
		go func(channel ssh.Channel, in <-chan *ssh.Request) {
			defer s.wg.Done()
			s.handleSession(connCtx, caller, channel, in)
		}(ch, chReqs)
	}
}

type sshExecPayload struct {
	Command string
}

type sshEnvPayload struct {
	Name  string
	Value string
}

type sshExitStatusPayload struct {
	Status uint32
}

func (s *SSHServer) handleSession(ctx context.Context, caller sshCaller, ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer func() { _ = ch.Close() }()

	var gitProto string
	for req := range reqs {
		switch req.Type {
		case "env":
			var envReq sshEnvPayload
			if err := ssh.Unmarshal(req.Payload, &envReq); err == nil &&
				envReq.Name == "GIT_PROTOCOL" &&
				safeGitProtocolHeader.MatchString(envReq.Value) {
				gitProto = envReq.Value
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
			} else if req.WantReply {
				_ = req.Reply(false, nil)
			}
		case "exec":
			var execReq sshExecPayload
			if err := ssh.Unmarshal(req.Payload, &execReq); err != nil {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				return
			}
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
			exitCode := s.runGitExec(ctx, caller, execReq.Command, gitProto, ch)
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(sshExitStatusPayload{Status: exitCode}))
			return
		default:
			// Refuse shell, pty-req, subsystem, x11-req, etc. (Git-only SSH server).
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

func writeBoundedSSHError(ch ssh.Channel, msg string) {
	if len(msg) > stderrCap {
		msg = msg[:stderrCap]
	}
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	_, _ = io.WriteString(ch.Stderr(), msg)
}

func sshExitCode(code int32) uint32 {
	if code < 0 {
		return 1
	}
	return uint32(code)
}

func (s *SSHServer) runGitExec(ctx context.Context, caller sshCaller, rawCmd, protocol string, ch ssh.Channel) uint32 {
	service, org, project, repo, err := parseSSHGitExec(rawCmd)
	if err != nil {
		writeBoundedSSHError(ch, "fatal: "+err.Error())
		return 1
	}
	if err := authorizeSSHExec(caller, service, org, project, repo, s.clock()); err != nil {
		writeBoundedSSHError(ch, "fatal: "+err.Error())
		return 1
	}

	var meta RepoMeta
	if s.cfg.Resolver != nil {
		meta, err = s.cfg.Resolver(ctx, org, project, repo)
		if err != nil {
			writeBoundedSSHError(ch, "fatal: repository not found")
			return 1
		}
	}
	if meta.DefaultBranch == "" {
		meta.DefaultBranch = defaultBranchName
	}

	stderrBuf := &cappedBuffer{cap: stderrCap}
	stderrWriter := &boundedMirrorWriter{cap: stderrCap, buf: stderrBuf, dst: ch.Stderr()}

	if service == svcUploadPack {
		res, err := s.exec.UploadPack(ctx, PackRequest{
			Org:          org,
			Project:      project,
			Repo:         repo,
			BareDir:      meta.BareDir,
			Protocol:     protocol,
			StatelessRPC: false,
			RefsBlob:     meta.RefsBlob,
			S3Endpoint:   s.cfg.S3Endpoint,
			PackManifest: meta.PackManifest,
			Stdin:        ch,
			Stdout:       ch,
			Stderr:       stderrWriter,
		})
		if err != nil {
			if stderrBuf.String() == "" {
				writeBoundedSSHError(ch, "fatal: upload-pack failed")
			}
			if res.ExitCode != 0 {
				return sshExitCode(res.ExitCode)
			}
			return 1
		}
		return sshExitCode(res.ExitCode)
	}

	// git-receive-pack: enforce refpolicy on the pkt-line command section BEFORE
	// any command or pack byte is forwarded to packExecutor, without deadlocking
	// stateful SSH clients waiting for the server's initial ref advertisement.
	return s.runGuardedReceivePack(ctx, caller, org, project, repo, protocol, meta, ch, stderrBuf, stderrWriter)
}

func (s *SSHServer) runGuardedReceivePack(
	ctx context.Context,
	caller sshCaller,
	org, project, repo, protocol string,
	meta RepoMeta,
	ch ssh.Channel,
	stderrBuf *cappedBuffer,
	stderrWriter io.Writer,
) uint32 {
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()

	pr, pw := io.Pipe()

	var (
		policyErrMu sync.Mutex
		policyErr   error
		policyCmds  []refCommand
		policyCaps  string
		filterDone  = make(chan struct{})
	)

	go func() {
		defer close(filterDone)
		defer func() { _ = pw.Close() }()

		cmdSection, cleanEOF, err := readSSHCommandSection(ch)
		if cleanEOF {
			return
		}
		if err != nil {
			policyErrMu.Lock()
			policyErr = fmt.Errorf("unreadable push: %w", err)
			policyErrMu.Unlock()
			cancelExec()
			_ = pw.CloseWithError(err)
			return
		}

		cmds, _, caps, perr := parseRefCommandsCaps(cmdSection)
		if perr != nil {
			policyErrMu.Lock()
			policyErr = fmt.Errorf("unreadable push: %w", perr)
			policyErrMu.Unlock()
			cancelExec()
			_ = pw.CloseWithError(perr)
			return
		}

		if verr := checkRefPolicy(cmds, meta.DefaultBranch, caller.GrantedRef); verr != nil {
			policyErrMu.Lock()
			policyErr = verr
			policyCmds = cmds
			policyCaps = caps
			policyErrMu.Unlock()
			cancelExec()
			_ = pw.CloseWithError(verr)
			return
		}

		// Policy passed: forward the exact validated command section verbatim,
		// then stream the remaining pack bytes directly into packExecutor.
		if _, werr := pw.Write(cmdSection); werr != nil {
			return
		}
		_, _ = io.Copy(pw, ch)
	}()

	res, runErr := s.exec.ReceivePack(execCtx, PackRequest{
		Org:          org,
		Project:      project,
		Repo:         repo,
		BareDir:      meta.BareDir,
		Protocol:     protocol,
		StatelessRPC: false,
		RefsBlob:     meta.RefsBlob,
		S3Endpoint:   s.cfg.S3Endpoint,
		PackManifest: meta.PackManifest,
		Stdin:        pr,
		Stdout:       ch,
		Stderr:       stderrWriter,
	})
	_ = pr.Close()

	// If our policy goroutine canceled execCtx, it is returning immediately and
	// closing filterDone; wait for it so policyErr is visible deterministically.
	// If ReceivePack exited on its own without policy cancellation, do not block
	// on an open client stdin channel (handleSession's defer ch.Close() unblocks it).
	if execCtx.Err() != nil && ctx.Err() == nil {
		<-filterDone
	} else {
		select {
		case <-filterDone:
		default:
		}
	}

	policyErrMu.Lock()
	pErr := policyErr
	pCmds := policyCmds
	pCaps := policyCaps
	policyErrMu.Unlock()

	if pErr != nil {
		s.log.Warn("git ssh push refused by ref policy", "org", org, "repo", repo, "principal", caller.Principal, "reason", pErr.Error())
		if len(pCmds) > 0 {
			_, _ = ch.Write(refusalReport(pCmds, pCaps, pErr.Error()))
		}
		writeBoundedSSHError(ch, "remote: "+pErr.Error())
		return 1
	}

	if runErr != nil {
		if stderrBuf.String() == "" {
			writeBoundedSSHError(ch, "fatal: receive-pack failed")
		}
		if res.ExitCode != 0 {
			return sshExitCode(res.ExitCode)
		}
		return 1
	}

	// Optional lock-free atomic ref CAS in Quasar :9182 after immutable S3 pack upload.
	if s.cfg.RefStore != nil && len(res.UpdatedRefs) > 0 && res.ExitCode == 0 {
		if err := s.cfg.RefStore.ApplyUpdates(ctx, org, project, repo, res.UpdatedRefs, res.PackDigests, caller.Principal); err != nil {
			writeBoundedSSHError(ch, "fatal: atomic ref update failed: "+err.Error())
			return 1
		}
	}

	return sshExitCode(res.ExitCode)
}

// readSSHCommandSection reads the pkt-line command section up to the flush
// packet "0000" using the exact same framing rules as readCommandSection, while
// distinguishing a clean zero-byte client EOF (e.g. "Everything up-to-date"
// disconnect) from a truncated pkt-line header.
func readSSHCommandSection(r io.Reader) (section []byte, cleanEOF bool, err error) {
	var first [1]byte
	n, rerr := r.Read(first[:])
	if n == 0 && errors.Is(rerr, io.EOF) {
		return nil, true, nil
	}
	if rerr != nil && n == 0 {
		return nil, false, rerr
	}
	combined := io.MultiReader(bytes.NewReader(first[:n]), r)
	sec, err := readCommandSection(combined)
	if err != nil {
		return nil, false, err
	}
	return sec, false, nil
}
