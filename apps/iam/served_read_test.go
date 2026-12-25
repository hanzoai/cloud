package iam

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"
	zaphttp "zap-proto.io/http"

	iamstore "hanzo.ai/iam/pkg/store"

	"hanzo.ai/cloud/sdk/locus"
)

// The store Cloud serves from gives up on a read the backend says nothing to,
// whether this replica runs the boot migration or leaves it to another.
func TestTheServedStoreBoundsItsReads(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var silent atomic.Bool
	release := make(chan struct{})
	srv := &zaphttp.Server{Handler: func(c *fasthttp.RequestCtx) {
		if silent.Load() {
			<-release
		}
		c.SetStatusCode(200)
		c.SetBodyString(`[]`)
	}}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { close(release); _ = ln.Close() })

	for name, skip := range map[string]string{"boot migration on": "", "boot migration off": "true"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(locus.SkipBootMigrateEnv, skip)
			silent.Store(false)
			db, err := openSQL("sql", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			silent.Store(true)
			start := time.Now()
			_, err = iamstore.GetUserByName(context.Background(), db, "hanzo", "alice")
			if d := time.Since(start); err == nil || d < iamstore.ReadTimeout || d > iamstore.ReadTimeout+2*time.Second {
				t.Errorf("%v after %v", err, d)
			}
		})
	}
}
