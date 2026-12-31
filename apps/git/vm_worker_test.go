package git

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/ha/hanzodlease"
	"hanzo.ai/ha/kine"
	luxlog "lux.network/log"
	zaplib "lux.network/zap"
	zaptransport "zap-proto.io/go/transport"
)

func generateGitPurePQTestPKI(t *testing.T) (serverTLS, clientTLS *tls.Config) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("generate ML-DSA-65 CA key: %v", err)
	}
	now := time.Now().Add(-time.Minute)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-git-pq-test-ca"},
		NotBefore:             now,
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	makeLeaf := func(cn string, serial int64) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("generate leaf key: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{"localhost", "git-worker.zt", "hanzo-pq-zap.internal"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			NotBefore:    now,
			NotAfter:     now.Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert: %v", err)
		}
		return tls.Certificate{Certificate: [][]byte{der, caDER}, PrivateKey: k}
	}

	srvCert := makeLeaf("hanzo-pq-zap.internal", 2)
	cliCert := makeLeaf("hanzo-git-client", 3)

	serverTLS = zaptransport.PurePQTLSConfig(&tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		Certificates:     []tls.Certificate{srvCert},
		ClientCAs:        roots,
		ClientAuth:       tls.RequireAndVerifyClientCert,
		NextProtos:       nil,
	})
	clientTLS = zaptransport.PurePQTLSConfig(&tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.MLKEM1024},
		Certificates:     []tls.Certificate{cliCert},
		RootCAs:          roots,
		ServerName:       "hanzo-pq-zap.internal",
		NextProtos:       nil,
	})
	return serverTLS, clientTLS
}

func TestVMWorkerRequestBinaryWireLayout(t *testing.T) {
	in := VMWorkerRequest{
		OpCode:       VMOpReceivePack,
		Flags:        VMFlagStatelessRPC | VMFlagHasStdin | VMFlagInlinePacks,
		RepoKey:      "acme/web/cloud",
		RefsBlob:     []byte("deadbeef refs/heads/main\n"),
		S3Endpoint:   "zap+pq://s3.zt:9000",
		PackManifest: []byte("manifest-v1"),
	}
	raw, err := EncodeVMWorkerRequest(in)
	if err != nil {
		t.Fatalf("EncodeVMWorkerRequest: %v", err)
	}

	// Verify exact byte-for-byte wire layout matching hanzoai/vm crates/git-worker:
	// [op_code: u8][flags: u8][repo_key_len: u16 LE][repo_key]
	// [refs_blob_len: u32 LE][refs_blob][s3_endpoint_len: u16 LE][s3_endpoint]
	// [pack_manifest_len: u32 LE][pack_manifest]
	pos := 0
	if raw[pos] != VMOpReceivePack || raw[pos+1] != (VMFlagStatelessRPC|VMFlagHasStdin|VMFlagInlinePacks) {
		t.Fatalf("header bytes = %x, want op=%d flags=%d", raw[:2], in.OpCode, in.Flags)
	}
	pos += 2
	if got := int(binary.LittleEndian.Uint16(raw[pos : pos+2])); got != len(in.RepoKey) {
		t.Fatalf("repo_key_len = %d, want %d", got, len(in.RepoKey))
	}
	pos += 2 + len(in.RepoKey)
	if got := int(binary.LittleEndian.Uint32(raw[pos : pos+4])); got != len(in.RefsBlob) {
		t.Fatalf("refs_blob_len = %d, want %d", got, len(in.RefsBlob))
	}
	pos += 4 + len(in.RefsBlob)
	if got := int(binary.LittleEndian.Uint16(raw[pos : pos+2])); got != len(in.S3Endpoint) {
		t.Fatalf("s3_endpoint_len = %d, want %d", got, len(in.S3Endpoint))
	}
	pos += 2 + len(in.S3Endpoint)
	if got := int(binary.LittleEndian.Uint32(raw[pos : pos+4])); got != len(in.PackManifest) {
		t.Fatalf("pack_manifest_len = %d, want %d", got, len(in.PackManifest))
	}

	got, err := DecodeVMWorkerRequest(raw)
	if err != nil {
		t.Fatalf("DecodeVMWorkerRequest: %v", err)
	}
	if got.OpCode != in.OpCode || got.Flags != in.Flags || got.RepoKey != in.RepoKey ||
		!bytes.Equal(got.RefsBlob, in.RefsBlob) || got.S3Endpoint != in.S3Endpoint ||
		!bytes.Equal(got.PackManifest, in.PackManifest) {
		t.Fatalf("roundtrip mismatch: got %+v, want %+v", got, in)
	}
}

