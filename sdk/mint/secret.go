package mint

import (
	"crypto/rand"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
)

// Secret returns a bearer token of 256 bits from crypto/rand and the hash to
// keep. The token is handed out once; the hash is all a store holds.
func Secret() (token, hash string) {
	var b [32]byte
	_, _ = rand.Read(b[:])
	token = base64.RawURLEncoding.EncodeToString(b[:])
	return token, Hash(token)
}

// Hash is the form a secret is kept in: its SHA-384.
func Hash(token string) string {
	sum := sha512.Sum384([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Matches reports whether token is the secret kept as hash, in the same time
// whether it is or not. No token matches nothing, so a caller with no record to
// compare against passes Hash("") and does the same work.
func Matches(token, hash string) bool {
	return subtle.ConstantTimeCompare([]byte(Hash(token)), []byte(hash)) == 1 && token != ""
}
