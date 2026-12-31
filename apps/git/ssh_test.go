package git

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"hanzo.ai/cloud/harness/sqltest"
	"hanzo.ai/ha/hanzodlease"
)

// TestGitKeysRetiredGone proves /v1/git/keys fails closed with HTTP 410 Gone
// directing callers to /v1/iam/ssh/ca and never creates a legacy ssh_keys.db.
func TestGitKeysRetiredGone(t *testing.T) {
	sqltest.Engines(t, func(t *testing.T, _ sqltest.Open) {
		app := mountApp(t)
		dataDir := mounted.Load().State.dataDir

		cases := []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodPost, "/v1/git/keys", map[string]any{"title": "laptop", "key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKey test@local"}},
			{http.MethodGet, "/v1/git/keys", nil},
			{http.MethodDelete, "/v1/git/keys/key_deadbeef", nil},
		}
		for _, tc := range cases {
			code, body := do(t, app, tc.method, tc.path, "acme", tc.body)
			if code != http.StatusGone {
				t.Fatalf("%s %s = %d (%s), want 410 Gone", tc.method, tc.path, code, body)
			}
			if !strings.Contains(string(body), "/v1/iam/ssh/ca") {
				t.Fatalf("%s %s body = %s, want pointer to /v1/iam/ssh/ca", tc.method, tc.path, body)
			}
		}

		// No legacy ssh_keys.db file may be created under the data directory.
		err := filepath.WalkDir(dataDir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.Contains(d.Name(), "ssh_keys") {
				t.Errorf("unexpected legacy bare-key database created at %s", path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk dataDir: %v", err)
		}
	})
}

// ---- Embedded Native Git SSH Server Tests (private ZT git.zt / ssh.zt) ----

type recordingPackExecutor struct {
	mu           sync.Mutex
	uploadCalls  []PackRequest
	receiveCalls []PackRequest
	receivedIn   [][]byte
	uploadOut    []byte
	receiveOut   []byte
	receiveRes   PackResult
	receiveErr   error
	blockOnCtx   bool
}

func (r *recordingPackExecutor) UploadPack(ctx context.Context, req PackRequest) (PackResult, error) {
	if r.blockOnCtx {
		<-ctx.Done()
		return PackResult{ExitCode: 1}, ctx.Err()
	}
	if req.Stdin != nil {
		_, _ = io.ReadAll(req.Stdin)
	}
	r.mu.Lock()
	r.uploadCalls = append(r.uploadCalls, req)
	out := r.uploadOut
	r.mu.Unlock()
	if req.Stdout != nil && len(out) > 0 {
		_, _ = req.Stdout.Write(out)
	}
	return PackResult{ExitCode: 0}, nil
}

func (r *recordingPackExecutor) ReceivePack(ctx context.Context, req PackRequest) (PackResult, error) {
	if r.blockOnCtx {
		<-ctx.Done()
		return PackResult{ExitCode: 1}, ctx.Err()
	}
	var in []byte
	if req.Stdin != nil {
		in, _ = io.ReadAll(req.Stdin)
	}
	if ctx.Err() != nil {
		return PackResult{ExitCode: 1}, ctx.Err()
	}
	r.mu.Lock()
	r.receiveCalls = append(r.receiveCalls, req)
	r.receivedIn = append(r.receivedIn, in)
	out := r.receiveOut
	res := r.receiveRes
	rerr := r.receiveErr
	r.mu.Unlock()
	if req.Stdout != nil && len(out) > 0 {
		_, _ = req.Stdout.Write(out)
	}
	return res, rerr
}

func (r *recordingPackExecutor) Repack(context.Context, PackRequest) (PackResult, error) {
	return PackResult{ExitCode: 0}, nil
}

func genTestSSHSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new ssh signer: %v", err)
	}
	return s
}

