// hanzo_vm.go — native hanzoai/vm (hanzo-container) zap-v1 binary wire client
// and sandbox runtime backend.
//
// Wire framing matches crates/hanzo-container/src/protocol.rs byte-for-byte:
//
//   16-byte big-endian header:
//     [0..4]   magic       = "ZAP\x01"
//     [4..6]   flags       = u16 BE (REQUEST=0x0001 | RESPONSE=0x0002 | ERROR=0x0004 | VSOCK=0x0008 | TCP=0x0010)
//     [6..8]   opcode      = u16 BE (1..=19)
//     [8..12]  request_id  = u32 BE
//     [12..16] payload_len = u32 BE (1..=4MiB)
//
//   Payload envelope:
//     [u8 proto_len]["zap-v1"]
//     [u8 transport_len]["zap+unix" | "zap+tcp" | "zap+vsock"]
//     [u32 BE body_len][canonical JSON body]
//
// Zero-config discovery prefers canonical /run/hanzo/vm.sock (zap+unix) and
// falls back to zt://vm (zap+tcp over Hanzo Zero Trust) when present. When
// neither is reachable, apps/sandbox falls back cleanly to the cluster runtime.

package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	zaptransport "zap-proto.io/go/transport"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

const (
	defaultHanzoVMSocket    = "/run/hanzo/vm.sock"
	defaultHanzoVMZTService = "vm"
	defaultHanzoVMStateDir  = "/var/lib/hanzo/vm/sandboxes"

	zapHeaderLen      = 16
	zapMaxFrameBytes  = 4 * 1024 * 1024
	zapWireProtocol   = "zap-v1"
	zapUnixTransport  = "zap+unix"
	zapTCPTransport   = "zap+tcp"
	zapVsockTransport = "zap+vsock"

	zapFlagRequest  uint16 = 0x0001
	zapFlagResponse uint16 = 0x0002
	zapFlagError    uint16 = 0x0004
	zapFlagVsock    uint16 = 0x0008
	zapFlagTCP      uint16 = 0x0010
	zapKnownFlags   uint16 = zapFlagRequest | zapFlagResponse | zapFlagError | zapFlagVsock | zapFlagTCP

	zapOpState        uint16 = 1
	zapOpCreate       uint16 = 2
	zapOpStart        uint16 = 3
	zapOpDelete       uint16 = 4
	zapOpPids         uint16 = 5
	zapOpPause        uint16 = 6
	zapOpResume       uint16 = 7
	zapOpCheckpoint   uint16 = 8
	zapOpKill         uint16 = 9
	zapOpExec         uint16 = 10
	zapOpResizePty    uint16 = 11
	zapOpCloseIO      uint16 = 12
	zapOpUpdate       uint16 = 13
	zapOpWait         uint16 = 14
	zapOpStats        uint16 = 15
	zapOpConnect      uint16 = 16
	zapOpShutdown     uint16 = 17
	zapOpRestore      uint16 = 18
	zapOpCapabilities uint16 = 19

	zapDialTimeout = 2 * time.Second
)

var zapMagic = [4]byte{'Z', 'A', 'P', 0x01}

type zapHeader struct {
	Magic      [4]byte
	Flags      uint16
	Opcode     uint16
	RequestID  uint32
	PayloadLen uint32
}

func validateZAPFlags(flags uint16) error {
	if flags&^zapKnownFlags != 0 {
		return fmt.Errorf("unknown ZAP frame flags 0x%04x", flags)
	}
	isReq := flags&zapFlagRequest != 0
	isResp := flags&zapFlagResponse != 0
	if isReq == isResp {
		return fmt.Errorf("invalid ZAP direction flags 0x%04x", flags)
	}
	if isReq && flags&zapFlagError != 0 {
		return fmt.Errorf("invalid ZAP flags 0x%04x: ERROR only valid on RESPONSE", flags)
	}
	if flags&zapFlagVsock != 0 && flags&zapFlagTCP != 0 {
		return fmt.Errorf("invalid ZAP flags 0x%04x: VSOCK and TCP flags are mutually exclusive", flags)
	}
	return nil
}

func transportFlagFor(transport string) (uint16, error) {
	switch transport {
	case zapUnixTransport:
		return 0, nil
	case zapVsockTransport:
		return zapFlagVsock, nil
	case zapTCPTransport:
		return zapFlagTCP, nil
	default:
		return 0, fmt.Errorf("unsupported ZAP transport %q", transport)
	}
}

func (h zapHeader) expectedTransport() string {
	if h.Flags&zapFlagVsock != 0 {
		return zapVsockTransport
	}
	if h.Flags&zapFlagTCP != 0 {
		return zapTCPTransport
	}
	return zapUnixTransport
}

func encodeZAPPayload(transport string, msg any) ([]byte, error) {
	if _, err := transportFlagFor(transport); err != nil {
		return nil, err
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("marshal ZAP body: %w", err)
	}
	total := 1 + len(zapWireProtocol) + 1 + len(transport) + 4 + len(body)
	if total > zapMaxFrameBytes {
		return nil, fmt.Errorf("ZAP payload %d exceeds max %d", total, zapMaxFrameBytes)
	}
	buf := make([]byte, 0, total)
	buf = append(buf, byte(len(zapWireProtocol)))
	buf = append(buf, zapWireProtocol...)
	buf = append(buf, byte(len(transport)))
	buf = append(buf, transport...)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(body)))
	buf = append(buf, lenBuf[:]...)
	buf = append(buf, body...)
	return buf, nil
}

func decodeZAPPayload(expectedTransport string, payload []byte) ([]byte, error) {
	if _, err := transportFlagFor(expectedTransport); err != nil {
		return nil, err
	}
	cur := 0
	if cur >= len(payload) {
		return nil, errors.New("truncated ZAP payload: missing wire_protocol length")
	}
	protoLen := int(payload[cur])
	cur++
	if cur+protoLen > len(payload) {
		return nil, errors.New("truncated ZAP payload: wire_protocol out of bounds")
	}
	protoBytes := payload[cur : cur+protoLen]
	if string(protoBytes) != zapWireProtocol {
		return nil, fmt.Errorf("unsupported ZAP wire_protocol %q (expected %q)", string(protoBytes), zapWireProtocol)
	}
	cur += protoLen

	if cur >= len(payload) {
		return nil, errors.New("truncated ZAP payload: missing transport length")
	}
	trLen := int(payload[cur])
	cur++
	if cur+trLen > len(payload) {
		return nil, errors.New("truncated ZAP payload: transport out of bounds")
	}
	trBytes := payload[cur : cur+trLen]
	if string(trBytes) != expectedTransport {
		return nil, fmt.Errorf("ZAP transport mismatch: got %q, expected %q", string(trBytes), expectedTransport)
	}
	cur += trLen

	if cur+4 > len(payload) {
		return nil, errors.New("truncated ZAP payload: missing body length")
	}
	bodyLen := int(binary.BigEndian.Uint32(payload[cur : cur+4]))
	cur += 4
	if cur+bodyLen != len(payload) {
		return nil, fmt.Errorf("ZAP body length mismatch: header=%d actual=%d", bodyLen, len(payload)-cur)
	}
	return payload[cur : cur+bodyLen], nil
}

