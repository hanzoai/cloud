package plane

import (
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
	"hanzo.ai/fabric"
)

func TestTransportServe_PreservesFailClosedPurePQOnNonLoopback(t *testing.T) {
	t.Setenv("HANZO_ZAP_TLS_CERT", "")
	t.Setenv("HANZO_ZAP_TLS_KEY", "")
	t.Setenv("HANZO_ZAP_TLS_CA", "")
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	// Exercise the absent-credentials case even on a host with a mounted
	// production bundle. A separate test covers default-path discovery.
	t.Cleanup(fabric.SetDefaultPQTLSPathForTest(t.TempDir()))

	srv := Transport().Serve("0.0.0.0:0", func(ctx *fasthttp.RequestCtx) {})
	err := srv.ListenAndServe()
	if err == nil || !strings.Contains(err.Error(), "refusing plaintext ZAP listener on non-loopback") {
		_ = srv.Close()
		t.Fatalf("Transport().Serve(0.0.0.0:0) = %v, want fail-closed plaintext refusal", err)
	}
}
