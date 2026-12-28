package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/iam"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"lux.network/crypto/evm"
)

func main() {
	ctx := context.Background()
	var err error
	switch cmd() {
	case "bootstrap":
		err = bootstrap(ctx)
	case "anchor":
		err = anchorRoot(ctx)
	default:
		fmt.Fprintln(os.Stderr, "usage: anchorctl {bootstrap|anchor}   (config via env; see package doc)")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "anchorctl: %v\n", err)
		os.Exit(1)
	}
}

func cmd() string {
	if len(os.Args) < 2 {
		return ""
	}
	return os.Args[1]
}

// anchorRoot sends TreasuryAnchor.anchor(bytes32) from the signer (the contract
// owner) with ANCHOR_ROOT, then reads count()+latestRoot() back to confirm the
// commit. This is the exact on-chain path apps/treasury/anchor_evm.go uses when
// TREASURY_ANCHOR_CONTRACT is set (same selector, same DynamicFeeTx fee strategy).
func anchorRoot(ctx context.Context) error {
	rpc := env.Or("RPC_URL", "")
	sk := env.Or("SIGNER_KEY", "")
	contractHex := env.Or("CONTRACT", "")
	rootHex := env.Or("ANCHOR_ROOT", "")
	if rpc == "" || sk == "" || contractHex == "" || rootHex == "" {
		return fmt.Errorf("anchor requires RPC_URL, SIGNER_KEY, CONTRACT, ANCHOR_ROOT")
	}
	rootBytes, err := hex.DecodeString(trim0x(rootHex))
	if err != nil || len(rootBytes) != 32 {
		return fmt.Errorf("ANCHOR_ROOT must be 32-byte hex, got %q", rootHex)
	}
	priv, err := evm.HexToECDSA(trim0x(sk))
	if err != nil {
		return fmt.Errorf("parse SIGNER_KEY: %w", err)
	}
	signer := evm.PubkeyToAddress(priv.PublicKey)
	contract := evm.HexToAddress(contractHex)

	cl, err := evm.DialContext(ctx, rpc)
	if err != nil {
		return fmt.Errorf("dial %s: %w", rpc, err)
	}
	defer cl.Close()
	chainID, err := cl.ChainID(ctx)
	if err != nil {
		return fmt.Errorf("chainID: %w", err)
	}
	// anchor(bytes32) selector — keccak256("anchor(bytes32)")[:4].
	sel := evm.Keccak256([]byte("anchor(bytes32)"))[:4]
	data := append(append([]byte{}, sel...), rootBytes...)
	txh, rcpt, txType, err := sendTx(ctx, rpc, cl, chainID, priv, &contract, big.NewInt(0), 200_000, data)
	if err != nil {
		return fmt.Errorf("anchor tx: %w", err)
	}
	if rcpt == nil {
		return fmt.Errorf("anchor tx %s: no receipt within timeout", txh.Hex())
	}
	if rcpt.Status != evm.ReceiptStatusSuccessful {
		return fmt.Errorf("anchor tx %s reverted (onlyOwner? signer %s)", txh.Hex(), signer.Hex())
	}
	// Read back count() (0x06661abd) and latestRoot() (0xd7b0fef1) to confirm.
	countRaw, _ := cl.CallContract(ctx, evm.CallMsg{To: &contract, Data: evm.Keccak256([]byte("count()"))[:4]}, nil)
	latestRaw, _ := cl.CallContract(ctx, evm.CallMsg{To: &contract, Data: evm.Keccak256([]byte("latestRoot()"))[:4]}, nil)
	out := map[string]any{
		"chainId":      chainID.String(),
		"contract":     contract.Hex(),
		"signer":       signer.Hex(),
		"anchoredRoot": "0x" + hex.EncodeToString(rootBytes),
		"txHash":       txh.Hex(),
		"block":        rcpt.BlockNumber.Uint64(),
		"txType":       txType,
		"count":        new(big.Int).SetBytes(countRaw).String(),
		"latestRoot":   "0x" + hex.EncodeToString(latestRaw),
		"rootMatches":  len(latestRaw) == 32 && string(latestRaw) == string(rootBytes),
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(b))
	return nil
}