const (
	vmFramePoolMaxCap = 64 * 1024
	vmMaxIdleConns    = 8
	vmIdleConnTTL     = 30 * time.Second
)

var (
	vmFrameBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, 2048)
			return &b
		},
	}
	vmHeaderBufPool = sync.Pool{
		New: func() any { return new([zapHeaderLen]byte) },
	}
)

func appendZAPFrameBody(dst []byte, flags, opcode uint16, reqID uint32, transport string, body []byte) (zapHeader, []byte, error) {
	tFlag, err := transportFlagFor(transport)
	if err != nil {
		return zapHeader{}, dst, err
	}
	fullFlags := flags | tFlag
	if err := validateZAPFlags(fullFlags); err != nil {
		return zapHeader{}, dst, err
	}
	if opcode < zapOpState || opcode > zapOpCapabilities {
		return zapHeader{}, dst, fmt.Errorf("unknown ZAP opcode %d", opcode)
	}
	payloadLen := 1 + len(zapWireProtocol) + 1 + len(transport) + 4 + len(body)
	if payloadLen > zapMaxFrameBytes {
		return zapHeader{}, dst, fmt.Errorf("ZAP payload %d exceeds max %d", payloadLen, zapMaxFrameBytes)
	}
	hdr := zapHeader{
		Magic:      zapMagic,
		Flags:      fullFlags,
		Opcode:     opcode,
		RequestID:  reqID,
		PayloadLen: uint32(payloadLen),
	}
	start := len(dst)
	dst = append(dst,
		hdr.Magic[0], hdr.Magic[1], hdr.Magic[2], hdr.Magic[3],
		byte(hdr.Flags>>8), byte(hdr.Flags),
		byte(hdr.Opcode>>8), byte(hdr.Opcode),
		byte(hdr.RequestID>>24), byte(hdr.RequestID>>16), byte(hdr.RequestID>>8), byte(hdr.RequestID),
		byte(hdr.PayloadLen>>24), byte(hdr.PayloadLen>>16), byte(hdr.PayloadLen>>8), byte(hdr.PayloadLen),
	)
	dst = append(dst, byte(len(zapWireProtocol)))
	dst = append(dst, zapWireProtocol...)
	dst = append(dst, byte(len(transport)))
	dst = append(dst, transport...)
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(body)))
	dst = append(dst, body...)
	return hdr, dst[start:], nil
}

func appendZAPFrame(dst []byte, flags, opcode uint16, reqID uint32, transport string, msg any) (zapHeader, []byte, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return zapHeader{}, dst, fmt.Errorf("marshal ZAP body: %w", err)
	}
	return appendZAPFrameBody(dst, flags, opcode, reqID, transport, body)
}

func appendZAPRequestFrame(dst []byte, opcode uint16, reqID uint32, transport, method string, params any) (zapHeader, []byte, error) {
	tFlag, err := transportFlagFor(transport)
	if err != nil {
		return zapHeader{}, dst, err
	}
	fullFlags := zapFlagRequest | tFlag
	if err := validateZAPFlags(fullFlags); err != nil {
		return zapHeader{}, dst, err
	}
	if opcode < zapOpState || opcode > zapOpCapabilities {
		return zapHeader{}, dst, fmt.Errorf("unknown ZAP opcode %d", opcode)
	}
	var paramsJSON []byte
	if params != nil {
		paramsJSON, err = json.Marshal(params)
		if err != nil {
			return zapHeader{}, dst, fmt.Errorf("marshal ZAP params: %w", err)
		}
	}
	// Exact body size for {"method":"<method>"} or {"method":"<method>","params":<paramsJSON>}
	// (all hanzo-vm method names are ASCII identifiers without quotes/backslashes).
	bodyLen := len(`{"method":""}`) + len(method)
	if len(paramsJSON) > 0 {
		bodyLen += len(`,"params":`) + len(paramsJSON)
	}
	payloadLen := 1 + len(zapWireProtocol) + 1 + len(transport) + 4 + bodyLen
	if payloadLen > zapMaxFrameBytes {
		return zapHeader{}, dst, fmt.Errorf("ZAP payload %d exceeds max %d", payloadLen, zapMaxFrameBytes)
	}
	hdr := zapHeader{
		Magic:      zapMagic,
		Flags:      fullFlags,
		Opcode:     opcode,
		RequestID:  reqID,
		PayloadLen: uint32(payloadLen),
	}
	start := len(dst)
	dst = append(dst,
		hdr.Magic[0], hdr.Magic[1], hdr.Magic[2], hdr.Magic[3],
		byte(hdr.Flags>>8), byte(hdr.Flags),
		byte(hdr.Opcode>>8), byte(hdr.Opcode),
		byte(hdr.RequestID>>24), byte(hdr.RequestID>>16), byte(hdr.RequestID>>8), byte(hdr.RequestID),
		byte(hdr.PayloadLen>>24), byte(hdr.PayloadLen>>16), byte(hdr.PayloadLen>>8), byte(hdr.PayloadLen),
	)
	dst = append(dst, byte(len(zapWireProtocol)))
	dst = append(dst, zapWireProtocol...)
	dst = append(dst, byte(len(transport)))
	dst = append(dst, transport...)
	dst = binary.BigEndian.AppendUint32(dst, uint32(bodyLen))
	dst = append(dst, `{"method":"`...)
	dst = append(dst, method...)
	if len(paramsJSON) > 0 {
		dst = append(dst, `","params":`...)
		dst = append(dst, paramsJSON...)
		dst = append(dst, '}')
	} else {
		dst = append(dst, `"}`...)
	}
	return hdr, dst[start:], nil
}

func writeZAPRequestFrame(w io.Writer, opcode uint16, reqID uint32, transport, method string, params any) (zapHeader, error) {
	bp := vmFrameBufPool.Get().(*[]byte)
	hdr, frame, err := appendZAPRequestFrame((*bp)[:0], opcode, reqID, transport, method, params)
	if err != nil {
		if cap(frame) <= vmFramePoolMaxCap {
			*bp = frame[:0]
			vmFrameBufPool.Put(bp)
		}
		return zapHeader{}, err
	}
	_, werr := w.Write(frame)
	if cap(frame) <= vmFramePoolMaxCap {
		*bp = frame[:0]
		vmFrameBufPool.Put(bp)
	}
	if werr != nil {
		return zapHeader{}, werr
	}
	return hdr, nil
}

func writeZAPFrame(w io.Writer, flags, opcode uint16, reqID uint32, transport string, msg any) (zapHeader, error) {
	bp := vmFrameBufPool.Get().(*[]byte)
	hdr, frame, err := appendZAPFrame((*bp)[:0], flags, opcode, reqID, transport, msg)
	if err != nil {
		if cap(frame) <= vmFramePoolMaxCap {
			*bp = frame[:0]
			vmFrameBufPool.Put(bp)
		}
		return zapHeader{}, err
	}
	_, werr := w.Write(frame)
	if cap(frame) <= vmFramePoolMaxCap {
		*bp = frame[:0]
		vmFrameBufPool.Put(bp)
	}
	if werr != nil {
		return zapHeader{}, werr
	}
	return hdr, nil
}

