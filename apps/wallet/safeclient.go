package wallet

// safeclient.go is the thin typed client to the DEPLOYED luxdao/mpc ring's
// Safe / ERC-4337 smart-wallet surface (luxdao/mpc/pkg/api/zap_safe.go):
//
//   - Preferred: Native Binary ZAP over Pure-PQ mTLS 1.3 (`zap+pq://<host>:9801`
//     or `zt://mpc-api`), speaking lockstep opcodes 0x0065-0x0069 (zero HTTP,
//     zero JSON, MLKEM1024 + FIPS 204 ML-DSA client certs + HS256 ring JWT).
//   - Legacy HTTP fallback (`http(s)://...:8081`) for local unit tests only;
//     rejected fail-closed whenever HANZO_ZAP_REQUIRE_PQ=true.
//
// A nil client, no base URL, or no secret ⇒ not configured ⇒ every op fails
// CLOSED (ErrMPCNotConfigured); a Safe/address/signature is NEVER fabricated.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"hanzo.ai/cloud/sdk"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"lux.network/zap"
	zaptransport "zap-proto.io/go/transport"
)

// safeHTTPTimeout bounds each product-API call. Deploy/propose fold in a
// threshold sign (propose triggers an MPC round), so the ceiling is generous.
const safeHTTPTimeout = 90 * time.Second

// The ring's product-API JWT contract (pkg/api/auth.go). role="admin" clears the
// deploy gate (requireRole owner|admin) and every propose gate.
const (
	ringJWTIssuer   = "mpc.lux.network"
	ringJWTAudience = "mpc-api"
	ringJWTRole     = "admin"
	ringJWTSubject  = "cloud-wallets" // the user_id cloud presents as (server-to-server)
	ringJWTTTL      = 5 * time.Minute // short-lived: minted per request, never stored
)

// Canonical cloud→ring product-API HTTP routes (local test fallback only).
const (
	pathDeploySmartWallet = "/v1/wallets/%s/smart-wallet"  // %s = ring MPC wallet id
	pathGetSmartWallet    = "/v1/smart-wallets/%s"         // %s = smart wallet id
	pathProposeSafeTx     = "/v1/smart-wallets/%s/propose" // %s = smart wallet id
)

// Canonical luxdao/mpc Native Binary ZAP opcodes & 8-byte-aligned slot offsets
// (exact lockstep with luxdao/mpc/pkg/api/zap_safe.go — zero HTTP, zero JSON).
const (
	opMPCVaultCreate       uint16 = 0x0065
	opMPCVaultWalletCreate uint16 = 0x0066
	opMPCSafeDeploy        uint16 = 0x0067
	opMPCSafeGet           uint16 = 0x0068
	opMPCSafePropose       uint16 = 0x0069

	safeZAPOK uint8 = 0

	safeReqAuthToken = 0
	safeReqOrgID     = 8

	safeRespStatus = 0
	safeRespError  = 8

	vaultCreateReqName  = 16
	vaultCreateReqSize  = 32
	vaultCreateRespID   = 16
	vaultCreateRespName = 24

	walletCreateReqVaultID     = 16
	walletCreateReqName        = 24
	walletCreateReqKeyType     = 32
	walletCreateReqProtocol    = 40
	walletCreateReqSize        = 48
	walletCreateRespID         = 16
	walletCreateRespWalletID   = 24
	walletCreateRespEVMAddress = 32

	safeDeployReqWalletID   = 16
	safeDeployReqChain      = 24
	safeDeployReqWalletType = 32
	safeDeployReqOwners     = 40
	safeDeployReqThreshold  = 48
	safeDeployReqSize       = 72

	safeWalletRespThreshold = 4
	safeWalletRespID        = 16
	safeWalletRespWalletID  = 24
	safeWalletRespContract  = 32
	safeWalletRespChain     = 40
	safeWalletRespType      = 48
	safeWalletRespState     = 56
	safeWalletRespOwners    = 64

	safeProposeReqSmartWalletID = 16
	safeProposeReqTo            = 24
	safeProposeReqValue         = 32
	safeProposeReqData          = 40
	safeProposeReqChainID       = 48
	safeProposeReqNonce         = 56
	safeProposeReqOperation     = 60
	safeProposeReqSize          = 72
	safeProposeRespHash         = 16
	safeProposeRespR            = 24
	safeProposeRespS            = 32
)

