package objects

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

type packUploadProbe struct {
	Blobs
	put func(context.Context, io.Reader) error
	del func(context.Context) error
}

func (p packUploadProbe) Put(ctx context.Context, _ string, r io.Reader, _ int64) error {
	return p.put(ctx, r)
}
func (p packUploadProbe) Delete(ctx context.Context, _ string) error { return p.del(ctx) }

func TestAbortPackNeverSignalsCleanEOF(t *testing.T) {
	for _, cause := range []error{io.EOF, io.ErrUnexpectedEOF, errors.New("copy failed")} {
		t.Run(cause.Error(), func(t *testing.T) {
			var readErr error
			s := Store{blobs: packUploadProbe{put: func(_ context.Context, r io.Reader) error {
				_, readErr = io.Copy(io.Discard, r)
				return readErr
			}}}
			up := s.startUpload(context.Background(), "nobody-else")
			if _, err := up.pw.Write([]byte("partial pack")); err != nil {
				t.Fatal(err)
			}
			up.abort(cause)
			// The S3 SDK treats both bare EOF values as a complete final part.
			if readErr == nil || readErr == io.EOF || readErr == io.ErrUnexpectedEOF || !errors.Is(readErr, cause) {
				t.Fatalf("unsafe read error: %v", readErr)
			}
		})
	}
}

func TestPackStoreEOFIsFailure(t *testing.T) {
	s := Store{blobs: packUploadProbe{put: func(_ context.Context, r io.Reader) error {
		if _, err := io.Copy(io.Discard, r); err != nil {
			return err
		}
		return io.EOF
	}}}
	up := s.startUpload(context.Background(), "pack")
	if err := up.finish(); err != io.EOF {
		t.Fatalf("lost storage failure: %v", err)
	}
}

func TestCanceledPackUploadUnblocksReader(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reading := make(chan struct{})
	s := Store{blobs: packUploadProbe{put: func(_ context.Context, r io.Reader) error {
		close(reading)
		_, err := r.Read(make([]byte, 1))
		return err
	}}}
	up := s.startUpload(ctx, "pack")
	defer up.pw.Close()
	<-reading
	cancel()
	select {
	case err := <-up.done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("wrong cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader stuck after cancellation")
	}
}

func TestPackDiscardDeadline(t *testing.T) {
	var called bool
	s := Store{blobs: packUploadProbe{del: func(ctx context.Context) error {
		called = true
		deadline, ok := ctx.Deadline()
		if !ok || ctx.Err() != nil || time.Until(deadline) > 15*time.Second {
			t.Error("discard needs fresh bounded context")
		}
		return nil
	}}}
	s.discard("pack")
	if !called {
		t.Fatal("did not request discard")
	}
}