func parseZAPHeader(raw []byte, expectedTransport string) (zapHeader, error) {
	var hdr zapHeader
	copy(hdr.Magic[:], raw[0:4])
	if hdr.Magic != zapMagic {
		return zapHeader{}, fmt.Errorf("invalid ZAP frame magic %x: expected ZAP\\x01", hdr.Magic)
	}
	hdr.Flags = binary.BigEndian.Uint16(raw[4:6])
	if err := validateZAPFlags(hdr.Flags); err != nil {
		return zapHeader{}, err
	}
	hdr.Opcode = binary.BigEndian.Uint16(raw[6:8])
	if hdr.Opcode < zapOpState || hdr.Opcode > zapOpCapabilities {
		return zapHeader{}, fmt.Errorf("unknown ZAP opcode %d", hdr.Opcode)
	}
	hdr.RequestID = binary.BigEndian.Uint32(raw[8:12])
	hdr.PayloadLen = binary.BigEndian.Uint32(raw[12:16])
	if hdr.PayloadLen == 0 || hdr.PayloadLen > zapMaxFrameBytes {
		return zapHeader{}, fmt.Errorf("ZAP payload_len %d out of bounds", hdr.PayloadLen)
	}
	if tr := hdr.expectedTransport(); tr != expectedTransport {
		return zapHeader{}, fmt.Errorf("ZAP header transport %q does not match expected %q", tr, expectedTransport)
	}
	return hdr, nil
}

// readZAPFrameInto reads one zap-v1 frame into dst (growing only when needed)
// and returns the parsed header, the JSON body subslice aliasing buf, and buf
// for pooling. Zero heap allocations once dst is warm.
func readZAPFrameInto(r io.Reader, expectedTransport string, dst []byte) (zapHeader, []byte, []byte, error) {
	if cap(dst) < zapHeaderLen {
		dst = make([]byte, zapHeaderLen, 2048)
	}
	raw := dst[:zapHeaderLen]
	if _, err := io.ReadFull(r, raw); err != nil {
		return zapHeader{}, nil, dst, err
	}
	hdr, err := parseZAPHeader(raw, expectedTransport)
	if err != nil {
		return zapHeader{}, nil, dst, err
	}
	n := int(hdr.PayloadLen)
	if cap(dst) < n {
		dst = make([]byte, n)
	}
	payload := dst[:n]
	if _, err := io.ReadFull(r, payload); err != nil {
		return zapHeader{}, nil, dst, err
	}
	body, err := decodeZAPPayload(expectedTransport, payload)
	if err != nil {
		return zapHeader{}, nil, dst, err
	}
	return hdr, body, dst, nil
}

func readZAPFrame(r io.Reader, expectedTransport string) (zapHeader, []byte, error) {
	raw := vmHeaderBufPool.Get().(*[zapHeaderLen]byte)
	_, err := io.ReadFull(r, raw[:])
	if err != nil {
		vmHeaderBufPool.Put(raw)
		return zapHeader{}, nil, err
	}
	hdr, err := parseZAPHeader(raw[:], expectedTransport)
	vmHeaderBufPool.Put(raw)
	if err != nil {
		return zapHeader{}, nil, err
	}
	payload := make([]byte, hdr.PayloadLen)
	if _, err := io.ReadFull(r, payload); err != nil {
		return zapHeader{}, nil, err
	}
	body, err := decodeZAPPayload(expectedTransport, payload)
	if err != nil {
		return zapHeader{}, nil, err
	}
	return hdr, body, nil
}

// ---------------------------------------------------------------------------
// Wire DTOs matching crates/hanzo-container/src/{protocol,runtime,capabilities}.rs
// ---------------------------------------------------------------------------

// VMStdioSpec carries stdio file/FIFO paths for hanzo-container Create/Exec.
type VMStdioSpec struct {
	Stdin    string `json:"stdin,omitempty"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	Terminal bool   `json:"terminal,omitempty"`
}

// VMCreateParams matches hanzo_container::CreateParams.
type VMCreateParams struct {
	ID                    string      `json:"id"`
	Bundle                string      `json:"bundle"`
	Stdio                 VMStdioSpec `json:"stdio"`
	RestoreSnapshotDir    string      `json:"restore_snapshot_dir,omitempty"`
	RestoreCheckpointPath string      `json:"restore_checkpoint_path,omitempty"`
	SealingKey            string      `json:"sealing_key,omitempty"`
}

// VMExecParams matches hanzo_container::ExecParams.
type VMExecParams struct {
	ContainerID string            `json:"container_id"`
	ExecID      string            `json:"exec_id"`
	Args        []string          `json:"args"`
	Env         map[string]string `json:"env,omitempty"`
	Cwd         string            `json:"cwd,omitempty"`
	Stdio       VMStdioSpec       `json:"stdio"`
}

// VMCheckpointParams matches hanzo_container::CheckpointParams.
type VMCheckpointParams struct {
	ID            string `json:"id"`
	CheckpointDir string `json:"checkpoint_dir"`
	Owner         string `json:"owner,omitempty"`
	SealingKey    string `json:"sealing_key,omitempty"`
	IncludeMemory bool   `json:"include_memory"`
}

// VMRestoreParams matches hanzo_container::RestoreParams.
type VMRestoreParams struct {
	ID            string `json:"id"`
	CheckpointDir string `json:"checkpoint_dir"`
	Owner         string `json:"owner,omitempty"`
	SealingKey    string `json:"sealing_key,omitempty"`
}

// VMCheckpointReceipt matches hanzo_container::CheckpointReceipt.
type VMCheckpointReceipt struct {
	SandboxID          string `json:"sandbox_id"`
	Generation         uint64 `json:"generation"`
	Round              uint64 `json:"round"`
	Kind               string `json:"kind"`
	ManifestDigest     string `json:"manifest_digest"`
	DiskRoot           string `json:"disk_root"`
	SealedManifestPath string `json:"sealed_manifest_path"`
	MemorySnapshotDir  string `json:"memory_snapshot_dir,omitempty"`
}

// VMRestoreResult matches TaskRpcResult::Restored.
type VMRestoreResult struct {
	WorkloadID string `json:"workload_id"`
	Generation uint64 `json:"generation"`
	Round      uint64 `json:"round"`
}

// VMExitOutcome matches hanzo_container::ExitOutcome.
type VMExitOutcome struct {
	PID            uint32 `json:"pid"`
	ExitStatus     uint32 `json:"exit_status"`
	ExitedAtUnixNS uint64 `json:"exited_at_unix_ns"`
}

// VMTaskState matches hanzo_container::TaskState.
type VMTaskState struct {
	ID             string `json:"id"`
	Bundle         string `json:"bundle"`
	PID            uint32 `json:"pid"`
	Status         string `json:"status"`
	ExitStatus     uint32 `json:"exit_status"`
	ExitedAtUnixNS uint64 `json:"exited_at_unix_ns"`
	ExecID         string `json:"exec_id"`
	SandboxID      string `json:"sandbox_id"`
	VMMBackend     string `json:"vmm_backend"`
	LaunchDigest   string `json:"launch_digest"`
}

// VMCapabilities matches hanzo_container::RuntimeCapabilities.
type VMCapabilities struct {
	Runtime                 string   `json:"runtime"`
	Version                 string   `json:"version"`
	RuntimeType             string   `json:"runtime_type"`
	OS                      string   `json:"os"`
	Arch                    string   `json:"arch"`
	VMMBackend              string   `json:"vmm_backend"`
	VirtualizationSupported bool     `json:"virtualization_supported"`
	ExclusiveGuestCID       bool     `json:"exclusive_guest_cid"`
	GuestAuth               bool     `json:"guest_auth"`
	Protocol                string   `json:"protocol"`
	Transport               string   `json:"transport"`
	GuestTransport          string   `json:"guest_transport"`
	Profiles                []string `json:"profiles"`
}

type zapRPCRequest struct {
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type zapRPCResult struct {
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data,omitempty"`
}

