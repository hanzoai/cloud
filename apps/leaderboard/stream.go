package leaderboard

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/zapstream"
)

// Reuse the existing masked hub. Do not expose the raw admin pulse bus.
// The ring is process-local and ordered by timestamp. A new replica cannot
// honor an offset into another replica's ring, so require a fresh window.
func boardStream(s *cloud.Service[state]) zapstream.Open {
	return func(_ zapstream.Viewer, cursor uint64) (zapstream.Stream, int) {
		if cursor != 0 {
			return nil, 409
		}
		return func(ctx context.Context, emit zapstream.Emit) error {
			h := hubFor(s.State.store, s.Log)
			h.fill(ctx)
			h.read(ctx)
			replay, live, leave := h.subscribe()
			defer leave()
			for _, l := range replay {
				if err := emit(lineEvent(l)); err != nil {
					return err
				}
			}
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case l, ok := <-live:
					if !ok {
						return nil
					}
					if err := emit(lineEvent(l)); err != nil {
						return err
					}
				}
			}
		}, 200
	}
}

func lineEvent(l FeedLine) zapstream.Event {
	b := make([]byte, 0, 24+len(l.Kind)+len(l.At)+len(l.Handle)+len(l.Detail))
	b = binary.LittleEndian.AppendUint64(b, uint64(l.ID))
	for _, field := range [...]string{l.Kind, l.At, l.Handle, l.Detail} {
		b = binary.LittleEndian.AppendUint32(b, uint32(len(field)))
		b = append(b, field...)
	}
	// The event payload includes its display ID. Omit Last-Event-ID on SSE
	// since the underlying feed deliberately provides snapshot + live only.
	return zapstream.Event{Sequence: uint64(l.ID), Data: b, JSON: func() ([]byte, error) { return json.Marshal(l) }}
}
