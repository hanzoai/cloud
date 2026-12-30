package git

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/ha/hanzodlease"
	"hanzo.ai/ha/kine"
	"hanzo.ai/ha/lease"
	luxlog "lux.network/log"
	zaplib "lux.network/zap"
	zaptransport "zap-proto.io/go/transport"
)

// vm_worker.go implements:
//  1. packExecutor — the clean, orthogonal execution interface for Git pack
//     operations (UploadPack, ReceivePack, Repack), with two implementations:
//       - localPackExecutor: wraps the existing hardened streaming gitexec.go
//         CLI (default when GIT_WORKER_ZAP_ADDR is empty).
//       - vmPackExecutor: dials an on-demand hanzo-vm git-worker microVM over
//         Pure-PQ mTLS 1.3 (ML-KEM-1024 + ML-DSA-65/87, NextProtos: nil) or
//         local UDS/vsock using Pure Native Binary ZAP v2 ([be32 len][ZAP\0 v2],
//         0x82 OpRequest / 0x84 bidirectional StreamFrame / 0x83 OpResponse).
//  2. QuasarRefStore — lock-free atomic ref compare-and-swap on
//     /git/refs/<org>/<project>/<repo>/<ref> over Quasar :9182 Pure-PQ ZAP
//     (0x40–0x45), replacing single-leader hanzo-git-lease serialization.

// Git worker binary ZAP op codes inside 0x82 OpRequest.Payload.
const (
	VMOpUploadPack  uint8 = 1
	VMOpReceivePack uint8 = 2
	VMOpRepack      uint8 = 3
	VMOpArchive     uint8 = 4
)

// Worker op flags in 0x82 OpRequest.Payload, matching hanzoai/vm
// crates/git-worker byte-for-byte.
const (
	VMFlagAdvertiseRefs uint8 = 0x01
	VMFlagStatelessRPC  uint8 = 0x02
	VMFlagHasStdin      uint8 = 0x04
	VMFlagInlinePacks   uint8 = 0x08
	VMFlagSingleShot    uint8 = 0x10
)

// StreamFrame extension flags in 0x84 StreamFrame.Flags (orthogonal to
// zt.StreamFlagData=0x0001, StreamFlagEnd=0x0002, StreamFlagCancel=0x0004).
const (
	// VMStreamFlagStderr tags stderr chunks carried in 0x84 StreamFrame.Flags.
	VMStreamFlagStderr uint32 = 1 << 4
	// VMStreamFlagArtifact tags inline pack artifact stream chunks (0x0100),
	// matching hanzoai/vm crates/git-worker.
	VMStreamFlagArtifact uint32 = 0x0100
)

// Pack artifact kind tags in 0x83 OpResponse.Payload (GitWorkerResponse),
// matching hanzoai/vm crates/git-worker byte-for-byte.
const (
	PackArtifactKindPack   uint8 = 1 // .pack
	PackArtifactKindIdx    uint8 = 2 // .idx
	PackArtifactKindBitmap uint8 = 5 // .bitmap
)

const maxWorkerResponseItems = 100_000

const (
	vmStreamChunkSize      = 64 << 10
	defaultVMWorkerTimeout = 10 * time.Second
	defaultQuasarTimeout   = 3 * time.Second
	quasarRefStateVersion  = uint8(1)
	quasarRefKeyPrefix     = "/git/refs/"
	quasarRefZAPField      = 0
	quasarRefZAPObjectSize = 8
	quasarDefaultPort      = "9182"
)

var (
	// ErrRefCASConflict is returned when an atomic Quasar ref CAS observes a
	// mismatch against oldSHA or loses a concurrent revision race.
	ErrRefCASConflict = errors.New("git quasar: ref compare-and-swap conflict")
	// ErrInvalidRefKey is returned fail-closed for invalid ref coordinates.
	ErrInvalidRefKey = errors.New("git quasar: invalid ref key")
	// ErrVMWorkerSchemeForbidden is returned fail-closed for HTTP or legacy ZAP-HTTP schemes.
	ErrVMWorkerSchemeForbidden = errors.New("git worker: http(s):// and zap-http:// transports are forbidden; use Pure-PQ ZAP (zap+pq://, unix://, or vsock://)")
)

// PackRequest describes one Git object-plane operation executed locally or on
// an on-demand hanzo-vm git-worker microVM.
type PackRequest struct {
	Org            string
	Project        string
	Repo           string
	BareDir        string // local bare directory for localPackExecutor
	Protocol       string // validated GIT_PROTOCOL (e.g. "version=2")
	StatelessRPC   bool   // true for smart-HTTP; false for stateful SSH
	Flags          uint8  // optional extra VM worker flags
	RefsBlob       []byte // optional serialized current refs snapshot for VM worker
	S3Endpoint     string // optional immutable S3 pack store endpoint
	PackManifest   []byte // optional serialized pack manifest for VM worker
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	ArtifactWriter io.Writer // optional sink for 0x84 StreamFrame with VMStreamFlagArtifact (0x0100)
}

// RefUpdate records one ref transition reported by ReceivePack.
type RefUpdate struct {
	Ref    string `json:"ref"`
	OldSHA string `json:"old_sha"`
	NewSHA string `json:"new_sha"`
}

// PackArtifact describes one immutable S3 pack/index/bitmap object returned by
// hanzo-vm crates/git-worker in 0x83 OpResponse.Payload.
type PackArtifact struct {
	Kind      uint8
	Name      string
	SHA256    [32]byte
	SizeBytes uint64
}

// PackResult captures the outcome of a packExecutor operation.
type PackResult struct {
	ExitCode      int32
	Stderr        string
	UpdatedRefs   []RefUpdate
	PackArtifacts []PackArtifact
	PackDigests   []string // lowercase 64-hex SHA-256 digests derived from PackArtifacts
	ErrorMessage  string
}

// packExecutor executes Git pack operations (upload-pack, receive-pack, repack).
type packExecutor interface {
	UploadPack(ctx context.Context, req PackRequest) (PackResult, error)
	ReceivePack(ctx context.Context, req PackRequest) (PackResult, error)
	Repack(ctx context.Context, req PackRequest) (PackResult, error)
}

// ---- Local gitexec.go packExecutor (default when GIT_WORKER_ZAP_ADDR is empty) ----

type localPackExecutor struct {
	log luxlog.Logger
}

func newLocalPackExecutor(log luxlog.Logger) packExecutor {
	return &localPackExecutor{log: log}
}

func (e *localPackExecutor) UploadPack(ctx context.Context, req PackRequest) (PackResult, error) {
	return e.runPack(ctx, svcUploadPack, req)
}

func (e *localPackExecutor) ReceivePack(ctx context.Context, req PackRequest) (PackResult, error) {
	return e.runPack(ctx, svcReceivePack, req)
}

func (e *localPackExecutor) Repack(ctx context.Context, req PackRequest) (PackResult, error) {
	if strings.TrimSpace(req.BareDir) == "" {
		return PackResult{ExitCode: 1}, errors.New("git local executor: empty BareDir")
	}
	if err := runMaintenance(ctx, req.BareDir); err != nil {
		return PackResult{ExitCode: 1, ErrorMessage: err.Error()}, err
	}
	return PackResult{ExitCode: 0}, nil
}

func (e *localPackExecutor) runPack(ctx context.Context, service string, req PackRequest) (PackResult, error) {
	if strings.TrimSpace(req.BareDir) == "" {
		return PackResult{ExitCode: 1}, errors.New("git local executor: empty BareDir")
	}
	args := append(packConfigArgs(service), packSubcommand(service))
	if req.StatelessRPC {
		args = append(args, "--stateless-rpc")
	}
	args = append(args, req.BareDir)

	cmd, err := gitCmd(ctx, gitProtocolEnv(req.Protocol), args...)
	if err != nil {
		return PackResult{ExitCode: 1, ErrorMessage: err.Error()}, err
	}
	cmd.Stdin = req.Stdin
	cmd.Stdout = req.Stdout
	stderrCapBuf := &cappedBuffer{cap: stderrCap}
	if req.Stderr != nil {
		cmd.Stderr = &boundedMirrorWriter{cap: stderrCap, buf: stderrCapBuf, dst: req.Stderr}
	} else {
		cmd.Stderr = stderrCapBuf
	}

	runErr := withPackSlot(ctx, cmd.Run)
	if runErr != nil {
		var exitErr *exec.ExitError
		code := int32(1)
		if errors.As(runErr, &exitErr) && exitErr.ExitCode() > 0 {
			code = int32(exitErr.ExitCode())
		}
		msg := strings.TrimSpace(stderrCapBuf.String())
		if msg == "" {
			msg = runErr.Error()
		}
		return PackResult{ExitCode: code, Stderr: msg, ErrorMessage: msg}, runErr
	}
	return PackResult{ExitCode: 0}, nil
}

