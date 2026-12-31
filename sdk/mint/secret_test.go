package mint

import "testing"

func TestASecretIsKeptOnlyAsItsHash(t *testing.T) {
	token, hash := Secret()
	if len(token) != 43 || len(hash) != 96 || hash == token {
		t.Fatalf("token %d characters, hash %d", len(token), len(hash))
	}
	other, _ := Secret()
	if !Matches(token, hash) || Matches(other, hash) || Matches("", Hash("")) {
		t.Fatal("a secret matches its own hash and nothing else does, the empty one included")
	}
}