// safeClient talks to ONE ring product-API endpoint (Pure-PQ binary ZAP on
// :9801 / zt://mpc-api preferred; plaintext HTTP rejected when
// HANZO_ZAP_REQUIRE_PQ=true). A nil client, empty base, or empty secret ⇒ fails closed.
type safeClient struct {
	base     string                       // e.g. zap+pq://mpc-api-svc.hanzo-mpc.svc.cluster.local:9801 or zt://mpc-api
	secret   []byte                       // MPC_JWT_SECRET (HS256), static override / tests
	secretFn func(context.Context) []byte // lazy cached KMS resolver for MPC_JWT_SECRET
	http     *http.Client
	nodeID   string
	pqTLS    *tls.Config                                                 // optional explicit Pure-PQ TLS config (tests)
	ztDial   func(ctx context.Context, service string) (net.Conn, error) // optional override for ZT dial in tests
	reqSeq   atomic.Uint32
}

func newSafeClient(base string, secret []byte) *safeClient {
	return newSafeClientWith(base, secret, nil)
}

func newSafeClientLazy(base string, secretFn func(context.Context) []byte) *safeClient {
	return newSafeClientWith(base, nil, secretFn)
}

func newSafeClientWith(base string, secret []byte, secretFn func(context.Context) []byte) *safeClient {
	nodeID := "hanzo-cloud-safe"
	if pod := strings.TrimSpace(os.Getenv("CLOUD_POD_NAME")); pod != "" {
		nodeID = "hanzo-cloud-safe-" + pod
	}
	return &safeClient{
		base:     strings.TrimRight(strings.TrimSpace(base), "/"),
		secret:   secret,
		secretFn: secretFn,
		http: &http.Client{
			Timeout:   safeHTTPTimeout,
			Transport: cloudzt.HTTPTransport(nil),
		},
		nodeID: nodeID,
	}
}

func (c *safeClient) resolveSecret(ctx context.Context) []byte {
	if c == nil {
		return nil
	}
	if len(c.secret) > 0 {
		return c.secret
	}
	if c.secretFn != nil {
		return c.secretFn(ctx)
	}
	return nil
}

// configured reports whether a base URL AND the HMAC secret are both present.
func (c *safeClient) configured() bool {
	return c.configuredWith(context.Background())
}

func (c *safeClient) configuredWith(ctx context.Context) bool {
	return c != nil && c.base != "" && len(c.resolveSecret(ctx)) > 0
}

// ── typed operations (the ring's Safe smart-wallet contract) ─────────────────

// safeWallet mirrors the ring's db.SmartWallet JSON (the subset cloud consumes).
type safeWallet struct {
	ID              string   `json:"id"`
	WalletID        string   `json:"walletId"`
	ContractAddress string   `json:"contractAddress"`
	Chain           string   `json:"chain"`
	WalletType      string   `json:"walletType"`
	Owners          []string `json:"owners"`
	Threshold       int      `json:"threshold"`
	Status          string   `json:"status"`
}

// SafeTx is the Safe transaction to propose (and MPC-sign the EIP-712 hash of).
type SafeTx struct {
	To      string `json:"to"`
	Value   string `json:"value"`
	Data    string `json:"data"`
	ChainID int64  `json:"chainId"`
	Nonce   int    `json:"nonce"`
}

// SafeTxResult is the outcome of a propose: the EIP-712 Safe-tx hash the ring
// computed and the threshold ECDSA signature (r,s) its MPC produced over it.
type SafeTxResult struct {
	SafeTxHash string `json:"safeTxHash"`
	R          string `json:"r"`
	S          string `json:"s"`
}

// mpcWallet mirrors the ring's db.Wallet JSON (the subset cloud consumes). ID is
// the DB primary key — the handle the Safe deploy route resolves (orm.Get); it is
// DISTINCT from WalletID, the internal threshold-key id used to threshold-sign.
type mpcWallet struct {
	ID         string `json:"id"`         // db.Wallet primary key — the Safe deploy handle
	WalletID   string `json:"walletId"`   // internal threshold-key id — the sign handle
	EVMAddress string `json:"evmAddress"` // the MPC EOA (the Safe owner)
}

func (c *safeClient) useZAP() bool {
	return c != nil && isZAPEndpoint(c.base)
}