type boundedMirrorWriter struct {
	cap     int
	written int
	buf     *cappedBuffer
	dst     io.Writer
}

func (w *boundedMirrorWriter) Write(p []byte) (int, error) {
	_, _ = w.buf.Write(p)
	if rem := w.cap - w.written; rem > 0 && w.dst != nil {
		chunk := p
		if len(chunk) > rem {
			chunk = chunk[:rem]
		}
		n, _ := w.dst.Write(chunk)
		w.written += n
	}
	return len(p), nil
}

// newPackExecutorFromEnv returns vmPackExecutor when GIT_WORKER_ZAP_ADDR is set,
// or localPackExecutor (gitexec.go) by default when empty.
func newPackExecutorFromEnv(log luxlog.Logger) (packExecutor, error) {
	addr := strings.TrimSpace(os.Getenv("GIT_WORKER_ZAP_ADDR"))
	if addr == "" {
		return newLocalPackExecutor(log), nil
	}
	return NewVMPackExecutor(VMPackExecutorConfig{
		Addr:       addr,
		S3Endpoint: strings.TrimSpace(os.Getenv("GIT_WORKER_S3_ENDPOINT")),
		Logger:     log,
	})
}

// ---- Pure Native Binary ZAP v2 VM Worker Wire Codec ----

// VMWorkerRequest is the binary 0x82 OpRequest.Payload contract shared with
// hanzo-vm git-worker:
//
//	[op_code: u8 (1=upload-pack, 2=receive-pack, 3=repack, 4=archive)]
//	[flags: u8]
//	[repo_key_len: u16 LE][repo_key]
//	[refs_blob_len: u32 LE][refs_blob]
//	[s3_endpoint_len: u16 LE][s3_endpoint]
//	[pack_manifest_len: u32 LE][pack_manifest]
type VMWorkerRequest struct {
	OpCode       uint8
	Flags        uint8
	RepoKey      string
	RefsBlob     []byte
	S3Endpoint   string
	PackManifest []byte
}

// EncodeVMWorkerRequest serializes r into the canonical binary layout.
func EncodeVMWorkerRequest(r VMWorkerRequest) ([]byte, error) {
	if r.OpCode < VMOpUploadPack || r.OpCode > VMOpArchive {
		return nil, fmt.Errorf("git worker: invalid op_code %d", r.OpCode)
	}
	if len(r.RepoKey) == 0 || len(r.RepoKey) > 0xFFFF {
		return nil, fmt.Errorf("git worker: invalid repo_key length %d", len(r.RepoKey))
	}
	if len(r.S3Endpoint) > 0xFFFF {
		return nil, fmt.Errorf("git worker: s3_endpoint exceeds u16 length (%d)", len(r.S3Endpoint))
	}
	if uint64(len(r.RefsBlob)) > uint64(zt.DefaultMaxZAPFrameSize) || uint64(len(r.PackManifest)) > uint64(zt.DefaultMaxZAPFrameSize) {
		return nil, errors.New("git worker: request blob exceeds max ZAP frame size")
	}

	total := 1 + 1 + 2 + len(r.RepoKey) + 4 + len(r.RefsBlob) + 2 + len(r.S3Endpoint) + 4 + len(r.PackManifest)
	out := make([]byte, 0, total)
	out = append(out, r.OpCode, r.Flags)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(r.RepoKey)))
	out = append(out, r.RepoKey...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(r.RefsBlob)))
	out = append(out, r.RefsBlob...)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(r.S3Endpoint)))
	out = append(out, r.S3Endpoint...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(r.PackManifest)))
	out = append(out, r.PackManifest...)
	return out, nil
}

// DecodeVMWorkerRequest parses the binary 0x82 OpRequest.Payload layout.
func DecodeVMWorkerRequest(raw []byte) (VMWorkerRequest, error) {
	pos := 0
	if len(raw) < 2 {
		return VMWorkerRequest{}, errors.New("git worker: truncated request header")
	}
	var r VMWorkerRequest
	r.OpCode = raw[0]
	r.Flags = raw[1]
	pos = 2
	if r.OpCode < VMOpUploadPack || r.OpCode > VMOpArchive {
		return VMWorkerRequest{}, fmt.Errorf("git worker: invalid op_code %d", r.OpCode)
	}

	if len(raw) < pos+2 {
		return VMWorkerRequest{}, errors.New("git worker: truncated repo_key_len")
	}
	rkLen := int(binary.LittleEndian.Uint16(raw[pos : pos+2]))
	pos += 2
	if rkLen == 0 || len(raw) < pos+rkLen {
		return VMWorkerRequest{}, errors.New("git worker: truncated repo_key")
	}
	r.RepoKey = string(raw[pos : pos+rkLen])
	pos += rkLen

	if len(raw) < pos+4 {
		return VMWorkerRequest{}, errors.New("git worker: truncated refs_blob_len")
	}
	refsLen := int(binary.LittleEndian.Uint32(raw[pos : pos+4]))
	pos += 4
	if refsLen < 0 || len(raw) < pos+refsLen {
		return VMWorkerRequest{}, errors.New("git worker: truncated refs_blob")
	}
	if refsLen > 0 {
		r.RefsBlob = make([]byte, refsLen)
		copy(r.RefsBlob, raw[pos:pos+refsLen])
	}
	pos += refsLen

	if len(raw) < pos+2 {
		return VMWorkerRequest{}, errors.New("git worker: truncated s3_endpoint_len")
	}
	s3Len := int(binary.LittleEndian.Uint16(raw[pos : pos+2]))
	pos += 2
	if len(raw) < pos+s3Len {
		return VMWorkerRequest{}, errors.New("git worker: truncated s3_endpoint")
	}
	r.S3Endpoint = string(raw[pos : pos+s3Len])
	pos += s3Len

	if len(raw) < pos+4 {
		return VMWorkerRequest{}, errors.New("git worker: truncated pack_manifest_len")
	}
	manLen := int(binary.LittleEndian.Uint32(raw[pos : pos+4]))
	pos += 4
	if manLen < 0 || len(raw) < pos+manLen {
		return VMWorkerRequest{}, errors.New("git worker: truncated pack_manifest")
	}
	if manLen > 0 {
		r.PackManifest = make([]byte, manLen)
		copy(r.PackManifest, raw[pos:pos+manLen])
	}
	return r, nil
}

