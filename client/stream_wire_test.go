// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package client

import (
	"bytes"
	"testing"
	zap "zap-proto.io/go"
)

// These are the original offsets used by the reflective codec. Exercise
// both directions of a rolling upgrade without round-tripping a new codec
// exclusively against itself.
func TestChatStreamRollingWire(t *testing.T) {
	const format uint32 = 0x0150415a
	req := []byte(`{"model":"m","stream":true}`)
	ct := "application/json"
	old := zap.NewBuilder(128)
	root := old.StartObject(16)
	root.SetBytes(0, req)
	root.SetText(8, ct)
	root.FinishAsRoot()
	var in ChatIn
	if err := in.UnmarshalZAP(old.Finish()); err != nil || !bytes.Equal(in.Request, req) || in.ContentType != ct || in.StreamFormat == format {
		t.Fatalf("old request decoded as %+v: %v", in, err)
	}
	in.StreamFormat = format
	data, err := in.MarshalZAP()
	if err != nil {
		t.Fatal(err)
	}
	m, err := zap.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(m.Root().Bytes(0), req) || m.Root().Text(8) != ct {
		t.Fatal("existing request fields moved")
	}
	var newer ChatIn
	if err := newer.UnmarshalZAP(data); err != nil || newer.StreamFormat != format {
		t.Fatal("offer did not survive ZAP", err)
	}
	clear(data)
	if !bytes.Equal(newer.Request, req) || newer.ContentType != ct {
		t.Fatal("retained pooled request buffer")
	}
	old = zap.NewBuilder(100)
	root = old.StartObject(16)
	root.SetText(0, "/run/test.sock")
	root.SetInt64(8, 30)
	root.FinishAsRoot()
	reply := Streamed{Socket: "/run/test.sock", ExpiresIn: 30}
	data, err = reply.MarshalZAP()
	if err != nil || !bytes.Equal(data, old.Finish()) {
		t.Fatal("socket reply wire changed", err)
	}
}
