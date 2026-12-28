package pubsub

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	amqp091 "github.com/rabbitmq/amqp091-go"
	psembed "hanzo.ai/pubsub/embed"
	luxlog "lux.network/log"
)

func TestAMQPAdapterServesOnTheBus(t *testing.T) {
	ps, err := psembed.Open(psembed.Options{Host: "127.0.0.1", Port: -1, ServerName: "use", StoreDir: t.TempDir()})
	if err != nil {
		t.Fatalf("pubsub open: %v", err)
	}
	defer ps.Shutdown()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	t.Setenv("CLOUD_PUBSUB_URL", ps.ClientURL())
	t.Setenv("CLOUD_AMQP_PORT", strconv.Itoa(port))

	startAdapters(testDeps(), luxlog.New("test"))
	t.Cleanup(func() { _ = stopAdapters(context.Background()) })
	awaitListening(t, port, 30*time.Second)

	conn, err := amqp091.Dial("amqp://127.0.0.1:" + strconv.Itoa(port))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	if _, err := ch.QueueDeclare("use", true, false, false, false, nil); err != nil {
		t.Fatalf("queue.declare: %v", err)
	}
}