// EncodeVMWorkerResponse serializes a PackResult into the zero-JSON binary
// 0x83 OpResponse.Payload matching hanzoai/vm crates/git-worker byte-for-byte:
//
//	[exit_code: i32 LE]
//	[stderr_len: u16 LE][stderr]
//	[updated_refs_count: u32 LE]([old_sha_len: u16 LE][old_sha][new_sha_len: u16 LE][new_sha][refname_len: u16 LE][refname])*
//	[pack_artifacts_count: u32 LE]([kind: u8 (1=.pack,2=.idx,5=.bitmap)][name_len: u16 LE][name][sha256: 32B][size_bytes: u64 LE])*
func EncodeVMWorkerResponse(r PackResult) ([]byte, error) {
	if len(r.UpdatedRefs) > maxWorkerResponseItems || len(r.PackArtifacts) > maxWorkerResponseItems {
		return nil, errors.New("git worker: response list exceeds safety bound")
	}
	stderrText := r.Stderr
	if stderrText == "" && r.ExitCode != 0 {
		stderrText = r.ErrorMessage
	}
	if len(stderrText) > 0xFFFF {
		stderrText = stderrText[:0xFFFF]
	}

	out := make([]byte, 0, 14+len(stderrText)+len(r.UpdatedRefs)*128+len(r.PackArtifacts)*96)
	out = binary.LittleEndian.AppendUint32(out, uint32(r.ExitCode))
	out = binary.LittleEndian.AppendUint16(out, uint16(len(stderrText)))
	out = append(out, stderrText...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(r.UpdatedRefs)))
	for _, u := range r.UpdatedRefs {
		if len(u.OldSHA) > 0xFFFF || len(u.NewSHA) > 0xFFFF || len(u.Ref) > 0xFFFF {
			return nil, errors.New("git worker: ref update field exceeds u16 length")
		}
		out = binary.LittleEndian.AppendUint16(out, uint16(len(u.OldSHA)))
		out = append(out, u.OldSHA...)
		out = binary.LittleEndian.AppendUint16(out, uint16(len(u.NewSHA)))
		out = append(out, u.NewSHA...)
		out = binary.LittleEndian.AppendUint16(out, uint16(len(u.Ref)))
		out = append(out, u.Ref...)
	}
	out = binary.LittleEndian.AppendUint32(out, uint32(len(r.PackArtifacts)))
	for _, a := range r.PackArtifacts {
		if len(a.Name) > 0xFFFF {
			return nil, errors.New("git worker: pack artifact name exceeds u16 length")
		}
		out = append(out, a.Kind)
		out = binary.LittleEndian.AppendUint16(out, uint16(len(a.Name)))
		out = append(out, a.Name...)
		out = append(out, a.SHA256[:]...)
		out = binary.LittleEndian.AppendUint64(out, a.SizeBytes)
	}
	return out, nil
}

// DecodeVMWorkerResponse parses the binary 0x83 OpResponse.Payload matching
// hanzoai/vm crates/git-worker into PackResult.
func DecodeVMWorkerResponse(raw []byte) (PackResult, error) {
	if len(raw) < 4+2+4+4 {
		return PackResult{}, errors.New("git worker: truncated response header")
	}
	pos := 0
	var res PackResult
	res.ExitCode = int32(binary.LittleEndian.Uint32(raw[pos : pos+4]))
	pos += 4

	stderrText, nextPos, err := readU16String(raw, pos, "stderr")
	if err != nil {
		return PackResult{}, err
	}
	res.Stderr = stderrText
	if res.ExitCode != 0 {
		res.ErrorMessage = stderrText
	}
	pos = nextPos

	if len(raw) < pos+4 {
		return PackResult{}, errors.New("git worker: truncated updated_refs_count")
	}
	refCount := binary.LittleEndian.Uint32(raw[pos : pos+4])
	pos += 4
	if refCount > maxWorkerResponseItems {
		return PackResult{}, fmt.Errorf("git worker: updated_refs_count %d exceeds limit", refCount)
	}
	if refCount > 0 {
		res.UpdatedRefs = make([]RefUpdate, 0, refCount)
	}
	for range refCount {
		oldSHA, np, err := readU16String(raw, pos, "old_sha")
		if err != nil {
			return PackResult{}, err
		}
		newSHA, np, err := readU16String(raw, np, "new_sha")
		if err != nil {
			return PackResult{}, err
		}
		refName, np, err := readU16String(raw, np, "refname")
		if err != nil {
			return PackResult{}, err
		}
		pos = np
		res.UpdatedRefs = append(res.UpdatedRefs, RefUpdate{Ref: refName, OldSHA: oldSHA, NewSHA: newSHA})
	}

	if len(raw) < pos+4 {
		return PackResult{}, errors.New("git worker: truncated pack_artifacts_count")
	}
	artCount := binary.LittleEndian.Uint32(raw[pos : pos+4])
	pos += 4
	if artCount > maxWorkerResponseItems {
		return PackResult{}, fmt.Errorf("git worker: pack_artifacts_count %d exceeds limit", artCount)
	}
	if artCount > 0 {
		res.PackArtifacts = make([]PackArtifact, 0, artCount)
		res.PackDigests = make([]string, 0, artCount)
	}
	for range artCount {
		if len(raw) < pos+1 {
			return PackResult{}, errors.New("git worker: truncated pack artifact kind")
		}
		kind := raw[pos]
		pos++
		name, np, err := readU16String(raw, pos, "artifact_name")
		if err != nil {
			return PackResult{}, err
		}
		pos = np
		if len(raw) < pos+32+8 {
			return PackResult{}, errors.New("git worker: truncated pack artifact sha256/size")
		}
		var sha [32]byte
		copy(sha[:], raw[pos:pos+32])
		pos += 32
		sizeBytes := binary.LittleEndian.Uint64(raw[pos : pos+8])
		pos += 8
		res.PackArtifacts = append(res.PackArtifacts, PackArtifact{
			Kind:      kind,
			Name:      name,
			SHA256:    sha,
			SizeBytes: sizeBytes,
		})
		res.PackDigests = append(res.PackDigests, hex.EncodeToString(sha[:]))
	}
	return res, nil
}

func readU16String(raw []byte, pos int, label string) (string, int, error) {
	if len(raw) < pos+2 {
		return "", pos, fmt.Errorf("git worker: truncated %s length", label)
	}
	n := int(binary.LittleEndian.Uint16(raw[pos : pos+2]))
	pos += 2
	if len(raw) < pos+n {
		return "", pos, fmt.Errorf("git worker: truncated %s bytes", label)
	}
	return string(raw[pos : pos+n]), pos + n, nil
}

// vmRepoKey produces the canonical repository key "<org>/<projectDir>/<repo>"
// matching storage.go's layout.
func vmRepoKey(org, project, repo string) (string, error) {
	if !orgRE.MatchString(org) {
		return "", fmt.Errorf("git worker: invalid org %q", org)
	}
	if project != "" && !projectRE.MatchString(project) {
		return "", fmt.Errorf("git worker: invalid project %q", project)
	}
	repo = normalizeName(repo)
	if !nameRE.MatchString(repo) {
		return "", fmt.Errorf("git worker: invalid repo %q", repo)
	}
	return org + "/" + projectDir(project) + "/" + repo, nil
}

// ---- vmPackExecutor (on-demand hanzo-vm git-worker Pure-PQ ZAP v2 client) ----

// VMPackExecutorConfig configures vmPackExecutor.
type VMPackExecutorConfig struct {
	// Addr is the git-worker endpoint (GIT_WORKER_ZAP_ADDR):
	//   - zap+pq://host:port or zap+native+pq://host:port or host:port (Pure-PQ mTLS 1.3)
	//   - *.zt[:port] (Hanzo Zero-Trust + Pure-PQ mTLS 1.3)
	//   - unix:///path/to/git-worker.sock or /path/to/git-worker.sock (local UDS)
	//   - vsock://<cid>:<port> (local Firecracker/hanzo-vm vsock via DialContext)
	Addr        string
	S3Endpoint  string
	TLSConfig   *tls.Config
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	DialTimeout time.Duration
	MaxFrame    uint32
	Logger      luxlog.Logger
}

// vmPackExecutor dispatches Git pack ops to an on-demand hanzo-vm git-worker
// microVM using Pure Native Binary ZAP v2 (0x82/0x83/0x84).
type vmPackExecutor struct {
	cfg       VMPackExecutorConfig
	streamSeq atomic.Uint64
}

var _ packExecutor = (*vmPackExecutor)(nil)

// NewVMPackExecutor validates cfg and constructs a Pure-PQ Binary ZAP v2
// git-worker packExecutor.
func NewVMPackExecutor(cfg VMPackExecutorConfig) (*vmPackExecutor, error) {
	cfg.Addr = strings.TrimSpace(cfg.Addr)
	if cfg.Addr == "" {
		return nil, errors.New("git worker: empty GIT_WORKER_ZAP_ADDR")
	}
	if err := validateWorkerAddr(cfg.Addr); err != nil {
		return nil, err
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultVMWorkerTimeout
	}
	if cfg.MaxFrame == 0 {
		cfg.MaxFrame = zt.DefaultMaxZAPFrameSize
	}
	return &vmPackExecutor{cfg: cfg}, nil
}

