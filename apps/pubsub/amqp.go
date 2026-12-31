package pubsub

import (
	"fmt"

	"hanzo.ai/amqp/protocol"
	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/env"
)

// amqpAdapter is the AMQP 0-9-1 wire gateway on the platform bus, listening on
// :5672 (or CLOUD_AMQP_PORT).
func amqpAdapter(version string) (adapter, error) {
	port, err := wirePort("CLOUD_AMQP_PORT", defaultAMQPPort)
	if err != nil {
		return adapter{}, fmt.Errorf("pubsub.amqp: %w", err)
	}
	rawURL := bus.URL()
	if err := bus.ValidateURL(rawURL); err != nil {
		return adapter{}, fmt.Errorf("pubsub.amqp: %w", err)
	}
	cfg := protocol.Config{
		PubSubURL:   bus.NormalizeDialURL(rawURL),
		PubSubCreds: env.Or("CLOUD_AMQP_PUBSUB_CREDS", ""),
		Product:     "hanzo-cloud",
		Version:     version,
	}
	connect := func() (wire, error) {
		b := protocol.NewBroker(cfg)
		if err := b.Connect(); err != nil {
			b.Shutdown()
			return nil, err
		}
		return b, nil
	}
	return adapter{name: "amqp", port: port, connect: connect}, nil
}
