// Package transport preserves the original commerce transport API.
// New callers should import hanzo.ai/cloud/client/commerce/transport.
package transport

import (
	"context"
	"net/http"
	"time"

	shared "hanzo.ai/cloud/client/commerce/transport"
	"zap-proto.io/fiber/v3"
	"zap-proto.io/zip"
)

const PlaceholderBase = shared.PlaceholderBase

// Keep a single handler, identity carrier and re-entry guard even in a process
// with callers compiled against both package paths.
func SetApp(app *fiber.App)                             { shared.SetApp(app) }
func SetZipApp(app *zip.App)                            { shared.SetZipApp(app) }
func SetHandler(h http.Handler)                         { shared.SetHandler(h) }
func Available() bool                                   { return shared.Available() }
func BaseURL(env string) string                         { return shared.BaseURL(env) }
func SetIdentity(fn func(context.Context, http.Header)) { shared.SetIdentity(fn) }
func Transport() http.RoundTripper                      { return shared.Transport() }
func Client(timeout time.Duration) *http.Client         { return shared.Client(timeout) }
