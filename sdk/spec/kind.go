package spec

import "encoding/json"

// How an operation answers.
const (
	Unary  = "unary"  // one request, one answer
	Stream = "stream" // server-sent events, or an upgraded socket
	Job    = "job"    // 202: accepted, read later
)

// Kind is read off the typed declaration: an event stream answer or a 101 is
// [Stream], a 202 status is [Job], anything else [Unary]. An untyped operation
// declares nothing and has no kind.
func Kind(op *Operation) string {
	if !op.Tool {
		return ""
	}
	kind := Unary
	for code, r := range Replies(op) {
		if _, sse := r.Content["text/event-stream"]; sse || code == "101" {
			return Stream
		}
		if code == "202" {
			kind = Job
		}
	}
	return kind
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
