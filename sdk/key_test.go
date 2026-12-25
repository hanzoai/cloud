package cloud

import "crypto/mldsa"

// GenerateKey is the pair every test signs with, of the type the verifier takes:
// ML-DSA-65 as the standard library holds it.
func GenerateKey() (*mldsa.PublicKey, *mldsa.PrivateKey, error) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return nil, nil, err
	}
	return key.PublicKey(), key, nil
}