func validateWorkerAddr(raw string) error {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return fmt.Errorf("%w: %q", ErrVMWorkerSchemeForbidden, raw)
	}
	if idx := strings.Index(lower, "://"); idx > 0 {
		scheme := lower[:idx]
		if zt.IsZapHTTPScheme(scheme) {
			return fmt.Errorf("%w: %q", ErrVMWorkerSchemeForbidden, raw)
		}
		if scheme == "zap" {
			return fmt.Errorf("%w: plain zap:// is forbidden; use zap+pq://", ErrVMWorkerSchemeForbidden)
		}
		switch scheme {
		case "zap+pq", "zap+purepq", "zap+native+pq", "zap+pq+zt", "zap+purepq+zt", "zap+native+pq+zt", "unix", "vsock":
			return nil
		default:
			return fmt.Errorf("git worker: unsupported scheme %q in %q", scheme, raw)
		}
	}
	return nil
}

func (e *vmPackExecutor) UploadPack(ctx context.Context, req PackRequest) (PackResult, error) {
	return e.execOp(ctx, VMOpUploadPack, "git-worker/upload-pack", req)
}

func (e *vmPackExecutor) ReceivePack(ctx context.Context, req PackRequest) (PackResult, error) {
	return e.execOp(ctx, VMOpReceivePack, "git-worker/receive-pack", req)
}

func (e *vmPackExecutor) Repack(ctx context.Context, req PackRequest) (PackResult, error) {
	return e.execOp(ctx, VMOpRepack, "git-worker/repack", req)
}