func packSafeStrings(ss []string) []byte {
	n := 4
	for _, s := range ss {
		n += 4 + len(s)
	}
	out := make([]byte, n)
	binary.LittleEndian.PutUint32(out[0:4], uint32(len(ss)))
	off := 4
	for _, s := range ss {
		binary.LittleEndian.PutUint32(out[off:off+4], uint32(len(s)))
		off += 4
		copy(out[off:], s)
		off += len(s)
	}
	return out
}

func unpackSafeStrings(b []byte) []string {
	if len(b) < 4 {
		return nil
	}
	count := int(binary.LittleEndian.Uint32(b[0:4]))
	if count <= 0 || count > 256 {
		return nil
	}
	off := 4
	out := make([]string, 0, count)
	for i := 0; i < count; i++ {
		if off+4 > len(b) {
			break
		}
		slen := int(binary.LittleEndian.Uint32(b[off : off+4]))
		off += 4
		if slen < 0 || off+slen > len(b) {
			break
		}
		out = append(out, string(b[off:off+slen]))
		off += slen
	}
	return out
}

// createVault creates a ring vault (the wallet's parent scope on the product API)
// and returns its id.
func (c *safeClient) createVault(ctx context.Context, org, name string) (string, error) {
	if c.useZAP() {
		reply, err := c.callSafeZAP(ctx, opMPCVaultCreate, org, func(b *zap.Builder, token string) {
			ob := b.StartObject(vaultCreateReqSize)
			ob.SetText(safeReqAuthToken, token)
			ob.SetText(safeReqOrgID, org)
			ob.SetText(vaultCreateReqName, name)
			ob.FinishAsRoot()
		})
		if err != nil {
			return "", err
		}
		id := reply.Root().Text(vaultCreateRespID)
		if id == "" {
			return "", fmt.Errorf("safe: create vault returned no id")
		}
		return id, nil
	}
	var v struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/vaults", org, map[string]any{"name": name}, &v); err != nil {
		return "", err
	}
	if v.ID == "" {
		return "", fmt.Errorf("safe: create vault returned no id")
	}
	return v.ID, nil
}

// createWallet threshold-keygens a secp256k1 MPC wallet under vaultID and returns
// its db id (the Safe deploy handle), internal WalletID (the sign handle), and EOA.
func (c *safeClient) createWallet(ctx context.Context, org, vaultID, name string) (*mpcWallet, error) {
	if c.useZAP() {
		var wl mpcWallet
		err := c.retryNotFound(ctx, "vault not found", func() error {
			reply, err := c.callSafeZAP(ctx, opMPCVaultWalletCreate, org, func(b *zap.Builder, token string) {
				ob := b.StartObject(walletCreateReqSize)
				ob.SetText(safeReqAuthToken, token)
				ob.SetText(safeReqOrgID, org)
				ob.SetText(walletCreateReqVaultID, vaultID)
				ob.SetText(walletCreateReqName, name)
				ob.SetText(walletCreateReqKeyType, "secp256k1")
				ob.SetText(walletCreateReqProtocol, "cggmp21")
				ob.FinishAsRoot()
			})
			if err != nil {
				return err
			}
			r := reply.Root()
			wl = mpcWallet{
				ID:         r.Text(walletCreateRespID),
				WalletID:   r.Text(walletCreateRespWalletID),
				EVMAddress: r.Text(walletCreateRespEVMAddress),
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if wl.ID == "" || wl.WalletID == "" || wl.EVMAddress == "" {
			return nil, fmt.Errorf("safe: create wallet returned an incomplete wallet (id/walletId/evmAddress)")
		}
		return &wl, nil
	}
	body := map[string]any{"name": name, "key_type": "secp256k1", "protocol": "cggmp21"}
	var wl mpcWallet
	if err := c.doRetryNotFound(ctx, http.MethodPost, "/v1/vaults/"+vaultID+"/wallets", org, body, &wl, "vault not found"); err != nil {
		return nil, err
	}
	if wl.ID == "" || wl.WalletID == "" || wl.EVMAddress == "" {
		return nil, fmt.Errorf("safe: create wallet returned an incomplete wallet (id/walletId/evmAddress)")
	}
	return &wl, nil
}

func (c *safeClient) retryNotFound(ctx context.Context, notFound string, fn func() error) error {
	var lastErr error
	for attempt := range 6 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
			}
		}
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		if !strings.Contains(strings.ToLower(lastErr.Error()), notFound) {
			return lastErr
		}
	}
	return lastErr
}

