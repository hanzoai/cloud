package pubsub

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	luxlog "lux.network/log"

	"hanzo.ai/cloud/apps/pubsub/mq"
	"hanzo.ai/cloud/internal/driver/pubsub"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/readiness"
	"hanzo.ai/cloud/sdk/zap"
)

// Mount order is the row position in manifest/apps.go: this infrastructure data
// plane binds PubSub + JetStream (:4222) and optionally the folded Kafka (:9092)
// and AMQP (:5672) wire protocol adapters.

// srv holds the running embedded broker so shutdown can stop it. Set once by Mount.
var srv *embeddedBroker

// Mount starts the embedded PubSub server, binding PubSub + JetStream in-process,
// and registers the tenant endpoint (/v1/pubsub, typed.go) over it.
func Use(app cloud.Router, deps cloud.Deps) error {
	// A typed op is a route PLUS a registry entry, and the registry lives on
	// the App. A router that cannot reach it would serve every route with no
	// schema, no prose, no MCP tool and no SDK method — so the mount FAILS
	// rather than quietly publishing a surface no projection knows about.
	log := luxlog.Default().New("subsystem", "pubsub")

	// Stateless Hanzo Streams over hanzod ZapDB 0x05 (zero local disk, zero Raft).
	if zapdbStreamsBackend() {
		if _, err := openZapDBStreams(log); err != nil {
			return fmt.Errorf("pubsub.Use: zapdb streams: %w", err)
		}
		if err := mq.Use(app, deps); err != nil {
			_ = closeZapDBStreams()
			return err
		}
		routes(app, &cloud.Service[state]{Base: cloud.NewBase(deps, "pubsub")})
		registerZapHandlers(zap.Default())
		log.Info("hanzo streams serving stateless over zapdb 0x05", "endpoint", resolveZapDBEndpoint(), "door", "/v1/pubsub")
		return nil
	}

	// THE PLANE IS SOMEWHERE ELSE. PUBSUB_URL names a remote hanzoai/pubsub
	// cluster unless PUBSUB_EMBED=true / PUBSUB_CONFIG explicitly runs
	// the clustered broker natively inside each cloud pod.
	if !shouldEmbed() {
		if err := mq.Use(app, deps); err != nil {
			return err
		}
		routes(app, &cloud.Service[state]{Base: cloud.NewBase(deps, "pubsub")})
		registerZapHandlers(zap.Default())
		log.Info("pubsub rides the shared cluster; no embedded server", "url", bus.Display(), "door", "/v1/pubsub")
		startAdapters(deps, log)
		return nil
	}

	dataDir := pubsubEnv("PUBSUB_STORE_DIR",
		filepath.Join(cmp.Or(strings.TrimSpace(cloud.DataDir()), "/var/lib/cloud"), "pubsub"))
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("pubsub.Use:  store dir %s: %w", dataDir, err)
	}

	var port int
	if v := pubsubEnv("PUBSUB_PORT", ""); v != "" {
		p, perr := strconv.Atoi(v)
		if perr != nil {
			return fmt.Errorf("pubsub.Use:  bad PUBSUB_PORT %q: %w", v, perr)
		}
		if p == 0 {
			port = -1
		} else {
			port = p
		}
	} else {
		var perr error
		port, perr = bus.Port()
		if perr != nil {
			return fmt.Errorf("pubsub.Use:  %w", perr)
		}
	}

	// The bus's message-body ceiling. Zero means the embed default (8 MiB), which
	// is deliberately well above the default 1 MiB: the Kafka-wire adaptor rides
	// this server, and its clients size themselves in MiB, so a 1 MiB bus caps
	// every one of them and the failure surfaces on the PRODUCER as
	// "Message size too large" — unfixable from the consumer side.
	var maxPayload int32
	if v := pubsubEnv("PUBSUB_MAX_PAYLOAD", ""); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n <= 0 {
			return fmt.Errorf("pubsub.Use:  bad PUBSUB_MAX_PAYLOAD %q (want a positive byte count)", v)
		}
		maxPayload = int32(n)
	}

	// The file store the plane may hold, when the deployment states one. See budget.go.
	store, err := declared()
	if err != nil {
		return fmt.Errorf("pubsub.Use:  %w", err)
	}

	host := pubsubEnv("PUBSUB_HOST", "0.0.0.0")

	s, err := openBroker(brokerParams{
		Host:       host,
		Port:       port,
		ServerName: defaultServerName(),
		StoreDir:   dataDir,
		MaxPayload: maxPayload,
	}, log)
	if err != nil {
		// Fail closed: a broken messaging plane must abort boot.
		return fmt.Errorf("pubsub.Use:  %w", err)
	}
	srv = s
	// State what the plane can hold on the global account when JetStream is active
	// on $G (multi-account server.conf sets explicit per-account limits instead).
	var held int64
	if ns := s.NATS(); ns != nil && ns.GlobalAccount() != nil && ns.GlobalAccount().JetStreamEnabled() {
		held, err = budget(ns, store)
		if err != nil {
			srv = nil
			s.Shutdown()
			return fmt.Errorf("pubsub.Use:  the store budget (fail-closed): %w", err)
		}
	}
	// Say so, so a co-resident client dials this server in memory rather than over
	// TCP. bus cannot ask — asking would mean importing this package, which is the
	// import that put a PubSub server in 27 binaries.
	pubsub.Serving(s.NATS())
	readiness.RegisterPubSubHealth(s.healthSnapshot)
	readiness.RegisterVitalProbe("pubsub", readiness.DefaultVitalProbeTTL, s.readinessProbe)

	if err := mq.Use(app, deps); err != nil {
		readiness.UnregisterVitalProbe("pubsub")
		readiness.UnregisterPubSubHealth()
		pubsub.Serving(nil)
		srv = nil
		s.Shutdown()
		return err
	}

	// The tenant endpoint rides the server just bound: registered only once the
	// plane is UP, so a served route always has a real bus behind it.
	routes(app, &cloud.Service[state]{Base: cloud.NewBase(deps, "pubsub")})
	registerZapHandlers(zap.Default())

	log.Info("pubsub embedded server serving", "client_url", s.ClientURL(), "store_dir", dataDir, "port", port, "door", "/v1/pubsub",
		"store_limit", held, "store_declared", store)
	// Last: the adapters are clients of the bus that is now serving.
	startAdapters(deps, log)
	return nil
}