func (e *vmPackExecutor) execOp(ctx context.Context, opCode uint8, opID string, req PackRequest) (PackResult, error) {
	if err := ctx.Err(); err != nil {
		return PackResult{ExitCode: 1}, err
	}
	repoKey, err := vmRepoKey(req.Org, req.Project, req.Repo)
	if err != nil {
		return PackResult{ExitCode: 1, ErrorMessage: err.Error()}, err
	}

	flags := req.Flags
	if req.StatelessRPC {
		flags |= VMFlagStatelessRPC
	}
	if req.Stdin != nil {
		flags |= VMFlagHasStdin
	}
	s3Endpoint := strings.TrimSpace(req.S3Endpoint)
	if s3Endpoint == "" {
		s3Endpoint = strings.TrimSpace(e.cfg.S3Endpoint)
	}

	payload, err := EncodeVMWorkerRequest(VMWorkerRequest{
		OpCode:       opCode,
		Flags:        flags,
		RepoKey:      repoKey,
		RefsBlob:     req.RefsBlob,
		S3Endpoint:   s3Endpoint,
		PackManifest: req.PackManifest,
	})
	if err != nil {
		return PackResult{ExitCode: 1, ErrorMessage: err.Error()}, err
	}

	conn, err := e.dialWorker(ctx)
	if err != nil {
		return PackResult{ExitCode: 1, ErrorMessage: err.Error()}, err
	}
	defer func() { _ = conn.Close() }()

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	streamID := "git-" + strconv.FormatUint(e.streamSeq.Add(1), 10)
	var hdrs []zt.HeaderPair
	if req.Protocol != "" && safeGitProtocolHeader.MatchString(req.Protocol) {
		hdrs = append(hdrs, zt.HeaderPair{Key: "Git-Protocol", Value: req.Protocol})
	}
	var edgeFlags uint32
	if opCode == VMOpUploadPack || opCode == VMOpReceivePack {
		edgeFlags |= zt.EdgeFlagStreaming
	}

	opReqBytes := zt.BuildOpRequestBytes(zt.OpRequest{
		OpID:      opID,
		TenantID:  req.Org,
		EdgeFlags: edgeFlags,
		StreamID:  streamID,
		Headers:   hdrs,
		Payload:   payload,
	})

	var writeMu sync.Mutex
	var wbuf []byte
	writeFrame := func(raw []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		var werr error
		wbuf, werr = zt.WriteZapFrame(conn, wbuf, raw)
		return werr
	}

	if err := writeFrame(opReqBytes); err != nil {
		return PackResult{ExitCode: 1, ErrorMessage: err.Error()}, fmt.Errorf("git worker: write op request: %w", err)
	}

	// Stream client stdin asynchronously as 0x84 StreamFrames (zero buffering).
	var stdinDone chan struct{}
	var stdinErr atomic.Pointer[error]
	if req.Stdin != nil {
		stdinDone = make(chan struct{})
		go func() {
			defer close(stdinDone)
			buf := make([]byte, vmStreamChunkSize)
			var seq uint64
			for {
				n, rerr := req.Stdin.Read(buf)
				if n > 0 {
					seq++
					frameBytes := zt.BuildStreamFrameBytes(zt.StreamFrame{
						StreamID: streamID,
						Seq:      seq,
						Flags:    zt.StreamFlagData,
						Data:     buf[:n],
					})
					if werr := writeFrame(frameBytes); werr != nil {
						stdinErr.Store(&werr)
						return
					}
				}
				if rerr != nil {
					seq++
					termFlags := zt.StreamFlagEnd
					if !errors.Is(rerr, io.EOF) {
						termFlags = zt.StreamFlagCancel
						stdinErr.Store(&rerr)
					}
					frameBytes := zt.BuildStreamFrameBytes(zt.StreamFrame{
						StreamID: streamID,
						Seq:      seq,
						Flags:    termFlags,
					})
					_ = writeFrame(frameBytes)
					return
				}
			}
		}()
	}

	br := bufio.NewReaderSize(conn, vmStreamChunkSize)
	var rbuf []byte
	stderrCapBuf := &cappedBuffer{cap: stderrCap}
	var stderrDst io.Writer = stderrCapBuf
	if req.Stderr != nil {
		stderrDst = &boundedMirrorWriter{cap: stderrCap, buf: stderrCapBuf, dst: req.Stderr}
	}

	var result PackResult
	var finalErr error
	for {
		rbuf, err = zt.ReadZapFrameInto(br, rbuf, e.cfg.MaxFrame)
		if err != nil {
			if ctx.Err() != nil {
				finalErr = ctx.Err()
			} else {
				finalErr = fmt.Errorf("git worker: read frame: %w", err)
			}
			break
		}
		msg, err := zaplib.Parse(rbuf)
		if err != nil {
			finalErr = fmt.Errorf("git worker: parse ZAP frame: %w", err)
			break
		}
		switch msgType := msg.Flags() >> 8; msgType {
		case zt.MsgTypeStreamFrame:
			frame, err := zt.ReadStreamFrame(msg)
			if err != nil {
				finalErr = fmt.Errorf("git worker: decode stream frame: %w", err)
				break
			}
			if frame.StreamID != "" && frame.StreamID != streamID {
				finalErr = fmt.Errorf("git worker: stream id mismatch %q != %q", frame.StreamID, streamID)
				break
			}
			if frame.Flags&zt.StreamFlagCancel != 0 {
				finalErr = context.Canceled
				break
			}
			if len(frame.Data) > 0 {
				switch {
				case frame.Flags&VMStreamFlagArtifact != 0:
					if req.ArtifactWriter != nil {
						if _, werr := req.ArtifactWriter.Write(frame.Data); werr != nil {
							finalErr = fmt.Errorf("git worker: write artifact: %w", werr)
							break
						}
					}
				case frame.Flags&VMStreamFlagStderr != 0:
					_, _ = stderrDst.Write(frame.Data)
				default:
					if req.Stdout != nil {
						if _, werr := req.Stdout.Write(frame.Data); werr != nil {
							finalErr = fmt.Errorf("git worker: write stdout: %w", werr)
							break
						}
					}
				}
			}
		case zt.MsgTypeOpResponse:
			opResp, err := zt.ReadOpResponse(msg)
			if err != nil {
				finalErr = fmt.Errorf("git worker: decode op response: %w", err)
				break
			}
			decoded, err := DecodeVMWorkerResponse(opResp.Payload)
			if err != nil {
				finalErr = err
				break
			}
			if decoded.Stderr != "" {
				_, _ = io.WriteString(stderrDst, decoded.Stderr)
			}
			if decoded.ErrorMessage == "" && stderrCapBuf.String() != "" {
				decoded.ErrorMessage = strings.TrimSpace(stderrCapBuf.String())
			}
			if opResp.Status >= 400 && decoded.ExitCode == 0 {
				decoded.ExitCode = int32(opResp.Status)
			}
			result = decoded
			if result.ExitCode != 0 {
				msgText := result.ErrorMessage
				if msgText == "" {
					msgText = fmt.Sprintf("exit status %d", result.ExitCode)
				}
				finalErr = fmt.Errorf("git worker %s failed (exit=%d): %s", opID, result.ExitCode, msgText)
			}
			goto done
		default:
			finalErr = fmt.Errorf("git worker: unexpected ZAP message type 0x%02x", msgType)
		}
		if finalErr != nil {
			break
		}
	}

done:
	// Close the connection before draining stdinDone so any blocked write exits
	// immediately. On normal completion the worker only sends 0x83 after reading
	// StreamFlagEnd, so stdinDone is already closed; on early worker abort, do
	// not block indefinitely if req.Stdin is a live stream closed by the caller.
	_ = conn.Close()
	if stdinDone != nil {
		select {
		case <-stdinDone:
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	if finalErr != nil {
		if result.ExitCode == 0 {
			result.ExitCode = 1
		}
		if result.ErrorMessage == "" {
			result.ErrorMessage = finalErr.Error()
		}
		return result, finalErr
	}
	if p := stdinErr.Load(); p != nil && *p != nil {
		return PackResult{ExitCode: 1, ErrorMessage: (*p).Error()}, *p
	}
	return result, nil
}

func (e *vmPackExecutor) dialWorker(ctx context.Context) (net.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, e.cfg.DialTimeout)
	defer cancel()

	raw := strings.TrimSpace(e.cfg.Addr)
	lower := strings.ToLower(raw)

	// Local Unix domain socket: unix:///path/to/sock or /path/to/sock
	if strings.HasPrefix(lower, "unix://") || strings.HasPrefix(raw, "/") {
		sockPath := strings.TrimPrefix(raw, "unix://")
		if sockPath == "" {
			return nil, errors.New("git worker: empty unix socket path")
		}
		var conn net.Conn
		var err error
		if e.cfg.DialContext != nil {
			conn, err = e.cfg.DialContext(dctx, "unix", sockPath)
		} else {
			conn, err = (&net.Dialer{Timeout: e.cfg.DialTimeout}).DialContext(dctx, "unix", sockPath)
		}
		if err != nil {
			return nil, fmt.Errorf("git worker: dial unix %q: %w", sockPath, err)
		}
		if e.cfg.TLSConfig != nil {
			return wrapPurePQClientConn(dctx, conn, e.cfg.TLSConfig, "localhost")
		}
		return conn, nil
	}

	// Local Firecracker/hanzo-vm vsock: vsock://<cid>:<port>
	if strings.HasPrefix(lower, "vsock://") {
		target := strings.TrimPrefix(raw, "vsock://")
		if _, _, err := parseVsockTarget(target); err != nil {
			return nil, err
		}
		if e.cfg.DialContext == nil {
			return nil, fmt.Errorf("git worker: vsock dial %q requires configured DialContext or host UDS proxy", raw)
		}
		conn, err := e.cfg.DialContext(dctx, "vsock", target)
		if err != nil {
			return nil, fmt.Errorf("git worker: dial vsock %q: %w", target, err)
		}
		if e.cfg.TLSConfig != nil {
			return wrapPurePQClientConn(dctx, conn, e.cfg.TLSConfig, "localhost")
		}
		return conn, nil
	}

	// Network TCP / Zero-Trust endpoint — ALWAYS Strict Pure-PQ mTLS 1.3 (NextProtos: nil).
	hostPort := raw
	if idx := strings.Index(raw, "://"); idx > 0 {
		hostPort = strings.TrimRight(raw[idx+3:], "/")
	}
	if hostPort == "" {
		return nil, errors.New("git worker: empty network host")
	}

	tlsCfg, err := loadGitPurePQClientTLS(e.cfg.TLSConfig, hostPort)
	if err != nil {
		return nil, err
	}

	var rawConn net.Conn
	if e.cfg.DialContext != nil {
		rawConn, err = e.cfg.DialContext(dctx, "tcp", hostPort)
	} else if ztSvc, ok := zt.ServiceName("zap+pq://" + hostPort); ok && ztSvc != "" {
		rawConn, err = zt.DialContext(dctx, ztSvc)
	} else {
		nd := &net.Dialer{Timeout: e.cfg.DialTimeout, KeepAlive: 30 * time.Second}
		rawConn, err = nd.DialContext(dctx, "tcp", hostPort)
		if err == nil {
			if tcp, ok := rawConn.(*net.TCPConn); ok {
				_ = tcp.SetNoDelay(true)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("git worker: dial %s: %w", hostPort, err)
	}
	return wrapPurePQClientConn(dctx, rawConn, tlsCfg, hostPort)
}

func parseVsockTarget(target string) (uint32, uint32, error) {
	cidStr, portStr, ok := strings.Cut(target, ":")
	if !ok || cidStr == "" || portStr == "" {
		return 0, 0, fmt.Errorf("git worker: invalid vsock target %q (want <cid>:<port>)", target)
	}
	cid, err := strconv.ParseUint(cidStr, 10, 32)
	if err != nil {
		return 0, 0, fmt.Errorf("git worker: invalid vsock cid %q: %w", cidStr, err)
	}
	port, err := strconv.ParseUint(portStr, 10, 32)
	if err != nil || port == 0 {
		return 0, 0, fmt.Errorf("git worker: invalid vsock port %q", portStr)
	}
	return uint32(cid), uint32(port), nil
}

// ---- Strict Pure-PQ mTLS 1.3 helpers (ML-KEM-1024 + ML-DSA-65/87, NextProtos: nil) ----

func hardenPurePQTLSConfig(base *tls.Config, targetAddr string) (*tls.Config, error) {
	if base == nil {
		return nil, fmt.Errorf("%w: git worker/quasar requires Pure-PQ mTLS config", zaptransport.ErrPurePQRequired)
	}
	if base.InsecureSkipVerify {
		return nil, errors.New("git pq tls: refusing InsecureSkipVerify")
	}
	for i := range base.Certificates {
		if err := verifyGitPQCert(base.Certificates[i]); err != nil {
			return nil, err
		}
	}
	cloned := base.Clone()
	cloned.SessionTicketsDisabled = true
	cloned.NextProtos = nil
	if cloned.ServerName == "" && targetAddr != "" {
		host, _, err := net.SplitHostPort(targetAddr)
		if err != nil {
			host = targetAddr
		}
		var cert tls.Certificate
		if len(cloned.Certificates) > 0 {
			cert = cloned.Certificates[0]
		}
		cloned.ServerName = zt.MeshServerName(host, cert)
	}
	cfg := zaptransport.PurePQTLSConfig(cloned)
	cfg.NextProtos = nil
	prevVerify := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if err := checkNoP256State(&cs); err != nil {
			return fmt.Errorf("%w: %w", zaptransport.ErrPurePQRequired, err)
		}
		if prevVerify != nil {
			return prevVerify(cs)
		}
		return nil
	}
	return cfg, nil
}

func loadGitPurePQClientTLS(injected *tls.Config, targetAddr string) (*tls.Config, error) {
	if injected != nil {
		return hardenPurePQTLSConfig(injected, targetAddr)
	}
	resolved, err := zt.ResolvePQTLSFiles(zt.PQTLSFiles{
		CertFile:   strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_CERT")),
		KeyFile:    strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_KEY")),
		CAFile:     strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_CA")),
		ServerName: strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_SERVER_NAME")),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", zaptransport.ErrPurePQRequired, err)
	}
	if resolved.CertFile == "" || resolved.KeyFile == "" || resolved.CAFile == "" {
		return nil, fmt.Errorf("%w: missing Pure-PQ mTLS cert/key/CA", zaptransport.ErrPurePQRequired)
	}
	cert, err := tls.LoadX509KeyPair(resolved.CertFile, resolved.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("git pq tls: load keypair: %w", err)
	}
	caPEM, err := os.ReadFile(resolved.CAFile)
	if err != nil {
		return nil, fmt.Errorf("git pq tls: read CA: %w", err)
	}
	pool, err := parseGitPQCAPool(caPEM)
	if err != nil {
		return nil, err
	}
	return hardenPurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		ServerName:   resolved.ServerName,
		NextProtos:   nil,
	}, targetAddr)
}