type result struct {
	ChainID       string `json:"chainId"`
	SignerAddr    string `json:"signerAddr"`
	SignerKMSRef  string `json:"signerKmsRef,omitempty"`
	KMSStored     bool   `json:"kmsStored"`
	FundTx        string `json:"fundTx,omitempty"`
	SignerBalWei  string `json:"signerBalanceWei"`
	ContractAddr  string `json:"contractAddr,omitempty"`
	DeployTx      string `json:"deployTx,omitempty"`
	DeployBlock   uint64 `json:"deployBlock,omitempty"`
	OwnerVerified bool   `json:"ownerVerified"`
}

func bootstrap(ctx context.Context) error {
	rpc := env.Or("RPC_URL", "")
	if rpc == "" {
		return fmt.Errorf("RPC_URL required")
	}
	cl, err := evm.DialContext(ctx, rpc)
	if err != nil {
		return fmt.Errorf("dial %s: %w", rpc, err)
	}
	defer cl.Close()
	chainID, err := cl.ChainID(ctx)
	if err != nil {
		return fmt.Errorf("chainID: %w", err)
	}
	res := result{ChainID: chainID.String()}

	// 1) Signer key: reuse SIGNER_KEY or generate a fresh one.
	var priv *ecdsa.PrivateKey
	generated := false
	if sk := env.Or("SIGNER_KEY", ""); sk != "" {
		if priv, err = evm.HexToECDSA(trim0x(sk)); err != nil {
			return fmt.Errorf("parse SIGNER_KEY: %w", err)
		}
	} else {
		if priv, err = evm.GenerateKey(); err != nil {
			return fmt.Errorf("generate signer key: %w", err)
		}
		generated = true
	}
	signer := evm.PubkeyToAddress(priv.PublicKey)
	res.SignerAddr = signer.Hex()

	// 2) Store the private key in KMS (never printed, never on disk).
	kmsPath := env.Or("KMS_PATH", "treasury-anchor")
	kmsKey := env.Or("KMS_KEY", "TREASURY_ANCHOR_SIGNER_KEY")
	res.SignerKMSRef = fmt.Sprintf("%s/%s/%s", env.Or("KMS_ORG", "hanzo"), kmsPath, kmsKey)
	if env.Or("KMS_CLIENT_ID", "") != "" {
		privHex := hex.EncodeToString(evm.FromECDSA(priv))
		if err := kmsPut(ctx, kmsPath, kmsKey, privHex); err != nil {
			return fmt.Errorf("kms put %s: %w", res.SignerKMSRef, err)
		}
		res.KMSStored = true
	} else if generated {
		return fmt.Errorf("generated a new signer but KMS_CLIENT_ID unset — refusing to lose the key")
	}

	// 3) Fund the signer from a funded genesis account (only if short).
	fundEth := env.Or("FUND_ETH", "10")
	want := new(big.Int).Mul(etherToWei(fundEth), big.NewInt(1))
	bal, err := cl.BalanceAt(ctx, signer, nil)
	if err != nil {
		return fmt.Errorf("balance: %w", err)
	}
	if bal.Cmp(want) < 0 {
		anvil := env.Or("ANVIL_KEY", "")
		if anvil == "" {
			return fmt.Errorf("signer underfunded (%s wei) and ANVIL_KEY unset — fund %s with >= %s wei", bal, signer.Hex(), want)
		}
		fpriv, err := evm.HexToECDSA(trim0x(anvil))
		if err != nil {
			return fmt.Errorf("parse ANVIL_KEY: %w", err)
		}
		topUp := new(big.Int).Sub(want, bal)
		txh, _, _, err := sendTx(ctx, rpc, cl, chainID, fpriv, &signer, topUp, 21000, nil)
		if err != nil {
			return fmt.Errorf("fund tx: %w", err)
		}
		res.FundTx = txh.Hex()
		if bal, err = cl.BalanceAt(ctx, signer, nil); err != nil {
			return fmt.Errorf("balance after fund: %w", err)
		}
	}
	res.SignerBalWei = bal.String()

	// 4) Deploy TreasuryAnchor (constructor sets owner = signer) unless one was given.
	contract := env.Or("CONTRACT", "")
	if contract == "" {
		code, err := loadBytecode()
		if err != nil {
			return err
		}
		gas, err := cl.EstimateGas(ctx, evm.CallMsg{From: signer, To: nil, Data: code})
		if err != nil {
			gas = 1_000_000 // generous fallback; ~916-byte contract deploys well under this
		} else {
			gas = gas + gas/5 // +20% headroom
		}
		txh, rcpt, _, err := sendTx(ctx, rpc, cl, chainID, priv, nil, big.NewInt(0), gas, code)
		if err != nil {
			return fmt.Errorf("deploy tx: %w", err)
		}
		res.DeployTx = txh.Hex()
		if rcpt == nil {
			return fmt.Errorf("deploy tx %s: no receipt within timeout", txh.Hex())
		}
		if rcpt.Status != evm.ReceiptStatusSuccessful {
			return fmt.Errorf("deploy tx %s reverted (status 0)", txh.Hex())
		}
		res.ContractAddr = rcpt.ContractAddress.Hex()
		res.DeployBlock = rcpt.BlockNumber.Uint64()
		contract = rcpt.ContractAddress.Hex()
	} else {
		res.ContractAddr = contract
	}

	// 5) Verify owner() == signer (proves the contract is anchor-ready for this signer).
	owner, err := callOwner(ctx, cl, evm.HexToAddress(contract))
	if err != nil {
		return fmt.Errorf("verify owner(): %w", err)
	}
	res.OwnerVerified = owner == signer

	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))
	if !res.OwnerVerified {
		return fmt.Errorf("owner mismatch: contract owner %s != signer %s", owner.Hex(), signer.Hex())
	}
	return nil
}

