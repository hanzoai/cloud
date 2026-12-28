package team

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/zap"
)

// frameSeen is one projected event.
type frameSeen struct {
	name string
	data map[string]any
}

// projectFor projects hub broadcasts for one member of the cast's space.
func projectFor(t *testing.T, c *cast, account, role string) (<-chan frameSeen, func()) {
	t.Helper()
	b := &channelBridge{trans: mounted.State.trans, accounts: mounted.State.accounts, ident: mounted.State.trans.ident}
	s := seat{caller: caller{account: account, org: c.org}, ws: c.ws, role: role}
	tp, stop, err := mounted.State.trans.hub.listen(account, []string{c.ws})
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan frameSeen, 256)
	go func() {
		defer close(frames)
		for bt := range tp.ch {
			for _, ev := range b.project(s, bt) {
				raw, _ := json.Marshal(ev.data)
				var decoded map[string]any
				_ = json.Unmarshal(raw, &decoded)
				frames <- frameSeen{name: ev.name, data: decoded}
			}
		}
	}()
	return frames, stop
}

// TestStreamsPerAccountAreCapped: an account holds at most streamsMax open
// taps; the next is refused, and a closed one frees a slot.
func TestStreamsPerAccountAreCapped(t *testing.T) {
	c := newCast(t)
	hub := mounted.State.trans.hub
	var stops []func()
	for range streamsMax {
		_, stop, err := hub.listen(c.bobID, []string{c.ws})
		if err != nil {
			t.Fatalf("stream within the cap refused: %v", err)
		}
		stops = append(stops, stop)
	}
	if _, _, err := hub.listen(c.bobID, []string{c.ws}); err == nil {
		t.Fatal("a stream past the cap was opened")
	}
	stops[0]()
	stops[0]() // idempotent: a second stop frees nothing twice
	_, again, err := hub.listen(c.bobID, []string{c.ws})
	if err != nil {
		t.Fatalf("a freed slot was not reusable: %v", err)
	}
	if _, _, err := hub.listen(c.bobID, []string{c.ws}); err == nil {
		t.Fatal("a double stop freed two slots")
	}
	again()
	for _, s := range stops[1:] {
		s()
	}
}

// until collects frames until one matches, failing after a deadline.
func until(t *testing.T, frames <-chan frameSeen, match func(frameSeen) bool) []frameSeen {
	t.Helper()
	var got []frameSeen
	deadline := time.After(3 * time.Second)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatalf("stream ended before the frame arrived; saw %v", frameNames(got))
			}
			got = append(got, f)
			if match(f) {
				return got
			}
		case <-deadline:
			t.Fatalf("no matching frame; saw %v", frameNames(got))
		}
	}
}

func frameNames(fs []frameSeen) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.name)
	}
	return out
}

