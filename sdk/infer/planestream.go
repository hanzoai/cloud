package infer

// planestream.go — a streamed completion across the peer plane.
//
// A plane op is one request and one reply, so a completion asked for with
// "stream": true cannot ride ai_chat and still arrive a delta at a time. Its op,
// ai_chat_stream, authorises like ai_chat and offers a direct stream in the
// same process or a one-shot unix socket for another process. Both paths
// present the HTTP response go-openai expects.
//
// The socket carries frames, [u32 LE length][kind][data], so the price can follow
// the body without being mistaken for it:
//
//	H  ZAP streamHead                    once, first
//	b  bytes of the body, as written     any number
//	T  ZAP streamPrice                   once, last
//
// For rolling upgrades, peers without the ZAP offer use lowercase h and t
// with the original JSON metadata. No frame re-encodes the body.
//
// THE PRICE IS TOLD ONCE, AT THE END. The trailer carries what the model API told
// the call's Bill, and the reading side tells it to the caller's Bill (BillOf) when
// it reads the trailer, so the meter that made the call settles it exactly once,
// as it settles a buffered completion. A reader that stops early (its client hung
// up) still drains to the trailer on Close: the model was asked, the vendor is
// paid, and the call is charged what it cost, never nothing.

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	zap "zap-proto.io/go"
)

const (
	// StreamFormatZAP is the explicit AIChatStream offer ("ZAP" + version
	// one, little endian). A legacy request's variable JSON body can occupy
	// the new trailing slot, so a nonzero value alone is never sufficient.
	StreamFormatZAP uint32 = 0x0150415a

	zapHead    = 'H'
	zapTrail   = 'T'
	frameHead  = 'h'
	frameBody  = 'b'
	frameTrail = 't'

	// maxFrame bounds one frame, so a corrupt length cannot ask for gigabytes.
	maxFrame = 16 << 20
)

// drainFor is how long Close waits for the trailer of a stream its reader left.
var drainFor = 2 * time.Minute

// Reuse the framing bytes across deltas. A fresh array passed through an
// io.Reader or io.Writer interface would escape on every call.
type frameHeader [5]byte

// Send header and body in one writev on Unix. WriteTo consumes the slice
// descriptors, so rebuild those in place without retaining a caller's bytes.
type frameWriter struct {
	head  frameHeader
	parts [2][]byte
	bufs  net.Buffers
}

func (f *frameWriter) write(w io.Writer, kind byte, data []byte) error {
	if len(data) >= maxFrame {
		return fmt.Errorf("infer: plane stream frame of %d bytes", len(data)+1)
	}
	binary.LittleEndian.PutUint32(f.head[:4], uint32(len(data)+1))
	f.head[4] = kind
	f.parts[0], f.parts[1] = f.head[:], data
	f.bufs = f.parts[:]
	n, err := f.bufs.WriteTo(w)
	f.parts[1], f.bufs = nil, nil
	if n != int64(len(f.head)+len(data)) && err == nil {
		return io.ErrShortWrite
	}
	return err
}

func (head *frameHeader) read(r io.Reader) (byte, int, error) {
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, 0, err
	}
	n := binary.LittleEndian.Uint32(head[:4])
	if n == 0 || n > maxFrame {
		return 0, 0, fmt.Errorf("infer: plane stream frame of %d bytes", n)
	}
	return head[4], int(n) - 1, nil
}

func readMetadata(r io.Reader, size int) ([]byte, error) {
	// Only the status, content type and price ever require buffering.
	if size > 64<<10 {
		return nil, fmt.Errorf("infer: plane stream metadata of %d bytes", size)
	}
	data := make([]byte, size)
	_, err := io.ReadFull(r, data)
	return data, err
}

type streamHead struct {
	Status      int    `json:"status" zap:"@0"`
	ContentType string `json:"contentType,omitempty" zap:"@8"`
}

// A zero price and an unpriced response have different billing semantics.
// Keep presence explicit on the native wire, including for a free completion.
type streamPrice struct {
	Nanos   int64 `zap:"@0"`
	Told    bool  `zap:"@8"`
	Covered bool  `zap:"@9"`
	Cash    bool  `zap:"@10"`
}

type streamTrail struct {
	Billed  *int64 `json:"billed,omitempty"`
	Covered bool   `json:"covered,omitempty"`
	Cash    bool   `json:"cash,omitempty"`
}

