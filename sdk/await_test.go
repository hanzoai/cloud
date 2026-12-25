package cloud

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	luxlog "lux.network/log"
)

// unheard is an address nothing listens on yet.
func unheard(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	_ = l.Close()
	return address
}

func TestMountingWaitsForTheDatabaseToAnswer(t *testing.T) {
	address := unheard(t)
	up := make(chan net.Listener, 1)
	time.AfterFunc(3*time.Second, func() {
		l, err := net.Listen("tcp", address)
		if err != nil {
			t.Error(err)
		}
		up <- l
	})
	start := time.Now()
	if err := awaitDatabase("tcp", address, luxlog.Default()); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	if l := <-up; l != nil {
		defer l.Close()
	}
	if took < 3*time.Second || took > 5*time.Second {
		t.Fatalf("a server that answers after 3s was waited for %s", took)
	}
}

func TestMountingGoesOnWhenTheDatabaseNeverAnswers(t *testing.T) {
	was := databaseWait
	databaseWait = time.Second
	t.Cleanup(func() { databaseWait = was })
	start := time.Now()
	if err := awaitDatabase("tcp", unheard(t), luxlog.Default()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < time.Second || took > 2*time.Second {
		t.Fatalf("waited %s, want the bound", took)
	}
}

func TestWaitingForTheDatabaseEndsWithTheProcess(t *testing.T) {
	time.AfterFunc(500*time.Millisecond, func() {
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	})
	start := time.Now()
	if err := awaitDatabase("tcp", unheard(t), luxlog.Default()); !errors.Is(err, errEnded) {
		t.Fatalf("told to end: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("ended after %s", took)
	}
}