func signTestIAMCert(t *testing.T, ca ssh.Signer, user ssh.Signer, principal string, orgs []string, serial uint64, validAfter, validBefore time.Time) ssh.Signer {
	t.Helper()
	homeOrg := ""
	if len(orgs) > 0 {
		homeOrg = orgs[0]
	}
	cert := &ssh.Certificate{
		Key:             user.PublicKey(),
		Serial:          serial,
		CertType:        ssh.UserCert,
		KeyId:           "hanzo:" + homeOrg + "/alice:" + principal,
		ValidPrincipals: []string{principal},
		ValidAfter:      uint64(validAfter.Unix()),
		ValidBefore:     uint64(validBefore.Unix()),
		Permissions: ssh.Permissions{
			Extensions: map[string]string{
				"home@hanzo.ai": homeOrg,
				"orgs@hanzo.ai": strings.Join(orgs, ","),
			},
		},
	}
	if err := cert.SignCert(rand.Reader, ca); err != nil {
		t.Fatalf("sign ssh cert: %v", err)
	}
	certSigner, err := ssh.NewCertSigner(cert, user)
	if err != nil {
		t.Fatalf("new cert signer: %v", err)
	}
	return certSigner
}

func startTestSSHServer(t *testing.T, cfg SSHServerConfig) (*SSHServer, string) {
	t.Helper()
	cfg.Addr = "127.0.0.1:0"
	srv, err := NewSSHServer(cfg)
	if err != nil {
		t.Fatalf("NewSSHServer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
		<-done
	})
	return srv, ln.Addr().String()
}

func dialTestSSH(addr, user string, authSigner ssh.Signer) (*ssh.Client, error) {
	return ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(authSigner)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
}

func TestParseSSHGitExecStrict(t *testing.T) {
	good := []struct {
		raw                     string
		svc, org, project, repo string
	}{
		{"git-upload-pack 'acme/widgets.git'", svcUploadPack, "acme", "", "widgets"},
		{"git-upload-pack '/acme/widgets.git'", svcUploadPack, "acme", "", "widgets"},
		{"git-upload-pack 'acme/web/site.git'", svcUploadPack, "acme", "web", "site"},
		{"git-receive-pack \"hanzo/cloud.git\"", svcReceivePack, "hanzo", "", "cloud"},
		{"git-receive-pack hanzo/core/cloud", svcReceivePack, "hanzo", "core", "cloud"},
	}
	for _, tc := range good {
		svc, org, proj, repo, err := parseSSHGitExec(tc.raw)
		if err != nil {
			t.Fatalf("parseSSHGitExec(%q) unexpected error: %v", tc.raw, err)
		}
		if svc != tc.svc || org != tc.org || proj != tc.project || repo != tc.repo {
			t.Fatalf("parseSSHGitExec(%q) = (%q,%q,%q,%q), want (%q,%q,%q,%q)",
				tc.raw, svc, org, proj, repo, tc.svc, tc.org, tc.project, tc.repo)
		}
	}

	bad := []string{
		"",
		"sh -c id",
		"git-upload-archive 'acme/widgets.git'",
		"git-upload-pack 'acme/widgets.git'; id",
		"git-upload-pack 'acme/widgets.git' --extra",
		"git-upload-pack '../etc/passwd'",
		"git-upload-pack 'acme/../other/repo.git'",
		"git-upload-pack '//acme/repo.git'",
		"git-upload-pack 'acme/a/b/c.git'",
		"git-upload-pack 'acme/$(whoami).git'",
		"git-upload-pack 'acme/repo.git\nid'",
		"git-upload-pack 'acme/repo.git\"",
		"git-receive-pack 'acme'",
	}
	for _, raw := range bad {
		if _, _, _, _, err := parseSSHGitExec(raw); err == nil {
			t.Fatalf("parseSSHGitExec(%q) succeeded, want error", raw)
		}
	}
}