// IsStream reports whether a completion request asks for its answer streamed.
func IsStream(body []byte) bool {
	var r struct {
		Stream bool `json:"stream"`
	}
	return json.Unmarshal(body, &r) == nil && r.Stream
}

// StreamWriter is the http.ResponseWriter a model API answers a streamed plane call
// into: each write leaves as a frame at once, so Flush has nothing to do. End
// writes the trailer.
type StreamWriter struct {
	local  *localBody
	native bool
	w      io.Writer
	header http.Header
	frame  frameWriter

	mu    sync.Mutex
	wrote bool
	err   error
}

// NewStreamWriter preserves the original socket contract for existing callers.
func NewStreamWriter(w io.Writer) *StreamWriter {
	return NewPlaneStreamWriter(w, 0)
}

// NewPlaneStreamWriter uses the metadata format the reader offered.
func NewPlaneStreamWriter(w io.Writer, format uint32) *StreamWriter {
	return &StreamWriter{w: w, native: format == StreamFormatZAP, header: http.Header{}}
}

func (s *StreamWriter) Header() http.Header { return s.header }

func (s *StreamWriter) WriteHeader(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.head(code)
}

// head writes the head frame once; the caller holds s.mu.
func (s *StreamWriter) head(code int) {
	if s.wrote {
		return
	}
	s.wrote = true
	h := streamHead{Status: code, ContentType: s.header.Get("Content-Type")}
	if s.local != nil {
		s.local.head <- h
		return
	}
	if s.native {
		data, err := h.MarshalZAP()
		if err == nil {
			err = s.frame.write(s.w, zapHead, data)
		}
		s.fail(err)
		return
	}
	b, _ := json.Marshal(h)
	s.fail(s.frame.write(s.w, frameHead, b))
}

func (s *StreamWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.head(http.StatusOK)
	if s.err != nil {
		return 0, s.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if s.local != nil {
		n, err := s.w.Write(p)
		s.fail(err)
		return n, err
	}
	written := 0
	for written < len(p) {
		n := min(len(p)-written, maxFrame-1)
		if err := s.frame.write(s.w, frameBody, p[written:written+n]); err != nil {
			s.fail(err)
			return written, err
		}
		written += n
	}
	return written, nil
}

// Flush is a no-op: every write is already on the socket.
func (s *StreamWriter) Flush() {}

// End writes the trailer: the price the call was told, when it was told one.
func (s *StreamWriter) End(nanos int64, told bool) error {
	return s.EndBilled(nanos, told, false)
}

// EndBilled writes the trailer with the billed price and whether only prepaid
// cash may pay for it.
func (s *StreamWriter) EndBilled(nanos int64, told, cash bool) error {
	var t streamTrail
	if told {
		t.Billed = &nanos
		t.Cash = cash
	}
	return s.end(t)
}

// EndCovered writes a trailer marking the streamed call as paid by the caller's
// plan or a free cap, so the meter releases its hold without debiting the wallet.
func (s *StreamWriter) EndCovered() error {
	return s.end(streamTrail{Covered: true})
}

func (s *StreamWriter) end(t streamTrail) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.head(http.StatusOK)
	if s.err != nil {
		return s.err
	}
	if s.local != nil {
		s.local.trail = &t
		return s.err
	}
	if s.native {
		p := streamPrice{Covered: t.Covered, Cash: t.Cash, Told: t.Billed != nil}
		if p.Told {
			p.Nanos = *t.Billed
		}
		data, err := p.MarshalZAP()
		if err == nil {
			err = s.frame.write(s.w, zapTrail, data)
		}
		s.fail(err)
		return s.err
	}
	b, _ := json.Marshal(t)
	s.fail(s.frame.write(s.w, frameTrail, b))
	return s.err
}

// Err is the first write that failed: the reader is gone.
func (s *StreamWriter) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *StreamWriter) fail(err error) {
	if err != nil && s.err == nil {
		s.err = err
	}
}

