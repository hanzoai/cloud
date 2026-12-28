// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package zap

import (
	"context"
	"encoding/binary"
	"net/http"
	"sync"
	"testing"
	"time"

	"zap-proto.io/go/rpc"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	iam "hanzo.ai/iam/pkg/model"
)

type staticVerifier struct {
	who cloud.VerifiedIdentity
}

func (v staticVerifier) Validate(string) (cloud.VerifiedIdentity, error) { return v.who, nil }

func TestCoordMultiReplicaFanoutAndFailoverReplay(t *testing.T) {
	mem := coord.NewMemory()
	podA := mem.Pod("cloud-0")
	podB := mem.Pod("cloud-1")
	t.Cleanup(func() {
		podA.Close(context.Background())
		podB.Close(context.Background())
	})

	who := cloud.VerifiedIdentity{
		Subject: "u-1",
		User:    "z",
		Owner:   "hanzo",
		Orgs:    []iam.OrgRef{{Org: "hanzo", Role: "member"}},
	}
	muxA := New()
	muxB := New()
	muxA.SetVerifier(staticVerifier{who: who})
	muxB.SetVerifier(staticVerifier{who: who})

	cancelA := muxA.AttachCoord(podA)
	cancelB := muxB.AttachCoord(podB)
	t.Cleanup(cancelA)
	t.Cleanup(cancelB)

	// Client connected to Pod B subscribes to "science.run.completed".
	var (
		mu       sync.Mutex
		gotA     [][]byte
		gotB     [][]byte
		gotEvent = make(chan []byte, 8)
	)
	pushA := func(_, status uint32, body []byte) error {
		if status == http.StatusOK && len(body) >= 4 && binary.LittleEndian.Uint32(body[0:4]) == MethodEventPush {
			mu.Lock()
			gotA = append(gotA, append([]byte(nil), body...))
			mu.Unlock()
		}
		return nil
	}
	pushB := func(_, status uint32, body []byte) error {
		if status == http.StatusOK && len(body) >= 4 && binary.LittleEndian.Uint32(body[0:4]) == MethodEventPush {
			cp := append([]byte(nil), body...)
			mu.Lock()
			gotB = append(gotB, cp)
			mu.Unlock()
			gotEvent <- cp
		}
		return nil
	}

	var sessA, sessB *Session
	subCall := rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 11,
		Cap:       []byte("tok"),
		Payload:   EncodeSubscribeBin(1, 0, "science.run.completed"),
	}
	muxA.dispatch(context.Background(), &sessA, subCall, pushA)
	muxB.dispatch(context.Background(), &sessB, subCall, pushB)

	// Publish on Pod A -> Pod A local subscriber gets it ONCE (zero self-echo) AND Pod B gets it via coord!
	seq1 := muxA.Publish("hanzo", "science.run.completed", []byte("run-001-ok"))
	if seq1 != 1 {
		t.Fatalf("expected seq 1, got %d", seq1)
	}

	select {
	case frame := <-gotEvent:
		seq, subID, topic, payload, err := DecodeEventPushBin(frame[4:])
		if err != nil {
			t.Fatalf("decode replica push: %v", err)
		}
		if seq != 1 || subID != 1 || topic != "science.run.completed" || string(payload) != "run-001-ok" {
			t.Fatalf("unexpected replica event: seq=%d sub=%d topic=%q payload=%q", seq, subID, topic, payload)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cross-replica event delivery on Pod B")
	}

	// Verify Pod A received exactly 1 event (zero self-echo loop).
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	countA, countB := len(gotA), len(gotB)
	mu.Unlock()
	if countA != 1 || countB != 1 {
		t.Fatalf("expected exactly 1 delivery on Pod A and 1 on Pod B, got A=%d B=%d", countA, countB)
	}

	// Publish a second event on Pod A, wait for Pod B's replay ring to receive it,
	// then simulate a fresh reconnecting client failing over onto Pod B from cursor_seq=1.
	seq2 := muxA.Publish("hanzo", "science.run.completed", []byte("run-002-sota"))
	if seq2 != 2 {
		t.Fatalf("expected seq 2, got %d", seq2)
	}
	select {
	case <-gotEvent:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for seq 2 on Pod B")
	}

	var replayed [][]byte
	var sessFailover *Session
	muxB.dispatch(context.Background(), &sessFailover, rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 22,
		Cap:       []byte("tok"),
		Payload:   EncodeSubscribeBin(9, 1, "science.run.completed"),
	}, func(_, status uint32, body []byte) error {
		if status == http.StatusOK && len(body) >= 4 && binary.LittleEndian.Uint32(body[0:4]) == MethodEventPush {
			replayed = append(replayed, append([]byte(nil), body...))
		}
		return nil
	})
	if len(replayed) != 1 {
		t.Fatalf("expected 1 replayed cross-replica event on Pod B after failover, got %d", len(replayed))
	}
	seq, subID, topic, payload, err := DecodeEventPushBin(replayed[0][4:])
	if err != nil || seq != 2 || subID != 9 || topic != "science.run.completed" || string(payload) != "run-002-sota" {
		t.Fatalf("unexpected failover replay: seq=%d sub=%d topic=%q payload=%q err=%v", seq, subID, topic, payload, err)
	}
}