func TestSSHServerCryptoAndPrivateZTDefaults(t *testing.T) {
	if DefaultSSHListenAddr != "127.0.0.1:2222" {
		t.Fatalf("DefaultSSHListenAddr = %q, want private loopback 127.0.0.1:2222 for ZT git.zt/ssh.zt", DefaultSSHListenAddr)
	}
	srv, err := NewSSHServer(SSHServerConfig{})
	if err != nil {
		t.Fatalf("NewSSHServer: %v", err)
	}
	kex := srv.sshCfg.KeyExchanges
	if len(kex) < 2 || kex[0] != ssh.KeyExchangeMLKEM768X25519 || kex[1] != ssh.KeyExchangeCurve25519 {
		t.Fatalf("KeyExchanges = %v, want [%s, %s]", kex, ssh.KeyExchangeMLKEM768X25519, ssh.KeyExchangeCurve25519)
	}
	if slices.Contains(kex, ssh.KeyExchangeECDHP256) {
		t.Fatalf("KeyExchanges must not include NIST P-256: %v", kex)
	}
}

func TestSSHServerIAMCertAuthAndOrgBoundary(t *testing.T) {
	now := time.Unix(1_760_000_000, 0).UTC()
	ca := genTestSSHSigner(t)
	rogueCA := genTestSSHSigner(t)
	userKey := genTestSSHSigner(t)

	var revokedSerial atomic.Uint64
	exec := &recordingPackExecutor{uploadOut: []byte("PACK-DATA-OK")}

	_, addr := startTestSSHServer(t, SSHServerConfig{
		UserCAs: []ssh.PublicKey{ca.PublicKey()},
		IsCertRevoked: func(cert *ssh.Certificate) bool {
			return cert.Serial == revokedSerial.Load()
		},
		Clock:    func() time.Time { return now },
		Executor: exec,
		Resolver: func(_ context.Context, org, project, repo string) (RepoMeta, error) {
			return RepoMeta{BareDir: "/srv/git/" + org + "/" + projectDir(project) + "/" + repo + ".git", DefaultBranch: "main"}, nil
		},
	})

	// 1. Valid IAM cert for org "acme": upload-pack to acme/app.git succeeds.
	validCert := signTestIAMCert(t, ca, userKey, "usr_alice", []string{"acme"}, 101, now.Add(-time.Minute), now.Add(time.Hour))
	cli, err := dialTestSSH(addr, "git", validCert)
	if err != nil {
		t.Fatalf("valid IAM cert dial failed: %v", err)
	}
	defer func() { _ = cli.Close() }()

	sess, err := cli.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr
	if err := sess.Run("git-upload-pack 'acme/app.git'"); err != nil {
		t.Fatalf("git-upload-pack failed: %v (stderr=%q)", err, stderr.String())
	}
	if stdout.String() != "PACK-DATA-OK" {
		t.Fatalf("stdout = %q, want PACK-DATA-OK", stdout.String())
	}
	_ = sess.Close()

	// 2. Cross-tenant org boundary: acme cert requesting otherorg/secret.git must be refused.
	sess2, err := cli.NewSession()
	if err != nil {
		t.Fatalf("NewSession 2: %v", err)
	}
	var stderr2 bytes.Buffer
	sess2.Stderr = &stderr2
	if err := sess2.Run("git-upload-pack 'otherorg/secret.git'"); err == nil {
		t.Fatalf("cross-tenant org access succeeded, want failure")
	}
	if !strings.Contains(stderr2.String(), "not authorized") {
		t.Fatalf("stderr = %q, want tenant org refusal", stderr2.String())
	}
	_ = sess2.Close()

	// 3. Interactive shell request must be rejected (Git-only SSH server).
	sess3, err := cli.NewSession()
	if err != nil {
		t.Fatalf("NewSession 3: %v", err)
	}
	if err := sess3.Shell(); err == nil {
		t.Fatalf("interactive shell succeeded, want refusal")
	}
	_ = sess3.Close()

	// 4. Expired IAM cert must fail closed.
	expiredCert := signTestIAMCert(t, ca, userKey, "usr_alice", []string{"acme"}, 102, now.Add(-2*time.Hour), now.Add(-time.Minute))
	if c, err := dialTestSSH(addr, "git", expiredCert); err == nil {
		_ = c.Close()
		t.Fatalf("expired IAM cert authenticated, want rejection")
	}

	// 5. Revoked IAM cert must fail closed.
	revokedSerial.Store(103)
	revokedCert := signTestIAMCert(t, ca, userKey, "usr_alice", []string{"acme"}, 103, now.Add(-time.Minute), now.Add(time.Hour))
	if c, err := dialTestSSH(addr, "git", revokedCert); err == nil {
		_ = c.Close()
		t.Fatalf("revoked IAM cert authenticated, want rejection")
	}

	// 6. Unknown CA must fail closed.
	unknownCACert := signTestIAMCert(t, rogueCA, userKey, "usr_alice", []string{"acme"}, 104, now.Add(-time.Minute), now.Add(time.Hour))
	if c, err := dialTestSSH(addr, "git", unknownCACert); err == nil {
		_ = c.Close()
		t.Fatalf("unknown CA cert authenticated, want rejection")
	}

	// 7. Bare key with no deploy-key lookup configured must fail closed.
	if c, err := dialTestSSH(addr, "git", userKey); err == nil {
		_ = c.Close()
		t.Fatalf("unscoped bare key authenticated, want rejection")
	}
}