// StreamResponse reads a plane stream from rc as the HTTP response it carries. The
// body yields the model API's bytes as they arrive; the trailer's price is told to
// the Bill r's context carries, once.
func StreamResponse(rc io.ReadCloser, r *http.Request) (*http.Response, error) {
	body := &streamBody{rc: rc, bill: BillOf(r.Context())}
	kind, size, err := body.frame.read(rc)
	body.native = kind == zapHead
	if err == nil && !body.native && kind != frameHead {
		err = fmt.Errorf("infer: a plane stream began with frame %q", kind)
	}
	var h streamHead
	if err == nil {
		var data []byte
		data, err = readMetadata(rc, size)
		if err == nil && body.native {
			err = parseHead(data, &h)
		} else if err == nil {
			err = json.Unmarshal(data, &h)
		}
	}
	if err != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("infer: read the head of a plane stream: %w", err)
	}
	return streamHTTPResponse(r, h, body), nil
}

// The generated accessors zero-fill absent fields to support evolving
// schemas. A truncated price must never be accepted as an unpriced call.
func validRoot(data []byte, fixed int) bool {
	return len(data) >= zap.HeaderSize+fixed &&
		binary.LittleEndian.Uint32(data[8:]) == zap.HeaderSize &&
		int(binary.LittleEndian.Uint32(data[12:])) == len(data)
}

func parseHead(data []byte, h *streamHead) error {
	if !validRoot(data, streamHeadSize) {
		return errors.New("infer: incomplete ZAP stream header")
	}
	if err := h.UnmarshalZAP(data); err != nil {
		return err
	}
	if h.Status < 100 || h.Status > 999 || len(data) != zap.HeaderSize+streamHeadSize+len(h.ContentType) {
		return errors.New("infer: invalid ZAP stream header")
	}
	return nil
}

func parsePrice(data []byte, t *streamTrail) error {
	if !validRoot(data, streamPriceSize) || len(data) != zap.HeaderSize+streamPriceSize {
		return errors.New("infer: incomplete ZAP stream price")
	}
	var p streamPrice
	if err := p.UnmarshalZAP(data); err != nil {
		return err
	}
	if (p.Told && p.Covered) || (!p.Told && (p.Nanos != 0 || p.Cash)) {
		return errors.New("infer: conflicting ZAP billing flags")
	}
	t.Covered, t.Cash = p.Covered, p.Cash
	if p.Told {
		t.Billed = &p.Nanos
	}
	return nil
}

func streamHTTPResponse(r *http.Request, h streamHead, body io.ReadCloser) *http.Response {
	ct := h.ContentType
	if ct == "" {
		ct = "application/json"
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", h.Status, http.StatusText(h.Status)),
		StatusCode:    h.Status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {ct}},
		Body:          body,
		ContentLength: -1,
		Request:       r,
	}
}

// streamBody is a plane stream's body frames, read as one body.
type streamBody struct {
	rc   io.ReadCloser
	bill *Bill

	frame     frameHeader
	native    bool
	remaining int
	err       error
	mu        sync.Mutex
	close     sync.Once
}

func (b *streamBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.remaining == 0 && b.err == nil {
		b.err = b.next()
	}
	if b.err != nil {
		return 0, b.err
	}
	// Read straight into the consumer's buffer, stopping at the next header.
	n, err := b.rc.Read(p[:min(len(p), b.remaining)])
	b.remaining -= n
	b.err = beforeTrailer(err)
	return n, b.err
}

func beforeTrailer(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (b *streamBody) next() error {
	kind, size, err := b.frame.read(b.rc)
	if err != nil {
		return beforeTrailer(err)
	}
	switch kind {
	case frameBody:
		b.remaining = size
		return nil
	case frameTrail, zapTrail:
		if (kind == zapTrail) != b.native {
			return errors.New("infer: plane stream changed metadata format")
		}
		data, err := readMetadata(b.rc, size)
		if err != nil {
			return beforeTrailer(err)
		}
		var t streamTrail
		if b.native {
			err = parsePrice(data, &t)
		} else {
			err = json.Unmarshal(data, &t)
		}
		if err != nil {
			return fmt.Errorf("infer: invalid stream trailer: %w", err)
		}
		t.apply(b.bill)
		return io.EOF
	default:
		return fmt.Errorf("infer: unexpected plane stream frame %q", kind)
	}
}

// Close reads a stream its reader left to its trailer, so what the call cost is
// told, and closes the socket.
func (b *streamBody) Close() error {
	var err error
	b.close.Do(func() {
		if d, ok := b.rc.(interface{ SetReadDeadline(time.Time) error }); ok {
			_ = d.SetReadDeadline(time.Now().Add(drainFor))
		}
		_, _ = io.Copy(io.Discard, b)
		err = b.rc.Close()
	})
	return err
}
