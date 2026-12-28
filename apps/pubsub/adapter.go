package pubsub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	luxlog "lux.network/log"

	"hanzo.ai/backoff"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/readiness"
)

// The wire adapters are clients of the bus, so none of them decides whether the
// bus serves. Each runs on its own goroutine: one that cannot connect or listen
// is reported degraded and tried again, and Shutdown waits for it to be gone.

// wire is a protocol server connected to the bus.
type wire interface {
	Accept(net.Listener) error
	Shutdown()
}

// adapter is one wire protocol: the port it listens on and how to connect it.
type adapter struct {
	name    string
	port    int
	connect func() (wire, error)
}

// adapterRetry paces the attempts of an adapter that is not serving.
var adapterRetry = backoff.Policy{Initial: time.Second, Max: 30 * time.Second, Jitter: 0.25}

// adapterSet is the adapters one mount started.
type adapterSet struct {
	stop    context.CancelFunc
	running sync.WaitGroup
	names   []string
}

// adapters is the set the mounted bus is serving, nil when there is none.
var adapters *adapterSet

// wireEnabled reports whether a protocol wire adapter is enabled via its
// explicit CLOUD_*_ENABLED flag, or implicitly when CLOUD_*_PORT is set.
func wireEnabled(enabledEnv, portEnv string) bool {
	if v := strings.TrimSpace(os.Getenv(enabledEnv)); v != "" {
		return strings.EqualFold(v, "true") || v == "1"
	}
	return strings.TrimSpace(os.Getenv(portEnv)) != ""
}

// wirePort parses CLOUD_*_PORT, allowing 0 to request an ephemeral port.
func wirePort(portEnv string, defaultPort int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(portEnv))
	if raw == "" {
		return defaultPort, nil
	}
	p, err := strconv.Atoi(raw)
	if err != nil || p < 0 || p >= 1<<16 {
		return 0, fmt.Errorf("%s=%q (want 0..65535)", portEnv, raw)
	}
	return p, nil
}

// startAdapters starts the folded Kafka (:9092) and AMQP (:5672) wire adapters
// when explicitly enabled or when their port env is set. It does not wait for
// either one.
func startAdapters(deps cloud.Deps, log luxlog.Logger) {
	ctx, cancel := context.WithCancel(context.Background())
	set := &adapterSet{stop: cancel}
	if wireEnabled("CLOUD_KAFKA_ENABLED", "CLOUD_KAFKA_PORT") {
		set.start(ctx, log, "kafka", kafkaAdapter)
	}
	if wireEnabled("CLOUD_AMQP_ENABLED", "CLOUD_AMQP_PORT") {
		set.start(ctx, log, "amqp", func() (adapter, error) { return amqpAdapter(deps.Version) })
	}
	adapters = set
}

// start runs the adapter configure describes. A configuration that cannot be
// read leaves the adapter degraded: trying again would read the same thing.
func (s *adapterSet) start(ctx context.Context, log luxlog.Logger, name string, configure func() (adapter, error)) {
	s.names = append(s.names, name)
	a, err := configure()
	if err != nil {
		degraded(log, name, err)
		return
	}
	s.running.Go(func() { a.run(ctx, log) })
}

// stopAdapters stops the adapters and waits, as long as ctx allows, for every
// one of them to be gone. One in the middle of connecting shuts down as soon as
// its client library returns. Idempotent.
func stopAdapters(ctx context.Context) error {
	set := adapters
	if set == nil {
		return nil
	}
	adapters = nil
	set.stop()
	gone := make(chan struct{})
	go func() {
		set.running.Wait()
		close(gone)
	}()
	select {
	case <-gone:
	case <-ctx.Done():
		return fmt.Errorf("pubsub: adapters still stopping: %w", ctx.Err())
	}
	for _, name := range set.names {
		readiness.Clear(name)
	}
	return nil
}

// degraded reports why an adapter is not serving. The bus libraries name the URL
// they dialed, so the reason is sanitized before it is logged.
func degraded(log luxlog.Logger, name string, err error) {
	readiness.Degraded(name, err)
	log.Warn("adapter not serving", "adapter", name, "err", readiness.SanitizeError(err))
}

// run keeps the adapter serving until ctx ends.
func (a adapter) run(ctx context.Context, log luxlog.Logger) {
	step := backoff.NewStepper(adapterRetry)
	for {
		err := a.serve(ctx, log, step)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("stopped serving")
		}
		degraded(log, a.name, err)
		if step.Sleep(ctx) != nil {
			return
		}
	}
}

// serve connects, listens and answers clients until ctx ends or the listener
// fails. Everything it opens is closed when it returns.
func (a adapter) serve(ctx context.Context, log luxlog.Logger, step *backoff.Stepper) error {
	w, err := a.connect()
	if err != nil {
		return fmt.Errorf("connect to the bus: %w", err)
	}
	defer w.Shutdown()
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", a.port))
	if err != nil {
		return fmt.Errorf("listen :%d: %w", a.port, err)
	}
	defer ln.Close()
	// Runs at once if ctx ended while connecting.
	stop := context.AfterFunc(ctx, func() {
		w.Shutdown()
		ln.Close()
	})
	defer stop()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	step.Reset()
	readiness.Clear(a.name)
	log.Info("adapter serving", "adapter", a.name, "listen", ln.Addr().String(), "pubsub_url", bus.Display())
	return w.Accept(ln)
}