func TestVMWorkerResponseBinaryRoundTrip(t *testing.T) {
	var shaPack, shaIdx [32]byte
	for i := range shaPack {
		shaPack[i] = 0xaa
		shaIdx[i] = 0xbb
	}
	in := PackResult{
		ExitCode: 0,
		Stderr:   "remote: packed 2 objects\n",
		UpdatedRefs: []RefUpdate{
			{Ref: "refs/heads/main", OldSHA: zeroOID, NewSHA: strings.Repeat("a", 40)},
			{Ref: "refs/tags/v1.0.0", OldSHA: zeroOID, NewSHA: strings.Repeat("b", 40)},
		},
		PackArtifacts: []PackArtifact{
			{Kind: PackArtifactKindPack, Name: "pack-aa.pack", SHA256: shaPack, SizeBytes: 4096},
			{Kind: PackArtifactKindIdx, Name: "pack-aa.idx", SHA256: shaIdx, SizeBytes: 512},
		},
	}
	raw, err := EncodeVMWorkerResponse(in)
	if err != nil {
		t.Fatalf("EncodeVMWorkerResponse: %v", err)
	}

	// Verify exact byte-for-byte wire layout matching hanzoai/vm crates/git-worker:
	// [exit_code:i32 LE][stderr_len:u16 LE][stderr]
	// [updated_refs_count:u32 LE]([old_sha][new_sha][refname])...
	// [pack_artifacts_count:u32 LE]([kind:u8][name][sha256:32B][size_bytes:u64 LE])...
	pos := 0
	if got := int32(binary.LittleEndian.Uint32(raw[pos : pos+4])); got != 0 {
		t.Fatalf("exit_code = %d, want 0", got)
	}
	pos += 4
	stderrLen := int(binary.LittleEndian.Uint16(raw[pos : pos+2]))
	if stderrLen != len(in.Stderr) {
		t.Fatalf("stderr_len = %d, want %d", stderrLen, len(in.Stderr))
	}
	pos += 2 + stderrLen
	if got := binary.LittleEndian.Uint32(raw[pos : pos+4]); got != 2 {
		t.Fatalf("updated_refs_count = %d, want 2", got)
	}

	got, err := DecodeVMWorkerResponse(raw)
	if err != nil {
		t.Fatalf("DecodeVMWorkerResponse: %v", err)
	}
	if got.ExitCode != in.ExitCode || got.Stderr != in.Stderr ||
		len(got.UpdatedRefs) != 2 || got.UpdatedRefs[0] != in.UpdatedRefs[0] || got.UpdatedRefs[1] != in.UpdatedRefs[1] ||
		len(got.PackArtifacts) != 2 || got.PackArtifacts[0] != in.PackArtifacts[0] || got.PackArtifacts[1] != in.PackArtifacts[1] ||
		len(got.PackDigests) != 2 || got.PackDigests[0] != hex.EncodeToString(shaPack[:]) || got.PackDigests[1] != hex.EncodeToString(shaIdx[:]) {
		t.Fatalf("response roundtrip mismatch: got %+v, want %+v", got, in)
	}
}

func TestPackExecutorEnvSelectionAndFailClosedSchemes(t *testing.T) {
	// Empty GIT_WORKER_ZAP_ADDR preserves default localPackExecutor (gitexec.go).
	t.Setenv("GIT_WORKER_ZAP_ADDR", "")
	ex, err := newPackExecutorFromEnv(luxlog.New("test"))
	if err != nil {
		t.Fatalf("newPackExecutorFromEnv(empty): %v", err)
	}
	if _, ok := ex.(*localPackExecutor); !ok {
		t.Fatalf("executor = %T, want *localPackExecutor", ex)
	}

	// Valid Pure-PQ ZAP endpoint selects *vmPackExecutor.
	t.Setenv("GIT_WORKER_ZAP_ADDR", "zap+pq://git-worker.zt:9443")
	ex, err = newPackExecutorFromEnv(luxlog.New("test"))
	if err != nil {
		t.Fatalf("newPackExecutorFromEnv(zap+pq): %v", err)
	}
	if _, ok := ex.(*vmPackExecutor); !ok {
		t.Fatalf("executor = %T, want *vmPackExecutor", ex)
	}

	// Forbidden legacy HTTP / ZAP-HTTP / plain zap schemes fail closed.
	for _, bad := range []string{
		"http://127.0.0.1:8080",
		"https://git-worker.internal:8443",
		"zap-http://127.0.0.1:9443",
		"zap://127.0.0.1:9443",
	} {
		if _, err := NewVMPackExecutor(VMPackExecutorConfig{Addr: bad}); !errors.Is(err, ErrVMWorkerSchemeForbidden) {
			t.Fatalf("NewVMPackExecutor(%q) err = %v, want ErrVMWorkerSchemeForbidden", bad, err)
		}
	}
}

