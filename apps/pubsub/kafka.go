package pubsub

import (
	"fmt"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"

	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
	"hanzo.ai/kafka/protocol"
	"hanzo.ai/kafka/types"
)

const (
	defaultKafkaPort = 9092
	defaultAMQPPort  = 5672
)

// kafkaAdapter is the Kafka wire adaptor on the platform bus, listening on
// :9092 (or CLOUD_KAFKA_PORT). It fails on retention or port config it cannot
// read.
func kafkaAdapter() (adapter, error) {
	port, err := wirePort("CLOUD_KAFKA_PORT", defaultKafkaPort)
	if err != nil {
		return adapter{}, fmt.Errorf("pubsub.kafka: %w", err)
	}
	adminPort := env.Int("CLOUD_KAFKA_ADMIN_PORT", 0)
	maxAge, err := time.ParseDuration(env.Or("CLOUD_KAFKA_RETENTION", "0s"))
	if err != nil {
		return adapter{}, fmt.Errorf("pubsub.kafka: CLOUD_KAFKA_RETENTION: %w", err)
	}
	maxBytes, err := strconv.ParseInt(env.Or("CLOUD_KAFKA_RETENTION_BYTES", "0"), 10, 64)
	if err != nil {
		return adapter{}, fmt.Errorf("pubsub.kafka: CLOUD_KAFKA_RETENTION_BYTES: %w", err)
	}

	rawURL := bus.URL()
	credFile := env.Or("CLOUD_KAFKA_PUBSUB_CREDS", "")
	host := env.Or("CLOUD_KAFKA_HOST", "cloud")
	replicas := bus.Replicas()

	connect := func() (wire, error) {
		dialURL, natsOpts, err := prepareKafkaPubSubDial(rawURL, credFile)
		if err != nil {
			return nil, err
		}
		b := protocol.NewBroker(&types.Configuration{
			PubSubUrl:         dialURL,
			PubSubCredFile:    credFile,
			BrokerHost:        host,
			BrokerPort:        port,
			AdminPort:         adminPort,
			NodeID:            1,
			StreamReplicas:    replicas,
			StorageType:       "file",
			RetentionMaxAge:   maxAge,
			RetentionMaxBytes: maxBytes,
		})
		if err := b.Connect(natsOpts...); err != nil {
			b.Shutdown()
			return nil, err
		}
		return b, nil
	}
	return adapter{name: "kafka", port: port, connect: connect}, nil
}

// prepareKafkaPubSubDial builds the canonical PubSub dial URL and options using
// bus.TLSConfig and cloudzt.PreparePubSubURL so pubsub+pq://, zap+pq://, *.zt,
// and zt://pubsub addresses negotiate Pure-PQ TLS 1.3 and dial the hanzozt
// fabric directly with zero CoreDNS lookup.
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
