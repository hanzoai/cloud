package pubsub

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	natsio "github.com/nats-io/nats.go"
	psembed "hanzo.ai/pubsub/embed"
	luxlog "lux.network/log"

	"hanzo.ai/cloud/sdk/readiness"
)

// awaitDegraded waits for subsystem to report a reason and returns it.
func awaitDegraded(t *testing.T, subsystem string) string {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if reason, ok := readiness.Degradations()[subsystem]; ok {
			return reason
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never reported itself degraded", subsystem)
		}
	}
}

func TestAnAdapterThatCannotConnectLeavesTheBusServing(t *testing.T) {
	port := freeTCPPort(t)
	t.Setenv("CLOUD_PUBSUB_HOST", "127.0.0.1")
	t.Setenv("CLOUD_PUBSUB_PORT", strconv.Itoa(freeTCPPort(t)))
	t.Setenv("CLOUD_PUBSUB_STORE_DIR", t.TempDir())
	// The adapter dials an address nothing answers; the embedded bus is up.
	t.Setenv("CLOUD_PUBSUB_URL", "nats://user:hidden@127.0.0.1:1")
	t.Setenv("CLOUD_PUBSUB_EMBED", "true")
	t.Setenv("CLOUD_KAFKA_PORT", strconv.Itoa(port))

	srv = nil
	if err := Use(testApp(), testDeps()); err != nil {
		t.Fatalf("Use: %v", err)
	}
	t.Cleanup(func() { _ = Shutdown(context.Background()) })

	reason := awaitDegraded(t, "kafka")
	if strings.Contains(reason, "hidden") {
		t.Fatal("the degraded reason carries the bus password")
	}
	nc, err := natsio.Connect(srv.ClientURL())
	if err != nil {
		t.Fatalf("the bus stopped serving: %v", err)
	}
	nc.Close()
}

func TestAnAdapterRecoversWhenTheBusCanServe(t *testing.T) {
	busPort, port := freeTCPPort(t), freeTCPPort(t)
	t.Setenv("CLOUD_PUBSUB_URL", "nats://127.0.0.1:"+strconv.Itoa(busPort))
	t.Setenv("CLOUD_KAFKA_PORT", strconv.Itoa(port))

	startAdapters(testDeps(), luxlog.New("test"))
	t.Cleanup(func() { _ = stopAdapters(context.Background()) })
	awaitDegraded(t, "kafka")

	ps, err := psembed.Open(psembed.Options{Host: "127.0.0.1", Port: busPort, ServerName: "late", StoreDir: t.TempDir()})
	if err != nil {
		t.Fatalf("pubsub open: %v", err)
	}
	t.Cleanup(ps.Shutdown)

	awaitListening(t, port, 60*time.Second)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, still := readiness.Degradations()["kafka"]; !still {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("kafka serves and still reports itself degraded")
		}
	}
}

// A bus that accepts and says nothing holds an adapter inside its connect.
func TestShutdownDuringAConnectLeavesNothingRunning(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	dialed := make(chan net.Conn, 8)
	go func() {
		for {
			c, err := silent.Accept()
			if err != nil {
				return
			}
			dialed <- c
		}
	}()

	kafkaPort, amqpPort := freeTCPPort(t), freeTCPPort(t)
	t.Setenv("CLOUD_PUBSUB_URL", "nats://"+silent.Addr().String())
	t.Setenv("CLOUD_KAFKA_PORT", strconv.Itoa(kafkaPort))
	t.Setenv("CLOUD_AMQP_PORT", strconv.Itoa(amqpPort))

	startAdapters(testDeps(), luxlog.New("test"))
	for range 2 {
		c := <-dialed
		defer c.Close()
	}
	set := adapters

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := stopAdapters(ctx); err != nil {
		t.Fatalf("stopAdapters: %v", err)
	}
	// Every goroutine of the set has returned, so this does not block.
	set.running.Wait()
	for _, port := range []int{kafkaPort, amqpPort} {
		if c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(port)); err == nil {
			c.Close()
			t.Fatalf("port %d is still served", port)
		}
	}
	if err := stopAdapters(ctx); err != nil {
		t.Fatalf("second stopAdapters: %v", err)
	}
}
