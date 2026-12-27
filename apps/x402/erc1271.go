package x402

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	protocol "hanzo.ai/commerce/payment/x402"
)

// erc1271MagicValue is the 4-byte return magic defined by ERC-1271:
// bytes4(keccak256("isValidSignature(bytes32,bytes)")) == 0x1626ba7e.
var erc1271MagicValue = [4]byte{0x16, 0x26, 0xba, 0x7e}

// ContractSignatureVerifier checks an ERC-1271 contract signature against a
// smart account or PQ Safe (such as SafeMLDSASigner on eip155:36963).
type ContractSignatureVerifier interface {
	IsValidSignature(ctx context.Context, network string, contract [20]byte, digest [32]byte, sig []byte) (bool, error)
}

// ContractSignatureVerifierFunc adapts a function to ContractSignatureVerifier.
type ContractSignatureVerifierFunc func(ctx context.Context, network string, contract [20]byte, digest [32]byte, sig []byte) (bool, error)

func (f ContractSignatureVerifierFunc) IsValidSignature(ctx context.Context, network string, contract [20]byte, digest [32]byte, sig []byte) (bool, error) {
	return f(ctx, network, contract, digest, sig)
}

var (
	erc1271Mu       sync.RWMutex
	erc1271Verifier ContractSignatureVerifier
)

// SetERC1271Verifier installs a process-wide ERC-1271 verifier override (used
// by tests or custom chain clients). Passing nil reverts to Config.RPCURL.
func SetERC1271Verifier(v ContractSignatureVerifier) {
	erc1271Mu.Lock()
	erc1271Verifier = v
	erc1271Mu.Unlock()
}

func currentERC1271Verifier(cfg Config) ContractSignatureVerifier {
	erc1271Mu.RLock()
	v := erc1271Verifier
	erc1271Mu.RUnlock()
	if v != nil {
		return v
	}
	if cfg.ERC1271Verifier != nil {
		return cfg.ERC1271Verifier
	}
	if url := strings.TrimSpace(cfg.RPCURL); url != "" {
		return NewRPCERC1271Verifier(url, nil)
	}
	return nil
}

// rpcERC1271Verifier verifies ERC-1271 signatures via eth_call against an EVM
// JSON-RPC endpoint (e.g., Hanzo L1 eip155:36963 SafeMLDSASigner).
type rpcERC1271Verifier struct {
	endpoint string
	client   *http.Client
}

// NewRPCERC1271Verifier returns a ContractSignatureVerifier backed by JSON-RPC
// eth_call against endpoint.
func NewRPCERC1271Verifier(endpoint string, httpClient *http.Client) ContractSignatureVerifier {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	}
	return &rpcERC1271Verifier{endpoint: strings.TrimSpace(endpoint), client: httpClient}
}

// encodeERC1271Call ABI-encodes isValidSignature(bytes32 hash, bytes signature):
//
//	selector (4B) || hash (32B) || offset=0x40 (32B) || len(sig) (32B) || pad32(sig)
func encodeERC1271Call(digest [32]byte, sig []byte) []byte {
	paddedLen := ((len(sig) + 31) / 32) * 32
	out := make([]byte, 4+32+32+32+paddedLen)
	copy(out[0:4], erc1271MagicValue[:])
	copy(out[4:36], digest[:])
	// Dynamic bytes offset = 0x40 (64 bytes past start of args).
	out[67] = 0x40
	// Length of sig as uint256 big-endian.
	big.NewInt(int64(len(sig))).FillBytes(out[68:100])
	copy(out[100:], sig)
	return out
}

// isERC1271Magic reports whether hexResult is an ABI-encoded bytes4 matching
// 0x1626ba7e (exact 32-byte word 0x1626ba7e000...000 or bare 4-byte 0x1626ba7e).
func isERC1271Magic(hexResult string) bool {
	s := strings.TrimSpace(hexResult)
	if len(s) < 2 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X') {
		return false
	}
	raw, err := hex.DecodeString(s[2:])
	if err != nil {
		return false
	}
	if len(raw) != 4 && len(raw) != 32 {
		return false
	}
	if !bytes.Equal(raw[:4], erc1271MagicValue[:]) {
		return false
	}
	for _, b := range raw[4:] {
		if b != 0 {
			return false
		}
	}
	return true
}