func (c *safeClient) doRetryNotFound(ctx context.Context, method, path, org string, reqBody, out any, notFound string) error {
	return c.retryNotFound(ctx, notFound, func() error {
		return c.do(ctx, method, path, org, reqBody, out)
	})
}

// deploySafe deploys a counterfactual Safe on chain, owned by the MPC EOA.
func (c *safeClient) deploySafe(ctx context.Context, org, walletID, chain string, owners []string, threshold int) (*safeWallet, error) {
	if walletID == "" {
		return nil, fmt.Errorf("safe: deploy requires the ring MPC wallet id")
	}
	if strings.TrimSpace(chain) == "" {
		return nil, fmt.Errorf("safe: deploy requires an EVM chain")
	}
	if threshold < 1 {
		threshold = 1
	}
	if c.useZAP() {
		var sw safeWallet
		err := c.retryNotFound(ctx, "wallet not found", func() error {
			reply, err := c.callSafeZAP(ctx, opMPCSafeDeploy, org, func(b *zap.Builder, token string) {
				ob := b.StartObject(safeDeployReqSize)
				ob.SetText(safeReqAuthToken, token)
				ob.SetText(safeReqOrgID, org)
				ob.SetText(safeDeployReqWalletID, walletID)
				ob.SetText(safeDeployReqChain, chain)
				ob.SetText(safeDeployReqWalletType, "safe")
				ob.SetBytes(safeDeployReqOwners, packSafeStrings(owners))
				ob.SetUint32(safeDeployReqThreshold, uint32(threshold))
				ob.FinishAsRoot()
			})
			if err != nil {
				return err
			}
			r := reply.Root()
			sw = safeWallet{
				ID:              r.Text(safeWalletRespID),
				WalletID:        r.Text(safeWalletRespWalletID),
				ContractAddress: r.Text(safeWalletRespContract),
				Chain:           r.Text(safeWalletRespChain),
				WalletType:      r.Text(safeWalletRespType),
				Owners:          unpackSafeStrings(r.Bytes(safeWalletRespOwners)),
				Threshold:       int(r.Uint32(safeWalletRespThreshold)),
				Status:          r.Text(safeWalletRespState),
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if sw.ID == "" || sw.ContractAddress == "" {
			return nil, fmt.Errorf("safe: deploy returned no id/address")
		}
		return &sw, nil
	}
	body := map[string]any{
		"chain":       chain,
		"wallet_type": "safe",
		"owners":      owners,
		"threshold":   threshold,
	}
	var sw safeWallet
	if err := c.doRetryNotFound(ctx, http.MethodPost, fmt.Sprintf(pathDeploySmartWallet, walletID), org, body, &sw, "wallet not found"); err != nil {
		return nil, err
	}
	if sw.ID == "" || sw.ContractAddress == "" {
		return nil, fmt.Errorf("safe: deploy returned no id/address")
	}
	return &sw, nil
}

// proposeSafeTx proposes a Safe transaction: the ring computes the EIP-712 Safe-tx
// hash (bound to the Safe contract + chain_id) and MPC-signs it, returning the
// hash + the threshold signature (r,s).
func (c *safeClient) proposeSafeTx(ctx context.Context, org, swID string, tx SafeTx) (*SafeTxResult, error) {
	if swID == "" {
		return nil, fmt.Errorf("safe: propose requires a smart wallet id")
	}
	if strings.TrimSpace(tx.To) == "" {
		return nil, fmt.Errorf("safe: propose requires a `to` address")
	}
	if tx.ChainID == 0 {
		return nil, fmt.Errorf("safe: propose requires a non-zero chain_id (EIP-712 domain)")
	}
	value := tx.Value
	if value == "" {
		value = "0"
	}
	if c.useZAP() {
		reply, err := c.callSafeZAP(ctx, opMPCSafePropose, org, func(b *zap.Builder, token string) {
			ob := b.StartObject(safeProposeReqSize)
			ob.SetText(safeReqAuthToken, token)
			ob.SetText(safeReqOrgID, org)
			ob.SetText(safeProposeReqSmartWalletID, swID)
			ob.SetText(safeProposeReqTo, tx.To)
			ob.SetText(safeProposeReqValue, value)
			ob.SetText(safeProposeReqData, tx.Data)
			ob.SetInt64(safeProposeReqChainID, tx.ChainID)
			ob.SetInt32(safeProposeReqNonce, int32(tx.Nonce))
			ob.SetInt32(safeProposeReqOperation, 0)
			ob.FinishAsRoot()
		})
		if err != nil {
			return nil, err
		}
		r := reply.Root()
		hash := r.Text(safeProposeRespHash)
		if hash == "" {
			return nil, fmt.Errorf("safe: propose returned no safe_tx_hash")
		}
		return &SafeTxResult{
			SafeTxHash: hash,
			R:          r.Text(safeProposeRespR),
			S:          r.Text(safeProposeRespS),
		}, nil
	}
	body := map[string]any{
		"to":        tx.To,
		"value":     value,
		"data":      tx.Data,
		"operation": 0,
		"chain_id":  tx.ChainID,
		"nonce":     tx.Nonce,
	}
	var resp struct {
		SafeTxHash string `json:"safe_tx_hash"`
		R          string `json:"signature_r"`
		S          string `json:"signature_s"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf(pathProposeSafeTx, swID), org, body, &resp); err != nil {
		return nil, err
	}
	if resp.SafeTxHash == "" {
		return nil, fmt.Errorf("safe: propose returned no safe_tx_hash")
	}
	return &SafeTxResult{SafeTxHash: resp.SafeTxHash, R: resp.R, S: resp.S}, nil
}

// ── Pure-PQ binary ZAP transport ─────────────────────────────────────────────

func (c *safeClient) resolvePQTLS(dialHost string) (*tls.Config, error) {
	if c.pqTLS != nil {
		cfg := zaptransport.PurePQTLSConfig(c.pqTLS)
		if cfg.ServerName == "" && dialHost != "" {
			cfg.ServerName = dialHost
		}
		return cfg, nil
	}
	return loadMPCZAPClientTLS(dialHost)
}

func (c *safeClient) dialZT(ctx context.Context, service string) (net.Conn, error) {
	if c.ztDial != nil {
		return c.ztDial(ctx, service)
	}
	return cloudzt.DialContext(ctx, service)
}

func (c *safeClient) callSafeZAP(ctx context.Context, opcode uint16, org string, build func(b *zap.Builder, token string)) (*zap.Message, error) {
	sec := c.resolveSecret(ctx)
	if c == nil || c.base == "" || len(sec) == 0 {
		return nil, ErrMPCNotConfigured
	}
	if !isPQZAPEndpoint(c.base) && cloudzt.RequirePQ() {
		return nil, fmt.Errorf("%w: safe client refuses plaintext zap:// when %s=true", cloudzt.ErrPQRequired, cloudzt.RequirePQEnv)
	}
	token, err := c.mintJWTWith(org, sec)
	if err != nil {
		return nil, err
	}

	var (
		rawConn  net.Conn
		addr     string
		dialHost string
	)
	if svc, ok := ztMPCServiceName(c.base); ok {
		addr = "zt://" + svc
		dialHost = svc + cloudzt.Suffix
		dialCtx := ctx
		var cancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			dialCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
		}
		rawConn, err = c.dialZT(dialCtx, svc)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			return nil, fmt.Errorf("safe zt dial %s: %w", svc, err)
		}
	} else {
		addr = zapDialAddr(c.base)
		dialHost, _, _ = net.SplitHostPort(addr)
		var dialer net.Dialer
		if deadline, ok := ctx.Deadline(); ok {
			dialer.Deadline = deadline
		} else {
			dialer.Timeout = 10 * time.Second
		}
		rawConn, err = dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("safe zap dial %s: %w", addr, err)
		}
	}

	conn := rawConn
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(safeHTTPTimeout))
	}

	if isPQZAPEndpoint(c.base) {
		tlsCfg, err := c.resolvePQTLS(dialHost)
		if err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("safe zap+pq tls config: %w", err)
		}
		if tlsCfg == nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("%w: safe zap+pq requires Pure-PQ mTLS 1.3 certificates (zero plaintext fallback)", cloudzt.ErrPQRequired)
		}
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return nil, fmt.Errorf("safe zap+pq tls handshake %s: %w", addr, err)
		}
		st := tlsConn.ConnectionState()
		if err := zaptransport.VerifyPurePQTLSState(&st); err != nil {
			_ = tlsConn.Close()
			return nil, fmt.Errorf("safe zap+pq tls %s: %w", addr, err)
		}
		conn = tlsConn
	}
	defer func() { _ = conn.Close() }()

	reqID := c.reqSeq.Add(1)
	peerID := fmt.Sprintf("%s-%d", c.nodeID, reqID)
	if err := writeZAPFrame(conn, zap.EncodeNodeIDHandshake(peerID)); err != nil {
		return nil, fmt.Errorf("safe zap handshake write: %w", err)
	}
	hsResp, err := readZAPFrame(conn)
	if err != nil {
		return nil, fmt.Errorf("safe zap handshake read: %w", err)
	}
	if _, ok := zap.DecodeNodeIDHandshake(hsResp); !ok {
		return nil, fmt.Errorf("safe zap invalid peer handshake from %s", addr)
	}

	b := zap.NewBuilder(512)
	build(b, token)
	reqBytes := b.FinishWithFlags(opcode << 8)
	if err := writeZAPFrame(conn, zap.WrapCorrelated(reqID, zap.ReqFlagReq, reqBytes)); err != nil {
		return nil, fmt.Errorf("safe zap send op 0x%04x: %w", opcode, err)
	}
	respFrame, err := readZAPFrame(conn)
	if err != nil {
		return nil, fmt.Errorf("safe zap recv op 0x%04x: %w", opcode, err)
	}
	gotID, flag, body, ok := zap.UnwrapCorrelated(respFrame)
	if !ok || flag != zap.ReqFlagResp || gotID != reqID {
		return nil, fmt.Errorf("safe zap unexpected response correlation (ok=%v flag=%d id=%d want=%d)", ok, flag, gotID, reqID)
	}
	reply, err := zap.Parse(body)
	if err != nil {
		return nil, fmt.Errorf("safe zap parse reply: %w", err)
	}
	if st := reply.Root().Uint8(safeRespStatus); st != safeZAPOK {
		return nil, fmt.Errorf("safe zap op 0x%04x: status %d: %s", opcode, st, cloud.ScrubText(strings.TrimSpace(reply.Root().Text(safeRespError))))
	}
	return reply, nil
}

// ── Legacy HTTP transport (local tests only; refused under HANZO_ZAP_REQUIRE_PQ=true) ──

func (c *safeClient) do(ctx context.Context, method, path, org string, reqBody, out any) error {
	sec := c.resolveSecret(ctx)
	if c == nil || c.base == "" || len(sec) == 0 {
		return ErrMPCNotConfigured
	}
	if cloudzt.RequirePQ() && strings.HasPrefix(strings.ToLower(c.base), "http://") {
		return fmt.Errorf("%w: safe client refuses plaintext http:// when %s=true", cloudzt.ErrPQRequired, cloudzt.RequirePQEnv)
	}
	token, err := c.mintJWTWith(org, sec)
	if err != nil {
		return err
	}
	var payload []byte
	if reqBody != nil {
		if payload, err = json.Marshal(reqBody); err != nil {
			return fmt.Errorf("safe: marshal request: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("safe %s %s: %w", method, path, err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("safe %s %s: status %d: %s", method, path, resp.StatusCode, cloud.ScrubText(strings.TrimSpace(string(respBody))))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("safe %s %s: decode response: %w", method, path, err)
	}
	return nil
}

func (c *safeClient) mintJWT(org string) (string, error) {
	return c.mintJWTWith(org, c.resolveSecret(context.Background()))
}

func (c *safeClient) mintJWTWith(org string, secret []byte) (string, error) {
	if strings.TrimSpace(org) == "" {
		return "", fmt.Errorf("safe: mint jwt requires an org")
	}
	now := time.Now()
	header := map[string]any{"alg": "HS256", "typ": "JWT"}
	claims := map[string]any{
		"user_id": ringJWTSubject,
		"org_id":  org,
		"role":    ringJWTRole,
		"iss":     ringJWTIssuer,
		"aud":     []string{ringJWTAudience},
		"iat":     now.Unix(),
		"exp":     now.Add(ringJWTTTL).Unix(),
	}
	hb, err := json.Marshal(header)
	if err != nil {
		return "", fmt.Errorf("safe: marshal jwt header: %w", err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("safe: marshal jwt claims: %w", err)
	}
	signingInput := b64url(hb) + "." + b64url(cb)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(signingInput))
	return signingInput + "." + b64url(mac.Sum(nil)), nil
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