func TestSSHServerScopedDeployKeys(t *testing.T) {
	roKey := genTestSSHSigner(t)
	rwKey := genTestSSHSigner(t)
	unknownKey := genTestSSHSigner(t)
	exec := &recordingPackExecutor{uploadOut: []byte("FETCH-OK"), receiveOut: []byte("PUSH-OK")}

	_, addr := startTestSSHServer(t, SSHServerConfig{
		DeployKeys: func(_ context.Context, pub ssh.PublicKey) (*DeployKeyGrant, error) {
			raw := pub.Marshal()
			switch {
			case bytes.Equal(raw, roKey.PublicKey().Marshal()):
				return &DeployKeyGrant{Org: "acme", Project: "web", Repo: "site", WriteAllowed: false, KeyID: "dk-ro"}, nil
			case bytes.Equal(raw, rwKey.PublicKey().Marshal()):
				return &DeployKeyGrant{Org: "acme", Project: "web", Repo: "site", WriteAllowed: true, GrantedRef: "refs/heads/agent/run-42", KeyID: "dk-rw"}, nil
			default:
				return nil, nil
			}
		},
		Executor: exec,
	})

	// Unknown deploy key rejected fail-closed.
	if c, err := dialTestSSH(addr, "git", unknownKey); err == nil {
		_ = c.Close()
		t.Fatalf("unknown deploy key authenticated")
	}

	// Read-only deploy key: upload-pack to exact repo succeeds.
	roCli, err := dialTestSSH(addr, "git", roKey)
	if err != nil {
		t.Fatalf("ro deploy key dial: %v", err)
	}
	defer func() { _ = roCli.Close() }()

	sess, err := roCli.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	sess.Stdout = &out
	if err := sess.Run("git-upload-pack 'acme/web/site.git'"); err != nil {
		t.Fatalf("ro deploy key upload-pack failed: %v", err)
	}
	if out.String() != "FETCH-OK" {
		t.Fatalf("stdout = %q, want FETCH-OK", out.String())
	}
	_ = sess.Close()

	// Read-only deploy key: receive-pack to same repo is denied.
	sess, _ = roCli.NewSession()
	var errBuf bytes.Buffer
	sess.Stderr = &errBuf
	if err := sess.Run("git-receive-pack 'acme/web/site.git'"); err == nil {
		t.Fatalf("ro deploy key receive-pack succeeded, want denial")
	}
	if !strings.Contains(errBuf.String(), "read-only") {
		t.Fatalf("stderr = %q, want read-only refusal", errBuf.String())
	}
	_ = sess.Close()

	// Read-only deploy key: different repo in same org is denied.
	sess, _ = roCli.NewSession()
	if err := sess.Run("git-upload-pack 'acme/other.git'"); err == nil {
		t.Fatalf("deploy key accessed unbound repo")
	}
	_ = sess.Close()

	// Read-write deploy key with GrantedRef: push to refs/heads/main refused by refpolicy,
	// push creating refs/heads/agent/run-42 allowed.
	rwCli, err := dialTestSSH(addr, "git", rwKey)
	if err != nil {
		t.Fatalf("rw deploy key dial: %v", err)
	}
	defer func() { _ = rwCli.Close() }()

	newOID := strings.Repeat("a", 40)
	badPush := append(packetWrite(zeroOID+" "+newOID+" refs/heads/main\x00report-status\n"), []byte("0000PACK")...)
	sess, _ = rwCli.NewSession()
	sess.Stdin = bytes.NewReader(badPush)
	var badOut, badErr bytes.Buffer
	sess.Stdout = &badOut
	sess.Stderr = &badErr
	if err := sess.Run("git-receive-pack 'acme/web/site.git'"); err == nil {
		t.Fatalf("deploy key pushed outside GrantedRef")
	}
	if !strings.Contains(badErr.String(), "refs/heads/agent/run-42") {
		t.Fatalf("stderr = %q, want GrantedRef refusal", badErr.String())
	}
	_ = sess.Close()

	goodPush := append(packetWrite(zeroOID+" "+newOID+" refs/heads/agent/run-42\x00report-status\n"), []byte("0000PACKDATA")...)
	sess, _ = rwCli.NewSession()
	sess.Stdin = bytes.NewReader(goodPush)
	var goodOut bytes.Buffer
	sess.Stdout = &goodOut
	if err := sess.Run("git-receive-pack 'acme/web/site.git'"); err != nil {
		t.Fatalf("deploy key push to GrantedRef failed: %v", err)
	}
	_ = sess.Close()

	exec.mu.Lock()
	defer exec.mu.Unlock()
	if len(exec.receiveCalls) != 1 {
		t.Fatalf("receiveCalls = %d, want 1 (refused push must never reach executor)", len(exec.receiveCalls))
	}
	if !bytes.Equal(exec.receivedIn[0], goodPush) {
		t.Fatalf("executor stdin = %q, want verbatim command+pack", string(exec.receivedIn[0]))
	}
}

