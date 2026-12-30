// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"bytes"
	"encoding/base64"
	"testing"
)

// TestBootMasterDoesNotLatchTransientFailure verifies that if BootMaster fails
// on a first call (e.g. HSM/MPC momentarily unreachable at boot), the error is
// NOT permanently latched by sync.Once — a subsequent BootMaster/BootMasterErr
// call retries and succeeds once the key source is available.
func TestBootMasterDoesNotLatchTransientFailure(t *testing.T) {
	// Snapshot and restore global master state so this test is isolated.
	masterMu.Lock()
	origReady := masterReady
	origMaster := master
	origErr := masterErr
	origFrom := masterFrom
	masterReady = false
	master = nil
	masterErr = nil
	masterFrom = ""
	masterMu.Unlock()
	t.Cleanup(func() {
		masterMu.Lock()
		masterReady = origReady
		master = origMaster
		masterErr = origErr
		masterFrom = origFrom
		masterMu.Unlock()
	})

	// First attempt fails (ring configured without ciphertext).
	t.Setenv(RingEndpointEnv, "zap://127.0.0.1:1")
	t.Setenv(RingSealedEnv, "")
	t.Setenv(MasterEnv, "")

	if err := BootMasterErr(t.TempDir()); err == nil {
		t.Fatal("expected first BootMasterErr call to fail")
	}
	if MasterErr() == nil || MasterB64() != "" {
		t.Fatalf("expected unready state after failure: err=%v b64=%q", MasterErr(), MasterB64())
	}

	// Now fix the key source and retry: MUST NOT be latched in permanent error state!
	t.Setenv(RingEndpointEnv, "")
	validKey := bytes.Repeat([]byte{0x42}, 32)
	validB64 := base64.StdEncoding.EncodeToString(validKey)
	t.Setenv(MasterEnv, validB64)

	if err := BootMasterErr(t.TempDir()); err != nil {
		t.Fatalf("expected second BootMasterErr call to recover, got %v", err)
	}
	if MasterErr() != nil {
		t.Fatalf("expected MasterErr() == nil after recovery, got %v", MasterErr())
	}
	if got := MasterB64(); got != validB64 {
		t.Fatalf("MasterB64() mismatch after recovery")
	}
}