// TestEventStreamCarriesWhatTheCallerMaySee drives every event kind through
// Bob's projection and checks what he must NOT receive: a message in a private
// channel he is not in, and anybody else's inbox.
func TestEventStreamCarriesWhatTheCallerMaySee(t *testing.T) {
	c := newCast(t)
	general := c.channel(t, "general", false, c.bobID)
	secret := c.channel(t, "secret", true)
	frames, stop := projectFor(t, c, c.bobID, roleMember)
	defer stop()

	var got []frameSeen
	step := func(want string, write func()) {
		t.Helper()
		write()
		got = append(got, until(t, frames, func(f frameSeen) bool { return f.name == want })...)
	}
	var m teamMessage
	var d teamDoc
	step(evMessageCreated, func() {
		c.say(t, c.ada, secret.ID, "the secret plan")
		m = c.say(t, c.ada, general.ID, "<@"+c.bobID+"> look")
	})
	step(evReaction, func() {
		c.must(t, http.StatusOK, http.MethodPut, "/v1/team/messages/"+m.ID+"/reactions/eyes", c.ada,
			map[string]any{"space": c.ws}, nil)
	})
	step(evMessageUpdated, func() {
		c.must(t, http.StatusOK, http.MethodPatch, "/v1/team/messages/"+m.ID, c.ada,
			map[string]any{"space": c.ws, "text": "<@" + c.bobID + "> look again"}, nil)
	})
	step(evChannel, func() {
		c.must(t, http.StatusOK, http.MethodPatch, "/v1/team/channels/"+general.ID, c.ada,
			map[string]any{"space": c.ws, "topic": "all hands"}, nil)
	})
	step(evDoc, func() { d = c.doc(t, c.ada, map[string]any{"title": "Notes"}) })
	step(evMessageDeleted, func() {
		c.must(t, http.StatusNoContent, http.MethodDelete, c.q("/v1/team/messages/"+m.ID), c.ada, nil, nil)
	})

	seen := map[string]bool{}
	for _, f := range got {
		seen[f.name] = true
		if f.data["space"] != c.ws {
			t.Errorf("%s carries space %v", f.name, f.data["space"])
		}
		raw, _ := json.Marshal(f.data)
		if strings.Contains(string(raw), secret.ID) || strings.Contains(string(raw), "secret plan") {
			t.Fatalf("bob's stream carried the private channel: %s %s", f.name, raw)
		}
		if f.name == evInboxCreated {
			item, _ := f.data["item"].(map[string]any)
			if item == nil || item["channel"] != general.ID {
				t.Errorf("inbox.created = %v, want bob's mention in general", f.data)
			}
		}
		if f.name == evDoc {
			doc, _ := f.data["doc"].(map[string]any)
			if doc == nil || doc["id"] != d.ID {
				t.Errorf("doc.changed = %v, want the new page", f.data)
			}
		}
		if f.name == evMessageDeleted && (f.data["id"] != m.ID || f.data["channel"] != general.ID) {
			t.Errorf("message.deleted = %v, want %s in %s", f.data, m.ID, general.ID)
		}
	}
	if !seen[evInboxCreated] {
		t.Errorf("never saw %s; saw %v", evInboxCreated, frameNames(got))
	}

	// Ada's projection never carries Bob's inbox.
	adaFrames, stopAda := projectFor(t, c, c.adaID, roleOwner)
	defer stopAda()
	c.say(t, c.ada, general.ID, "<@"+c.bobID+"> once more")
	for _, f := range until(t, adaFrames, func(f frameSeen) bool { return f.name == evMessageCreated }) {
		if f.name == evInboxCreated {
			t.Fatalf("ada's stream carried bob's notification: %v", f.data)
		}
	}
}

// TestASlowStreamIsCutNotWaitedOn: a tap nobody reads is closed once it falls
// tapDepth broadcasts behind, and the writer broadcasting never blocks on it.
func TestASlowStreamIsCutNotWaitedOn(t *testing.T) {
	h := newHub(nil)
	tp, stop, err := h.listen("u", []string{"ws"})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	done := make(chan struct{})
	go func() {
		for range tapDepth + 5 {
			h.broadcast("ws", []json.RawMessage{json.RawMessage(`{}`)})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("broadcast blocked on a reader that never reads")
	}
	n := 0
	for range tp.ch {
		n++
	}
	if n != tapDepth {
		t.Fatalf("the cut tap held %d batches, want %d then closed", n, tapDepth)
	}
	if len(h.present(context.Background(), "ws")) != 0 {
		t.Fatal("a cut tap still counts as presence")
	}
}

// TestEventStreamOverHTTP verifies GET /v1/team/events: no credential is 401,
// a space the caller is not in is 404, and an authorized member receives the
// canonical binary ZAP realtime descriptor (/v1/zap + /v1/ws).
func TestEventStreamOverHTTP(t *testing.T) {
	c := newCast(t)
	if code, _ := call(t, c.app, http.MethodGet, "/v1/team/events", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("no credential = %d, want 401", code)
	}
	for _, s := range strangers {
		if code, _ := call(t, c.app, http.MethodGet, c.q("/v1/team/events"), s.who(c), nil); code != s.want {
			t.Errorf("%s requesting team events = %d, want %d", s.name, code, s.want)
		}
	}
	code, raw := call(t, c.app, http.MethodGet, c.q("/v1/team/events"), c.bob, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/team/events = %d (%s), want 200", code, raw)
	}
	var out teamEventsOut
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode teamEventsOut: %v (%s)", err, raw)
	}
	if out.Org != c.org || len(out.Spaces) != 1 || out.Spaces[0] != c.ws ||
		out.Realtime.Protocol != "zap" || out.Realtime.Endpoint != zap.Path ||
		out.Realtime.WSEndpoint != zap.WSPath || out.Realtime.Subject != "t-"+c.org+"-team.events" {
		t.Fatalf("unexpected teamEventsOut: %+v", out)
	}
}
