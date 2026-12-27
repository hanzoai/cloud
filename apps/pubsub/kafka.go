package pubsub

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	luxlog "lux.network/log"

	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/readiness"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/kafka/protocol"
	"hanzo.ai/kafka/types"
)

const (
	defaultKafkaPort = 9092
	defaultAMQPPort  = 5672
)

// kafkaBroker holds the running Kafka wire adaptor so Shutdown can stop it.
var kafkaBroker *protocol.Broker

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

// startKafka connects the Kafka wire adaptor to the platform bus and listens on
// :9092 (or CLOUD_KAFKA_PORT). Fails closed if the bus is unreachable or
// retention config is invalid.
func startKafka(log luxlog.Logger) error {
	port, err := wirePort("CLOUD_KAFKA_PORT", defaultKafkaPort)
	if err != nil {
		return fmt.Errorf("pubsub.kafka: %w", err)
	}
	adminPort := env.Int("CLOUD_KAFKA_ADMIN_PORT", 0)
	maxAge, err := time.ParseDuration(env.Or("CLOUD_KAFKA_RETENTION", "0s"))
	if err != nil {
		return fmt.Errorf("pubsub.kafka: CLOUD_KAFKA_RETENTION: %w", err)
	}
	maxBytes, err := strconv.ParseInt(env.Or("CLOUD_KAFKA_RETENTION_BYTES", "0"), 10, 64)
	if err != nil {
		return fmt.Errorf("pubsub.kafka: CLOUD_KAFKA_RETENTION_BYTES: %w", err)
	}

	rawURL := bus.URL()
	credFile := env.Or("CLOUD_KAFKA_PUBSUB_CREDS", "")
	dialURL, natsOpts, err := prepareKafkaPubSubDial(rawURL, credFile)
	if err != nil {
		return fmt.Errorf("pubsub.kafka: %w", err)
	}

	cfg := &types.Configuration{
		PubSubUrl:         dialURL,
		PubSubCredFile:    credFile,
		BrokerHost:        env.Or("CLOUD_KAFKA_HOST", "cloud"),
		BrokerPort:        port,
		AdminPort:         adminPort,
		NodeID:            1,
		StreamReplicas:    bus.Replicas(),
		StorageType:       "file",
		RetentionMaxAge:   maxAge,
		RetentionMaxBytes: maxBytes,
	}

	b := protocol.NewBroker(cfg)
	if err := b.Connect(natsOpts...); err != nil {
		b.Shutdown()
		return fmt.Errorf("pubsub.kafka: connect to the bus (fail-closed): %w", err)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		b.Shutdown()
		return fmt.Errorf("pubsub.kafka: listen :%d: %w", port, err)
	}
	where := ln.Addr().String()
	kafkaBroker = b
	go func() {
		if err := b.Accept(ln); err != nil {
			readiness.Degraded("kafka", err)
			log.Error("kafka broker accept loop exited", "err", err)
		}
	}()

	log.Info("kafka adaptor serving", "listen", where, "advertise", fmt.Sprintf("%s:%d", cfg.BrokerHost, cfg.BrokerPort), "pubsub_url", bus.Display())
	return nil
}

// prepareKafkaPubSubDial builds the canonical NATS dial URL and options using
// bus.TLSConfig and cloudzt.PreparePubSubURL so *.zt and zt://pubsub addresses
// dial the hanzozt fabric directly with zero CoreDNS lookup.
func prepareKafkaPubSubDial(rawURL, credFile string) (string, []nats.Option, error) {
	opts := []nats.Option{nats.Name("cloud-kafka")}
	if credFile != "" {
		opts = append(opts, nats.UserCredentials(credFile))
	}
	tlsCfg, err := bus.TLSConfig(rawURL)
	if err != nil {
		return "", nil, fmt.Errorf("pq-tls %s (fail-closed): %w", bus.Display(), err)
	}
	dialURL, ztDialer := cloudzt.PreparePubSubURL(rawURL, tlsCfg)
	if tlsCfg != nil {
		opts = append(opts, nats.Secure(tlsCfg))
	}
	if ztDialer != nil {
		opts = append(opts, nats.SetCustomDialer(ztDialer), nats.SkipHostLookup())
	}
	return dialURL, opts, nil
}

// stopKafka stops the Kafka wire adaptor. Idempotent.
func stopKafka() {
	if kafkaBroker != nil {
		kafkaBroker.Shutdown()
		kafkaBroker = nil
	}
}
