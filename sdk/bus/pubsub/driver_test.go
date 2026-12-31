package pubsub

import (
	"context"
	"errors"
	"testing"

	"hanzo.ai/cloud/sdk/bus"
	"hanzo.ai/cloud/sdk/env"
	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestStreamingClientRequiresDriver(t *testing.T) {
	previous := connector.Load()
	t.Cleanup(func() { connector.Store(previous) })
	cfg := &Config{URL: "pubsub://broker.invalid", EnableJetStream: true}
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

func TestConnectFailsClosedOnNonLoopbackPlaintext(t *testing.T) {
	previous := connector.Load()
	t.Cleanup(func() { connector.Store(previous) })
	Register(func(context.Context, *Config) (Driver, error) {
		t.Fatal("driver must not be invoked for forbidden non-loopback plaintext URL")
		return nil, nil
	})
	for _, key := range []string{cloudzt.RequirePQEnv, env.CloudZAPOnlyEnv} {
		t.Run(key+"=true", func(t *testing.T) {
			t.Setenv(cloudzt.RequirePQEnv, "")
			t.Setenv(env.CloudZAPOnlyEnv, "")
			t.Setenv(key, "true")
			if _, err := Connect(context.Background(), &Config{URL: "nats://pubsub.hanzo.svc:4222"}); !errors.Is(err, cloudzt.ErrPQRequired) {
				t.Fatalf("Connect plaintext under %s=true = %v, want ErrPQRequired", key, err)
			}
		})
	}
}