// serveMockVMWorkerConn serves one Pure Native Binary ZAP v2 git-worker session
// (0x82 OpRequest -> bidirectional 0x84 StreamFrame -> 0x83 OpResponse).
func serveMockVMWorkerConn(t *testing.T, c net.Conn, onReq func(VMWorkerRequest, []byte) ([]byte, []byte, PackResult)) {
	t.Helper()
	defer func() { _ = c.Close() }()

	br := bufio.NewReader(c)
	var rbuf, wbuf []byte
	var err error
	rbuf, err = zt.ReadZapFrameInto(br, rbuf, zt.DefaultMaxZAPFrameSize)
	if err != nil {
		return
	}
	msg, err := zaplib.Parse(rbuf)
	if err != nil {
		t.Errorf("mock worker parse 0x82: %v", err)
		return
	}
	if msg.Version() != zaplib.Version2 {
		t.Errorf("mock worker ZAP version = %d, want v2 (%d)", msg.Version(), zaplib.Version2)
		return
	}
	opReq, err := zt.ReadOpRequest(msg)
	if err != nil {
		t.Errorf("mock worker ReadOpRequest: %v", err)
		return
	}
	streamID := strings.Clone(opReq.StreamID)
	workerReq, err := DecodeVMWorkerRequest(opReq.Payload)
	if err != nil {
		t.Errorf("mock worker DecodeVMWorkerRequest: %v", err)
		return
	}

	var stdinBuf bytes.Buffer
	if workerReq.OpCode == VMOpUploadPack || workerReq.OpCode == VMOpReceivePack {
		for {
			rbuf, err = zt.ReadZapFrameInto(br, rbuf, zt.DefaultMaxZAPFrameSize)
			if err != nil {
				return
			}
			smsg, err := zaplib.Parse(rbuf)
			if err != nil {
				return
			}
			frame, err := zt.ReadStreamFrame(smsg)
			if err != nil {
				return
			}
			if len(frame.Data) > 0 {
				stdinBuf.Write(frame.Data)
			}
			if frame.Flags&zt.StreamFlagEnd != 0 || frame.Flags&zt.StreamFlagCancel != 0 {
				break
			}
		}
	}

	stdoutData, stderrData, res := onReq(workerReq, stdinBuf.Bytes())
	var seq uint64
	if len(stderrData) > 0 {
		seq++
		f := zt.BuildStreamFrameBytes(zt.StreamFrame{
			StreamID: streamID,
			Seq:      seq,
			Flags:    zt.StreamFlagData | VMStreamFlagStderr,
			Data:     stderrData,
		})
		wbuf, _ = zt.WriteZapFrame(c, wbuf, f)
	}
	if len(stdoutData) > 0 {
		seq++
		f := zt.BuildStreamFrameBytes(zt.StreamFrame{
			StreamID: streamID,
			Seq:      seq,
			Flags:    zt.StreamFlagData | zt.StreamFlagEnd,
			Data:     stdoutData,
		})
		wbuf, _ = zt.WriteZapFrame(c, wbuf, f)
	}

	respPayload, err := EncodeVMWorkerResponse(res)
	if err != nil {
		t.Errorf("mock worker encode response: %v", err)
		return
	}
	opResp := zt.BuildOpResponseBytes(zt.OpResponse{
		Status:  200,
		Payload: respPayload,
	})
	_, _ = zt.WriteZapFrame(c, wbuf, opResp)
}

