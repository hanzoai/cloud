package pubsub

import (
	"testing"

	luxlog "lux.network/log"
)

func TestAMQPFailsClosedWhenPubSubUnreachable(t *testing.T) {
	amqpGateway = nil
	t.Setenv("CLOUD_PUBSUB_URL", "nats://127.0.0.1:1")
	t.Setenv("CLOUD_AMQP_PORT", "0")
	if err := startAMQP(testDeps(), luxlog.New("test")); err == nil {
		t.Fatal("startAMQP with unreachable pubsub must fail closed")
	}
	if amqpGateway != nil {
		t.Fatal("failed startAMQP must not leave a gateway ref")
	}
}

func TestAMQPShutdownIsIdempotent(t *testing.T) {
	amqpGateway = nil
	for range 2 {
		stopAMQP()
	}
}