type zapRPCResponse struct {
	Code   string        `json:"code"`
	Error  string        `json:"error,omitempty"`
	Result *zapRPCResult `json:"result,omitempty"`
}

// VMRPCError represents a structured non-OK RpcCode from hanzo-container.
type VMRPCError struct {
	Code    string
	Message string
}

func (e *VMRPCError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("hanzo-vm [%s]: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("hanzo-vm [%s]", e.Code)
}

func isVMNotFound(err error) bool {
	var re *VMRPCError
	return errors.As(err, &re) && re.Code == "NOT_FOUND"
}

// ---------------------------------------------------------------------------
// HanzoVMClient: native zap-v1 client driving hanzo-container directly
// ---------------------------------------------------------------------------

type vmIdleConn struct {
	conn      net.Conn
	br        *bufio.Reader
	transport string
	idleSince time.Time
}

// HanzoVMClient speaks the native zap-v1 binary protocol to hanzo-container
// over zap+unix (/run/hanzo/vm.sock) or zap+tcp (zt://vm).
type HanzoVMClient struct {
	dial     func(ctx context.Context) (net.Conn, string, error)
	stateDir string
	nextID   atomic.Uint32

	mu         sync.Mutex
	pingCached time.Time
	pingOK     bool

	idleMu sync.Mutex
	idle   []vmIdleConn
}

// Close closes all idle connections pooled by this client.
func (c *HanzoVMClient) Close() error {
	if c == nil {
		return nil
	}
	c.idleMu.Lock()
	conns := c.idle
	c.idle = nil
	c.idleMu.Unlock()
	for _, ic := range conns {
		_ = ic.conn.Close()
	}
	return nil
}

func (c *HanzoVMClient) acquireConn(ctx context.Context) (net.Conn, *bufio.Reader, string, bool, error) {
	now := time.Now()
	c.idleMu.Lock()
	for len(c.idle) > 0 {
		last := len(c.idle) - 1
		ic := c.idle[last]
		c.idle[last] = vmIdleConn{}
		c.idle = c.idle[:last]
		if now.Sub(ic.idleSince) > vmIdleConnTTL {
			_ = ic.conn.Close()
			continue
		}
		c.idleMu.Unlock()
		return ic.conn, ic.br, ic.transport, true, nil
	}
	c.idleMu.Unlock()

	dialCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, zapDialTimeout)
		defer cancel()
	}
	conn, transport, err := c.dial(dialCtx)
	if err != nil {
		return nil, nil, "", false, fmt.Errorf("dial hanzo-vm: %w", err)
	}
	return conn, bufio.NewReaderSize(conn, 4096), transport, false, nil
}

func (c *HanzoVMClient) releaseConn(conn net.Conn, br *bufio.Reader, transport string) {
	_ = conn.SetDeadline(time.Time{})
	c.idleMu.Lock()
	if len(c.idle) >= vmMaxIdleConns {
		c.idleMu.Unlock()
		_ = conn.Close()
		return
	}
	c.idle = append(c.idle, vmIdleConn{
		conn:      conn,
		br:        br,
		transport: transport,
		idleSince: time.Now(),
	})
	c.idleMu.Unlock()
}

func isVMStaleConnErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
}

func isVMIdempotentOp(opcode uint16) bool {
	switch opcode {
	case zapOpCapabilities, zapOpState, zapOpPids, zapOpStats:
		return true
	}
	return false
}

// NewHanzoVMUnixClient builds a client targeting a zap+unix:// socket path.
func NewHanzoVMUnixClient(socketPath, stateDir string) *HanzoVMClient {
	if stateDir == "" {
		stateDir = defaultHanzoVMStateDir
	}
	return &HanzoVMClient{
		stateDir: stateDir,
		dial: func(ctx context.Context) (net.Conn, string, error) {
			var d net.Dialer
			c, err := d.DialContext(ctx, "unix", socketPath)
			if err != nil {
				return nil, "", err
			}
			return c, zapUnixTransport, nil
		},
	}
}

// NewHanzoVMTCPClient builds a client targeting a remote zap+tcp:// host:port
// (or zt://<service>) endpoint over strict Pure-PQ mTLS 1.3 (MLKEM1024 +
// ML-DSA-65), auto-loading the bundle from HANZO_ZAP_TLS_* / HANZO_PQ_TLS_DIR
// / /etc/hanzo/pq-zap-tls. Plaintext, classical, and hybrid TLS connections
// are rejected fail-closed.
func NewHanzoVMTCPClient(addr, stateDir string) *HanzoVMClient {
	return NewHanzoVMTCPClientWithTLS(addr, stateDir, nil)
}

// NewHanzoVMTCPClientWithTLS builds a remote zap+tcp:// (or zt://<service>)
// client hardened to strict Pure-PQ mTLS 1.3 (MLKEM1024 + ML-DSA-65). When
// baseTLS is nil, the canonical Pure-PQ bundle is auto-loaded from
// HANZO_ZAP_TLS_* / HANZO_PQ_TLS_DIR / /etc/hanzo/pq-zap-tls.
func NewHanzoVMTCPClientWithTLS(addr, stateDir string, baseTLS *tls.Config) *HanzoVMClient {
	if stateDir == "" {
		stateDir = defaultHanzoVMStateDir
	}
	if svc, ok := cloudzt.ServiceName(addr); ok {
		return newHanzoVMZTClient(svc, stateDir, cloudzt.DialContext, baseTLS)
	}
	dialHost := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		dialHost = h
	}
	tlsCache := newPQTLSResolverCache(dialHost, baseTLS)
	return &HanzoVMClient{
		stateDir: stateDir,
		dial: func(ctx context.Context) (net.Conn, string, error) {
			var d net.Dialer
			raw, err := d.DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, "", err
			}
			if tc, ok := raw.(*net.TCPConn); ok {
				_ = tc.SetNoDelay(true)
			}
			conn, err := wrapHanzoVMPQTLSWithResolver(ctx, raw, tlsCache)
			if err != nil {
				return nil, "", err
			}
			return conn, zapTCPTransport, nil
		},
	}
}

