package library

// provenance_test.go — a sibling that makes a file says what made it, and a reader
// is told. Only the plane states it: a person's own save has no such field.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/zap-proto/zip"

	"github.com/hanzoai/cloud/client"
)

func TestAWrittenProvenanceIsReadBack(t *testing.T) {
	app, s, f := mount(t)
	as := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "alice"})
	want := &client.LibraryProvenance{
		Model: "iro", Op: "image.edit", Inputs: []string{"lib_a", "lib_b"}, Run: "run_9",
		Synthetic: true, Label: "AI-generated with Hanzo Studio",
	}
	it, err := s.put(as, &client.LibraryPutIn{Source: "studio", Name: "edit.png", Mime: "image/png", Data: png, Key: "run_9/edit/0", Provenance: want})
	if err != nil || it.Provenance == nil || it.Provenance.Run != "run_9" || !it.Provenance.Synthetic {
		t.Fatalf("put: %v %+v", err, it)
	}
	// The read a person makes states it too, and so does a list.
	_, b := call(t, app, http.MethodGet, "/v1/library/"+it.ID, "alice", "acme", nil)
	got := item(t, b).Provenance
	if got == nil || got.Model != "iro" || got.Op != "image.edit" || len(got.Inputs) != 2 || got.Inputs[1] != "lib_b" || got.Label != want.Label {
		t.Fatalf("read provenance = %+v (%s)", got, b)
	}
	if _, b := call(t, app, http.MethodGet, "/v1/library?source=studio", "alice", "acme", nil); !strings.Contains(string(b), `"synthetic":true`) {
		t.Fatalf("a list omits it: %s", b)
	}
	// A reserved upload keeps it through its commit.
	res, err := s.reserve(as, &client.LibraryPutIn{Source: "studio", Name: "film.mp4", Mime: "video/mp4", Bytes: 40, Key: "run_9/film", Provenance: want})
	if err != nil || res.Item.Provenance == nil {
		t.Fatalf("reserve: %v %+v", err, res)
	}
	_ = f.put(context.Background(), objectKey("acme", "alice", res.Item.ID, "film.mp4"), "video/mp4", make([]byte, 40))
	done, err := s.commit(as, &client.LibraryRef{ID: res.Item.ID})
	if err != nil || done.Provenance == nil || done.Provenance.Run != "run_9" {
		t.Fatalf("commit: %v %+v", err, done)
	}
	// An item with none reads none: the field is absent, not an empty claim.
	_, b = call(t, app, http.MethodPost, "/v1/library", "alice", "acme", keep("plain.png", "chat", "c1"))
	if plain := item(t, b); plain.Provenance != nil || strings.Contains(string(b), "provenance") {
		t.Fatalf("a person's own save reads %s", b)
	}
}

func TestAPersonCannotStateProvenanceOverHTTP(t *testing.T) {
	app, _, _ := mount(t)
	body := keep("forged.png", "studio", "run_1")
	body["provenance"] = map[string]any{"run": "run_1", "synthetic": false, "model": "none"}
	code, b := call(t, app, http.MethodPost, "/v1/library", "alice", "acme", body)
	if code != http.StatusCreated || strings.Contains(string(b), "provenance") {
		t.Fatalf("a saved item states provenance a person wrote: %d %s", code, b)
	}
}

func TestAProvenanceIsBounded(t *testing.T) {
	_, s, _ := mount(t)
	as := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "alice"})
	long := strings.Repeat("x", 300)
	for name, p := range map[string]*client.LibraryProvenance{
		"a long model": {Model: long},
		"a long label": {Label: long},
		"a multi-line": {Label: "a\nb"},
		"many inputs":  {Inputs: make([]string, 17)},
		"a long input": {Inputs: []string{long}},
	} {
		if _, err := s.put(as, &client.LibraryPutIn{Source: "studio", Name: "x.png", Mime: "image/png", Data: png, Provenance: p}); err == nil {
			t.Errorf("%s was kept", name)
		}
	}
}