// claimable reports whether host:port can be bound right now, by binding it and
// letting it go. A non-positive port means "pick a free one" (-1 in tests), which
// cannot collide and so is nothing to probe.
func claimable(host string, port int) error {
	if port <= 0 {
		return nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	return ln.Close()
}

// Shutdown stops the wire adapters, folded MQ admin surface, cached client
// connection, and embedded server on graceful cloud shutdown. Idempotent.
func Shutdown(ctx context.Context) error {
	// First the adapters: they are clients of everything below.
	err := stopAdapters(ctx)
	_ = mq.Shutdown(ctx)
	if zerr := closeZapDBStreams(); zerr != nil && err == nil {
		err = zerr
	}
	bus.Disconnect()
	if srv != nil {
		// Withdraw the in-process route BEFORE stopping the server, or a dial
		// racing this shutdown reaches a server that is going away.
		readiness.UnregisterVitalProbe("pubsub")
		readiness.UnregisterPubSubHealth()
		pubsub.Serving(nil)
		srv.leave(ctx, luxlog.Default().New("subsystem", "pubsub"))
		srv.Shutdown()
		srv = nil
	}
	return err
}

// ----- riding the plane -----------------------------------------------------
//
// ONE plane, more than one product on it. Everything below is what an app on
// this plane needs and nothing else: how to REACH it, WHO is asking, what the
// caller's name is called out there, and what a refusal from it means on the
// wire. Four calls, four separate questions.
//
// They are exported because apps/kv is the second tenant endpoint on this same
// plane. Key-value is not messaging — a bucket holds values and answers reads;
// nothing about it publishes, subscribes or waits for a reply — so it is its own
// capability at its own address under its own name. But it is the same bus: it
// dials the server THIS package runs, through the dialer below, rather than
// starting a second one. The alternative was a second copy of the tenancy rule
// and a second connection policy, free to drift from these on the day one of
// them changed.
