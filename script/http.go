package script

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"hanzo.ai/outbound"
)

// defaultTimeout bounds a provider HTTP call when the provider sets none.
const defaultTimeout = 30 * time.Second

// maxResponseBytes caps a provider response so a hostile endpoint cannot
// exhaust memory (fail-secure, mirrors the KB ingest limit).
const maxResponseBytes = 32 << 20

// defaultDoerClient has NO timeout of its own; per-request deadlines come from
// the ctx the doer derives, so a slow endpoint is bounded by the caller's
// context or defaultTimeout, whichever is first. It is the outbound client
// because custom_api_call takes its URL from the caller: every address it dials
// must be public, and X-Subscription-Token, Brave's credential header, is
// dropped with Authorization when a redirect leaves the origin.
var defaultDoerClient = outbound.Client(outbound.Options{Redirects: 10, Secret: []string{"X-Subscription-Token"}})

// defaultHTTPDoer performs a provider HTTP request with Go net/http. It builds
// the final URL (merging queryParams), JSON-encodes an object body, sends, and
// decodes the response as JSON when it looks like JSON.
func defaultHTTPDoer(ctx context.Context, req HTTPRequest) (HTTPResponse, error) {
	timeout := defaultTimeout
	if req.TimeoutMS > 0 {
		timeout = time.Duration(req.TimeoutMS) * time.Millisecond
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	u, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil {
		return HTTPResponse{}, fmt.Errorf("bad url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return HTTPResponse{}, fmt.Errorf("unsupported url scheme %q", u.Scheme)
	}
	if len(req.QueryParams) > 0 {
		q := u.Query()
		for k, v := range req.QueryParams {
			q.Set(k, v)
		}
		u.RawQuery = q.Encode()
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}

	var bodyReader io.Reader
	jsonBody := false
	if req.Body != nil {
		switch b := req.Body.(type) {
		case string:
			bodyReader = strings.NewReader(b)
		case []byte:
			bodyReader = bytes.NewReader(b)
		default:
			raw, e := json.Marshal(b)
			if e != nil {
				return HTTPResponse{}, fmt.Errorf("encode body: %w", e)
			}
			bodyReader = bytes.NewReader(raw)
			jsonBody = true
		}
	}

	r, err := http.NewRequestWithContext(cctx, method, u.String(), bodyReader)
	if err != nil {
		return HTTPResponse{}, err
	}
	for k, v := range req.Headers {
		r.Header.Set(k, v)
	}
	if jsonBody && r.Header.Get("Content-Type") == "" {
		r.Header.Set("Content-Type", "application/json")
	}

	resp, err := defaultDoerClient.Do(r)
	if err != nil {
		return HTTPResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return HTTPResponse{}, fmt.Errorf("read response: %w", err)
	}

	return HTTPResponse{
		Status:  resp.StatusCode,
		Headers: firstValueHeaders(resp.Header),
		Body:    decodeBody(resp.Header.Get("Content-Type"), raw),
	}, nil
}

// decodeBody returns parsed JSON when the response is JSON, else the raw string.
func decodeBody(contentType string, raw []byte) any {
	looksJSON := strings.Contains(strings.ToLower(contentType), "json")
	if !looksJSON {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			looksJSON = true
		}
	}
	if looksJSON {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			return v
		}
	}
	return string(raw)
}

func firstValueHeaders(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		if len(v) > 0 {
			out[strings.ToLower(k)] = v[0]
		}
	}
	return out
}

// toStringMap converts an object map to string values (headers / queryParams
// are string-keyed in HTTP). Numeric values stringify without a trailing .0.
func toStringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		out[k] = scalarString(val)
	}
	return out
}

func scalarString(val any) string {
	switch x := val.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	default:
		return fmt.Sprintf("%v", x)
	}
}

func toInt(v any) int {
	switch x := v.(type) {
	case int64:
		return int(x)
	case int:
		return x
	case float64:
		return int(x)
	default:
		return 0
	}
}
