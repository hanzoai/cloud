package bus

import (
	"bytes"
	"encoding/json"
	"errors"
	"time"
	zap "zap-proto.io/go"
)

// Pulse is one fleet fact: a person signed up, an org was created, money was paid.
// Kind is "signup", "org", "paid", "model", or one the public board states
// (apps/leaderboard feed.go): "referral" (an org joined through a referral link),
// "bounty" (an award, Detail its points) and "expert" (an expert listed). Key names
// the thing it is about so a reader can fold repeats; Cents is set for "paid".
//
// Pulses ride the reserved admin org's own subject, so the readers that subscribe
// there are in-process: GET /v1/admin/feed (SuperAdmin only) and the public board's
// hub, which republishes nothing but masked lines.
type Pulse struct {
	Kind   string `json:"kind"`
	Key    string `json:"key"`
	At     string `json:"at"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Org    string `json:"org"`
	Cents  int64  `json:"cents,omitempty"`
}

// PulseSubject is where every pulse is published and read.
func PulseSubject() string { return Phys("admin", "pulse") }

// Announce publishes one pulse. Best effort: the write that produced the fact has
// already happened, so a bus that is down loses a feed line and nothing else.
func Announce(p Pulse) error {
	if p.At == "" {
		p.At = time.Now().UTC().Format(time.RFC3339)
	}
	b, err := p.MarshalBinary()
	if err != nil {
		return err
	}
	return Publish(PulseSubject(), b)
}

// Pulse layout v1. Six text slots, signed cents and a version. Keep this
// separate from the public projection: the bus carries private account data.
const pulseSize = 64

func (p Pulse) MarshalBinary() ([]byte, error) {
	b := zap.NewBuilderV2(zap.HeaderSize + pulseSize + len(p.Kind) + len(p.Key) + len(p.At) + len(p.Title) + len(p.Detail) + len(p.Org) + 32)
	r := b.StartObject(pulseSize)
	r.SetText(0, p.Kind)
	r.SetText(8, p.Key)
	r.SetText(16, p.At)
	r.SetText(24, p.Title)
	r.SetText(32, p.Detail)
	r.SetText(40, p.Org)
	r.SetInt64(48, p.Cents)
	r.SetUint32(56, 1)
	r.FinishAsRoot()
	return b.Finish(), nil
}

// UnmarshalBinary also reads the previous bus format during rolling deploys.
// The message is decoded once at the consumer, independent of subscriber count.
func (p *Pulse) UnmarshalBinary(b []byte) error {
	if !bytes.HasPrefix(b, []byte(zap.Magic)) {
		var prior Pulse
		if err := json.Unmarshal(b, &prior); err != nil {
			return err
		}
		*p = prior
		return nil
	}
	if len(b) < zap.HeaderSize+pulseSize {
		return errors.New("short pulse")
	}
	m, err := zap.Parse(b)
	if err != nil {
		return err
	}
	r := m.Root()
	if r.Uint32(56) != 1 {
		return errors.New("unsupported pulse version")
	}
	*p = Pulse{Kind: r.Text(0), Key: r.Text(8), At: r.Text(16), Title: r.Text(24), Detail: r.Text(32), Org: r.Text(40), Cents: r.Int64(48)}
	return nil
}
