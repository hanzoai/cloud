package pubsub

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	natsio "github.com/nats-io/nats.go"
)

// peer is one broker process of the group being replaced.
type peer struct {
	name                   string
	client, cluster, watch int
	stop                   func()
}

// startPeer runs a broker of its own name over an empty store, listening for
// routes on cluster and dialing the routes given, the way a new pod joins.
func startPeer(t *testing.T, name string, cluster int, routed []int) *peer {
	t.Helper()
	return startPeerAt(t, name, cluster, routed, t.TempDir(), "")
}

func startPeerAt(t *testing.T, name string, cluster int, routed []int, dir, advertise string) *peer {
	t.Helper()
	p := &peer{name: name, client: freeTCPPort(t), cluster: cluster, watch: freeTCPPort(t)}
	var routes []string
	for _, port := range routed {
		routes = append(routes, fmt.Sprintf("nats-route://127.0.0.1:%d", port))
	}
	// The login every client uses is in an account of its own, as deployed.
	conf := filepath.Join(t.TempDir(), "server.conf")
	if err := os.WriteFile(conf, []byte(`
jetstream {}
accounts {
  app { users: [{user: app, password: app}], jetstream: enabled }
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestClusterBrokerProcess$", "-test.v")
	cmd.Env = append(os.Environ(),
		brokerProcess+"=1",
		"CLOUD_PUBSUB_CONFIG="+conf,
		"CLOUD_PUBSUB_URL=nats://app:app@127.0.0.1:"+strconv.Itoa(p.client),
		"CLOUD_PUBSUB_HOST=127.0.0.1",
		"CLOUD_PUBSUB_PORT="+strconv.Itoa(p.client),
		"CLOUD_PUBSUB_HTTP_PORT="+strconv.Itoa(p.watch),
		"CLOUD_PUBSUB_HTTP_HOST=127.0.0.1",
		"CLOUD_PUBSUB_STORE_DIR="+dir,
		"CLOUD_PUBSUB_CLUSTER_ADVERTISE="+advertise,
		"CLOUD_PUBSUB_SERVER_NAME="+name,
		"CLOUD_PUBSUB_CLUSTER_NAME=replaced",
		"CLOUD_PUBSUB_CLUSTER_HOST=127.0.0.1",
		"CLOUD_PUBSUB_CLUSTER_PORT="+strconv.Itoa(p.cluster),
		"CLOUD_PUBSUB_ROUTES="+strings.Join(routes, ","),
	)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	stopped := false
	p.stop = func() {
		if stopped {
			return
		}
		stopped = true
		_ = stdin.Close()
		kill := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
		defer kill.Stop()
		_ = cmd.Wait()
	}
	t.Cleanup(p.stop)
	return p
}

// group is what a broker reports of the meta group.
type group struct {
	Meta struct {
		Leader string `json:"leader"`
		Size   int    `json:"cluster_size"`
	} `json:"meta_cluster"`
}

// await retries check until it passes.
func await(t *testing.T, what string, check func() error) {
	t.Helper()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
	}
}

// fetch decodes a monitoring page of p, which must answer 200.
func (p *peer) fetch(path string, into any) error {
	client := http.Client{Timeout: 2 * time.Second}
	res, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", p.watch, path))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s %s: %d %s", p.name, path, res.StatusCode, body)
	}
	return json.Unmarshal(body, into)
}

// seats checks that p sees a leader over exactly n seats and holds everything
// assigned to it up to date.
func (p *peer) seats(n int) error {
	var g group
	if err := p.fetch("/jsz", &g); err != nil {
		return err
	}
	if g.Meta.Leader == "" || g.Meta.Size != n {
		return fmt.Errorf("%s sees leader %q over %d seats, want %d", p.name, g.Meta.Leader, g.Meta.Size, n)
	}
	var health map[string]any
	return p.fetch("/healthz", &health)
}

// kept checks through p that the stream has three current replicas and every
// message it was given.
func (p *peer) kept(messages int) error {
	nc, err := natsio.Connect(fmt.Sprintf("nats://app:app@127.0.0.1:%d", p.client))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := nc.JetStream(natsio.MaxWait(2 * time.Second))
	if err != nil {
		return err
	}
	info, err := js.StreamInfo("KEPT")
	if err != nil {
		return err
	}
	if info.Cluster == nil || info.Cluster.Leader == "" || len(info.Cluster.Replicas) != 2 {
		return fmt.Errorf("stream replicas: %+v", info.Cluster)
	}
	for _, r := range info.Cluster.Replicas {
		if !r.Current || r.Offline {
			return fmt.Errorf("replica %s is not current", r.Name)
		}
	}
	for seq := 1; seq <= messages; seq++ {
		msg, err := js.GetMsg("KEPT", uint64(seq))
		if err != nil {
			return fmt.Errorf("message %d: %w", seq, err)
		}
		if want := strconv.Itoa(seq); string(msg.Data) != want {
			return fmt.Errorf("message %d reads %q", seq, msg.Data)
		}
	}
	return nil
}

func seedStream(t *testing.T, p *peer, messages int) {
	t.Helper()
	await(t, "create the stream", func() error {
		nc, err := natsio.Connect(fmt.Sprintf("nats://app:app@127.0.0.1:%d", p.client))
		if err != nil {
			return err
		}
		defer nc.Close()
		js, err := nc.JetStream(natsio.MaxWait(2 * time.Second))
		if err != nil {
			return err
		}
		if _, err := js.AddStream(&natsio.StreamConfig{Name: "KEPT", Subjects: []string{"kept"}, Replicas: 3}); err != nil {
			return err
		}
		for i := 1; i <= messages; i++ {
			if _, err := js.Publish("kept", []byte(strconv.Itoa(i))); err != nil {
				_ = js.PurgeStream("KEPT")
				_ = js.DeleteStream("KEPT")
				return err
			}
		}
		return nil
	})
	await(t, "the messages at the start", func() error { return p.kept(messages) })
}

// A StatefulSet rolls one ordinal at a time. Its seat must survive the entire
// stop, even before the same broker reopens its persistent store.
func TestListedBrokersKeepSeatsAndMessagesOnRestart(t *testing.T) {
	const messages = 10
	ports := []int{freeTCPPort(t), freeTCPPort(t), freeTCPPort(t)}
	dirs := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	start := func(i int) *peer {
		addr := fmt.Sprintf("127.0.0.1:%d", ports[i])
		return startPeerAt(t, "cloud-"+strconv.Itoa(i), ports[i], ports, dirs[i], addr)
	}
	peers := []*peer{start(0), start(1), start(2)}
	await(t, "the first group", func() error { return peers[0].seats(3) })
	seedStream(t, peers[0], messages)
	for i, p := range peers {
		p.stop()
		other := peers[(i+1)%len(peers)]
		await(t, "seat retained", func() error { return other.seats(3) })
		peers[i] = start(i)
		await(t, "replica restored", func() error { return peers[i].kept(messages) })
	}
}

// Every broker is replaced, twice over, by one with a new name and an empty
// store: the new one joins, then the old one stops.
func TestReplacedBrokersLeaveThreeSeatsAndEveryMessage(t *testing.T) {
	const messages = 100
	first := []int{freeTCPPort(t), freeTCPPort(t), freeTCPPort(t)}
	var peers []*peer
	for i, port := range first {
		peers = append(peers, startPeer(t, "first-"+strconv.Itoa(i), port, first))
	}
	await(t, "the first group", func() error { return peers[0].seats(3) })

	seedStream(t, peers[0], messages)

	for round := range 2 {
		for i := range peers {
			name := fmt.Sprintf("round%d-%d", round, i)
			port := freeTCPPort(t)
			next := startPeer(t, name, port, []int{port, peers[0].cluster, peers[1].cluster, peers[2].cluster})
			await(t, name+" joins", func() error { return next.seats(4) })
			peers[i].stop()
			peers[i] = next
			for _, p := range peers {
				await(t, "after "+name, func() error { return p.seats(3) })
			}
			await(t, "messages after "+name, func() error { return next.kept(messages) })
		}
	}
}