func (r *rpcERC1271Verifier) IsValidSignature(ctx context.Context, _ string, contract [20]byte, digest [32]byte, sig []byte) (bool, error) {
	if r.endpoint == "" {
		return false, errors.New("x402: erc1271 rpc endpoint not configured")
	}
	calldata := encodeERC1271Call(digest, sig)
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "eth_call",
		"params": []any{
			map[string]string{
				"to":   "0x" + hex.EncodeToString(contract[:]),
				"data": "0x" + hex.EncodeToString(calldata),
			},
			"latest",
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.endpoint, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("x402: erc1271 rpc status %d", resp.StatusCode)
	}
	var rpcResp struct {
		Result string `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		return false, err
	}
	if rpcResp.Error != nil {
		return false, nil
	}
	return isERC1271Magic(rpcResp.Result), nil
}

// verifyPayment verifies an EIP-3009 payment authorization. Classical EOA
// signatures pass directly through protocol.Verify with zero RPC calls.
// When protocol.Verify refuses solely on signature recovery (ReasonSignature)
// and an ERC-1271 verifier is configured, verifyPayment validates all non-signature
// EIP-3009 terms and falls back to ERC-1271 isValidSignature(bytes32,bytes) on
// auth.From so PQ Safe smart accounts (e.g. SafeMLDSASigner on eip155:36963)
// settle natively.
func verifyPayment(ctx context.Context, cfg Config, offered protocol.PaymentRequirements, pay protocol.PaymentPayload) error {
	err := protocol.Verify(offered, pay)
	if err == nil {
		return nil
	}
	if protocol.ReasonOf(err, "") != protocol.ReasonSignature {
		return err
	}
	verifier := currentERC1271Verifier(cfg)
	if verifier == nil {
		return err
	}

	// Re-check every non-signature EIP-3009 invariant before calling ERC-1271.
	if pay.X402Version != protocol.Version {
		return err
	}
	if sameErr := protocol.Same(offered, pay.Accepted); sameErr != nil {
		return sameErr
	}
	if offered.Scheme != protocol.SchemeExact {
		return err
	}
	var extra protocol.Extra
	if offered.Extra != nil {
		extra = *offered.Extra
	}
	if extra.AssetTransferMethod != "" && extra.AssetTransferMethod != protocol.TransferEIP3009 {
		return err
	}
	chainID, cerr := protocol.ChainID(offered.Network)
	if cerr != nil {
		return cerr
	}
	auth, perr := pay.Payload.Authorization.Parse()
	if perr != nil {
		return err
	}
	to, terr := protocol.Address(offered.PayTo)
	if terr != nil || auth.To != to {
		return err
	}
	want, ok := new(big.Int).SetString(strings.TrimSpace(offered.Amount), 10)
	if !ok || auth.Value.Cmp(want) != 0 {
		return err
	}
	digest, derr := protocol.Domain{
		Name:              extra.Name,
		Version:           extra.Version,
		ChainID:           chainID,
		VerifyingContract: offered.Asset,
	}.Digest(auth)
	if derr != nil {
		return err
	}
	sigHex := strings.TrimSpace(pay.Payload.Signature)
	if len(sigHex) < 4 || sigHex[0] != '0' || (sigHex[1] != 'x' && sigHex[1] != 'X') {
		return err
	}
	sigBytes, herr := hex.DecodeString(sigHex[2:])
	if herr != nil || len(sigBytes) == 0 {
		return err
	}
	valid, verr := verifier.IsValidSignature(ctx, offered.Network, auth.From, digest, sigBytes)
	if verr != nil || !valid {
		return err
	}
	return nil
}