func wrapPurePQClientConn(ctx context.Context, raw net.Conn, cfg *tls.Config, targetAddr string) (net.Conn, error) {
	hardened, err := hardenPurePQTLSConfig(cfg, targetAddr)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	tc := tls.Client(raw, hardened)
	if err := tc.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	cs := tc.ConnectionState()
	if err := checkNoP256State(&cs); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("%w: %w", zaptransport.ErrPurePQRequired, err)
	}
	if err := zaptransport.VerifyPurePQTLSState(&cs); err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("git pq tls: verification failed: %w", err)
	}
	return tc, nil
}

func checkNoP256State(st *tls.ConnectionState) error {
	if st == nil {
		return nil
	}
	if st.CurveID == tls.CurveP256 || st.CurveID == tls.SecP256r1MLKEM768 {
		return fmt.Errorf("%w: negotiated curve %v", zt.ErrP256Banned, st.CurveID)
	}
	for i, c := range st.PeerCertificates {
		if c != nil && isGitBannedP256(c.PublicKey) {
			return fmt.Errorf("%w: peer cert[%d] uses NIST P-256", zt.ErrP256Banned, i)
		}
	}
	return nil
}

func isGitBannedP256(pub any) bool {
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		return k != nil && k.Curve == elliptic.P256()
	case *ecdh.PublicKey:
		return k != nil && k.Curve() == ecdh.P256()
	default:
		return false
	}
}

func verifyGitMLDSACert(cert *x509.Certificate, label string) error {
	if cert == nil {
		return fmt.Errorf("%w: nil %s", zaptransport.ErrPurePQRequired, label)
	}
	if isGitBannedP256(cert.PublicKey) {
		return fmt.Errorf("%w: %s uses NIST P-256", zt.ErrP256Banned, label)
	}
	if cert.PublicKeyAlgorithm != x509.MLDSA || !zaptransport.IsPQCert(cert) {
		return fmt.Errorf("%w: %s uses %v/%v, want FIPS 204 ML-DSA",
			zaptransport.ErrPurePQRequired, label, cert.PublicKeyAlgorithm, cert.SignatureAlgorithm)
	}
	if pub, ok := cert.PublicKey.(*mldsa.PublicKey); ok && pub != nil {
		if pub.Parameters() != mldsa.MLDSA65() && pub.Parameters() != mldsa.MLDSA87() {
			return fmt.Errorf("%w: %s must use ML-DSA-65 or ML-DSA-87", zaptransport.ErrPurePQRequired, label)
		}
	}
	return nil
}

func verifyGitPQCert(cert tls.Certificate) error {
	if len(cert.Certificate) == 0 {
		if cert.Leaf != nil {
			return verifyGitMLDSACert(cert.Leaf, "client leaf")
		}
		return fmt.Errorf("%w: empty client certificate", zaptransport.ErrPurePQRequired)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("%w: parse cert[%d]: %v", zaptransport.ErrPurePQRequired, i, err)
		}
		if err := verifyGitMLDSACert(parsed, fmt.Sprintf("cert[%d]", i)); err != nil {
			return err
		}
	}
	return nil
}

func parseGitPQCAPool(caPEM []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	rest := caPEM
	found := 0
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		parsed, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: parse CA[%d]: %v", zaptransport.ErrPurePQRequired, found, err)
		}
		if err := verifyGitMLDSACert(parsed, fmt.Sprintf("CA[%d]", found)); err != nil {
			return nil, err
		}
		pool.AddCert(parsed)
		found++
	}
	if found == 0 {
		return nil, fmt.Errorf("%w: CA bundle contains no certificates", zaptransport.ErrPurePQRequired)
	}
	return pool, nil
}

// ---- QuasarRefStore: Lock-free Atomic Ref CAS over Quasar :9182 Pure-PQ ZAP (0x40–0x45) ----

// QuasarRefKey returns the canonical Quasar ref key:
//
//	/git/refs/<org>/<project>/<repo>/<ref>
//
// Org-level repos (empty project) use "_" matching storage.go's projectDir.
func QuasarRefKey(org, project, repo, ref string) (string, error) {
	if !orgRE.MatchString(org) {
		return "", fmt.Errorf("%w: invalid org %q", ErrInvalidRefKey, org)
	}
	if project != "" && !projectRE.MatchString(project) {
		return "", fmt.Errorf("%w: invalid project %q", ErrInvalidRefKey, project)
	}
	repo = normalizeName(repo)
	if !nameRE.MatchString(repo) {
		return "", fmt.Errorf("%w: invalid repo %q", ErrInvalidRefKey, repo)
	}
	if ref == "" || !strings.HasPrefix(ref, "refs/") || len(ref) > 256 ||
		strings.Contains(ref, "..") || strings.ContainsAny(ref, " \t\r\n\x00\\~^:?*[") {
		return "", fmt.Errorf("%w: invalid ref %q", ErrInvalidRefKey, ref)
	}
	return quasarRefKeyPrefix + org + "/" + projectDir(project) + "/" + repo + "/" + ref, nil
}

// QuasarRefState is the binary value stored at /git/refs/<org>/<project>/<repo>/<ref>
// in Quasar after immutable S3 pack upload.
type QuasarRefState struct {
	SHA         string
	PackDigests []string
	UpdatedBy   string
	UpdatedAt   int64
}

// QuasarRefRecord pairs a stored QuasarRefState with its Quasar ModRevision.
type QuasarRefRecord struct {
	Exists bool
	ModRev int64
	State  QuasarRefState
}

// EncodeQuasarRefState encodes s into a compact zero-JSON binary record.
func EncodeQuasarRefState(s QuasarRefState) ([]byte, error) {
	if len(s.SHA) > 0xFFFF || len(s.UpdatedBy) > 0xFFFF || len(s.PackDigests) > 0xFFFF {
		return nil, errors.New("git quasar: ref state field exceeds u16 limit")
	}
	out := make([]byte, 0, 1+2+len(s.SHA)+8+2+len(s.UpdatedBy)+2+len(s.PackDigests)*70)
	out = append(out, quasarRefStateVersion)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(s.SHA)))
	out = append(out, s.SHA...)
	out = binary.LittleEndian.AppendUint64(out, uint64(s.UpdatedAt))
	out = binary.LittleEndian.AppendUint16(out, uint16(len(s.UpdatedBy)))
	out = append(out, s.UpdatedBy...)
	out = binary.LittleEndian.AppendUint16(out, uint16(len(s.PackDigests)))
	for _, d := range s.PackDigests {
		if len(d) > 0xFFFF {
			return nil, errors.New("git quasar: pack digest exceeds u16 limit")
		}
		out = binary.LittleEndian.AppendUint16(out, uint16(len(d)))
		out = append(out, d...)
	}
	return out, nil
}

// DecodeQuasarRefState decodes a binary QuasarRefState produced by EncodeQuasarRefState.
func DecodeQuasarRefState(raw []byte) (QuasarRefState, error) {
	if len(raw) < 1+2+8+2+2 {
		return QuasarRefState{}, errors.New("git quasar: truncated ref state")
	}
	if raw[0] != quasarRefStateVersion {
		return QuasarRefState{}, fmt.Errorf("git quasar: unsupported ref state version %d", raw[0])
	}
	pos := 1
	sha, pos, err := readU16String(raw, pos, "sha")
	if err != nil {
		return QuasarRefState{}, err
	}
	if len(raw) < pos+8 {
		return QuasarRefState{}, errors.New("git quasar: truncated updated_at")
	}
	updatedAt := int64(binary.LittleEndian.Uint64(raw[pos : pos+8]))
	pos += 8
	updatedBy, pos, err := readU16String(raw, pos, "updated_by")
	if err != nil {
		return QuasarRefState{}, err
	}
	if len(raw) < pos+2 {
		return QuasarRefState{}, errors.New("git quasar: truncated digest_count")
	}
	count := int(binary.LittleEndian.Uint16(raw[pos : pos+2]))
	pos += 2
	var digests []string
	if count > 0 {
		digests = make([]string, 0, count)
	}
	for i := 0; i < count; i++ {
		d, nextPos, err := readU16String(raw, pos, "digest")
		if err != nil {
			return QuasarRefState{}, err
		}
		pos = nextPos
		digests = append(digests, d)
	}
	return QuasarRefState{
		SHA:         sha,
		PackDigests: digests,
		UpdatedBy:   updatedBy,
		UpdatedAt:   updatedAt,
	}, nil
}