func TestSSHServerRefPolicyAndQuasarRefCAS(t *testing.T) {
	now := time.Unix(1_760_000_000, 0).UTC()
	ca := genTestSSHSigner(t)
	userKey := genTestSSHSigner(t)
	cert := signTestIAMCert(t, ca, userKey, "usr_bob", []string{"acme"}, 201, now.Add(-time.Minute), now.Add(time.Hour))

	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	digest := strings.Repeat("d", 64)

	memTr := newInMemoryQuasarTransport()
	refStore, err := NewQuasarRefStore(QuasarRefStoreConfig{
		Endpoints: []string{"zap+pq://127.0.0.1:9182"},
		Transport: memTr,
		Clock:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewQuasarRefStore: %v", err)
	}

	exec := &recordingPackExecutor{
		receiveRes: PackResult{
			ExitCode:    0,
			UpdatedRefs: []RefUpdate{{Ref: "refs/heads/main", OldSHA: zeroOID, NewSHA: sha1}},
			PackDigests: []string{digest},
		},
	}

	_, addr := startTestSSHServer(t, SSHServerConfig{
		UserCAs:  []ssh.PublicKey{ca.PublicKey()},
		Clock:    func() time.Time { return now },
		Executor: exec,
		RefStore: refStore,
		Resolver: func(_ context.Context, _, _, _ string) (RepoMeta, error) {
			return RepoMeta{DefaultBranch: "main"}, nil
		},
	})

	cli, err := dialTestSSH(addr, "git", cert)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = cli.Close() }()

	// 1. Default branch deletion must be refused by refpolicy before executor runs.
	delMain := append(packetWrite(sha1+" "+zeroOID+" refs/heads/main\x00report-status\n"), []byte("0000")...)
	sess, _ := cli.NewSession()
	sess.Stdin = bytes.NewReader(delMain)
	var delOut, delErr bytes.Buffer
	sess.Stdout = &delOut
	sess.Stderr = &delErr
	if err := sess.Run("git-receive-pack 'acme/repo.git'"); err == nil {
		t.Fatalf("default branch deletion succeeded, want refusal")
	}
	if !strings.Contains(delErr.String(), "default branch") {
		t.Fatalf("stderr = %q, want default branch refusal", delErr.String())
	}
	_ = sess.Close()

	// 2. Agent branch rewrite must be refused by refpolicy.
	rewriteAgent := append(packetWrite(sha1+" "+sha2+" refs/heads/agent/s1\x00report-status\n"), []byte("0000PACK")...)
	sess, _ = cli.NewSession()
	sess.Stdin = bytes.NewReader(rewriteAgent)
	var agErr bytes.Buffer
	sess.Stderr = &agErr
	if err := sess.Run("git-receive-pack 'acme/repo.git'"); err == nil {
		t.Fatalf("agent branch rewrite succeeded, want refusal")
	}
	if !strings.Contains(agErr.String(), "agent branch") {
		t.Fatalf("stderr = %q, want agent branch refusal", agErr.String())
	}
	_ = sess.Close()

	// 3. Valid push lands and commits ref atomically into QuasarRefStore.
	createMain := append(packetWrite(zeroOID+" "+sha1+" refs/heads/main\x00report-status\n"), []byte("0000PACK")...)
	sess, _ = cli.NewSession()
	sess.Stdin = bytes.NewReader(createMain)
	if err := sess.Run("git-receive-pack 'acme/repo.git'"); err != nil {
		t.Fatalf("valid push failed: %v", err)
	}
	_ = sess.Close()

	rec, err := refStore.Get(context.Background(), "acme", "", "repo", "refs/heads/main")
	if err != nil {
		t.Fatalf("QuasarRefStore.Get: %v", err)
	}
	if !rec.Exists || rec.State.SHA != sha1 || len(rec.State.PackDigests) != 1 || rec.State.PackDigests[0] != digest {
		t.Fatalf("unexpected quasar ref state: %+v", rec)
	}
}

