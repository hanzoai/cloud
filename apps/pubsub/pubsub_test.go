package pubsub

import (
	"context"
	"testing"

	natsio "github.com/nats-io/nats.go"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

func testDeps() cloud.Deps { return cloud.Deps{} }

// connectTestBus dials rawURL attaching Pure-PQ TLS 1.3 via bus.TLSConfig when
// the broker requires TLS (e.g. when Pure-PQ certs are present).
func connectTestBus(t *testing.T, rawURL string) *natsio.Conn {
	t.Helper()
	var opts []natsio.Option
	if tlsCfg, err := bus.TLSConfig(rawURL); err != nil {
		t.Fatalf("bus.TLSConfig(%s): %v", rawURL, err)
	} else if tlsCfg != nil {
		opts = append(opts, natsio.Secure(tlsCfg))
	}
	nc, err := natsio.Connect(bus.NormalizeDialURL(rawURL), opts...)
	if err != nil {
		t.Fatalf("connect %s: %v", rawURL, err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// compose gives the test app what every real composer gives its program: the
// fused host installs cloud.Bridge at its root and a plugin program's
// constructor does the same, so a bare test app that skipped it would answer
// 403 for a reason production can never produce.
func compose(app *zip.App) { app.Use(cloud.Bridge()) }

func testApp() *zip.App {
	app := zip.New(zip.Config{Logger: luxlog.New("test")})
	compose(app)
	return app
}

// TestMountServesAndShutsDown: Mount always opens the embedded server (on a
// random port here) and Shutdown tears it down cleanly.
func TestMountServesAndShutsDown(t *testing.T) {
	srv = nil
	t.Setenv("PUBSUB_PORT", "-1") // random free port
	t.Setenv("PUBSUB_STORE_DIR", t.TempDir())

	if err := Use(testApp(), testDeps()); err != nil {
		t.Fatalf("Use:  %v", err)
	}
	if srv == nil {
		t.Fatal("Mount did not start a server")
	}
	if srv.ClientURL() == "" {
		t.Fatal("empty client URL")
	}
	if err := Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if srv != nil {
		t.Fatal("shutdown did not clear server ref")
	}
}

func TestPubsubPortEnvIgnoresK8sServiceLink(t *testing.T) {
	t.Setenv("PUBSUB_PORT", "tcp://10.43.104.173:4222")
	t.Setenv("CLOUD_PUBSUB_PORT", "4222")
	if got := pubsubPortEnv(); got != "4222" {
		t.Fatalf("pubsubPortEnv() = %q, want %q", got, "4222")
	}

	t.Setenv("CLOUD_PUBSUB_PORT", "")
	if got := pubsubPortEnv(); got != "" {
		t.Fatalf("pubsubPortEnv() = %q, want empty when only k8s tcp:// link is set", got)
	}

	t.Setenv("PUBSUB_PORT", "-1")
	if got := pubsubPortEnv(); got != "-1" {
		t.Fatalf("pubsubPortEnv() = %q, want %q", got, "-1")
	}
}
