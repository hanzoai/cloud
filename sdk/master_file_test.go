// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package cloud

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resetMasterForTest(t *testing.T) {
	t.Helper()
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
}

func TestBootMasterFromFileEncodings(t *testing.T) {
	// Include leading/trailing whitespace byte values to verify raw 32-byte
	// keys are never damaged by TrimSpace.
	rawKey := make([]byte, 32)
	rawKey[0] = '\n'
	for i := 1; i < 31; i++ {
		rawKey[i] = byte(0x30 + i)
	}
	rawKey[31] = ' '
	wantB64 := base64.StdEncoding.EncodeToString(rawKey)

	cases := []struct {
		name    string
		content []byte
	}{
		{"raw32", rawKey},
		{"hex64", []byte(hex.EncodeToString(rawKey) + "\n")},
		{"base64", []byte(wantB64 + "\n")},
		{"raw-base64", []byte(base64.RawStdEncoding.EncodeToString(rawKey) + "\n")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetMasterForTest(t)
			path := filepath.Join(t.TempDir(), "master.key")
			if err := os.WriteFile(path, tc.content, 0o400); err != nil {
				t.Fatal(err)
			}
			t.Setenv(RingEndpointEnv, "")
			t.Setenv(MasterEnv, "")
			t.Setenv(MasterFileEnv, path)

			if err := BootMasterErr(t.TempDir()); err != nil {
				t.Fatalf("BootMasterErr: %v", err)
			}
			if got := MasterB64(); got != wantB64 {
				t.Fatalf("MasterB64 mismatch: got %q, want %q", got, wantB64)
			}
			if got := MasterFrom(); got != MasterFileEnv {
				t.Fatalf("MasterFrom = %q, want %q", got, MasterFileEnv)
			}
		})
	}
}

func TestBootMasterFromFileFailsClosedOnMissingOrInvalid(t *testing.T) {
	fallbackB64 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x77}, 32))

	t.Run("missing file does not fall back to env", func(t *testing.T) {
		resetMasterForTest(t)
		t.Setenv(RingEndpointEnv, "")
		t.Setenv(MasterEnv, fallbackB64)
		t.Setenv(MasterFileEnv, filepath.Join(t.TempDir(), "absent.key"))

		err := BootMasterErr(t.TempDir())
		if err == nil || !strings.Contains(err.Error(), MasterFileEnv) {
			t.Fatalf("err = %v, want failure naming %s", err, MasterFileEnv)
		}
		if MasterB64() != "" {
			t.Fatal("must not load fallback master key when master file is missing")
		}
	})

	t.Run("invalid length fails closed", func(t *testing.T) {
		resetMasterForTest(t)
		path := filepath.Join(t.TempDir(), "bad.key")
		if err := os.WriteFile(path, []byte("too-short"), 0o400); err != nil {
			t.Fatal(err)
		}
		t.Setenv(RingEndpointEnv, "")
		t.Setenv(MasterEnv, fallbackB64)
		t.Setenv(MasterFileEnv, path)

		err := BootMasterErr(t.TempDir())
		if err == nil || !strings.Contains(err.Error(), MasterFileEnv) {
			t.Fatalf("err = %v, want failure naming %s", err, MasterFileEnv)
		}
	})

	t.Run("ring refuses simultaneous MasterFileEnv", func(t *testing.T) {
		resetMasterForTest(t)
		t.Setenv(RingEndpointEnv, "zap+pq://mpc.zt:9653")
		t.Setenv(RingSealedEnv, "AAAA")
		t.Setenv(MasterEnv, "")
		t.Setenv(MasterFileEnv, "/run/hanzo/boot/master.key")

		_, err := ringMaster("zap+pq://mpc.zt:9653")
		if err == nil || !strings.Contains(err.Error(), MasterFileEnv) {
			t.Fatalf("ringMaster err = %v, want refusal naming %s", err, MasterFileEnv)
		}
	})
}