func newHanzoVMZTClient(service, stateDir string, ztDial func(context.Context, string) (net.Conn, error), baseTLS *tls.Config) *HanzoVMClient {
	if stateDir == "" {
		stateDir = defaultHanzoVMStateDir
	}
	if ztDial == nil {
		ztDial = cloudzt.DialContext
	}
	tlsCache := newPQTLSResolverCache(service, baseTLS)
	return &HanzoVMClient{
		stateDir: stateDir,
		dial: func(ctx context.Context) (net.Conn, string, error) {
			raw, err := ztDial(ctx, service)
			if err != nil {
				return nil, "", err
			}
			if tc, ok := raw.(*net.TCPConn); ok {
				_ = tc.SetNoDelay(true)
			}
			conn, err := wrapHanzoVMPQTLSWithResolver(ctx, raw, tlsCache)
			if err != nil {
				return nil, "", err
			}
			return conn, zapTCPTransport, nil
		},
	}
}

type pqTLSResolverCache struct {
	dialHost string
	override *tls.Config

	mu  sync.Mutex
	cfg *tls.Config
}

func newPQTLSResolverCache(dialHost string, override *tls.Config) *pqTLSResolverCache {
	return &pqTLSResolverCache{dialHost: dialHost, override: override}
}

func (r *pqTLSResolverCache) get() (*tls.Config, error) {
	r.mu.Lock()
	if r.cfg != nil {
		cfg := r.cfg
		r.mu.Unlock()
		return cfg, nil
	}
	r.mu.Unlock()

	cfg, err := resolveHanzoVMPQTLS(r.dialHost, r.override)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.cfg == nil {
		r.cfg = cfg
	} else {
		cfg = r.cfg
	}
	r.mu.Unlock()
	return cfg, nil
}

// resolveHanzoVMPQTLS resolves and hardens a strict Pure-PQ mTLS 1.3 client
// configuration (TLS 1.3 + MLKEM1024 + FIPS 204 ML-DSA-65 client & CA certs).
// Fails closed with zaptransport.ErrPurePQRequired if no valid Pure-PQ bundle
// is configured or if any classical/hybrid material is supplied.
func resolveHanzoVMPQTLS(dialHost string, override *tls.Config) (*tls.Config, error) {
	if override != nil {
		if override.RootCAs == nil {
			return nil, fmt.Errorf("%w: hanzo-vm remote TCP requires Pure-PQ RootCAs", zaptransport.ErrPurePQRequired)
		}
		if len(override.Certificates) == 0 && override.GetClientCertificate == nil {
			return nil, fmt.Errorf("%w: hanzo-vm remote TCP requires a Pure-PQ ML-DSA client certificate for mTLS", zaptransport.ErrPurePQRequired)
		}
		for i := range override.Certificates {
			if err := verifyHanzoVMPQCert(&override.Certificates[i]); err != nil {
				return nil, err
			}
		}
		cfg := zaptransport.PurePQTLSConfig(override)
		cfg.MaxVersion = tls.VersionTLS13
		cfg.SessionTicketsDisabled = true
		if cfg.ServerName == "" && dialHost != "" {
			if len(cfg.Certificates) > 0 {
				cfg.ServerName = hanzoVMServerName(dialHost, cfg.Certificates[0])
			} else {
				cfg.ServerName = dialHost
			}
		}
		return cfg, nil
	}

	resolved, err := cloudzt.ResolvePQTLSFiles(cloudzt.PQTLSFiles{})
	if err != nil {
		return nil, fmt.Errorf("%w: hanzo-vm %v", zaptransport.ErrPurePQRequired, err)
	}
	if resolved.CertFile == "" || resolved.KeyFile == "" || resolved.CAFile == "" {
		return nil, fmt.Errorf(
			"%w: hanzo-vm remote TCP requires Pure-PQ mTLS 1.3 bundle in %s (cert=%t key=%t ca=%t)",
			zaptransport.ErrPurePQRequired,
			cloudzt.DefaultPQTLSPath,
			resolved.CertFile != "",
			resolved.KeyFile != "",
			resolved.CAFile != "",
		)
	}
	cfg, err := zaptransport.LoadPQTLS(zaptransport.PQTLSFiles{
		CertFile:   resolved.CertFile,
		KeyFile:    resolved.KeyFile,
		CAFile:     resolved.CAFile,
		ServerName: resolved.ServerName,
	})
	if err != nil {
		return nil, err
	}
	cfg.MaxVersion = tls.VersionTLS13
	cfg.SessionTicketsDisabled = true
	if resolved.ServerName == "" && dialHost != "" && len(cfg.Certificates) > 0 {
		cfg.ServerName = hanzoVMServerName(dialHost, cfg.Certificates[0])
	}
	return cfg, nil
}

func hanzoVMServerName(dialHost string, clientCert tls.Certificate) string {
	sn := cloudzt.MeshServerName(dialHost, clientCert)
	if ip := net.ParseIP(sn); ip != nil && len(clientCert.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(clientCert.Certificate[0]); err == nil && leaf.Subject.CommonName == cloudzt.MeshInternalSNI {
			hasIP := false
			for _, certIP := range leaf.IPAddresses {
				if certIP.Equal(ip) {
					hasIP = true
					break
				}
			}
			if !hasIP {
				return cloudzt.MeshInternalSNI
			}
		}
	}
	return sn
}

