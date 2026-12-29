package pubsub

import (
	"context"
	"errors"
	"testing"

	"hanzo.ai/cloud/sdk/bus"
)

func TestStreamingClientRequiresDriver(t *testing.T) {
	previous := connector.Load()
	t.Cleanup(func() { connector.Store(previous) })
	cfg := &Config{URL: "nats://broker.invalid", EnableJetStream: true}
	for _, driver := range []Connector{nil, func(context.Context, *Config) (Driver, error) { return nil, nil }} {
		Register(driver)
		if client, err := Connect(context.Background(), cfg); client != nil || !errors.Is(err, bus.ErrNoDriver) {
			t.Fatalf("no driver: client=%v, err=%v", client, err)
		}
	}
	denied := errors.New("connection refused")
	Register(func(ctx context.Context, got *Config) (Driver, error) {
		if got != cfg {
			t.Fatal("changed broker configuration")
		}
		return nil, denied
	})
	if client, err := Connect(context.Background(), cfg); client != nil || !errors.Is(err, denied) {
		t.Fatalf("refused: client=%v, err=%v", client, err)
	}
}
