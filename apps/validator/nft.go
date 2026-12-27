package validator

// nft.go — the NFT-ownership trust boundary. A caller proves control of a wallet
// (a challenge signed with personal_sign, address recovered here) AND that the
// wallet holds a Validator-tier GenesisNFT on Ethereum mainnet (ownerOf read
// against the canonical ERC-721). Only then is a slot entitlement admitted.
//
// Read logic mirrors ~/work/lux/state/pkg/bridge/nft_scanner.go (luxfi/geth
// ethclient + ERC-721 ABI); signature recovery mirrors apps/wallet/anchor.go
// (luxfi/crypto SigToPub/PubkeyToAddress). One dependency set, reused.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"lux.network/crypto/evm"
)

// GenesisNFTContract is the ETH-mainnet ERC-721 whose Validator-tier tokens gate
// validator onboarding. Overridable via VALIDATORS_NFT_CONTRACT for testnet, but
// this is the live mainnet address (50 minted / 28 holders as of the Genesis
// re-mint). NEVER the dead C-Chain copy or the GaugeController mis-address.
const GenesisNFTContract = "0x31e0F919C67ceDd2Bc3E294340Dc900735810311"

// nftReader reads ownership from an EVM chain. Config-driven (RPC + contract)
// so testnet points at a testnet deployment without a code change.
type nftReader struct {
	rpc      string
	contract evm.Address
	// validatorSlots is the Validator-tier bound: tokenIds in [1, validatorSlots]
	// are validator slots (the tokenId IS the slot). Matches the portal's
	// VALIDATOR_SLOTS_AUTHORIZED and lux/tokenomics eth-authorized-supply.
	validatorSlots uint64
}

func newNFTReader(rpcURL, contract string, validatorSlots uint64) (*nftReader, error) {
	return &nftReader{
		rpc:            rpcURL,
		contract:       evm.HexToAddress(contract),
		validatorSlots: validatorSlots,
	}, nil
}

// isValidatorTier reports whether tokenId is a Validator-tier slot. The tokenId
// IS the slot; slots 1..validatorSlots are the authorized validator tier.
func (r *nftReader) isValidatorTier(tokenID uint64) bool {
	return tokenID >= 1 && tokenID <= r.validatorSlots
}

// ownerOf reads the on-chain owner of tokenId. A revert (nonexistent token)
// surfaces as an error, never a zero address masquerading as an owner.
func (r *nftReader) ownerOf(ctx context.Context, tokenID uint64) (evm.Address, error) {
	cl, err := evm.DialContext(ctx, r.rpc)
	if err != nil {
		return evm.Address{}, fmt.Errorf("dial eth rpc: %w", err)
	}
	defer cl.Close()

	data := evm.PackCall("ownerOf(uint256)", evm.PackUint256(new(big.Int).SetUint64(tokenID)))
	out, err := cl.CallContract(ctx, evm.CallMsg{To: &r.contract, Data: data}, nil)
	if err != nil {
		return evm.Address{}, fmt.Errorf("ownerOf(%d) call: %w", tokenID, err)
	}
	owner, err := evm.UnpackAddress(out)
	if err != nil {
		return evm.Address{}, fmt.Errorf("ownerOf(%d) decode: %w", tokenID, err)
	}
	return owner, nil
}

// verifyOwnership confirms `addr` is the on-chain owner of a Validator-tier
// tokenId. It fails closed: a non-validator tier, a read error, or an owner
// mismatch all reject. This is the on-chain half of the entitlement proof; the
// wallet-control half is recoverSigner.
func (r *nftReader) verifyOwnership(ctx context.Context, tokenID uint64, addr evm.Address) error {
	if !r.isValidatorTier(tokenID) {
		return fmt.Errorf("token %d is not a Validator-tier slot (1..%d)", tokenID, r.validatorSlots)
	}
	owner, err := r.ownerOf(ctx, tokenID)
	if err != nil {
		return err
	}
	if owner != addr {
		return fmt.Errorf("wallet %s does not own validator slot %d (owner is %s)", addr.Hex(), tokenID, owner.Hex())
	}
	return nil
}

// ── wallet-control proof (EIP-191 personal_sign) ────────────────────────────

// challengeMessage is the canonical human-readable string the caller signs with
// personal_sign. The server reconstructs it verbatim from the VALIDATED org
// (JWT), the requested tokenId, and the issued nonce — so a signature is bound
// to (org, slot, nonce) and cannot be replayed for a different org/slot/session.
func challengeMessage(org string, tokenID uint64, nonce string) string {
	return "Lux Validator Onboarding\n" +
		"Organization: " + org + "\n" +
		"Validator slot: " + strconv.FormatUint(tokenID, 10) + "\n" +
		"Nonce: " + nonce
}

// recoverSigner recovers the Ethereum address that produced an EIP-191
// personal_sign signature over `message`. sigHex is the 65-byte r‖s‖v signature
// (v as 27/28 or 0/1) as returned by window.ethereum personal_sign. Mirrors the
// recovery in apps/wallet/anchor.go.
func recoverSigner(message, sigHex string) (evm.Address, error) {
	sig, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(sigHex), "0x"))
	if err != nil {
		return evm.Address{}, fmt.Errorf("decode signature hex: %w", err)
	}
	if len(sig) != 65 {
		return evm.Address{}, fmt.Errorf("signature must be 65 bytes, got %d", len(sig))
	}
	// personal_sign yields v ∈ {27,28}; evm.SigToPub wants {0,1}.
	if sig[64] >= 27 {
		sig[64] -= 27
	}
	if sig[64] > 1 {
		return evm.Address{}, fmt.Errorf("invalid signature recovery id %d", sig[64])
	}
	pub, err := evm.SigToPub(personalSignHash(message), sig)
	if err != nil {
		return evm.Address{}, fmt.Errorf("recover pubkey: %w", err)
	}
	return evm.PubkeyToAddress(*pub), nil
}

// personalSignHash is the EIP-191 digest: keccak256("\x19Ethereum Signed
// Message:\n" + len(msg) + msg). This is exactly what an EIP-1193 wallet hashes
// for personal_sign, so recovering over it yields the signing wallet.
func personalSignHash(message string) []byte {
	prefixed := "\x19Ethereum Signed Message:\n" + strconv.Itoa(len(message)) + message
	return evm.Keccak256([]byte(prefixed))
}

// newNonce returns a 128-bit random hex nonce for a challenge.
func newNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
