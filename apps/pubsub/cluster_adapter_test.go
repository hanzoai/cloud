package pubsub

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// awaitListening waits until something accepts on the loopback port.
func awaitListening(t *testing.T, port int, within time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(within); ; time.Sleep(200 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
		if err == nil {
			c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing listens on port %d after %s: %v", port, within, err)
		}
	}
}

const (
	brokerProcess = "PUBSUB_TEST_BROKER"
	// startStep and mountPause keep brokers that give up on a failed mount from
	// ever being up together: a mount lasts seconds, shorter than the step.
	startStep  = 15 * time.Second
	mountPause = 30 * time.Second
)

// TestClusterBrokerProcess is one broker of the cluster below, in a process of
// its own as a pod is. It mounts the way the host does, trying again after a
// failed mount, and serves until its input closes.
func TestClusterBrokerProcess(t *testing.T) {
	if os.Getenv(brokerProcess) == "" {
		t.Skip("run by TestClusterStartedOutOfStepServesKafka")
	}
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(closed)
	}()
	for {
		err := Use(testApp(), testDeps())
		if err == nil {
			break
		}
		t.Logf("mount failed: %v", err)
		select {
		case <-closed:
			return
		case <-time.After(mountPause):
		}
	}
	<-closed
	_ = Shutdown(context.Background())
}

// Three brokers that start apart reach a meta leader, which the Kafka adapter
// needs for its replicated offset bucket before it listens.
func TestClusterStartedOutOfStepServesKafka(t *testing.T) {
	var routes []string
	var cluster [3]int
	for i := range cluster {
		cluster[i] = freeTCPPort(t)
		routes = append(routes, fmt.Sprintf("nats-route://127.0.0.1:%d", cluster[i]))
	}
	var kafka [3]int
	for i := range kafka {
		if i > 0 {
			time.Sleep(startStep)
		}
		kafka[i] = freeTCPPort(t)
		cmd := exec.Command(os.Args[0], "-test.run=^TestClusterBrokerProcess$", "-test.v")
		cmd.Env = append(os.Environ(),
			brokerProcess+"=1",
			"CLOUD_PUBSUB_HOST=127.0.0.1",
			"CLOUD_PUBSUB_PORT="+strconv.Itoa(freeTCPPort(t)),
			"CLOUD_PUBSUB_STORE_DIR="+t.TempDir(),
			"CLOUD_PUBSUB_SERVER_NAME=broker-"+strconv.Itoa(i),
			"CLOUD_PUBSUB_CLUSTER_NAME=outofstep",
			"CLOUD_PUBSUB_CLUSTER_HOST=127.0.0.1",
			"CLOUD_PUBSUB_CLUSTER_PORT="+strconv.Itoa(cluster[i]),
			"CLOUD_PUBSUB_ROUTES="+strings.Join(routes, ","),
			"CLOUD_PUBSUB_REPLICAS=3",
			"CLOUD_KAFKA_PORT="+strconv.Itoa(kafka[i]),
		)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("start broker %d: %v", i, err)
		}
		t.Cleanup(func() {
			_ = stdin.Close()
			kill := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
			defer kill.Stop()
			_ = cmd.Wait()
		})
	}
	for _, port := range kafka {
		awaitListening(t, port, 90*time.Second)
	}
}