// QuasarRefStoreConfig configures QuasarRefStore over Quasar :9182 Pure-PQ ZAP
// (opcodes 0x40–0x45).
type QuasarRefStoreConfig struct {
	Endpoints []string
	Service   string
	TLSConfig *tls.Config
	Timeout   time.Duration
	Clock     func() time.Time
	Transport hanzodlease.LeaseTransport // optional custom transport for testing
}

// QuasarRefStore executes lock-free atomic ref compare-and-swap
// (old_sha -> new_sha) on /git/refs/<org>/<project>/<repo>/<ref> directly over
// Quasar :9182 Pure-PQ ZAP (0x40–0x45), eliminating single-leader hanzo-git-lease.
type QuasarRefStore struct {
	endpoints []string
	service   string
	transport hanzodlease.LeaseTransport
	clock     func() time.Time

	mu  sync.Mutex
	idx int
}

// NewQuasarRefStore constructs a fail-closed Pure-PQ ZAP QuasarRefStore.
func NewQuasarRefStore(cfg QuasarRefStoreConfig) (*QuasarRefStore, error) {
	eps := make([]string, 0, len(cfg.Endpoints))
	for _, raw := range cfg.Endpoints {
		ep := strings.TrimSpace(raw)
		if ep == "" {
			continue
		}
		lower := strings.ToLower(ep)
		switch {
		case strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://"):
			return nil, hanzodlease.ErrHTTPTransportForbidden
		case strings.HasPrefix(lower, "zap://"):
			return nil, hanzodlease.ErrPlainZAPForbidden
		case strings.HasPrefix(lower, "zap+pq://"):
			host := strings.TrimRight(ep[len("zap+pq://"):], "/")
			if host == "" {
				return nil, errors.New("git quasar: empty zap+pq:// endpoint")
			}
			eps = append(eps, ensurePort(host, quasarDefaultPort))
		case strings.HasPrefix(lower, "zap+purepq://"):
			host := strings.TrimRight(ep[len("zap+purepq://"):], "/")
			if host == "" {
				return nil, errors.New("git quasar: empty zap+purepq:// endpoint")
			}
			eps = append(eps, ensurePort(host, quasarDefaultPort))
		default:
			if strings.Contains(lower, "://") {
				return nil, fmt.Errorf("git quasar: unsupported endpoint scheme in %q", ep)
			}
			eps = append(eps, ensurePort(strings.TrimRight(ep, "/"), quasarDefaultPort))
		}
	}
	if len(eps) == 0 {
		return nil, errors.New("git quasar: at least one Quasar :9182 endpoint is required")
	}

	service := strings.TrimSpace(cfg.Service)
	if service == "" {
		service = "cloud-git"
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}

	if cfg.Transport != nil {
		return &QuasarRefStore{
			endpoints: eps,
			service:   service,
			transport: cfg.Transport,
			clock:     clock,
		}, nil
	}

	if cfg.TLSConfig == nil {
		return nil, kine.ErrPQConfigRequired
	}
	tlsCfg, err := hardenPurePQTLSConfig(cfg.TLSConfig, eps[0])
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultQuasarTimeout
	}
	tr, err := newQuasarRefZAPTransport(tlsCfg, timeout)
	if err != nil {
		return nil, err
	}
	return &QuasarRefStore{
		endpoints: eps,
		service:   service,
		transport: tr,
		clock:     clock,
	}, nil
}

func ensurePort(hostPort, defaultPort string) string {
	if _, _, err := net.SplitHostPort(hostPort); err == nil {
		return hostPort
	}
	return net.JoinHostPort(hostPort, defaultPort)
}

// Close releases the underlying persistent Pure-PQ ZAP node.
func (s *QuasarRefStore) Close() error {
	if s == nil || s.transport == nil {
		return nil
	}
	return s.transport.Close()
}

func (s *QuasarRefStore) orderedEndpoints() []string {
	s.mu.Lock()
	start := s.idx % len(s.endpoints)
	s.mu.Unlock()
	out := make([]string, len(s.endpoints))
	for i := range s.endpoints {
		out[i] = s.endpoints[(start+i)%len(s.endpoints)]
	}
	return out
}

func (s *QuasarRefStore) advanceEndpoint() {
	s.mu.Lock()
	s.idx = (s.idx + 1) % len(s.endpoints)
	s.mu.Unlock()
}

func (s *QuasarRefStore) call(ctx context.Context, op uint16, payload []byte) (hanzodlease.ZAPLeaseResponse, error) {
	var lastErr error
	for _, ep := range s.orderedEndpoints() {
		if ctx.Err() != nil {
			return hanzodlease.ZAPLeaseResponse{}, ctx.Err()
		}
		resp, err := s.transport.Call(ctx, ep, op, payload)
		if err != nil {
			lastErr = err
			s.advanceEndpoint()
			continue
		}
		if resp.ErrCode == hanzodlease.LeaseErrUnavailable {
			lastErr = fmt.Errorf("git quasar: %s unavailable: %s", ep, resp.Err)
			s.advanceEndpoint()
			continue
		}
		return resp, nil
	}
	if lastErr == nil {
		lastErr = lease.ErrQuorumLost
	}
	return hanzodlease.ZAPLeaseResponse{}, fmt.Errorf("%w: %v", lease.ErrQuorumLost, lastErr)
}

// Get reads the current ref record at /git/refs/<org>/<project>/<repo>/<ref>
// via Quasar ZAP opcode 0x40 -> 0x41.
func (s *QuasarRefStore) Get(ctx context.Context, org, project, repo, ref string) (QuasarRefRecord, error) {
	key, err := QuasarRefKey(org, project, repo, ref)
	if err != nil {
		return QuasarRefRecord{}, err
	}
	req, err := hanzodlease.EncodeLeaseGetReq(key)
	if err != nil {
		return QuasarRefRecord{}, err
	}
	resp, err := s.call(ctx, hanzodlease.ZAPOpLeaseGet, req)
	if err != nil {
		return QuasarRefRecord{}, err
	}
	if !resp.OK || resp.ErrCode != hanzodlease.LeaseErrOK {
		return QuasarRefRecord{}, fmt.Errorf("git quasar: get %s: code=%d (%s)", key, resp.ErrCode, resp.Err)
	}
	if !resp.Exists || len(resp.Value) == 0 {
		return QuasarRefRecord{Exists: false, ModRev: resp.ModRev}, nil
	}
	st, err := DecodeQuasarRefState(resp.Value)
	if err != nil {
		return QuasarRefRecord{}, fmt.Errorf("git quasar: decode %s: %w", key, err)
	}
	return QuasarRefRecord{Exists: true, ModRev: resp.ModRev, State: st}, nil
}

