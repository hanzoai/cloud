package script

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
)

// HTTPRequest is the request a connector action hands to the Go doer.
type HTTPRequest struct {
	Method      string
	URL         string
	Headers     map[string]string
	QueryParams map[string]string
	Body        any
	TimeoutMS   int
}

// HTTPResponse is what the doer returns; Body is the parsed value (JSON
// decoded when the response is JSON, else the raw string).
type HTTPResponse struct {
	Status  int
	Headers map[string]string
	Body    any
}

// HTTPDoer performs one provider HTTP call. ctx bounds it; the default doer is
// net/http backed by hanzo.ai/outbound (see http.go).
type HTTPDoer func(ctx context.Context, req HTTPRequest) (HTTPResponse, error)

// Runtime executes native pure-Go connector actions and validates connector
// programs without an embedded JavaScript VM. Safe for concurrent use.
type Runtime struct {
	http HTTPDoer
}

// Program is one validated connector program.
type Program struct {
	Name   string
	Source []byte
}

// RunInput is one action invocation.
type RunInput struct {
	Action string         // action name, e.g. "web_search" / "custom_api_call"
	Auth   any            // resolved credential value
	Props  map[string]any // action input properties
}

// ErrNoCheck is Validate's answer for a provider that declares no credential check.
var ErrNoCheck = errors.New("script: the piece declares no credential check")

// NewRuntime returns a pure-Go connector runtime. A nil doer selects the
// default net/http outbound doer.
func NewRuntime(doer HTTPDoer) (*Runtime, error) {
	if doer == nil {
		doer = defaultHTTPDoer
	}
	return &Runtime{http: doer}, nil
}

// Compile validates a provider bundle's JavaScript syntax using esbuild without
// booting an embedded JS VM.
func (rt *Runtime) Compile(name string, bundledJS []byte) (*Program, error) {
	if name == "" {
		return nil, errors.New("script: empty provider name")
	}
	if len(bundledJS) == 0 {
		return nil, fmt.Errorf("script: empty provider %s", name)
	}
	res := api.Transform(string(bundledJS), api.TransformOptions{
		Loader:   api.LoaderJS,
		Format:   api.FormatCommonJS,
		Target:   api.ES2017,
		LogLevel: api.LogLevelSilent,
	})
	if len(res.Errors) > 0 {
		return nil, fmt.Errorf("script: compile provider %s: %s", name, esbuildErrs(res.Errors))
	}
	return &Program{Name: name, Source: append([]byte(nil), bundledJS...)}, nil
}

