package bus

import (
	"bytes"
	"encoding/json"
	"testing"
	zap "zap-proto.io/go"
)

func TestPulseWire(t *testing.T) {
	want := Pulse{Kind: "paid", Key: "k", At: "2026-01-01T00:00:00Z", Title: "漢字", Detail: "Δ\n\"quoted\"", Org: "example", Cents: -471}
	b, err := want.MarshalBinary()
	if err != nil || !bytes.HasPrefix(b, []byte(zap.Magic)) {
		t.Fatalf("unexpected wire %x %v", b, err)
	}
	legacy, _ := json.Marshal(want)
	for _, raw := range [][]byte{b, legacy} {
		var got Pulse
		if err := got.UnmarshalBinary(raw); err != nil || got != want {
			t.Fatalf("got %#v %v", got, err)
		}
	}
	for _, raw := range [][]byte{nil, b[:12], b[:len(b)-12], []byte("nothing")} {
		var got Pulse
		if got.UnmarshalBinary(raw) == nil {
			t.Fatalf("accepted malformed pulse %x", raw)
		}
	}
}

func TestPulseNativeAnnouncement(t *testing.T) {
	t.Setenv(urlEnv, "")
	ch := make(chan Message, 1)
	sub, err := Subscribe(PulseSubject(), ch)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	if err := Announce(Pulse{Kind: "model", Key: "new"}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-ch:
		if json.Valid(msg.Data) {
			t.Fatal("JSON on native bus")
		}
		var got Pulse
		if err := got.UnmarshalBinary(msg.Data); err != nil || got.Key != "new" || got.At == "" {
			t.Fatalf("%+v %v", got, err)
		}
	default:
		t.Fatal("announcement missing")
	}
}