// CompareAndSwap atomically transitions /git/refs/<org>/<project>/<repo>/<ref>
// from oldSHA to newSHA over Quasar :9182 Pure-PQ ZAP (0x40/0x42/0x44).
//
// Create uses oldSHA == zeroOID (opcode 0x42 when absent, or 0x44 if a deleted
// tombstone exists). Update/delete verifies the current SHA matches oldSHA
// before submitting the ModRevision-fenced 0x44 CAS. Any mismatch or concurrent
// race fails closed with ErrRefCASConflict.
func (s *QuasarRefStore) CompareAndSwap(
	ctx context.Context,
	org, project, repo, ref string,
	oldSHA, newSHA string,
	packDigests []string,
	updatedBy string,
) (QuasarRefRecord, error) {
	key, err := QuasarRefKey(org, project, repo, ref)
	if err != nil {
		return QuasarRefRecord{}, err
	}
	if !validOID(oldSHA) || !validOID(newSHA) {
		return QuasarRefRecord{}, fmt.Errorf("%w: invalid object id (old=%q new=%q)", ErrInvalidRefKey, oldSHA, newSHA)
	}

	cur, err := s.Get(ctx, org, project, repo, ref)
	if err != nil {
		return QuasarRefRecord{}, err
	}

	nextState := QuasarRefState{
		SHA:         strings.ToLower(newSHA),
		PackDigests: append([]string(nil), packDigests...),
		UpdatedBy:   updatedBy,
		UpdatedAt:   s.clock().UTC().Unix(),
	}
	valBytes, err := EncodeQuasarRefState(nextState)
	if err != nil {
		return QuasarRefRecord{}, err
	}

	if !cur.Exists {
		if !isZero(oldSHA) {
			return QuasarRefRecord{}, fmt.Errorf("%w: %s does not exist (expected %s)", ErrRefCASConflict, ref, oldSHA)
		}
		if isZero(newSHA) {
			return QuasarRefRecord{}, fmt.Errorf("%w: cannot delete non-existent ref %s", ErrRefCASConflict, ref)
		}
		req, err := hanzodlease.EncodeLeaseCreateReq(key, s.service, valBytes)
		if err != nil {
			return QuasarRefRecord{}, err
		}
		resp, err := s.call(ctx, hanzodlease.ZAPOpLeaseCreate, req)
		if err != nil {
			return QuasarRefRecord{}, err
		}
		if resp.OK && resp.ErrCode == hanzodlease.LeaseErrOK {
			return QuasarRefRecord{Exists: true, ModRev: resp.ModRev, State: nextState}, nil
		}
		if resp.ErrCode == hanzodlease.LeaseErrConflict {
			return QuasarRefRecord{}, fmt.Errorf("%w: %s already created concurrently", ErrRefCASConflict, ref)
		}
		return QuasarRefRecord{}, fmt.Errorf("git quasar: create %s: code=%d (%s)", key, resp.ErrCode, resp.Err)
	}

	curSHA := cur.State.SHA
	if curSHA == "" {
		curSHA = zeroOID
	}
	if !strings.EqualFold(curSHA, oldSHA) {
		return QuasarRefRecord{}, fmt.Errorf("%w: %s current=%s expected=%s", ErrRefCASConflict, ref, curSHA, oldSHA)
	}

	req, err := hanzodlease.EncodeLeaseCASReq(key, cur.ModRev, s.service, valBytes)
	if err != nil {
		return QuasarRefRecord{}, err
	}
	resp, err := s.call(ctx, hanzodlease.ZAPOpLeaseCAS, req)
	if err != nil {
		return QuasarRefRecord{}, err
	}
	if resp.OK && resp.ErrCode == hanzodlease.LeaseErrOK {
		return QuasarRefRecord{Exists: true, ModRev: resp.ModRev, State: nextState}, nil
	}
	if resp.ErrCode == hanzodlease.LeaseErrConflict || resp.ErrCode == hanzodlease.LeaseErrStaleEpoch {
		return QuasarRefRecord{}, fmt.Errorf("%w: %s modified concurrently (rev=%d)", ErrRefCASConflict, ref, cur.ModRev)
	}
	return QuasarRefRecord{}, fmt.Errorf("git quasar: cas %s: code=%d (%s)", key, resp.ErrCode, resp.Err)
}

// ApplyUpdates commits each ref transition produced by ReceivePack atomically
// via Quasar CompareAndSwap after immutable S3 pack upload.
func (s *QuasarRefStore) ApplyUpdates(
	ctx context.Context,
	org, project, repo string,
	updates []RefUpdate,
	packDigests []string,
	updatedBy string,
) error {
	for _, u := range updates {
		if _, err := s.CompareAndSwap(ctx, org, project, repo, u.Ref, u.OldSHA, u.NewSHA, packDigests, updatedBy); err != nil {
			return err
		}
	}
	return nil
}

// ---- Pooled Pure-PQ ZAP Transport for Quasar :9182 (0x40–0x45) ----

var quasarRefClientSeq atomic.Uint64

type quasarRefZAPTransport struct {
	timeout time.Duration

	mu     sync.Mutex
	node   *zaplib.Node
	peers  map[string]string
	closed bool
}

func newQuasarRefZAPTransport(tlsCfg *tls.Config, timeout time.Duration) (*quasarRefZAPTransport, error) {
	cloned := tlsCfg.Clone()
	cloned.NextProtos = nil
	clientID := fmt.Sprintf("cloud-git-quasar-%d-%d", time.Now().UnixNano(), quasarRefClientSeq.Add(1))
	node := zaplib.NewNode(zaplib.NodeConfig{
		NodeID:      clientID,
		ServiceType: "_hanzo-git-quasar._tcp",
		Address:     "127.0.0.1:0",
		NoDiscovery: true,
		TLS:         cloned,
		Logger:      slog.New(slog.DiscardHandler),
	})
	if err := node.Start(); err != nil {
		return nil, fmt.Errorf("git quasar zap: start node: %w", err)
	}
	return &quasarRefZAPTransport{
		timeout: timeout,
		node:    node,
		peers:   make(map[string]string),
	}, nil
}

func (t *quasarRefZAPTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	node := t.node
	t.peers = nil
	t.mu.Unlock()
	if node != nil {
		node.Stop()
	}
	return nil
}

func (t *quasarRefZAPTransport) ensurePeer(ctx context.Context, addr string) (string, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return "", errors.New("git quasar zap: client closed")
	}
	if pid, ok := t.peers[addr]; ok && pid != "" {
		t.mu.Unlock()
		return pid, nil
	}
	node := t.node
	t.mu.Unlock()

	type dialRes struct {
		pid string
		err error
	}
	ch := make(chan dialRes, 1)
	go func() {
		pid, err := node.ConnectDirectID(addr)
		ch <- dialRes{pid: pid, err: err}
	}()

	dctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	select {
	case res := <-ch:
		if res.err != nil {
			return "", fmt.Errorf("git quasar zap: dial %s: %w", addr, res.err)
		}
		t.mu.Lock()
		if !t.closed {
			t.peers[addr] = res.pid
		}
		t.mu.Unlock()
		return res.pid, nil
	case <-dctx.Done():
		return "", fmt.Errorf("git quasar zap: dial %s: %w", addr, dctx.Err())
	}
}

func (t *quasarRefZAPTransport) dropPeer(addr string) {
	t.mu.Lock()
	delete(t.peers, addr)
	t.mu.Unlock()
}

func encodeQuasarRefZAPFrame(op uint16, payload []byte) (*zaplib.Message, error) {
	b := zaplib.GetBuilder()
	ob := b.StartObject(quasarRefZAPObjectSize)
	ob.SetBytes(quasarRefZAPField, payload)
	ob.FinishAsRoot()
	frame := b.FinishWithFlags(op << 8)
	owned := make([]byte, len(frame))
	copy(owned, frame)
	zaplib.PutBuilder(b)
	return zaplib.Parse(owned)
}

func decodeQuasarRefZAPFrame(msg *zaplib.Message) ([]byte, error) {
	if msg == nil {
		return nil, errors.New("git quasar zap: empty message")
	}
	raw := msg.Root().Bytes(quasarRefZAPField)
	if len(raw) == 0 {
		return nil, errors.New("git quasar zap: empty payload")
	}
	return raw, nil
}

func (t *quasarRefZAPTransport) Call(ctx context.Context, addr string, op uint16, payload []byte) (hanzodlease.ZAPLeaseResponse, error) {
	pid, err := t.ensurePeer(ctx, addr)
	if err != nil {
		return hanzodlease.ZAPLeaseResponse{}, err
	}
	reqMsg, err := encodeQuasarRefZAPFrame(op, payload)
	if err != nil {
		return hanzodlease.ZAPLeaseResponse{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()

	respMsg, err := t.node.Call(callCtx, pid, reqMsg)
	if err != nil {
		t.dropPeer(addr)
		return hanzodlease.ZAPLeaseResponse{}, fmt.Errorf("git quasar zap: call %s op=0x%02x: %w", addr, op, err)
	}
	defer respMsg.Release()

	raw, err := decodeQuasarRefZAPFrame(respMsg)
	if err != nil {
		return hanzodlease.ZAPLeaseResponse{}, err
	}
	return hanzodlease.DecodeLeaseResp(raw)
}