// Run executes c's action natively in pure Go with the given auth and props.
func (rt *Runtime) Run(ctx context.Context, c *Program, in RunInput) (any, error) {
	if c == nil {
		return nil, errors.New("script: nil provider")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch c.Name {
	case "notion":
		return rt.runNotion(ctx, in)
	case "brave-search":
		return rt.runBraveSearch(ctx, in)
	case "bitly":
		return rt.runBitly(ctx, in)
	default:
		return nil, fmt.Errorf("script: provider %q requires a native Go runner (in-process JS VM removed)", c.Name)
	}
}

// Validate runs a provider's native credential check against auth.
func (rt *Runtime) Validate(ctx context.Context, c *Program, kind string, auth any) error {
	if c == nil {
		return errors.New("script: nil provider")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch c.Name {
	case "bitly":
		return rt.validateBitly(ctx, kind, auth)
	default:
		return ErrNoCheck
	}
}

func (rt *Runtime) runNotion(ctx context.Context, in RunInput) (any, error) {
	if in.Action != "custom_api_call" {
		return nil, fmt.Errorf("unknown action %q on provider %q", in.Action, "notion")
	}
	tok := extractToken(in.Auth, "access_token", "token", "secret_text")
	headers := map[string]string{}
	if tok != "" {
		headers["Authorization"] = "Bearer " + tok
	}
	return rt.runCustomAPICall(ctx, "https://api.notion.com/v1", headers, in.Props)
}

func (rt *Runtime) runBraveSearch(ctx context.Context, in RunInput) (any, error) {
	tok := extractToken(in.Auth, "secret_text", "api_key", "token")
	switch in.Action {
	case "web_search":
		q := map[string]string{}
		if v := scalarString(in.Props["query"]); v != "" {
			q["q"] = v
		}
		if v, ok := in.Props["count"]; ok && v != nil {
			q["count"] = scalarString(v)
		}
		if v := scalarString(in.Props["country"]); v != "" {
			q["country"] = v
		}
		if v := scalarString(in.Props["search_lang"]); v != "" {
			q["search_lang"] = v
		}
		if v := scalarString(in.Props["freshness"]); v != "" {
			q["freshness"] = v
		}
		headers := map[string]string{"Accept": "application/json"}
		if tok != "" {
			headers["X-Subscription-Token"] = tok
		}
		resp, err := rt.http(ctx, HTTPRequest{
			Method:      http.MethodGet,
			URL:         "https://api.search.brave.com/res/v1/web/search",
			Headers:     headers,
			QueryParams: q,
		})
		if err != nil {
			return nil, err
		}
		if resp.Status < 200 || resp.Status >= 300 {
			return nil, fmt.Errorf("provider: HTTP %d", resp.Status)
		}
		return resp.Body, nil
	case "custom_api_call":
		headers := map[string]string{}
		if tok != "" {
			headers["X-Subscription-Token"] = tok
		}
		return rt.runCustomAPICall(ctx, "https://api.search.brave.com/res/v1", headers, in.Props)
	default:
		return nil, fmt.Errorf("unknown action %q on provider %q", in.Action, "brave-search")
	}
}

func (rt *Runtime) validateBitly(ctx context.Context, kind string, auth any) error {
	if kind != "" && kind != "CUSTOM_AUTH" && kind != "SECRET_TEXT" {
		return ErrNoCheck
	}
	tok := extractToken(auth, "accessToken", "access_token", "secret_text", "token")
	if tok == "" {
		return errors.New("missing bitly access token")
	}
	resp, err := rt.http(ctx, HTTPRequest{
		Method: http.MethodGet,
		URL:    "https://api-ssl.bitly.com/v4/user",
		Headers: map[string]string{
			"Authorization": "Bearer " + tok,
			"Accept":        "application/json",
		},
	})
	if err != nil {
		return err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return fmt.Errorf("bitly rejected credential: HTTP %d", resp.Status)
	}
	return nil
}

func (rt *Runtime) runBitly(ctx context.Context, in RunInput) (any, error) {
	tok := extractToken(in.Auth, "accessToken", "access_token", "secret_text", "token")
	switch in.Action {
	case "create_bitlink":
		body := map[string]any{}
		for _, k := range []string{"long_url", "domain", "group_guid", "title", "tags"} {
			if v, ok := in.Props[k]; ok && v != nil {
				body[k] = v
			}
		}
		resp, err := rt.http(ctx, HTTPRequest{
			Method: http.MethodPost,
			URL:    "https://api-ssl.bitly.com/v4/bitlinks",
			Headers: map[string]string{
				"Authorization": "Bearer " + tok,
				"Content-Type":  "application/json",
				"Accept":        "application/json",
			},
			Body: body,
		})
		if err != nil {
			return nil, err
		}
		if resp.Status < 200 || resp.Status >= 300 {
			return nil, fmt.Errorf("provider: HTTP %d", resp.Status)
		}
		return resp.Body, nil
	case "custom_api_call":
		headers := map[string]string{}
		if tok != "" {
			headers["Authorization"] = "Bearer " + tok
		}
		return rt.runCustomAPICall(ctx, "https://api-ssl.bitly.com/v4", headers, in.Props)
	default:
		return nil, fmt.Errorf("unknown action %q on provider %q", in.Action, "bitly")
	}
}

func (rt *Runtime) runCustomAPICall(ctx context.Context, baseURL string, authHeaders map[string]string, props map[string]any) (any, error) {
	method := strings.ToUpper(strings.TrimSpace(scalarString(props["method"])))
	if method == "" {
		method = http.MethodGet
	}

	rawURL := ""
	switch u := props["url"].(type) {
	case string:
		rawURL = u
	case map[string]any:
		rawURL = scalarString(u["url"])
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		rawURL = baseURL
	} else if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		rawURL = strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(rawURL, "/")
	}

	headers := map[string]string{}
	for k, v := range toStringMap(props["headers"]) {
		headers[k] = v
	}
	for k, v := range authHeaders {
		headers[k] = v
	}

	query := toStringMap(props["queryParams"])

	var body any
	if rawBody, ok := props["body"]; ok && rawBody != nil {
		if m, ok := rawBody.(map[string]any); ok {
			if data, hasData := m["data"]; hasData {
				body = data
			} else {
				body = m
			}
		} else {
			body = rawBody
		}
	}

	resp, err := rt.http(ctx, HTTPRequest{
		Method:      method,
		URL:         rawURL,
		Headers:     headers,
		QueryParams: query,
		Body:        body,
		TimeoutMS:   toInt(props["timeout"]),
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"status":  int64(resp.Status),
		"headers": resp.Headers,
		"body":    resp.Body,
	}, nil
}

func extractToken(auth any, keys ...string) string {
	switch a := auth.(type) {
	case string:
		return a
	case map[string]any:
		if props, ok := a["props"].(map[string]any); ok {
			if tok := extractToken(props, keys...); tok != "" {
				return tok
			}
		}
		for _, k := range keys {
			if v, ok := a[k]; ok && v != nil {
				if s := scalarString(v); s != "" {
					return s
				}
			}
		}
	}
	return ""
}
