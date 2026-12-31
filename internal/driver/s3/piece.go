// Copyright (c) 2026 Hanzo AI Inc.

package s3

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"hanzo.ai/cloud/sdk/object"
	objectwire "hanzo.ai/s3/s3/wire/object"
)

// One message holds at most 64 MiB, headers included. An object of any size is
// therefore written and read in pieces of 16 MiB, which is also all of it that is
// held in memory.
const (
	piece = 16 << 20
	// most is the largest body one message carries, for a write that cannot be split.
	most = 60 << 20
	// maxPieces is how many pieces S3 joins into one object. A larger object gets
	// larger pieces.
	maxPieces = 10000
)

func short(got, want int64) error {
	return fmt.Errorf("s3: the body ended after %d of %d bytes: %w", got, want, io.ErrUnexpectedEOF)
}

// putPieces writes body as a multipart upload. Nothing is visible under key before
// the last piece is stored; a failure leaves the object that was there.
func (s *zapStore) putPieces(ctx context.Context, bucket, key string, body io.Reader, size int64, o object.Put) (_ object.Info, err error) {
	id, err := s.Begin(ctx, bucket, key, o)
	if err != nil {
		return object.Info{}, err
	}
	defer func() {
		if err != nil {
			ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer stop()
			_ = s.Abort(ctx, bucket, key, id)
		}
	}()
	buf := make([]byte, min(max(piece, (size+maxPieces-1)/maxPieces), most))
	var parts []object.Part
	var sent int64
	for end := false; !end; {
		n := 0
		for n < len(buf) && err == nil {
			var m int
			m, err = body.Read(buf[n:])
			n += m
		}
		if end = err == io.EOF; err != nil && !end {
			return object.Info{}, err
		}
		if err = nil; n == 0 {
			break
		}
		if len(parts) == maxPieces {
			return object.Info{}, wrap(&zapError{Code: "EntityTooLarge", Status: 413, Message: fmt.Sprintf("a body of unknown size holds at most %d bytes", sent)})
		}
		part := object.Part{Number: len(parts) + 1, Size: int64(n)}
		if part.ETag, err = s.UploadPart(ctx, bucket, key, id, uint32(part.Number), buf[:n]); err != nil {
			return object.Info{}, err
		}
		parts, sent = append(parts, part), sent+int64(n)
	}
	if size >= 0 && sent != size {
		return object.Info{}, short(sent, size)
	}
	info, err := s.Join(ctx, bucket, key, id, parts)
	if err != nil {
		return object.Info{}, err
	}
	if info.ContentType == "" {
		info.ContentType = o.ContentType
	}
	if info.CacheControl == "" {
		info.CacheControl = o.CacheControl
	}
	if info.Meta == nil {
		info.Meta = lowerMeta(o.Meta)
	}
	return info, nil
}

func (s *zapStore) Open(ctx context.Context, bucket, key string, o object.Get) (*object.Body, error) {
	return s.open(ctx, bucket, key, o, "")
}

// open reads the first piece. The body asks for the others as it is read, under the
// same ctx.
func (s *zapStore) open(ctx context.Context, bucket, key string, o object.Get, match string) (*object.Body, error) {
	first, last := int64(0), int64(-1)
	if o.Ranged {
		if first = o.First; o.Last >= o.First {
			last = o.Last
		}
	}
	end := first + piece - 1
	if last >= 0 {
		end = min(end, last)
	}
	in := objectwire.GetObjectRequestInput{Bucket: bucket, Key: key, IfMatch: match, HasRange: true, RangeStart: first, RangeEnd: end}
	resp, err := s.get(ctx, in)
	if err != nil && !o.Ranged && code(err) == "InvalidRange" {
		in.HasRange, in.RangeStart, in.RangeEnd = false, 0, 0 // an empty object has no first byte
		resp, err = s.get(ctx, in)
	}
	if err != nil {
		return nil, err
	}
	ml := resp.Metadata()
	info := object.Info{
		Key:          key,
		Size:         resp.Size(),
		ETag:         strings.Trim(resp.Etag(), `"`),
		ContentType:  resp.ContentType(),
		CacheControl: resp.CacheControl(),
		Meta:         zapMetaOut(ml.Length(), func(i int) objectwire.MetadataEntry { return objectwire.MetadataEntryFromObject(ml.ObjectAt(i)) }),
	}
	if ts := resp.LastModifiedUnix(); ts > 0 {
		info.Modified = time.Unix(ts, 0).UTC()
	}
	if last < 0 || last >= info.Size {
		last = info.Size - 1
	}
	if o.Ranged {
		info.Size = last - first + 1
	}
	in.IfMatch = info.ETag // the other pieces are of the same object
	data := bytes.Clone(resp.Data())
	return &object.Body{Info: info, ReadCloser: io.NopCloser(&pieces{s: s, ctx: ctx, in: in, have: data, next: first + int64(len(data)), last: last})}, nil
}

func (s *zapStore) get(ctx context.Context, in objectwire.GetObjectRequestInput) (objectwire.GetObjectResponse, error) {
	_, body, err := s.client(ctx).GetObject(objectwire.NewGetObjectRequest(in))
	if err != nil {
		return objectwire.GetObjectResponse{}, failed(err)
	}
	return objectwire.WrapGetObjectResponse(body)
}

// pieces is the body of an object: what of it is here, and the bytes still to ask for.
type pieces struct {
	s          *zapStore
	ctx        context.Context
	in         objectwire.GetObjectRequestInput
	have       []byte
	next, last int64
}

func (p *pieces) Read(b []byte) (int, error) {
	if len(p.have) == 0 {
		if p.next > p.last {
			return 0, io.EOF
		}
		p.in.HasRange, p.in.RangeStart, p.in.RangeEnd = true, p.next, min(p.next+piece-1, p.last)
		resp, err := p.s.get(p.ctx, p.in)
		if err != nil {
			return 0, err
		}
		if p.have = bytes.Clone(resp.Data()); len(p.have) == 0 {
			return 0, short(p.next, p.last+1)
		}
		p.next += int64(len(p.have))
	}
	n := copy(b, p.have)
	p.have = p.have[n:]
	return n, nil
}
