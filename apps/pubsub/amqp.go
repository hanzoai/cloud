package pubsub

import (
	"fmt"
	"net"

	luxlog "lux.network/log"

	"hanzo.ai/amqp/protocol"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/env"
	"hanzo.ai/cloud/sdk/readiness"
)

// amqpGateway holds the running AMQP 0-9-1 wire gateway so Shutdown can stop it.
var amqpGateway *protocol.Broker

// startAMQP connects the AMQP 0-9-1 wire gateway to the platform bus and
// listens on :5672 (or CLOUD_AMQP_PORT). Fails closed if the bus is unreachable.
func startAMQP(deps cloud.Deps, log luxlog.Logger) error {
	port, err := wirePort("CLOUD_AMQP_PORT", defaultAMQPPort)
	if err != nil {
		return fmt.Errorf("pubsub.amqp: %w", err)
	}

	b := protocol.NewBroker(protocol.Config{
		PubSubURL:   bus.URL(),
		PubSubCreds: env.Or("CLOUD_AMQP_PUBSUB_CREDS", ""),
		Product:     "hanzo-cloud",
		Version:     deps.Version,
	})
	if err := b.Connect(); err != nil {
		b.Shutdown()
		return fmt.Errorf("pubsub.amqp: connect to the bus (fail-closed): %w", err)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		b.Shutdown()
		return fmt.Errorf("pubsub.amqp: listen :%d: %w", port, err)
	}
	where := ln.Addr().String()
	amqpGateway = b
	go func() {
		if err := b.Accept(ln); err != nil {
			readiness.Degraded("amqp", err)
			log.Error("amqp gateway accept loop exited", "err", err)
		}
	}()

	log.Info("amqp gateway serving", "listen", where, "pubsub_url", bus.Display())
	return nil
}

// stopAMQP stops the AMQP wire gateway. Idempotent.
func stopAMQP() {
	if amqpGateway != nil {
		amqpGateway.Shutdown()
		amqpGateway = nil
	}
}