func verifyHanzoVMPQCert(cert *tls.Certificate) error {
	if cert == nil {
		return fmt.Errorf("%w: hanzo-vm nil client certificate", zaptransport.ErrPurePQRequired)
	}
	if len(cert.Certificate) > 0 {
		for i, der := range cert.Certificate {
			parsed, err := x509.ParseCertificate(der)
			if err != nil {
				return fmt.Errorf("%w: hanzo-vm parse client cert[%d]: %v", zaptransport.ErrPurePQRequired, i, err)
			}
			if !zaptransport.IsPQCert(parsed) {
				return fmt.Errorf("%w: hanzo-vm client cert[%d] uses %v/%v, want ML-DSA",
					zaptransport.ErrPurePQRequired, i, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
			}
		}
		return nil
	}
	if cert.Leaf != nil {
		if !zaptransport.IsPQCert(cert.Leaf) {
			return fmt.Errorf("%w: hanzo-vm client leaf cert uses %v/%v, want ML-DSA",
				zaptransport.ErrPurePQRequired, cert.Leaf.PublicKeyAlgorithm, cert.Leaf.SignatureAlgorithm)
		}
		return nil
	}
	return fmt.Errorf("%w: hanzo-vm empty client certificate", zaptransport.ErrPurePQRequired)
}

func wrapHanzoVMPQTLS(ctx context.Context, raw net.Conn, dialHost string, baseTLS *tls.Config) (net.Conn, error) {
	tlsCfg, err := resolveHanzoVMPQTLS(dialHost, baseTLS)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return handshakeHanzoVMPQTLS(ctx, raw, tlsCfg)
}

func wrapHanzoVMPQTLSWithResolver(ctx context.Context, raw net.Conn, cache *pqTLSResolverCache) (net.Conn, error) {
	tlsCfg, err := cache.get()
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return handshakeHanzoVMPQTLS(ctx, raw, tlsCfg)
}

func handshakeHanzoVMPQTLS(ctx context.Context, raw net.Conn, tlsCfg *tls.Config) (net.Conn, error) {
	tlsConn := tls.Client(raw, tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("hanzo-vm pure-pq mTLS handshake: %w", err)
	}
	st := tlsConn.ConnectionState()
	if err := zaptransport.VerifyPurePQTLSState(&st); err != nil {
		_ = tlsConn.Close()
		return nil, fmt.Errorf("hanzo-vm pure-pq mTLS verify: %w", err)
	}
	return tlsConn, nil
}

// probeHanzoVM performs fast zero-config discovery of a native hanzo-vm daemon:
//  1. Canonical Unix socket /run/hanzo/vm.sock (zap+unix)
//  2. Canonical Zero Trust fabric service zt://vm (zap+tcp over strict Pure-PQ
//     mTLS 1.3 via sdk/zt + zaptransport.PurePQTLSConfig) when ZT is enrolled
//
// Returns nil without blocking when neither endpoint is present on this host,
// allowing seamless fallback to the cluster runtime.
func probeHanzoVM() *HanzoVMClient {
	sock := strings.TrimSpace(os.Getenv("HANZO_VM_SOCKET"))
	if strings.EqualFold(sock, "none") || sock == "-" {
		return nil
	}
	if sock == "" {
		sock = defaultHanzoVMSocket
	}
	if fi, err := os.Stat(sock); err == nil && fi.Mode()&os.ModeSocket != 0 {
		return NewHanzoVMUnixClient(sock, defaultHanzoVMStateDir)
	}
	// Check Zero Trust fabric only if a local ZT dialer can reach zt://vm cleanly.
	if os.Getenv("HANZO_ZT_IDENTITY") != "" || os.Getenv("ZT_IDENTITY") != "" {
		return newHanzoVMZTClient(defaultHanzoVMZTService, defaultHanzoVMStateDir, cloudzt.DialContext, nil)
	}
	return nil
}

type vmIDParams struct {
	ID string `json:"id"`
}

type vmIDExecParams struct {
	ID     string `json:"id"`
	ExecID string `json:"exec_id"`
}

type vmKillParams struct {
	ID     string `json:"id"`
	ExecID string `json:"exec_id"`
	Signal uint32 `json:"signal"`
	All    bool   `json:"all"`
}

type vmPIDOut struct {
	PID uint32 `json:"pid"`
}

type zapRPCResultInto[T any] struct {
	Kind string `json:"kind"`
	Data *T     `json:"data,omitempty"`
}

type zapRPCResponseInto[T any] struct {
	Code   string              `json:"code"`
	Error  string              `json:"error,omitempty"`
	Result zapRPCResultInto[T] `json:"result"`
}

type zapRPCVoidResponse struct {
	Code  string `json:"code"`
	Error string `json:"error,omitempty"`
}

func (c *HanzoVMClient) roundtrip(ctx context.Context, opcode uint16, method string, params any, decode func(respHdr zapHeader, body []byte) error) error {
	if c == nil || c.dial == nil {
		return errors.New("hanzo-vm client not configured")
	}

	for attempt := range 2 {
		conn, br, transport, fromPool, err := c.acquireConn(ctx)
		if err != nil {
			return err
		}

		if dl, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(dl)
		} else {
			_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
		}

		reqID := c.nextID.Add(1)
		if reqID == 0 {
			reqID = c.nextID.Add(1)
		}
		hdr, err := writeZAPRequestFrame(conn, opcode, reqID, transport, method, params)
		if err != nil {
			_ = conn.Close()
			if attempt == 0 && fromPool && isVMStaleConnErr(err) {
				continue
			}
			return fmt.Errorf("write ZAP %s frame: %w", method, err)
		}

		rbp := vmFrameBufPool.Get().(*[]byte)
		respHdr, body, rbuf, err := readZAPFrameInto(br, transport, *rbp)
		if err != nil {
			if cap(rbuf) <= vmFramePoolMaxCap {
				*rbp = rbuf[:0]
				vmFrameBufPool.Put(rbp)
			}
			_ = conn.Close()
			if attempt == 0 && fromPool && isVMIdempotentOp(opcode) && isVMStaleConnErr(err) {
				continue
			}
			return fmt.Errorf("read ZAP %s reply: %w", method, err)
		}
		if respHdr.Flags&zapFlagResponse == 0 {
			if cap(rbuf) <= vmFramePoolMaxCap {
				*rbp = rbuf[:0]
				vmFrameBufPool.Put(rbp)
			}
			_ = conn.Close()
			return fmt.Errorf("expected ZAP RESPONSE frame for %s, got flags 0x%04x", method, respHdr.Flags)
		}
		if respHdr.RequestID != hdr.RequestID {
			if cap(rbuf) <= vmFramePoolMaxCap {
				*rbp = rbuf[:0]
				vmFrameBufPool.Put(rbp)
			}
			_ = conn.Close()
			return fmt.Errorf("ZAP request_id mismatch: got %d, want %d", respHdr.RequestID, hdr.RequestID)
		}
		if respHdr.Opcode != hdr.Opcode {
			if cap(rbuf) <= vmFramePoolMaxCap {
				*rbp = rbuf[:0]
				vmFrameBufPool.Put(rbp)
			}
			_ = conn.Close()
			return fmt.Errorf("ZAP opcode mismatch: got %d, want %d", respHdr.Opcode, hdr.Opcode)
		}

		// Connection framing is cleanly aligned; return to idle pool if context is still live.
		if ctx.Err() == nil {
			c.releaseConn(conn, br, transport)
		} else {
			_ = conn.Close()
		}

		derr := decode(respHdr, body)
		if cap(rbuf) <= vmFramePoolMaxCap {
			*rbp = rbuf[:0]
			vmFrameBufPool.Put(rbp)
		}
		return derr
	}
	return fmt.Errorf("hanzo-vm %s failed after reconnect", method)
}

func checkVMResponseCode(respHdr zapHeader, code, errMsg string) error {
	hasErrFlag := respHdr.Flags&zapFlagError != 0
	isErrCode := code != "OK"
	if hasErrFlag != isErrCode {
		return fmt.Errorf("ZAP ERROR flag (%v) disagrees with code %q", hasErrFlag, code)
	}
	if isErrCode {
		return &VMRPCError{Code: code, Message: errMsg}
	}
	return nil
}

func callVMInto[T any](c *HanzoVMClient, ctx context.Context, opcode uint16, method string, params any, out *T) error {
	return c.roundtrip(ctx, opcode, method, params, func(respHdr zapHeader, body []byte) error {
		var resp zapRPCResponseInto[T]
		resp.Result.Data = out
		if err := json.Unmarshal(body, &resp); err != nil {
			return fmt.Errorf("decode ZAP %s response: %w", method, err)
		}
		return checkVMResponseCode(respHdr, resp.Code, resp.Error)
	})
}

func (c *HanzoVMClient) callVoid(ctx context.Context, opcode uint16, method string, params any) error {
	return c.roundtrip(ctx, opcode, method, params, func(respHdr zapHeader, body []byte) error {
		var resp zapRPCVoidResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return fmt.Errorf("decode ZAP %s response: %w", method, err)
		}
		return checkVMResponseCode(respHdr, resp.Code, resp.Error)
	})
}

