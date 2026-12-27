package s3

import (
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"hanzo.ai/cloud/sdk/object"
	"hanzo.ai/cloud/sdk/object/objecttest"
)

// TestConformanceAgainstTheConfiguredStore runs the SDK's conformance suite against
// the object store the environment configures (S3_ADMIN_*, S3_PUBLIC_ENDPOINT), the
// same way production does. With none configured there is nothing to run against
// and the case is skipped; the fake in fake_test.go answers the gate.
func TestConformanceAgainstTheConfiguredStore(t *testing.T) {
	a := New()
	if !a.Configured() {
		t.Skip("no object store configured (S3_ADMIN_ACCESS_KEY)")
	}
	s, err := Open(a)
	if err != nil {
		t.Fatal(err)
	}
	var _ object.Delegator = s.(object.Delegator)
	objecttest.Run(t, s, objecttest.Options{Conditional: true, Links: a.PresignConfigured()})
}

// TestLargeObjectsAgainstTheConfiguredStore stores and reads what does not fit into
// one message.
func TestLargeObjectsAgainstTheConfiguredStore(t *testing.T) {
	a := New()
	if !a.Configured() {
		t.Skip("no object store configured (S3_ADMIN_ACCESS_KEY)")
	}
	s, err := Open(a)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	bucket := fmt.Sprintf("large-%d", time.Now().UnixNano())
	if err := s.Ensure(ctx, bucket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_ = s.RemoveMany(ctx, bucket, []string{"known", "unknown", "copy"})
		_ = s.Drop(ctx, bucket)
	})
	const size = 100<<20 + 3
	want, _ := sum(t, &counting{n: size})
	for name, given := range map[string]int64{"known": size, "unknown": -1} {
		if _, err := s.Put(ctx, bucket, name, &counting{n: size}, given, object.Put{ContentType: "a/b", Meta: map[string]string{"who": "me"}}); err != nil {
			t.Errorf("%s: Put: %v", name, err)
		}
	}
	if _, err := s.Copy(ctx, object.Ref{Bucket: bucket, Key: "copy"}, object.Ref{Bucket: bucket, Key: "known"}, object.Copy{}); err != nil {
		t.Errorf("Copy: %v", err)
	}
	for _, name := range []string{"known", "unknown", "copy"} {
		body, err := s.Open(ctx, bucket, name, object.Get{})
		if err != nil {
			t.Errorf("%s: Open: %v", name, err)
			continue
		}
		if got, n := sum(t, body); got != want || n != size || body.Info.Size != size || body.Info.ContentType != "a/b" || body.Info.Meta["who"] != "me" {
			t.Errorf("%s: %d bytes, same content %v, Info %+v", name, n, got == want, body.Info)
		}
		_ = body.Close()
	}
	body, err := s.Open(ctx, bucket, "known", object.Get{Ranged: true, First: piece - 5, Last: 3*piece + 5})
	if err != nil {
		t.Fatal(err)
	}
	part, _ := sum(t, io.LimitReader(&counting{at: piece - 5, n: size}, 2*piece+11))
	if got, n := sum(t, body); got != part || n != 2*piece+11 {
		t.Errorf("range: %d bytes, same content %v", n, got == part)
	}
}
