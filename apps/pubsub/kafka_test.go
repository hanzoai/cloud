package pubsub

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
	luxlog "lux.network/log"
)

func TestKafkaFailsClosedWhenPubSubUnreachable(t *testing.T) {
	kafkaBroker = nil
	t.Setenv("CLOUD_PUBSUB_URL", "nats://127.0.0.1:1")
	t.Setenv("CLOUD_KAFKA_PORT", "0")
	if err := startKafka(luxlog.New("test")); err == nil {
		t.Fatal("startKafka with unreachable pubsub must fail closed")
	}
	if kafkaBroker != nil {
		t.Fatal("failed startKafka must not leave a broker ref")
	}
}

func TestKafkaRefusesUnreadableRetention(t *testing.T) {
	for key, val := range map[string]string{
		"CLOUD_KAFKA_RETENTION":       "a week",
		"CLOUD_KAFKA_RETENTION_BYTES": "1GiB",
	} {
		t.Run(key, func(t *testing.T) {
			kafkaBroker = nil
			t.Setenv("CLOUD_PUBSUB_URL", "nats://127.0.0.1:1")
			t.Setenv("CLOUD_KAFKA_PORT", "0")
			t.Setenv(key, val)
			err := startKafka(luxlog.New("test"))
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("startKafka with %s=%q: err %v; want one naming %s", key, val, err, key)
			}
			if kafkaBroker != nil {
				t.Fatal("failed startKafka must not leave a broker ref")
			}
		})
	}
}

func TestKafkaDialsPubSubZTWithoutCoreDNS(t *testing.T) {
	for _, rawURL := range []string{
		"tls://user:pass@pubsub.zt:4222",
		"zt://pubsub",
	} {
		t.Run(rawURL, func(t *testing.T) {
			kafkaBroker = nil
			var dialedHost atomic.Value
			restore := cloudzt.SetPubSubDialerForTest(func(_ context.Context, host string) (net.Conn, error) {
				dialedHost.Store(host)
				return nil, errors.New("zt fabric dial intercepted")
			})
			t.Cleanup(restore)

			t.Setenv("CLOUD_PUBSUB_URL", rawURL)
			t.Setenv("CLOUD_KAFKA_PORT", "0")
			t.Setenv("CLOUD_PUBSUB_TLS_INSECURE", "true")

			err := startKafka(luxlog.New("test"))
			if err == nil {
				t.Fatalf("expected intercepted dial error for %q", rawURL)
			}
			got, _ := dialedHost.Load().(string)
			if got != "pubsub.zt" {
				t.Fatalf("zt dialer host = %q, want %q (err=%v)", got, "pubsub.zt", err)
			}
			if strings.Contains(err.Error(), "no such host") {
				t.Fatalf("kafka fell back to CoreDNS lookup on %q: %v", rawURL, err)
			}
			if kafkaBroker != nil {
				t.Fatal("failed startKafka must not leave a broker ref")
			}
		})
	}
}