// Ping probes whether the hanzo-vm ZAP daemon is reachable and responsive.
func (c *HanzoVMClient) Ping(ctx context.Context) error {
	if c == nil {
		return errors.New("hanzo-vm unavailable")
	}
	c.mu.Lock()
	if time.Since(c.pingCached) < 5*time.Second {
		ok := c.pingOK
		c.mu.Unlock()
		if ok {
			return nil
		}
		return errors.New("hanzo-vm unreachable (cached)")
	}
	c.mu.Unlock()

	pctx, cancel := context.WithTimeout(ctx, zapDialTimeout)
	defer cancel()
	_, err := c.Capabilities(pctx)

	c.mu.Lock()
	c.pingCached = time.Now()
	c.pingOK = err == nil
	c.mu.Unlock()
	return err
}

// Capabilities queries host hypervisor and HIP-1146 capability metadata over ZAP.
func (c *HanzoVMClient) Capabilities(ctx context.Context) (*VMCapabilities, error) {
	var caps VMCapabilities
	if err := callVMInto(c, ctx, zapOpCapabilities, "Capabilities", nil, &caps); err != nil {
		return nil, err
	}
	return &caps, nil
}

// Create provisions a new sandbox microVM (or warm-restores from a snapshot/checkpoint).
func (c *HanzoVMClient) Create(ctx context.Context, p VMCreateParams) (uint32, error) {
	var out vmPIDOut
	if err := callVMInto(c, ctx, zapOpCreate, "Create", p, &out); err != nil {
		return 0, err
	}
	return out.PID, nil
}

// Start boots a created sandbox microVM or starts a registered exec process.
func (c *HanzoVMClient) Start(ctx context.Context, id, execID string) (uint32, error) {
	var out vmPIDOut
	if err := callVMInto(c, ctx, zapOpStart, "Start", vmIDExecParams{ID: id, ExecID: execID}, &out); err != nil {
		return 0, err
	}
	return out.PID, nil
}

