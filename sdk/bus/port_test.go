package bus

import "testing"

func TestPortIgnoresK8sServiceLink(t *testing.T) {
	t.Run("k8s tcp link with CLOUD_PUBSUB_PORT wins", func(t *testing.T) {
		t.Setenv("PUBSUB_PORT", "tcp://10.43.104.173:4222")
		t.Setenv("CLOUD_PUBSUB_PORT", "4333")
		got, err := Port()
		if err != nil {
			t.Fatalf("Port(): %v", err)
		}
		if got != 4333 {
			t.Fatalf("Port() = %d, want 4333", got)
		}
	})

	t.Run("k8s tcp link alone falls back to default", func(t *testing.T) {
		t.Setenv("PUBSUB_PORT", "tcp://10.43.104.173:4222")
		t.Setenv("CLOUD_PUBSUB_PORT", "")
		got, err := Port()
		if err != nil {
			t.Fatalf("Port(): %v", err)
		}
		if got != defaultPort {
			t.Fatalf("Port() = %d, want %d", got, defaultPort)
		}
	})

	t.Run("malformed non-link value still fails closed", func(t *testing.T) {
		t.Setenv("PUBSUB_PORT", "not-a-port")
		t.Setenv("CLOUD_PUBSUB_PORT", "")
		if _, err := Port(); err == nil {
			t.Fatal("expected error for malformed PUBSUB_PORT")
		}
	})
}
