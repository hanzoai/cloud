// SPDX-License-Identifier: Apache-2.0 OR MIT

package governance

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"golang.org/x/crypto/sha3"
	"lux.network/crypto/secp256k1"
)

// secp256k1HalfN is floor(N / 2) for secp256k1, used to enforce EIP-2 low-S
// signature non-malleability consistently across CGO_ENABLED=0 and cgo builds.
var secp256k1HalfN = func() *big.Int {
	n := secp256k1.S256().Params().N
	return new(big.Int).Rsh(new(big.Int).Set(n), 1)
}()

// DomainSeparator computes the EIP-712 domain separator hash.
func (d EIP712Domain) DomainSeparator() [32]byte {
	typeHash := Keccak256Bytes([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	nameHash := Keccak256Bytes([]byte(d.Name))
	verHash := Keccak256Bytes([]byte(d.Version))

	var chainWord [32]byte
	binary.BigEndian.PutUint64(chainWord[24:], d.ChainID)

	var addrWord [32]byte
	if raw, err := decodeAddressBytes(d.VerifyingContract); err == nil {
		copy(addrWord[12:], raw[:])
	}
	return Keccak256Bytes(typeHash[:], nameHash[:], verHash[:], chainWord[:], addrWord[:])
}

// TypedDataDigest computes keccak256("\x19\x01" || domainSeparator || structHash).
func (d EIP712Domain) TypedDataDigest(structHash [32]byte) [32]byte {
	sep := d.DomainSeparator()
	return Keccak256Bytes([]byte{0x19, 0x01}, sep[:], structHash[:])
}

// KeyPair holds an ephemeral runtime secp256k1 signing key and its EIP-55 EVM address.
type KeyPair struct {
	priv               *secp256k1.PrivateKey
	uncompressedPubKey []byte
	compressedPubKey   []byte
	address            string
}

// GenerateKeyPair creates a fresh cryptographically random secp256k1 keypair at runtime.
func GenerateKeyPair() (*KeyPair, error) {
	priv, err := secp256k1.NewPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("governance: generate secp256k1 key: %w", err)
	}
	return keyPairFromPrivate(priv)
}

// KeyPairFromSeed deterministically derives an ephemeral secp256k1 keypair from
// domain-separated bytes for reproducible tests and benchmarks without hardcoding secrets.
func KeyPairFromSeed(seed []byte) (*KeyPair, error) {
	if len(seed) == 0 {
		return nil, errors.New("governance: empty key seed")
	}
	for counter := uint64(0); counter < 1024; counter++ {
		var ctr [8]byte
		binary.BigEndian.PutUint64(ctr[:], counter)
		digest := Keccak256Bytes([]byte("governance:seed:v1:"), seed, ctr[:])
		priv, err := secp256k1.ToPrivateKey(digest[:])
		if err == nil {
			return keyPairFromPrivate(priv)
		}
	}
	return nil, errors.New("governance: failed to derive secp256k1 key from seed")
}

func keyPairFromPrivate(priv *secp256k1.PrivateKey) (*KeyPair, error) {
	ec := priv.ToECDSA()
	uncompressed := make([]byte, 65)
	uncompressed[0] = 0x04
	copy(uncompressed[1:33], secp256k1.PaddedBigBytes(ec.PublicKey.X, 32))
	copy(uncompressed[33:65], secp256k1.PaddedBigBytes(ec.PublicKey.Y, 32))
	compressed := secp256k1.CompressPubkey(ec.PublicKey.X, ec.PublicKey.Y)

	addr, err := AddressFromUncompressedPubKey(uncompressed)
	if err != nil {
		return nil, err
	}
	return &KeyPair{
		priv:               priv,
		uncompressedPubKey: uncompressed,
		compressedPubKey:   compressed,
		address:            addr,
	}, nil
}

// Address returns the EIP-55 checksummed EVM address.
func (k *KeyPair) Address() string { return k.address }

// SignDigest produces a 65-byte canonical low-S recoverable secp256k1 ECDSA signature.
func (k *KeyPair) SignDigest(digest [32]byte) (string, error) {
	if k == nil || k.priv == nil {
		return "", errors.New("governance: nil keypair")
	}
	sig, err := secp256k1.Sign(digest[:], k.priv.Bytes())
	if err != nil {
		return "", fmt.Errorf("governance: sign digest: %w", err)
	}
	if len(sig) != 65 {
		return "", fmt.Errorf("governance: unexpected signature length %d", len(sig))
	}
	return "0x" + hex.EncodeToString(sig), nil
}

// Keccak256Bytes returns the 32-byte legacy Ethereum Keccak-256 digest.
func Keccak256Bytes(parts ...[]byte) [32]byte {
	h := sha3.NewLegacyKeccak256()
	for _, p := range parts {
		_, _ = h.Write(p)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// SHA256Hex returns the lowercase hex SHA-256 digest of all concatenated parts.
func SHA256Hex(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// CanonicalJSON marshals v deterministically (Go encoding/json sorts map keys).
func CanonicalJSON(v any) ([]byte, error) {
	return json.Marshal(v)
}

// AddressFromUncompressedPubKey derives an EIP-55 checksummed EVM address.
func AddressFromUncompressedPubKey(uncompressed []byte) (string, error) {
	if len(uncompressed) != 65 || uncompressed[0] != 0x04 {
		return "", errors.New("governance: expected 65-byte uncompressed secp256k1 public key")
	}
	digest := Keccak256Bytes(uncompressed[1:])
	return ToChecksumAddress(digest[12:]), nil
}

// ToChecksumAddress encodes a 20-byte EVM address with an EIP-55 checksum.
func ToChecksumAddress(addr []byte) string {
	lower := hex.EncodeToString(addr)
	hash := Keccak256Bytes([]byte(lower))
	hashHex := hex.EncodeToString(hash[:])
	var b strings.Builder
	b.Grow(42)
	b.WriteString("0x")
	for i := 0; i < len(lower); i++ {
		c := lower[i]
		if c >= 'a' && c <= 'f' && hashHex[i] >= '8' {
			b.WriteByte(c - 32)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// NormalizeAddress validates and returns the canonical EIP-55 EVM address.
func NormalizeAddress(addr string) (string, error) {
	raw, err := decodeAddressBytes(addr)
	if err != nil {
		return "", err
	}
	return ToChecksumAddress(raw[:]), nil
}

// SameAddress compares two EVM addresses after canonical EIP-55 normalization.
func SameAddress(a, b string) bool {
	na, errA := NormalizeAddress(a)
	nb, errB := NormalizeAddress(b)
	return errA == nil && errB == nil && na == nb
}

func decodeAddressBytes(addr string) ([20]byte, error) {
	var out [20]byte
	raw, err := decodeHex(addr)
	if err != nil || len(raw) != 20 {
		return out, fmt.Errorf("%w: invalid EVM address %q", ErrInvalidRequest, addr)
	}
	copy(out[:], raw)
	return out, nil
}

func decodeHex(s string) ([]byte, error) {
	trimmed := strings.TrimSpace(s)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	return hex.DecodeString(trimmed)
}

// RecoverSignerAddress recovers the EIP-55 EVM address from a 32-byte digest and
// a 65-byte recoverable secp256k1 signature hex string. Rejects EIP-2 high-S signatures.
func RecoverSignerAddress(digest [32]byte, sigHex string) (string, error) {
	sig, err := decodeHex(sigHex)
	if err != nil || len(sig) != 65 {
		return "", fmt.Errorf("%w: signature must be 65 bytes", ErrInvalidSignature)
	}
	sVal := new(big.Int).SetBytes(sig[32:64])
	if sVal.Sign() <= 0 || sVal.Cmp(secp256k1HalfN) > 0 {
		return "", fmt.Errorf("%w: non-canonical high-S or zero S value", ErrInvalidSignature)
	}
	normalized := make([]byte, 65)
	copy(normalized, sig)
	switch normalized[64] {
	case 0, 1:
	case 27, 28:
		normalized[64] -= 27
	default:
		return "", fmt.Errorf("%w: invalid recovery id %d", ErrInvalidSignature, normalized[64])
	}

	pub, err := secp256k1.RecoverPubkey(digest[:], normalized)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	addr, err := AddressFromUncompressedPubKey(pub)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	return addr, nil
}

// ProposalDigest computes the EIP-712 digest for a ProposalRequest.
func ProposalDigest(domain EIP712Domain, req ProposalRequest) ([32]byte, error) {
	actionsRaw, err := CanonicalJSON(req.Actions)
	if err != nil {
		return [32]byte{}, err
	}
	proposerNorm, err := NormalizeAddress(req.Proposer)
	if err != nil {
		return [32]byte{}, err
	}
	typeHash := Keccak256Bytes([]byte("ProposalSubmission(address proposer,bytes32 titleHash,bytes32 descriptionHash,bytes32 actionsHash,bytes32 saltHash)"))
	titleHash := Keccak256Bytes([]byte(req.Title))
	descHash := Keccak256Bytes([]byte(req.Description))
	actionsHash := Keccak256Bytes(actionsRaw)
	saltHash := Keccak256Bytes([]byte(req.Salt))
	var addrWord [32]byte
	rawAddr, _ := decodeAddressBytes(proposerNorm)
	copy(addrWord[12:], rawAddr[:])

	structHash := Keccak256Bytes(typeHash[:], addrWord[:], titleHash[:], descHash[:], actionsHash[:], saltHash[:])
	return domain.TypedDataDigest(structHash), nil
}

// SignProposal signs a ProposalRequest with key under domain.
func SignProposal(domain EIP712Domain, key *KeyPair, req ProposalRequest) (ProposalRequest, error) {
	if key == nil {
		return ProposalRequest{}, errors.New("governance: nil proposer key")
	}
	req.Proposer = key.Address()
	digest, err := ProposalDigest(domain, req)
	if err != nil {
		return ProposalRequest{}, err
	}
	sig, err := key.SignDigest(digest)
	if err != nil {
		return ProposalRequest{}, err
	}
	req.Signature = sig
	return req, nil
}

// BallotDigest computes the EIP-712 digest for a SignedBallot.
func BallotDigest(domain EIP712Domain, b SignedBallot) ([32]byte, error) {
	voterNorm, err := NormalizeAddress(b.Voter)
	if err != nil {
		return [32]byte{}, err
	}
	typeHash := Keccak256Bytes([]byte("Ballot(bytes32 proposalIdHash,address voter,uint8 support,uint64 snapshotEpoch,uint64 nonce,bytes32 reasonHash)"))
	propHash := Keccak256Bytes([]byte(b.ProposalID))
	reasonHash := Keccak256Bytes([]byte(b.Reason))
	var addrWord [32]byte
	rawAddr, _ := decodeAddressBytes(voterNorm)
	copy(addrWord[12:], rawAddr[:])

	var supportWord, epochWord, nonceWord [32]byte
	supportWord[31] = byte(b.Support)
	binary.BigEndian.PutUint64(epochWord[24:], b.SnapshotEpoch)
	binary.BigEndian.PutUint64(nonceWord[24:], b.Nonce)

	structHash := Keccak256Bytes(typeHash[:], propHash[:], addrWord[:], supportWord[:], epochWord[:], nonceWord[:], reasonHash[:])
	return domain.TypedDataDigest(structHash), nil
}

// SignBallot signs a ballot with key under domain.
func SignBallot(domain EIP712Domain, key *KeyPair, b SignedBallot) (SignedBallot, error) {
	if key == nil {
		return SignedBallot{}, errors.New("governance: nil voter key")
	}
	b.Voter = key.Address()
	digest, err := BallotDigest(domain, b)
	if err != nil {
		return SignedBallot{}, err
	}
	sig, err := key.SignDigest(digest)
	if err != nil {
		return SignedBallot{}, err
	}
	b.Signature = sig
	return b, nil
}

// EmergencyPauseDigest computes the EIP-712 digest for an EmergencyPauseRequest.
func EmergencyPauseDigest(domain EIP712Domain, req EmergencyPauseRequest) ([32]byte, error) {
	guardNorm, err := NormalizeAddress(req.Guardian)
	if err != nil {
		return [32]byte{}, err
	}
	typeHash := Keccak256Bytes([]byte("EmergencyPause(address guardian,bytes32 targetHash,int64 durationNs,bytes32 reasonHash,uint64 nonce)"))
	targetHash := Keccak256Bytes([]byte(req.Target))
	reasonHash := Keccak256Bytes([]byte(req.Reason))
	var addrWord, durWord, nonceWord [32]byte
	rawAddr, _ := decodeAddressBytes(guardNorm)
	copy(addrWord[12:], rawAddr[:])
	binary.BigEndian.PutUint64(durWord[24:], uint64(req.Duration.Nanoseconds()))
	binary.BigEndian.PutUint64(nonceWord[24:], req.Nonce)

	structHash := Keccak256Bytes(typeHash[:], addrWord[:], targetHash[:], durWord[:], reasonHash[:], nonceWord[:])
	return domain.TypedDataDigest(structHash), nil
}

// SignEmergencyPause signs an EmergencyPauseRequest with key under domain.
func SignEmergencyPause(domain EIP712Domain, key *KeyPair, req EmergencyPauseRequest) (EmergencyPauseRequest, error) {
	if key == nil {
		return EmergencyPauseRequest{}, errors.New("governance: nil guardian key")
	}
	req.Guardian = key.Address()
	digest, err := EmergencyPauseDigest(domain, req)
	if err != nil {
		return EmergencyPauseRequest{}, err
	}
	sig, err := key.SignDigest(digest)
	if err != nil {
		return EmergencyPauseRequest{}, err
	}
	req.Signature = sig
	return req, nil
}

// ForkBundleDigest computes the EIP-712 digest for a ForkBundle's bundleDigest.
func ForkBundleDigest(domain EIP712Domain, bundleDigest string) [32]byte {
	typeHash := Keccak256Bytes([]byte("ForkBundle(bytes32 bundleDigestHash)"))
	dHash := Keccak256Bytes([]byte(bundleDigest))
	structHash := Keccak256Bytes(typeHash[:], dHash[:])
	return domain.TypedDataDigest(structHash)
}