func TestVMPackExecutorPurePQZAPStreaming(t *testing.T) {
	srvTLS, cliTLS := generateGitPurePQTestPKI(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls.Listen Pure-PQ: %v", err)
	}
	defer func() { _ = ln.Close() }()

	sha1 := strings.Repeat("a", 40)
	var packSHA [32]byte
	for i := range packSHA {
		packSHA[i] = 0xee
	}
	packDigest := hex.EncodeToString(packSHA[:])
	packArt := PackArtifact{Kind: PackArtifactKindPack, Name: "pack-ee.pack", SHA256: packSHA, SizeBytes: 1024}

	var gotOp VMWorkerRequest
	var gotStdin []byte
	var mu sync.Mutex

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveMockVMWorkerConn(t, conn, func(req VMWorkerRequest, stdin []byte) ([]byte, []byte, PackResult) {
				mu.Lock()
				gotOp = req
				gotStdin = append([]byte(nil), stdin...)
				mu.Unlock()
				if req.OpCode == VMOpRepack {
					return nil, nil, PackResult{ExitCode: 0, PackArtifacts: []PackArtifact{packArt}}
				}
				return []byte("STREAMED-PACK-OUT"), []byte("remote: counting objects\n"), PackResult{
					ExitCode:      0,
					Stderr:        "remote: indexed 1 pack\n",
					UpdatedRefs:   []RefUpdate{{Ref: "refs/heads/main", OldSHA: zeroOID, NewSHA: sha1}},
					PackArtifacts: []PackArtifact{packArt},
				}
			})
		}
	}()

	exec, err := NewVMPackExecutor(VMPackExecutorConfig{
		Addr:       "zap+pq://" + ln.Addr().String(),
		S3Endpoint: "zap+pq://s3.zt:9000",
		TLSConfig:  cliTLS,
	})
	if err != nil {
		t.Fatalf("NewVMPackExecutor: %v", err)
	}

	// ReceivePack over Pure-PQ mTLS 1.3 (ML-KEM-1024 + ML-DSA-65, NextProtos: nil).
	var stdout, stderr bytes.Buffer
	res, err := exec.ReceivePack(context.Background(), PackRequest{
		Org:          "acme",
		Project:      "core",
		Repo:         "cloud",
		Protocol:     "version=2",
		RefsBlob:     []byte("refs-snapshot"),
		PackManifest: []byte("manifest-0"),
		Stdin:        bytes.NewReader([]byte("PACK-IN-BYTES")),
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if err != nil {
		t.Fatalf("ReceivePack: %v", err)
	}
	if stdout.String() != "STREAMED-PACK-OUT" {
		t.Fatalf("stdout = %q, want STREAMED-PACK-OUT", stdout.String())
	}
	if !strings.Contains(stderr.String(), "counting objects") || !strings.Contains(stderr.String(), "indexed 1 pack") {
		t.Fatalf("stderr = %q, want remote stderr chunks", stderr.String())
	}
	if res.ExitCode != 0 || len(res.UpdatedRefs) != 1 || res.UpdatedRefs[0].NewSHA != sha1 ||
		len(res.PackArtifacts) != 1 || res.PackArtifacts[0] != packArt ||
		len(res.PackDigests) != 1 || res.PackDigests[0] != packDigest {
		t.Fatalf("unexpected PackResult: %+v", res)
	}

	mu.Lock()
	if gotOp.OpCode != VMOpReceivePack || gotOp.Flags&VMFlagHasStdin == 0 || gotOp.RepoKey != "acme/core/cloud" ||
		gotOp.S3Endpoint != "zap+pq://s3.zt:9000" || string(gotStdin) != "PACK-IN-BYTES" {
		t.Fatalf("worker saw op=%+v stdin=%q", gotOp, string(gotStdin))
	}
	mu.Unlock()

	// Repack unary op over Pure-PQ Binary ZAP.
	repackRes, err := exec.Repack(context.Background(), PackRequest{Org: "acme", Repo: "cloud"})
	if err != nil {
		t.Fatalf("Repack: %v", err)
	}
	if len(repackRes.PackDigests) != 1 || repackRes.PackDigests[0] != packDigest {
		t.Fatalf("repack digests = %v, want [%s]", repackRes.PackDigests, packDigest)
	}
}

func TestVMPackExecutorUnixSocketAndRejectP256(t *testing.T) {
	// 1. Local UDS (unix://) transport works without TCP hop.
	sockPath := filepath.Join(t.TempDir(), "git-worker.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		serveMockVMWorkerConn(t, conn, func(req VMWorkerRequest, stdin []byte) ([]byte, []byte, PackResult) {
			return append([]byte("UDS:"), stdin...), nil, PackResult{ExitCode: 0}
		})
	}()

	exec, err := NewVMPackExecutor(VMPackExecutorConfig{Addr: "unix://" + sockPath})
	if err != nil {
		t.Fatalf("NewVMPackExecutor(unix): %v", err)
	}
	var out bytes.Buffer
	if _, err := exec.UploadPack(context.Background(), PackRequest{
		Org:    "acme",
		Repo:   "repo",
		Stdin:  bytes.NewReader([]byte("WANT")),
		Stdout: &out,
	}); err != nil {
		t.Fatalf("UploadPack(unix): %v", err)
	}
	if out.String() != "UDS:WANT" {
		t.Fatalf("unix stdout = %q, want UDS:WANT", out.String())
	}

	// 2. Classical NIST P-256 certificate must be rejected fail-closed.
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(9),
		Subject:      pkix.Name{CommonName: "p256-banned"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, p256Key.Public(), p256Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hardenPurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: p256Key}},
	}, "127.0.0.1:9443"); !errors.Is(err, zt.ErrP256Banned) {
		t.Fatalf("hardenPurePQTLSConfig(P256) err = %v, want ErrP256Banned", err)
	}
}

