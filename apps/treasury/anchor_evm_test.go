package treasury

import (
	"context"
	"fmt"
	"math/big"
	"testing"

	"lux.network/crypto/evm"
)

// recoverSender recovers the signer address of a signed tx via evm.SigToPub
// (lux.network/crypto/evm does not yet expose Sender).
func recoverSender(s evm.Signer, tx *evm.Transaction) (evm.Address, error) {
	v, r, sv := tx.RawSignatureValues()
	if v == nil || r == nil || sv == nil {
		return evm.Address{}, fmt.Errorf("unsigned transaction")
	}
	var recID byte
	if tx.Type() == evm.DynamicFeeTxType {
		recID = byte(v.Uint64())
	} else if cid := s.ChainID(); cid != nil && cid.Sign() > 0 {
		base := new(big.Int).Add(new(big.Int).Mul(cid, big.NewInt(2)), big.NewInt(35))
		recID = byte(new(big.Int).Sub(v, base).Uint64())
	} else {
		recID = byte(v.Uint64() - 27)
	}
	var sig [evm.SignatureLength]byte
	r.FillBytes(sig[:32])
	sv.FillBytes(sig[32:64])
	sig[64] = recID
	pub, err := evm.SigToPub(s.Hash(tx).Bytes(), sig[:])
	if err != nil {
		return evm.Address{}, err
	}
	return evm.PubkeyToAddress(*pub), nil
}

// TestAnchorSignerClient proves the anchor's signing was decoupled from a single
// in-process key into a quorum-gateable client WITHOUT changing the on-chain result:
//   - keySigner (the local KMS key path) still produces a tx that recovers to its
//     address — byte-identical to the reference types.SignTx.
//   - a bound quorum signer (BindAnchorSigner — the reserve's treasury MPC wallet)
//     WINS over any local key, is invoked exactly once, and its tx recovers to the
//     bound address. This is the "single-signer → MPC treasury sign, quorum-gated"
//     path, exercised with a stand-in ring signer (the real ring is a config swap).
func TestAnchorSignerClient(t *testing.T) {
	chainID := big.NewInt(defaultHanzoChainID)
	evmSigner := evm.LatestSignerForChainID(chainID)
	to := evm.HexToAddress("0x00112233445566778899aabbccddeeff00112233")
	newTx := func() *evm.Transaction {
		return evm.NewTx(&evm.LegacyTx{
			Nonce: 7, To: &to, Value: big.NewInt(0),
			Gas: anchorGasLimit, GasPrice: big.NewInt(1_000_000_000), Data: append(selfTxMagic, []byte("root")...),
		})
	}

	// ── keySigner: client output == reference evm.SignTx, recovers to address ──
	priv, err := evm.GenerateKey()
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	ks := keySigner{priv: priv}
	sig, err := ks.signHash(context.Background(), evmSigner.Hash(newTx()).Bytes())
	if err != nil {
		t.Fatalf("keySigner sign: %v", err)
	}
	signed, err := newTx().WithSignature(evmSigner, sig)
	if err != nil {
		t.Fatalf("apply signature: %v", err)
	}
	sender, err := recoverSender(evmSigner, signed)
	if err != nil {
		t.Fatalf("recover sender: %v", err)
	}
	if sender != ks.address() {
		t.Fatalf("keySigner tx recovered to %s, want %s", sender, ks.address())
	}
	ref, err := evm.SignTx(newTx(), evmSigner, priv)
	if err != nil {
		t.Fatalf("reference SignTx: %v", err)
	}
	if signed.Hash() != ref.Hash() {
		t.Fatalf("client-signed tx %s != reference SignTx %s", signed.Hash().Hex(), ref.Hash().Hex())
	}

	// ── mpcSigner (quorum-gated) via BindAnchorSigner wins over the local key ──
	ringPriv, err := evm.GenerateKey()
	if err != nil {
		t.Fatalf("gen ring key: %v", err)
	}
	ringAddr := evm.PubkeyToAddress(ringPriv.PublicKey)
	called := 0
	BindAnchorSigner(ringAddr, func(_ context.Context, hash []byte) ([]byte, error) {
		called++
		return evm.Sign(hash, ringPriv)
	})
	t.Cleanup(func() { BindAnchorSigner(evm.Address{}, nil) })

	a := &anchorer{} // NO local key: only the bound quorum signer is available
	sgn, err := a.signer(context.Background())
	if err != nil {
		t.Fatalf("signer() with bound quorum signer: %v", err)
	}
	if sgn.address() != ringAddr {
		t.Fatalf("bound signer address %s, want ring %s", sgn.address(), ringAddr)
	}
	rsig, err := sgn.signHash(context.Background(), evmSigner.Hash(newTx()).Bytes())
	if err != nil {
		t.Fatalf("mpc sign: %v", err)
	}
	rsigned, err := newTx().WithSignature(evmSigner, rsig)
	if err != nil {
		t.Fatalf("apply mpc signature: %v", err)
	}
	rsender, err := recoverSender(evmSigner, rsigned)
	if err != nil {
		t.Fatalf("recover mpc sender: %v", err)
	}
	if rsender != ringAddr {
		t.Fatalf("quorum-signed tx recovered to %s, want ring %s", rsender, ringAddr)
	}
	if called != 1 {
		t.Fatalf("quorum signer invoked %d times, want exactly 1", called)
	}

	// configured() must hold with a bound signer even with no local key (rpc set).
	a.rpcURL = "http://hanzod-rpc-internal/v1/chain/c/rpc"
	if !a.configured(context.Background()) {
		t.Fatal("bound quorum signer must satisfy configured() without a local key")
	}
}
