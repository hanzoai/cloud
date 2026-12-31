package host

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/valyala/fasthttp"
	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	"hanzo.ai/cloud/sdk/plane"
	luxlog "lux.network/log"
	"zap-proto.io/zip"
)

// peerScheme is the optional legacy standalone peer transport (opted-in only
// when CLOUD_PEER_LISTEN is explicitly set). By default pod-to-pod peer RPCs
// multiplex onto the primary :9653 Pure-PQ mTLS 1.3 ZAP listener.
const peerScheme = "peer"

// joinDeployment takes this pod's place in the deployment, and this is the only
// process that takes it: the root of the pod, which exists before any child and
// outlives every one. A child the reaper stops when idle must not take the pod out
// of the live set with it, so children read the set and never write it.
//
// It registers the deployment's Pure-PQ mTLS 1.3 peer authority on the primary
// :9653 ZAP listener (SNI = coord.PeerServerName) so zero extra :8443 listener
// is bound by default. An explicit CLOUD_PEER_LISTEN override still binds a
// standalone Pure-PQ ZAP peer listener on that address.
func joinDeployment(log luxlog.Logger) (*coord.Coord, []string, error) {
	cfg := coord.Env()
	if len(cfg.Secret) == 0 {
		if raw := cloud.MasterB64(); raw != "" {
			if k, err := base64.StdEncoding.DecodeString(raw); err == nil && len(k) == 32 {
				cfg.Secret = k
			}
		}
	}
	cfg.Root = true
	cfg.Log = log
	c, err := coord.New(cfg)
	if err != nil {
		// The children refuse to serve on the same configuration (cloud.Listen), so
		// the reason is logged here once and the pod answers alone until it is fixed.
		log.Error("coord: this pod cannot take its place in the deployment", "err", err)
		return coord.Alone(), nil, nil
	}
	c.Start(context.Background())
	if err := c.Err(); err != nil {
		return nil, nil, fmt.Errorf("coord: %w", err)
	}
	if !c.Shared() && cfg.Declared < 2 {
		return c, nil, nil
	}
	srv, err := c.ServerTLS()
	if err != nil {
		log.Error("coord: no peer listener; this pod's peers cannot forward to it", "err", err)
		return c, nil, nil
	}
	// Multiplex pod-to-pod Pure-PQ mTLS 1.3 peer RPCs onto the primary :9653
	// ZAP listener by default (zero standalone :8443 listener).
	plane.RegisterPeerTLS(coord.PeerServerName, srv)
	legacyPeer := coord.PeerListenAddr()
	if legacyPeer == "" {
		return c, nil, nil
	}
	zip.RegisterTransport(peerScheme, zip.Transport{
		Serve: func(addr string, h fasthttp.RequestHandler) zip.Server {
			return plane.NewPeerZAPServer(addr, srv, h)
		},
	})
	return c, []string{peerScheme + "://" + legacyPeer}, nil
}

// watchDeployment halts the host when another pod takes its id while it serves:
// two pods answering to one id each believe they own the same orgs. It exits
// cleanly when ctx is cancelled so its ticker does not outlive the host.
func watchDeployment(ctx context.Context, c *coord.Coord, log luxlog.Logger, halt func(reason string, cause error)) {
	watchDeploymentEvery(ctx, c, 5*time.Second, log, halt)
}

func watchDeploymentEvery(ctx context.Context, c *coord.Coord, interval time.Duration, log luxlog.Logger, halt func(reason string, cause error)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.Err(); err != nil {
				log.Error("coord: stopping — another live pod holds this pod's id", "err", err)
				halt("deployment_coordinator", err)
				return
			}
		}
	}
}
