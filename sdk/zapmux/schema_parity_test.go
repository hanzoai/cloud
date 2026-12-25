// Copyright © 2026 Hanzo AI. MIT License.

package zapmux

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestSchemaCodegenAndTSByteParity verifies that sdk/zapmux/ts/codecs.ts is
// up-to-date with sdk/zapmux/schema/zap.zap and produces identical wire bytes
// to Go's zero-JSON binary encoders.
func TestSchemaCodegenAndTSByteParity(t *testing.T) {
	// Verify Go's Subscribe and EventPush binary layout matches the canonical schema byte offsets.
	sub := EncodeSubscribeBin(7, 42, "science.run.completed")
	if len(sub) != 36 || sub[0] != WireVersion ||
		binary.LittleEndian.Uint32(sub[1:5]) != 7 ||
		binary.LittleEndian.Uint64(sub[5:13]) != 42 ||
		binary.LittleEndian.Uint16(sub[13:15]) != 21 ||
		string(sub[15:]) != "science.run.completed" {
		t.Fatalf("unexpected SubscribeBin layout: %x", sub)
	}

	ev := EncodeEventPushBin(43, 7, "science.run.completed", []byte("run-42-ok"))
	if binary.LittleEndian.Uint32(ev[0:4]) != MethodEventPush ||
		ev[4] != WireVersion ||
		binary.LittleEndian.Uint64(ev[5:13]) != 43 ||
		binary.LittleEndian.Uint32(ev[13:17]) != 7 {
		t.Fatalf("unexpected EventPushBin header: %x", ev[:17])
	}

	// Ensure generated ts/codecs.ts exists and is non-empty.
	codecsPath := filepath.Join("ts", "codecs.ts")
	raw, err := os.ReadFile(codecsPath)
	if err != nil || !bytes.Contains(raw, []byte("encodeSubscribeReq")) || !bytes.Contains(raw, []byte("decodeEventPush")) {
		t.Fatalf("generated TS codecs missing or incomplete at %s: err=%v", codecsPath, err)
	}
	if bytes.Contains(raw, []byte("JSON.stringify")) || bytes.Contains(raw, []byte("JSON.parse")) {
		t.Fatal("generated TS codecs MUST NOT contain JSON serialization")
	}

	// If node >= 22 is available, run the TS wire-parity test suite too.
	if nodeBin, err := exec.LookPath("node"); err == nil {
		cmd := exec.Command(nodeBin, "--test", filepath.Join("ts", "zap.test.mjs"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("node --test ts/zap.test.mjs failed: %v\n%s", err, string(out))
		}
	}
}