// State queries the runtime state of a sandbox container or exec process.
func (c *HanzoVMClient) State(ctx context.Context, id, execID string) (*VMTaskState, error) {
	var st VMTaskState
	if err := callVMInto(c, ctx, zapOpState, "State", vmIDExecParams{ID: id, ExecID: execID}, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// Exec registers a command to run inside an active microVM (started via Start).
func (c *HanzoVMClient) Exec(ctx context.Context, p VMExecParams) error {
	return c.callVoid(ctx, zapOpExec, "Exec", p)
}

// Wait blocks until the container or exec process finishes and returns its exit outcome.
func (c *HanzoVMClient) Wait(ctx context.Context, id, execID string) (*VMExitOutcome, error) {
	var out VMExitOutcome
	if err := callVMInto(c, ctx, zapOpWait, "Wait", vmIDExecParams{ID: id, ExecID: execID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Pause freezes the microVM vCPUs in-place while preserving RAM.
func (c *HanzoVMClient) Pause(ctx context.Context, id string) error {
	return c.callVoid(ctx, zapOpPause, "Pause", vmIDParams{ID: id})
}

// Resume unfreezes a paused microVM in-place.
func (c *HanzoVMClient) Resume(ctx context.Context, id string) error {
	return c.callVoid(ctx, zapOpResume, "Resume", vmIDParams{ID: id})
}

// Checkpoint seals an AES-256-GCM checkpoint (with optional live memory snapshot).
func (c *HanzoVMClient) Checkpoint(ctx context.Context, p VMCheckpointParams) (*VMCheckpointReceipt, error) {
	var out VMCheckpointReceipt
	if err := callVMInto(c, ctx, zapOpCheckpoint, "Checkpoint", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Restore warm-restores a sandbox microVM from a sealed checkpoint / memory snapshot.
func (c *HanzoVMClient) Restore(ctx context.Context, p VMRestoreParams) (*VMRestoreResult, error) {
	var out VMRestoreResult
	if err := callVMInto(c, ctx, zapOpRestore, "Restore", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Kill delivers a POSIX signal to the container or exec process.
func (c *HanzoVMClient) Kill(ctx context.Context, id, execID string, signal uint32, all bool) error {
	return c.callVoid(ctx, zapOpKill, "Kill", vmKillParams{
		ID:     id,
		ExecID: execID,
		Signal: signal,
		All:    all,
	})
}

// Delete removes a stopped container or exec process and returns its exit outcome.
func (c *HanzoVMClient) Delete(ctx context.Context, id, execID string) (*VMExitOutcome, error) {
	var out VMExitOutcome
	if err := callVMInto(c, ctx, zapOpDelete, "Delete", vmIDExecParams{ID: id, ExecID: execID}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------------------------------------------------------------------
// High-level Sandbox lifecycle backed by native hanzo-vm ZAP daemon
// ---------------------------------------------------------------------------

func (c *HanzoVMClient) vmID(m Sandbox) string {
	if m.Pod != "" {
		return m.Pod
	}
	return m.ID
}

func (c *HanzoVMClient) bundleDir(id string) string {
	return filepath.Join(c.stateDir, "bundles", id)
}

func (c *HanzoVMClient) checkpointDir(id string) string {
	return filepath.Join(c.stateDir, "checkpoints", id)
}

func (c *HanzoVMClient) writeSandboxBundle(m Sandbox) (string, error) {
	id := c.vmID(m)
	dir := c.bundleDir(id)
	if err := os.MkdirAll(filepath.Join(dir, "rootfs"), 0o750); err != nil {
		return "", fmt.Errorf("create bundle dir: %w", err)
	}
	spec := map[string]any{
		"ociVersion": "1.1.0",
		"hostname":   id,
		"root":       map[string]any{"path": "rootfs", "readonly": true},
		"process": map[string]any{
			"args":            []string{"/bin/sh", "-c", reaper},
			"cwd":             workdirFor(m.Class),
			"noNewPrivileges": true,
		},
		"linux": map[string]any{
			"resources": map[string]any{
				"cpu":    map[string]any{"quota": 200000, "period": 100000},
				"memory": map[string]any{"limit": int64(2048) * 1024 * 1024},
			},
			"namespaces": []map[string]any{
				{"type": "pid"},
				{"type": "ipc"},
				{"type": "network"},
			},
		},
		"annotations": map[string]string{
			"io.kubernetes.cri.container-type":    "sandbox",
			"io.kubernetes.cri.sandbox-name":      id,
			"io.kubernetes.cri.sandbox-namespace": "hanzo-sandboxes",
		},
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		return "", fmt.Errorf("write bundle config.json: %w", err)
	}
	return dir, nil
}

// StartSandbox creates and boots a native hanzo-vm microVM (warm-restoring from
// a cached memory snapshot when present for sub-50ms startup).
func (c *HanzoVMClient) StartSandbox(ctx context.Context, m Sandbox) error {
	id := c.vmID(m)
	bundle, err := c.writeSandboxBundle(m)
	if err != nil {
		return err
	}
	createParams := VMCreateParams{
		ID:     id,
		Bundle: bundle,
	}
	ckptDir := c.checkpointDir(m.ID)
	manifestPath := filepath.Join(ckptDir, "manifest.sealed.json")
	if _, err := os.Stat(manifestPath); err == nil {
		createParams.RestoreCheckpointPath = manifestPath
	}
	memSnapDir := filepath.Join(ckptDir, "memory-snapshot")
	if fi, err := os.Stat(memSnapDir); err == nil && fi.IsDir() {
		createParams.RestoreSnapshotDir = memSnapDir
	}
	if _, err := c.Create(ctx, createParams); err != nil {
		return fmt.Errorf("hanzo-vm create %s: %w", id, err)
	}
	if _, err := c.Start(ctx, id, ""); err != nil {
		_ = c.StopSandbox(context.WithoutCancel(ctx), m)
		return fmt.Errorf("hanzo-vm start %s: %w", id, err)
	}
	return nil
}

// ParkSandbox preserves microVM RAM and disk state via native ZAP Pause + Checkpoint
// (allowing sub-50ms warm restore on ResumeSandbox).
func (c *HanzoVMClient) ParkSandbox(ctx context.Context, m Sandbox) error {
	id := c.vmID(m)
	if err := c.Pause(ctx, id); err != nil {
		return fmt.Errorf("hanzo-vm pause %s: %w", id, err)
	}
	ckptDir := c.checkpointDir(m.ID)
	if err := os.MkdirAll(ckptDir, 0o750); err != nil {
		return fmt.Errorf("create checkpoint dir: %w", err)
	}
	if _, err := c.Checkpoint(ctx, VMCheckpointParams{
		ID:            id,
		CheckpointDir: ckptDir,
		Owner:         m.Org,
		IncludeMemory: true,
	}); err != nil {
		return fmt.Errorf("hanzo-vm checkpoint %s: %w", id, err)
	}
	return nil
}

// ResumeSandbox warm-restores a parked hanzo-vm microVM from its memory snapshot
// and resumes vCPUs in place; if no snapshot exists it starts fresh.
func (c *HanzoVMClient) ResumeSandbox(ctx context.Context, m Sandbox) error {
	id := c.vmID(m)
	ckptDir := c.checkpointDir(m.ID)
	if _, err := os.Stat(ckptDir); err == nil {
		if _, rerr := c.Restore(ctx, VMRestoreParams{
			ID:            id,
			CheckpointDir: ckptDir,
			Owner:         m.Org,
		}); rerr == nil {
			if err := c.Resume(ctx, id); err != nil && !isVMNotFound(err) {
				// Restore may already leave the microVM running; tolerate non-paused resume cleanly.
				if st, serr := c.State(ctx, id, ""); serr == nil && strings.EqualFold(st.Status, "RUNNING") {
					return nil
				}
				return fmt.Errorf("hanzo-vm resume %s: %w", id, err)
			}
			return nil
		}
	}
	return c.StartSandbox(ctx, m)
}

// StopSandbox terminates and deletes a native hanzo-vm microVM idempotently.
func (c *HanzoVMClient) StopSandbox(ctx context.Context, m Sandbox) error {
	id := c.vmID(m)
	if err := c.Kill(ctx, id, "", 9, true); err != nil && !isVMNotFound(err) {
		return fmt.Errorf("hanzo-vm kill %s: %w", id, err)
	}
	if _, err := c.Delete(ctx, id, ""); err != nil && !isVMNotFound(err) {
		return fmt.Errorf("hanzo-vm delete %s: %w", id, err)
	}
	_ = os.RemoveAll(c.bundleDir(id))
	return nil
}

// LostSandbox reports whether the native hanzo-vm microVM is gone or stopped.
func (c *HanzoVMClient) LostSandbox(ctx context.Context, m Sandbox) (string, bool) {
	st, err := c.State(ctx, c.vmID(m), "")
	if isVMNotFound(err) {
		return "deleted", true
	}
	if err != nil {
		return "", false
	}
	if strings.EqualFold(st.Status, "STOPPED") {
		return fmt.Sprintf("stopped (exit %d)", st.ExitStatus), true
	}
	return "", false
}

// ExecSandbox runs argv inside an active native hanzo-vm microVM over zap-v1
// and captures stdout, stderr, and exit status.
func (c *HanzoVMClient) ExecSandbox(ctx context.Context, m Sandbox, argv []string, stdin io.Reader, say *tell) (ExecResult, error) {
	id := c.vmID(m)
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	execID := "exec-" + hex.EncodeToString(rnd[:])

	ioDir := filepath.Join(c.stateDir, "exec", execID)
	if err := os.MkdirAll(ioDir, 0o700); err != nil {
		return ExecResult{}, fmt.Errorf("create exec io dir: %w", err)
	}
	defer os.RemoveAll(ioDir)

	stdoutPath := filepath.Join(ioDir, "stdout")
	stderrPath := filepath.Join(ioDir, "stderr")
	stdinPath := ""
	if stdin != nil {
		stdinData, err := io.ReadAll(io.LimitReader(stdin, zapMaxFrameBytes))
		if err != nil {
			return ExecResult{}, fmt.Errorf("read exec stdin: %w", err)
		}
		if len(stdinData) > 0 {
			stdinPath = filepath.Join(ioDir, "stdin")
			if err := os.WriteFile(stdinPath, stdinData, 0o600); err != nil {
				return ExecResult{}, fmt.Errorf("write exec stdin: %w", err)
			}
		}
	}

	if err := c.Exec(ctx, VMExecParams{
		ContainerID: id,
		ExecID:      execID,
		Args:        argv,
		Cwd:         workdirFor(m.Class),
		Stdio: VMStdioSpec{
			Stdin:  stdinPath,
			Stdout: stdoutPath,
			Stderr: stderrPath,
		},
	}); err != nil {
		return ExecResult{}, fmt.Errorf("hanzo-vm exec %s: %w", id, err)
	}
	if _, err := c.Start(ctx, id, execID); err != nil {
		return ExecResult{}, fmt.Errorf("hanzo-vm start exec %s/%s: %w", id, execID, err)
	}
	outcome, err := c.Wait(ctx, id, execID)
	_, _ = c.Delete(context.WithoutCancel(ctx), id, execID)
	if err != nil {
		return ExecResult{}, fmt.Errorf("hanzo-vm wait exec %s/%s: %w", id, execID, err)
	}

	var outCap, errCap capped
	if rawOut, rerr := os.ReadFile(stdoutPath); rerr == nil {
		_, _ = outCap.Write(rawOut)
		if say != nil && len(rawOut) > 0 {
			_, _ = say.stdout().Write(rawOut)
		}
	}
	if rawErr, rerr := os.ReadFile(stderrPath); rerr == nil {
		_, _ = errCap.Write(rawErr)
		if say != nil && len(rawErr) > 0 {
			_, _ = say.Write(rawErr)
		}
	}
	res := ExecResult{
		Stdout: outCap.String(),
		Stderr: errCap.String(),
	}
	if outcome != nil {
		res.ExitCode = int(outcome.ExitStatus)
	}
	return res, nil
}

// Helper used by tests to serialize a valid zap-v1 request/response over an in-memory buffer.
func roundtripZAPBytes(buf *bytes.Buffer, flags, op uint16, reqID uint32, transport string, msg any) error {
	_, err := writeZAPFrame(buf, flags, op, reqID, transport, msg)
	return err
}
