// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package zap

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"zap-proto.io/zip"
)

const (
	sseChannelCap = 256
	sseKeepalive  = 25 * time.Second
)

// formatSSEData converts a binary event payload ONLY at the external `/v1/sse`
// compatibility boundary: valid single-line UTF-8 text is emitted directly,
// while arbitrary binary or multiline payloads are base64-encoded inside a
// compact JSON envelope. Internal ZAP transports never execute this path.
func formatSSEData(payload []byte) string {
	if utf8.Valid(payload) && !strings.ContainsAny(string(payload), "\r\n") {
		return string(payload)
	}
	return `{"encoding":"base64","data":"` + base64.StdEncoding.EncodeToString(payload) + `"}`
}

func writeSSEEvent(w *bufio.Writer, seq uint64, topic string, payload []byte) error {
	if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, topic, formatSSEData(payload)); err != nil {
		return err
	}
	return w.Flush()
}

// handleSSE serves `GET /v1/sse` — explicit HTTP/2 Server-Sent Events backed
// by the exact same IAM verifier and durable sequence-cursor event bus as
// `/v1/zap` and `/v1/ws`.
//
// Auth: `Authorization: Bearer <token>` (or `?access_token=<token>` for native
// browser `EventSource` clients that cannot set custom headers).
// Filter: `?topic=<topic>` (defaults to `*` for all tenant events).
// Replay: `Last-Event-ID: <seq>` header or `?cursor=<seq>` query parameter.
func (m *Mux) handleSSE(c *zip.Ctx) error {
	hdrReq := &c.Fiber().Request().Header
	rawCap := extractAuthCap(string(hdrReq.Peek("Authorization")), string(hdrReq.Peek(TicketHeader)))
	if len(rawCap) == 0 {
		if q := strings.TrimSpace(c.Fiber().Query("ticket")); q != "" {
			rawCap = []byte(q)
		} else if q := strings.TrimSpace(c.Fiber().Query("access_token")); q != "" {
			rawCap = []byte(q)
		}
	}

	topic := strings.TrimSpace(c.Fiber().Query("topic"))
	if topic == "" {
		topic = "*"
	}

	var cursorSeq uint64
	if lastID := strings.TrimSpace(string(c.Fiber().Request().Header.Peek("Last-Event-ID"))); lastID != "" {
		cursorSeq, _ = strconv.ParseUint(lastID, 10, 64)
	} else if curQ := strings.TrimSpace(c.Fiber().Query("cursor")); curQ != "" {
		cursorSeq, _ = strconv.ParseUint(curQ, 10, 64)
	}

	evCh := make(chan Event, sseChannelCap)
	pushFn := func(_, status uint32, body []byte) error {
		if status != http.StatusOK || len(body) < 5 {
			return nil
		}
		seq, _, evTopic, payload, err := DecodeEventPushBin(body[4:])
		if err != nil {
			return nil
		}
		cp := make([]byte, len(payload))
		copy(cp, payload)
		select {
		case evCh <- Event{Seq: seq, Topic: evTopic, Payload: cp}:
		default:
			// Bounded buffer: drop oldest to preserve newest live state under slow consumer.
			select {
			case <-evCh:
			default:
			}
			select {
			case evCh <- Event{Seq: seq, Topic: evTopic, Payload: cp}:
			default:
			}
		}
		return nil
	}

	sess, code, msg := m.authenticate(rawCap, pushFn)
	if code != http.StatusOK {
		return c.Fiber().Status(int(code)).Send(msg)
	}

	targetOrg, targetTopic, targetCode, targetMsg := resolveSubscribeTarget(sess, topic)
	if targetCode != http.StatusOK {
		return c.Fiber().Status(int(targetCode)).SendString(targetMsg)
	}

	replayed, latestSeq := m.subscribeOrg(sess, targetOrg, 1, 1, targetTopic, cursorSeq)

	hdr := &c.Fiber().Response().Header
	hdr.Set("Content-Type", "text/event-stream; charset=utf-8")
	hdr.Set("Cache-Control", "no-cache, no-transform")
	hdr.Set("Connection", "keep-alive")
	hdr.Set("X-Accel-Buffering", "no")

	c.Fiber().Response().SetBodyStreamWriter(func(w *bufio.Writer) {
		defer sess.closeHooks()

		if _, err := fmt.Fprintf(w, ": connected seq=%d\n\n", latestSeq); err != nil {
			return
		}
		if err := w.Flush(); err != nil {
			return
		}

		var lastSent uint64
		for _, ev := range replayed {
			if err := writeSSEEvent(w, ev.Seq, ev.Topic, ev.Payload); err != nil {
				return
			}
			if ev.Seq > lastSent {
				lastSent = ev.Seq
			}
		}

		ticker := time.NewTicker(sseKeepalive)
		defer ticker.Stop()
		for {
			select {
			case ev := <-evCh:
				if ev.Seq <= lastSent {
					continue
				}
				if err := writeSSEEvent(w, ev.Seq, ev.Topic, ev.Payload); err != nil {
					return
				}
				lastSent = ev.Seq
			case <-ticker.C:
				if _, err := w.WriteString(": keepalive\n\n"); err != nil {
					return
				}
				if err := w.Flush(); err != nil {
					return
				}
			}
		}
	})
	return nil
}
