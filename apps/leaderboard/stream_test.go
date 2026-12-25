package leaderboard

import (
	"encoding/binary"
	"encoding/json"
	"testing"

	"hanzo.ai/cloud/sdk/zapstream"
)

func TestSnapshotWireKeepsDisplayIDSeparate(t *testing.T) {
	l := FeedLine{ID: 9007199254740995, Kind: "award", At: "2026-12-25T00:00:00Z", Handle: "Z…k", Detail: "Earned a bounty 🥇"}
	ev := lineEvent(l)
	if ev.Sequence != 0 {
		t.Fatal("a display ID is not a replay cursor")
	}
	b := ev.Data
	if binary.LittleEndian.Uint64(b) != uint64(l.ID) {
		t.Fatal("lost display ID")
	}
	b = b[8:]
	for _, field := range []string{l.Kind, l.At, l.Handle, l.Detail} {
		n := int(binary.LittleEndian.Uint32(b))
		if string(b[4:4+n]) != field {
			t.Fatal(field)
		}
		b = b[4+n:]
	}
	if len(b) != 0 {
		t.Fatal("unexpected trailing data")
	}
	text, err := ev.JSON()
	var got FeedLine
	if err != nil || json.Unmarshal(text, &got) != nil || got != l {
		t.Fatalf("text mismatch %s", text)
	}
	if _, status := boardStream(nil)(zapstream.Viewer{}, 42); status != 409 {
		t.Fatalf("cursor returned %d", status)
	}
}
