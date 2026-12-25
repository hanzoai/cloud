package datastore

import (
	"context"
	"net"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/audit"
	_ "hanzo.ai/cloud/sdk/kit/master"
)

// silent is a warehouse that takes connections and never says a word. taken
// receives once for each.
func silent(t *testing.T) (addr string, taken <-chan struct{}) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan struct{}, 64)
	var held []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
			select {
			case seen <- struct{}{}:
			default:
			}
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-done
		for _, c := range held {
			_ = c.Close()
		}
	})
	return l.Addr().String(), seen
}

// A delivery may take a minute, and a process has less than that to stop in: Close
// ends the one in flight. What is left is the last checkpoint and its own bound.
func TestStopWhileTheDatastoreDoesNotAnswer(t *testing.T) {
	for name, scheme := range map[string]string{"native": "", "http": "http://", "zap": "zap://"} {
		t.Run(name, func(t *testing.T) {
			addr, taken := silent(t)
			t.Setenv("CLOUD_AUDIT_DATASTORE_ADDR", scheme+addr)
			m, err := New(nil)
			if err != nil || m == nil {
				t.Fatalf("New() = %v, %v", m, err)
			}
			rec, err := audit.Open(t.TempDir(), "stop", m)
			if err != nil {
				t.Fatal(err)
			}
			rec.StartMirror(nil, nil)
			// The mirror starts at the head it finds: wait for it to have looked.
			for until := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, err := rec.Lag(context.Background()); err == nil {
					break
				} else if time.Now().After(until) {
					t.Fatalf("the mirror has not started: %v", err)
				}
			}
			if _, err := rec.Append(context.Background(), audit.Record{Action: "stop.test"}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-taken:
			case <-time.After(30 * time.Second):
				t.Fatal("nothing was sent")
			}
			time.Sleep(time.Second) // well inside the delivery
			began := time.Now()
			if err := rec.Close(); err != nil {
				t.Fatal(err)
			}
			took := time.Since(began)
			t.Logf("Close took %v", took)
			if took > 15*time.Second {
				t.Fatalf("Close took %v", took)
			}
		})
	}
}
