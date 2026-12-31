package pubsub

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	cloudzt "hanzo.ai/cloud/sdk/zt"
)

func TestKafkaRefusesUnreadableRetention(t *testing.T) {
	for key, val := range map[string]string{
		"CLOUD_KAFKA_RETENTION":       "a week",
		"CLOUD_KAFKA_RETENTION_BYTES": "1GiB",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv("PUBSUB_URL", "nats://127.0.0.1:1")
			t.Setenv("CLOUD_KAFKA_PORT", "0")
			t.Setenv(key, val)
			_, err := kafkaAdapter()
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Fatalf("kafkaAdapter with %s=%q: err %v; want one naming %s", key, val, err, key)
			}
		})
	}
}

func TestKafkaDialsPubSubZTWithoutCoreDNS(t *testing.T) {
	for _, rawURL := range []string{
		"zap://user:pass@pubsub.zt:4222",
		"tls://user:pass@pubsub.zt:4222",
		"pubsub+pq://user:pass@pubsub.zt:4222",
		"zap+pq://user:pass@pubsub.zt:4222",
		"zt://pubsub",
	} {
		t.Run(rawURL, func(t *testing.T) {
			var dialedHost atomic.Value
			restore := cloudzt.SetPubSubDialerForTest(func(_ context.Context, host string) (net.Conn, error) {
				dialedHost.Store(host)
				return nil, errors.New("zt fabric dial intercepted")
			})
			t.Cleanup(restore)

			t.Setenv("PUBSUB_URL", rawURL)
			t.Setenv("CLOUD_KAFKA_PORT", "0")
			t.Setenv("PUBSUB_TLS_INSECURE", "true")

			a, err := kafkaAdapter()
			if err != nil {
				t.Fatalf("kafkaAdapter: %v", err)
			}
			_, err = a.connect()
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
		})
	}
}