// sendTx builds, signs and sends a DynamicFeeTx, then waits (bounded) for its receipt.
// to == nil is contract creation.
func sendTx(ctx context.Context, rpcURL string, cl *evm.Client, chainID *big.Int, priv *ecdsa.PrivateKey, to *evm.Address, value *big.Int, gas uint64, data []byte) (evm.Hash, *evm.Receipt, uint8, error) {
	from := evm.PubkeyToAddress(priv.PublicKey)
	nonce, err := cl.PendingNonceAt(ctx, from)
	if err != nil {
		return evm.Hash{}, nil, 0, fmt.Errorf("nonce: %w", err)
	}
	tipCap, feeCap, err := dynamicFees(ctx, rpcURL, cl)
	if err != nil {
		return evm.Hash{}, nil, 0, err
	}
	tx := evm.NewTx(&evm.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		To:        to,
		Value:     value,
		Gas:       gas,
		GasTipCap: tipCap,
		GasFeeCap: feeCap,
		Data:      data,
	})
	signed, err := evm.SignTx(tx, evm.LatestSignerForChainID(chainID), priv)
	if err != nil {
		return evm.Hash{}, nil, 0, fmt.Errorf("sign: %w", err)
	}
	if err := cl.SendTransaction(ctx, signed); err != nil {
		return signed.Hash(), nil, signed.Type(), fmt.Errorf("send: %w", err)
	}
	for range 45 {
		if r, rerr := cl.TransactionReceipt(ctx, signed.Hash()); rerr == nil && r != nil {
			return signed.Hash(), r, signed.Type(), nil
		}
		select {
		case <-ctx.Done():
			return signed.Hash(), nil, signed.Type(), ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return signed.Hash(), nil, signed.Type(), nil
}

// latestBaseFee fetches baseFeePerGas from eth_getBlockByNumber("latest", false)
// (lux.network/crypto/evm does not yet expose HeaderByNumber).
func latestBaseFee(ctx context.Context, rpcURL string) (*big.Int, error) {
	body := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["latest",false]}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rpcURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var out struct {
		Result struct {
			BaseFeePerGas string `json:"baseFeePerGas"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, fmt.Errorf("eth_getBlockByNumber (%d): %s", out.Error.Code, out.Error.Message)
	}
	hexVal := trim0x(out.Result.BaseFeePerGas)
	if hexVal == "" {
		return nil, nil
	}
	bf, ok := new(big.Int).SetString(hexVal, 16)
	if !ok {
		return nil, fmt.Errorf("invalid baseFeePerGas %q", out.Result.BaseFeePerGas)
	}
	return bf, nil
}

// dynamicFees — identical to apps/treasury/anchor_evm.go's dynamicFees. See its doc.
func dynamicFees(ctx context.Context, rpcURL string, cl *evm.Client) (tipCap, feeCap *big.Int, err error) {
	baseFee, err := latestBaseFee(ctx, rpcURL)
	if err != nil {
		return nil, nil, fmt.Errorf("latest header (base fee): %w", err)
	}
	if baseFee == nil || baseFee.Sign() == 0 {
		gp, gerr := cl.SuggestGasPrice(ctx)
		if gerr != nil {
			return nil, nil, fmt.Errorf("gas price: %w", gerr)
		}
		return gp, gp, nil
	}
	tipCap, err = cl.SuggestGasTipCap(ctx)
	if err != nil || tipCap == nil {
		tipCap = big.NewInt(0)
	}
	if minTip := big.NewInt(1_000_000_000); tipCap.Cmp(minTip) < 0 {
		tipCap = minTip
	}
	feeCap = new(big.Int).Add(new(big.Int).Mul(baseFee, big.NewInt(2)), tipCap)
	return tipCap, feeCap, nil
}

// callOwner reads TreasuryAnchor.owner() (selector 0x8da5cb5b).
func callOwner(ctx context.Context, cl *evm.Client, contract evm.Address) (evm.Address, error) {
	sel := evm.Keccak256([]byte("owner()"))[:4]
	out, err := cl.CallContract(ctx, evm.CallMsg{To: &contract, Data: sel}, nil)
	if err != nil {
		return evm.Address{}, err
	}
	return evm.UnpackAddress(out)
}

// kmsPut stores value at org/path/name over the KMS HTTP API, with a token from
// IAM's client_credentials grant asking the minimal scope (iam.ClientCredentials):
// a KMS write needs the identity, never Hanzo Factory scopes the application declares.
func kmsPut(ctx context.Context, path, name, value string) error {
	kms := strings.TrimRight(env.Or("KMS_ADDR", "http://kms.zt"), "/")
	issuer := strings.TrimRight(env.Or("IAM_ADDR", "http://iam.zt"), "/")
	org := env.Or("KMS_ORG", "hanzo")

	tok, err := iam.ClientCredentials(ctx, env.Or("KMS_CLIENT_ID", ""), env.Or("KMS_CLIENT_SECRET", ""), issuer+"/v1/iam/oauth/token", "").Token()
	if err != nil {
		return fmt.Errorf("iam token: %w", err)
	}
	// env=prod: the KMSSecret operator reads storage keyed by {path}/{env}/{name}
	// (kms/secrets layout). Omitting env lands the key at "default", where the
	// operator's prod-scoped sync can't see it.
	payload, _ := json.Marshal(map[string]string{"path": path, "name": name, "env": env.Or("KMS_ENV", "prod"), "value": value})
	pReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, kms+"/v1/kms/orgs/"+url.PathEscape(org)+"/secrets", bytes.NewReader(payload))
	pReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	pReq.Header.Set("Content-Type", "application/json")
	pResp, err := cloudzt.HTTPClient(30 * time.Second).Do(pReq)
	if err != nil {
		return fmt.Errorf("kms put: %w", err)
	}
	defer pResp.Body.Close()
	if pResp.StatusCode != http.StatusCreated && pResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(pResp.Body)
		return fmt.Errorf("kms put status %d: %s", pResp.StatusCode, b)
	}
	return nil
}

func loadBytecode() ([]byte, error) {
	hexStr := env.Or("ANCHOR_BYTECODE", "")
	if hexStr == "" {
		if f := env.Or("ANCHOR_BYTECODE_FILE", ""); f != "" {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, fmt.Errorf("read ANCHOR_BYTECODE_FILE: %w", err)
			}
			hexStr = strings.TrimSpace(string(b))
		}
	}
	if hexStr == "" {
		return nil, fmt.Errorf("ANCHOR_BYTECODE or ANCHOR_BYTECODE_FILE required for deploy")
	}
	code, err := hex.DecodeString(trim0x(hexStr))
	if err != nil {
		return nil, fmt.Errorf("decode bytecode: %w", err)
	}
	return code, nil
}

func etherToWei(eth string) *big.Int {
	f, _, err := big.ParseFloat(strings.TrimSpace(eth), 10, 256, big.ToNearestEven)
	if err != nil {
		f = big.NewFloat(10)
	}
	wei, _ := new(big.Float).Mul(f, big.NewFloat(1e18)).Int(nil)
	return wei
}

func trim0x(s string) string {
	if len(s) >= 2 && (s[:2] == "0x" || s[:2] == "0X") {
		return s[2:]
	}
	return s
}
