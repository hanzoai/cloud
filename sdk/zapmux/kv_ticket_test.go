// Copyright © 2026 Hanzo AI. MIT License.

package zapmux

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"zap-proto.io/go/rpc"

	cloud "hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/coord"
	iam "hanzo.ai/iam/pkg/model"
)

type memValueStore struct {
	mu   sync.RWMutex
	data map[string][]byte
}

func newMemValueStore() *memValueStore { return &memValueStore{data: map[string][]byte{}} }

func (s *memValueStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.data[key]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), v...), true, nil
}

func (s *memValueStore) Set(_ context.Context, key string, val []byte, _ time.Duration) error {
	s.mu.Lock()
	s.data[key] = append([]byte(nil), val...)
	s.mu.Unlock()
	return nil
}

// TestColdPodHydratesReplayRingFromKV proves 100% stateless pods: Pod A publishes
// events 1..5 to shared KV, dies, and a brand-new cold Pod C (that never saw pubsub)
// hydrates from KV on cursor_seq=2 and replays exact events 3, 4, 5.
func TestColdPodHydratesReplayRingFromKV(t *testing.T) {
	kv := newMemValueStore()
	who := cloud.VerifiedIdentity{
		Subject: "u-1", User: "z", Owner: "hanzo",
		Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}},
	}

	podA := New()
	podA.SetVerifier(staticVerifier{who: who})
	podA.SetValueStore(kv)

	for i := 1; i <= 5; i++ {
		podA.Publish("hanzo", "science.run", []byte{byte('0' + i)})
	}

	// Wait briefly for async KV persistence of seq 5.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if raw, ok, _ := kv.Get(context.Background(), "log:hanzo"); ok {
			if evs, err := DecodeEventRingBin("hanzo", raw); err == nil && len(evs) == 5 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Brand-new cold Pod C starts up (empty RAM ring, never connected to pubsub).
	podC := New()
	podC.SetVerifier(staticVerifier{who: who})
	podC.SetValueStore(kv)

	var replayed []string
	var sess *Session
	podC.dispatch(context.Background(), &sess, rpc.Call{
		Method:    MethodSubscribe,
		PromiseID: 7,
		Cap:       []byte("tok"),
		Payload:   EncodeSubscribeBin(1, 2, "science.run"),
	}, func(_, status uint32, body []byte) error {
		if status == http.StatusOK && len(body) >= 4 && binary.LittleEndian.Uint32(body[0:4]) == MethodEventPush {
			seq, _, topic, payload, err := DecodeEventPushBin(body[4:])
			if err != nil {
				t.Fatalf("decode replay: %v", err)
			}
			replayed = append(replayed, string(rune('0'+seq))+":"+topic+":"+string(payload))
		}
		return nil
	})

	if len(replayed) != 3 || replayed[0] != "3:science.run:3" || replayed[1] != "4:science.run:4" || replayed[2] != "5:science.run:5" {
		t.Fatalf("cold pod KV replay = %v, want [3:science.run:3 4:science.run:4 5:science.run:5]", replayed)
	}
}

type rejectAllVerifier struct{}

func (rejectAllVerifier) Validate(string) (cloud.VerifiedIdentity, error) {
	return cloud.VerifiedIdentity{}, errors.New("iam offline")
}

// TestStatelessSessionTicketAcrossReplicas proves that a "ZPT1" AES-256-GCM ticket
// minted on Pod A authenticates on Pod B in sub-microsecond with ZERO IAM/KV calls.
func TestStatelessSessionTicketAcrossReplicas(t *testing.T) {
	mem := coord.NewMemory()
	coA := mem.Pod("cloud-0")
	coB := mem.Pod("cloud-1")
	t.Cleanup(func() {
		coA.Close(context.Background())
		coB.Close(context.Background())
	})

	who := cloud.VerifiedIdentity{
		Subject: "usr-z", User: "z", Owner: "hanzo", Super: true,
		Orgs: []iam.OrgRef{{Org: "hanzo", Role: "member"}},
	}

	muxA := New()
	muxA.SetVerifier(staticVerifier{who: who})
	t.Cleanup(muxA.AttachCoord(coA))

	muxB := New()
	muxB.SetVerifier(rejectAllVerifier{}) // IAM completely unreachable on Pod B!
	t.Cleanup(muxB.AttachCoord(coB))

	// 1. Authenticate on Pod A and request a stateless cross-pod session ticket (MethodTicket = 0x0003).
	var sessA *Session
	respBytes, closeAfter := muxA.dispatch(context.Background(), &sessA, rpc.Call{
		Method: MethodTicket, PromiseID: 1, Cap: []byte("iam-jwt"),
	}, func(uint32, uint32, []byte) error { return nil })
	if closeAfter {
		t.Fatal("unexpected close on MethodTicket")
	}
	resp, err := rpc.ParseResponse(respBytes)
	if err != nil || resp.Status != http.StatusOK || len(resp.Body) < 32 {
		t.Fatalf("MethodTicket = %+v err=%v", resp, err)
	}
	ticket := resp.Body

	// 2. Present that ticket to Pod B (whose IAM verifier is offline) -> succeeds locally!
	var sessB *Session
	pingRespBytes, closeB := muxB.dispatch(context.Background(), &sessB, rpc.Call{
		Method: MethodPing, PromiseID: 2, Cap: ticket,
	}, func(uint32, uint32, []byte) error { return nil })
	if closeB {
		t.Fatal("Pod B closed valid ticket session")
	}
	pingResp, err := rpc.ParseResponse(pingRespBytes)
	if err != nil || pingResp.Status != http.StatusOK || sessB == nil || sessB.Org != "hanzo" || !sessB.Who.Super {
		t.Fatalf("Pod B ticket auth failed: resp=%+v sess=%+v err=%v", pingResp, sessB, err)
	}

	// 3. Tampered ticket MUST be rejected with 401.
	badTicket := append([]byte(nil), ticket...)
	badTicket[len(badTicket)-1] ^= 0xff
	var sessBad *Session
	badRespBytes, closeBad := muxB.dispatch(context.Background(), &sessBad, rpc.Call{
		Method: MethodPing, PromiseID: 3, Cap: badTicket,
	}, func(uint32, uint32, []byte) error { return nil })
	badResp, _ := rpc.ParseResponse(badRespBytes)
	if !closeBad || badResp.Status != http.StatusUnauthorized {
		t.Fatalf("tampered ticket was not rejected: close=%v resp=%+v", closeBad, badResp)
	}

	// 4. Expired ticket MUST be rejected.
	expTicket, err := muxA.issueTicketAt(sessA, time.Now().UTC().Add(-2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := muxB.VerifyTicket(expTicket); ok {
		t.Fatal("expired ticket must be rejected")
	}
}

func BenchmarkStatelessTicketVerify(b *testing.B) {
	m := New()
	_ = m.SetTicketKey([]byte("0123456789abcdef0123456789abcdef"))
	sess := &Session{
		ID: 42, Org: "hanzo", Subject: "z",
		Who: cloud.VerifiedIdentity{Subject: "usr-z", User: "z", Owner: "hanzo"},
	}
	ticket, err := m.IssueTicket(sess, DefaultTicketTTL)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, ok := m.VerifyTicket(ticket); !ok {
			b.Fatal("verify failed")
		}
	}
}