func TestSSHServerContextCancelAndBoundedStderr(t *testing.T) {
	now := time.Unix(1_760_000_000, 0).UTC()
	ca := genTestSSHSigner(t)
	userKey := genTestSSHSigner(t)
	cert := signTestIAMCert(t, ca, userKey, "usr_cancel", []string{"acme"}, 301, now.Add(-time.Minute), now.Add(time.Hour))

	// 1. Bounded stderr: an executor emitting 32 KiB of stderr must be capped at stderrCap (8 KiB).
	noisyExec := &noisyStderrExecutor{bytesToEmit: stderrCap * 4}
	_, addr := startTestSSHServer(t, SSHServerConfig{
		UserCAs:  []ssh.PublicKey{ca.PublicKey()},
		Clock:    func() time.Time { return now },
		Executor: noisyExec,
	})
	cli, err := dialTestSSH(addr, "git", cert)
	if err != nil {
		t.Fatalf("dial noisy: %v", err)
	}
	sess, err := cli.NewSession()
	if err != nil {
		t.Fatalf("session noisy: %v", err)
	}
	var errBuf bytes.Buffer
	sess.Stderr = &errBuf
	if err := sess.Run("git-upload-pack 'acme/repo.git'"); err == nil {
		t.Fatalf("expected upload-pack failure from noisy executor")
	}
	if errBuf.Len() > stderrCap {
		t.Fatalf("stderr length = %d, exceeds stderrCap (%d)", errBuf.Len(), stderrCap)
	}
	_ = sess.Close()
	_ = cli.Close()

	// 2. Context cancellation on server Close aborts blocked packExecutor cleanly.
	blockingExec := &recordingPackExecutor{blockOnCtx: true}
	srv, addr2 := startTestSSHServer(t, SSHServerConfig{
		UserCAs:  []ssh.PublicKey{ca.PublicKey()},
		Clock:    func() time.Time { return now },
		Executor: blockingExec,
	})
	cli2, err := dialTestSSH(addr2, "git", cert)
	if err != nil {
		t.Fatalf("dial blocking: %v", err)
	}
	defer func() { _ = cli2.Close() }()
	sess2, err := cli2.NewSession()
	if err != nil {
		t.Fatalf("session blocking: %v", err)
	}
	defer func() { _ = sess2.Close() }()
	if err := sess2.Start("git-upload-pack 'acme/repo.git'"); err != nil {
		t.Fatalf("start blocking: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	if err := sess2.Wait(); err == nil {
		t.Fatalf("expected canceled session error after server Close")
	}
}

type noisyStderrExecutor struct {
	bytesToEmit int
}

func (n *noisyStderrExecutor) UploadPack(_ context.Context, req PackRequest) (PackResult, error) {
	if req.Stderr != nil {
		_, _ = req.Stderr.Write(bytes.Repeat([]byte("E"), n.bytesToEmit))
	}
	return PackResult{ExitCode: 2, ErrorMessage: "noisy failure"}, errors.New("noisy failure")
}

func (n *noisyStderrExecutor) ReceivePack(context.Context, PackRequest) (PackResult, error) {
	return PackResult{ExitCode: 0}, nil
}

func (n *noisyStderrExecutor) Repack(context.Context, PackRequest) (PackResult, error) {
	return PackResult{ExitCode: 0}, nil
}

// inMemoryQuasarTransport is a lock-free deterministic in-memory implementation
// of hanzodlease.LeaseTransport for unit tests (real Pure-PQ ZAP network tests
// live in vm_worker_test.go).
type inMemoryQuasarTransport struct {
	mu   sync.Mutex
	rev  int64
	data map[string]struct {
		modRev int64
		val    []byte
	}
}

func newInMemoryQuasarTransport() *inMemoryQuasarTransport {
	return &inMemoryQuasarTransport{
		data: make(map[string]struct {
			modRev int64
			val    []byte
		}),
	}
}

func (m *inMemoryQuasarTransport) Close() error { return nil }

func (m *inMemoryQuasarTransport) Call(_ context.Context, _ string, op uint16, payload []byte) (hanzodlease.ZAPLeaseResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	switch op {
	case hanzodlease.ZAPOpLeaseGet:
		key, err := hanzodlease.DecodeLeaseGetReq(payload)
		if err != nil {
			return hanzodlease.ZAPLeaseResponse{ErrCode: hanzodlease.LeaseErrMalformed, Err: err.Error()}, nil
		}
		entry, ok := m.data[key]
		if !ok {
			return hanzodlease.ZAPLeaseResponse{OK: true, Exists: false, ErrCode: hanzodlease.LeaseErrOK}, nil
		}
		return hanzodlease.ZAPLeaseResponse{OK: true, Exists: true, ErrCode: hanzodlease.LeaseErrOK, ModRev: entry.modRev, Value: append([]byte(nil), entry.val...)}, nil

	case hanzodlease.ZAPOpLeaseCreate:
		key, _, val, err := hanzodlease.DecodeLeaseCreateReq(payload)
		if err != nil {
			return hanzodlease.ZAPLeaseResponse{ErrCode: hanzodlease.LeaseErrMalformed, Err: err.Error()}, nil
		}
		if entry, exists := m.data[key]; exists {
			return hanzodlease.ZAPLeaseResponse{OK: false, Exists: true, ErrCode: hanzodlease.LeaseErrConflict, ModRev: entry.modRev, Value: append([]byte(nil), entry.val...)}, nil
		}
		m.rev++
		m.data[key] = struct {
			modRev int64
			val    []byte
		}{modRev: m.rev, val: append([]byte(nil), val...)}
		return hanzodlease.ZAPLeaseResponse{OK: true, Exists: true, ErrCode: hanzodlease.LeaseErrOK, ModRev: m.rev, Value: append([]byte(nil), val...)}, nil

	case hanzodlease.ZAPOpLeaseCAS:
		key, expectedRev, _, val, err := hanzodlease.DecodeLeaseCASReq(payload)
		if err != nil {
			return hanzodlease.ZAPLeaseResponse{ErrCode: hanzodlease.LeaseErrMalformed, Err: err.Error()}, nil
		}
		entry, exists := m.data[key]
		if !exists || entry.modRev != expectedRev {
			return hanzodlease.ZAPLeaseResponse{OK: false, Exists: exists, ErrCode: hanzodlease.LeaseErrConflict, ModRev: entry.modRev, Value: append([]byte(nil), entry.val...)}, nil
		}
		m.rev++
		m.data[key] = struct {
			modRev int64
			val    []byte
		}{modRev: m.rev, val: append([]byte(nil), val...)}
		return hanzodlease.ZAPLeaseResponse{OK: true, Exists: true, ErrCode: hanzodlease.LeaseErrOK, ModRev: m.rev, Value: append([]byte(nil), val...)}, nil

	default:
		return hanzodlease.ZAPLeaseResponse{}, errors.New("unknown op")
	}
}

func TestGitUseWiresEmbeddedSSH(t *testing.T) {
	// Default (unset GIT_SSH_MODE): worker mode is default and cloud NEVER binds
	// embedded SSH (:2222) in-process, even if GIT_SSH_ENABLED or keys are set.
	t.Setenv("GIT_SSH_MODE", "")
	t.Setenv("GIT_SSH_ENABLED", "true")
	t.Setenv("GIT_SSH_HOST_KEY", "")
	t.Setenv("GIT_SSH_CA_KEY", "")
	if gitSSHMode() != "worker" {
		t.Fatalf("gitSSHMode() = %q with empty env, want worker", gitSSHMode())
	}
	if sshEnabled() {
		t.Fatal("sshEnabled() = true in default worker mode, want false")
	}

	// Explicit GIT_SSH_MODE=worker also keeps embedded SSH disabled.
	t.Setenv("GIT_SSH_MODE", "worker")
	if sshEnabled() {
		t.Fatal("sshEnabled() = true with GIT_SSH_MODE=worker, want false")
	}

	// Explicit opt-in GIT_SSH_MODE=embedded binds the unix wire socket (sock + ".wire").
	sockDir, err := os.MkdirTemp("/tmp", "gitssh")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sock := filepath.Join(sockDir, "git.sock")

	t.Setenv("ZIP_ADDR", sock)
	t.Setenv("GIT_SSH_MODE", "embedded")
	if !sshEnabled() {
		t.Fatal("sshEnabled() = false with GIT_SSH_MODE=embedded")
	}

	_ = mountApp(t)
	s := mounted.Load()
	if s == nil || s.State.sshSrv == nil {
		t.Fatalf("expected embedded SSHServer mounted when GIT_SSH_MODE=embedded")
	}
	wirePath := sock + ".wire"
	if got := s.State.sshSrv.Addr(); got != wirePath {
		t.Fatalf("sshSrv.Addr() = %q, want %q", got, wirePath)
	}

	// Verify SSH banner is live on the unix wire socket.
	c, err := net.DialTimeout("unix", wirePath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial git wire ssh socket %s: %v", wirePath, err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	banner := make([]byte, 64)
	n, err := c.Read(banner)
	_ = c.Close()
	if err != nil || !strings.HasPrefix(string(banner[:n]), sshServerVersion) {
		t.Fatalf("SSH banner = %q (err=%v), want prefix %q", string(banner[:n]), err, sshServerVersion)
	}

	if err := Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}
