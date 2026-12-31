package spec

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// How an operation answers.
const (
	Unary  = "unary"  // one request, one answer
	Stream = "stream" // server-sent events, or an upgraded socket
	Job    = "job"    // 202 only: accepted, read later
)

// Kind is read off the typed declaration: an event stream answer or a 101 is
// [Stream], a [Success] of 202 is [Job], anything else [Unary]. An untyped
// operation declares nothing and has no kind.
func Kind(op *Operation) string {
	if !op.Tool {
		return ""
	}
	replies := Replies(op)
	for code, r := range replies {
		if _, sse := r.Content["text/event-stream"]; sse || code == "101" {
			return Stream
		}
	}
	if Success(replies) == "202" {
		return Job
	}
	return Unary
}

// Success is the status a call normally answers: the lowest 2xx other than 202,
// which is it only when alone (beside another it is a hold, RFC 9110 §15.3.3).
// Empty when no 2xx is declared.
func Success(replies map[string]Content) string {
	found := ""
	for _, code := range slices.Sorted(maps.Keys(replies)) {
		if !strings.HasPrefix(code, "2") {
			continue
		}
		if code != "202" {
			return code
		}
		found = code
	}
	return found
}

// Content is a request body or one response, by media type.
type Content struct {
	Content map[string]struct {
		Schema json.RawMessage `json:"schema"`
	} `json:"content"`
}

// Replies is the operation's responses by status code. Responses is open-typed
// (registry JSON or Go structs), so it is read through its JSON form.
func Replies(op *Operation) map[string]Content {
	var out map[string]Content
	if raw, err := json.Marshal(op.Responses); err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}