func TestQuasarRefStoreKeyValidationAndPurePQZAPCAS(t *testing.T) {
	// Key validation.
	k, err := QuasarRefKey("acme", "", "cloud.git", "refs/heads/main")
	if err != nil || k != "/git/refs/acme/_/cloud/refs/heads/main" {
		t.Fatalf("QuasarRefKey org-level = (%q, %v)", k, err)
	}
	k, err = QuasarRefKey("acme", "web", "site", "refs/tags/v1.0.0")
	if err != nil || k != "/git/refs/acme/web/site/refs/tags/v1.0.0" {
		t.Fatalf("QuasarRefKey project-level = (%q, %v)", k, err)
	}
	for _, bad := range [][4]string{
		{"../bad", "", "repo", "refs/heads/main"},
		{"acme", "../bad", "repo", "refs/heads/main"},
		{"acme", "", "repo", "heads/main"},
		{"acme", "", "repo", "refs/heads/../../etc"},
	} {
		if _, err := QuasarRefKey(bad[0], bad[1], bad[2], bad[3]); !errors.Is(err, ErrInvalidRefKey) {
			t.Fatalf("QuasarRefKey(%v) err = %v, want ErrInvalidRefKey", bad, err)
		}
	}

	// Fail-closed transport validation.
	if _, err := NewQuasarRefStore(QuasarRefStoreConfig{Endpoints: []string{"http://127.0.0.1:9183"}}); !errors.Is(err, hanzodlease.ErrHTTPTransportForbidden) {
		t.Fatalf("http endpoint err = %v, want ErrHTTPTransportForbidden", err)
	}
	if _, err := NewQuasarRefStore(QuasarRefStoreConfig{Endpoints: []string{"zap://127.0.0.1:9182"}}); !errors.Is(err, hanzodlease.ErrPlainZAPForbidden) {
		t.Fatalf("plain zap endpoint err = %v, want ErrPlainZAPForbidden", err)
	}
	if _, err := NewQuasarRefStore(QuasarRefStoreConfig{Endpoints: []string{"zap+pq://127.0.0.1:9182"}}); !errors.Is(err, kine.ErrPQConfigRequired) {
		t.Fatalf("nil TLSConfig err = %v, want kine.ErrPQConfigRequired", err)
	}

	// Real Pure-PQ mTLS 1.3 lux.network/zap server speaking Quasar :9182 opcodes 0x40–0x45!
	srvTLS, cliTLS := generateGitPurePQTestPKI(t)
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	quasarAddr := probeLn.Addr().String()
	_ = probeLn.Close()

	mem := newInMemoryQuasarTransport()
	srvNode := zaplib.NewNode(zaplib.NodeConfig{
		NodeID:      "test-quasar-9182",
		ServiceType: "_hanzo-git-quasar._tcp",
		Address:     quasarAddr,
		NoDiscovery: true,
		TLS:         srvTLS,
		Logger:      slog.New(slog.DiscardHandler),
	})
	registerTestQuasarRefHandlers(srvNode, mem)
	if err := srvNode.Start(); err != nil {
		t.Fatalf("start Pure-PQ Quasar ZAP node: %v", err)
	}
	defer srvNode.Stop()

	store, err := NewQuasarRefStore(QuasarRefStoreConfig{
		Endpoints: []string{"zap+pq://" + quasarAddr},
		TLSConfig: cliTLS,
		Clock:     func() time.Time { return time.Unix(1_760_000_000, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("NewQuasarRefStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	dig1 := strings.Repeat("a", 64)
	dig2 := strings.Repeat("b", 64)

	// 1. Initial Get -> !Exists.
	rec, err := store.Get(ctx, "acme", "core", "cloud", "refs/heads/main")
	if err != nil || rec.Exists {
		t.Fatalf("initial Get = (%+v, %v), want not exists", rec, err)
	}

	// 2. Create with non-zero oldSHA fails closed with ErrRefCASConflict.
	if _, err := store.CompareAndSwap(ctx, "acme", "core", "cloud", "refs/heads/main", sha1, sha2, []string{dig1}, "alice"); !errors.Is(err, ErrRefCASConflict) {
		t.Fatalf("create with non-zero oldSHA err = %v, want ErrRefCASConflict", err)
	}

	// 3. Create (zeroOID -> sha1) via opcode 0x42 succeeds.
	rec, err = store.CompareAndSwap(ctx, "acme", "core", "cloud", "refs/heads/main", zeroOID, sha1, []string{dig1}, "alice")
	if err != nil || !rec.Exists || rec.State.SHA != sha1 || rec.ModRev != 1 {
		t.Fatalf("create CAS = (%+v, %v)", rec, err)
	}

	// 4. Stale CAS (zeroOID -> sha2) conflicts cleanly.
	if _, err := store.CompareAndSwap(ctx, "acme", "core", "cloud", "refs/heads/main", zeroOID, sha2, []string{dig2}, "bob"); !errors.Is(err, ErrRefCASConflict) {
		t.Fatalf("duplicate create err = %v, want ErrRefCASConflict", err)
	}

	// 5. Valid atomic CAS (sha1 -> sha2) via opcode 0x44 succeeds and advances ModRev.
	rec, err = store.CompareAndSwap(ctx, "acme", "core", "cloud", "refs/heads/main", sha1, sha2, []string{dig2}, "bob")
	if err != nil || rec.State.SHA != sha2 || rec.ModRev != 2 || len(rec.State.PackDigests) != 1 || rec.State.PackDigests[0] != dig2 {
		t.Fatalf("update CAS = (%+v, %v)", rec, err)
	}

	// 6. Stale oldSHA (sha1 -> sha3) fails closed with ErrRefCASConflict.
	if _, err := store.CompareAndSwap(ctx, "acme", "core", "cloud", "refs/heads/main", sha1, sha3, nil, "carol"); !errors.Is(err, ErrRefCASConflict) {
		t.Fatalf("stale CAS err = %v, want ErrRefCASConflict", err)
	}
}

func registerTestQuasarRefHandlers(node *zaplib.Node, mem *inMemoryQuasarTransport) {
	handle := func(reqOp, respOp uint16) {
		node.Handle(reqOp, func(ctx context.Context, _ string, msg *zaplib.Message) (*zaplib.Message, error) {
			raw, err := decodeQuasarRefZAPFrame(msg)
			if err != nil {
				return encodeQuasarRefZAPFrame(respOp, hanzodlease.EncodeLeaseResp(hanzodlease.ZAPLeaseResponse{
					ErrCode: hanzodlease.LeaseErrMalformed,
					Err:     err.Error(),
				}))
			}
			resp, err := mem.Call(ctx, "", reqOp, raw)
			if err != nil {
				return encodeQuasarRefZAPFrame(respOp, hanzodlease.EncodeLeaseResp(hanzodlease.ZAPLeaseResponse{
					ErrCode: hanzodlease.LeaseErrUnavailable,
					Err:     err.Error(),
				}))
			}
			return encodeQuasarRefZAPFrame(respOp, hanzodlease.EncodeLeaseResp(resp))
		})
	}
	handle(hanzodlease.ZAPOpLeaseGet, hanzodlease.ZAPOpLeaseGetResp)
	handle(hanzodlease.ZAPOpLeaseCreate, hanzodlease.ZAPOpLeaseCreateResp)
	handle(hanzodlease.ZAPOpLeaseCAS, hanzodlease.ZAPOpLeaseCASResp)
}
