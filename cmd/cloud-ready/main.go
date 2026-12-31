package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"hanzo.ai/cloud/factory"
	"hanzo.ai/cloud/sdk/readiness"
)

// probeReady is the exec probe for the ZAP-only deployment. Always contact
// this pod, never another replica behind a service name. RoundTrip goes
// directly over ZAP, without proxy settings, redirect following or plaintext.
func probeReady(ctx context.Context, canary bool) error {
	timeout := 3 * time.Second
	if canary {
		// Zoo checks its own dependencies for up to two more seconds.
		timeout = 6 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tr := factory.NewZAPProbeTransport()
	defer tr.Close()
	return checkReady(ctx, tr, canary)
}

func checkReady(ctx context.Context, tr http.RoundTripper, canary bool) error {
	// The stream client half-closes sends on cancellation. A stuck peer can
	// still leave Recv blocked. Bound this one-shot command independently
	// and let the owner close the transport on return.
	done := make(chan error, 1)
	go func() { done <- readReady(ctx, tr, canary) }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

const target = "zap://127.0.0.1:9653"

func readReady(ctx context.Context, tr http.RoundTripper, canary bool) error {
	if err := readVerdict(ctx, tr, "/readyz"); err != nil || !canary {
		return err
	}
	if err := readVerdict(ctx, tr, "/v1/health"); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target+"/v1/zoo/health", nil)
	if err != nil {
		return err
	}
	reply, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusOK {
		return errors.New("canary route failed")
	}
	return ctx.Err()
}

func readVerdict(ctx context.Context, tr http.RoundTripper, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", readiness.VerdictMedia)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("unsuccessful readiness response")
	}
	if resp.Header.Get("Content-Type") != readiness.VerdictMedia {
		return errors.New("missing native readiness verdict")
	}
	want := readiness.Verdict(true)
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(want)+1)))
	if err != nil || !bytes.Equal(body, want) {
		return errors.New("invalid or unready host")
	}
	return ctx.Err()
}

// Keep the exec path independent of the full Cloud plugin registry and init.
// No response body, identity or transport details belong in kubelet events.
func main() {
	canary := len(os.Args) == 2 && os.Args[1] == "--canary"
	if (len(os.Args) != 1 && !canary) || probeReady(context.Background(), canary) != nil {
		os.Exit(1)
	}
}
