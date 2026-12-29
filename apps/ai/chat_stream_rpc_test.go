// Copyright © 2026 Hanzo AI. MIT OR Apache-2.0.

package ai

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	aiobject "hanzo.ai/ai/object"
	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/sdk/infer"
	"zap-proto.io/zip"
)

// A streamed completion is bought as ai_chat buys one, for the stated caller with
// the deployment's credential, and its answer crosses the socket as the model API
// writes it, with the price the model API told after the last byte. A refusal
// crosses as its status and body, priced at nothing.
func TestAStreamedCompletionCrossesAsWrittenAndCarriesItsPrice(t *testing.T) {
	iam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"machine-token","token_type":"Bearer","expires_in":3600}`))
	}))
	defer iam.Close()
	t.Setenv("IAM_URL", iam.URL)
	t.Setenv("IAM_CLIENT_ID", "hanzo-cloud")
	t.Setenv("IAM_CLIENT_SECRET", "s3cret")

	refuse := false
	var asked aiobject.Caller
	was := modelAPI
	modelAPI = func(caller aiobject.Caller) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked = caller
			if refuse {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = w.Write([]byte(`{"error":{"message":"insufficient_balance"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, d := range []string{"Hel", "lo"} {
				_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"`+d+`"}}]}`+"\n\n")
				w.(http.Flusher).Flush()
			}
			caller.Bill.Add(4200)
		})
	}
	t.Cleanup(func() { modelAPI = was })

	for _, mode := range []string{"socket", "native", "direct"} {
		t.Run(mode, func(t *testing.T) {
			refuse = false
			asked = aiobject.Caller{}
			buy := func() (*http.Response, string, *infer.Bill) {
				t.Helper()
				ctx := zip.WithCaller(context.Background(), zip.Caller{Org: "acme", User: "u-7"})
				rctx, bill := infer.WithBill(context.Background())
				r, _ := http.NewRequestWithContext(rctx, http.MethodPost, "http://ai/v1/chat/completions", nil)
				in := &client.ChatIn{Request: []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)}
				var resp *http.Response
				var err error
				if mode == "direct" {
					c, slot := infer.WithLocalStream(ctx)
					out, callErr := planeChatStream(c, in)
					if callErr != nil || out == nil || out.Socket != "" {
						t.Fatalf("expected direct reply, got %+v: %v", out, callErr)
					}
					resp, err = slot.Open(r)
				} else {
					if mode == "native" {
						in.StreamFormat = infer.StreamFormatZAP
					}
					near, far := net.Pipe()
					go func() {
						defer far.Close()
						_ = buyStreamed(ctx, infer.NewPlaneStreamWriter(far, in.StreamFormat), in)
					}()
					resp, err = infer.StreamResponse(near, r)
				}
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				return resp, string(body), bill
			}

			resp, body, bill := buy()
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" ||
				strings.Count(body, "data: ") != 2 || !strings.Contains(body, `"Hel"`) || !strings.Contains(body, `"lo"`) {
				t.Errorf("answer %d %s %q, want the model API's stream", resp.StatusCode, resp.Header.Get("Content-Type"), body)
			}
			if n, told := bill.Nanos(); !told || n != 4200 {
				t.Errorf("price %d (%v), want the 4200 the model API told, once", n, told)
			}
			if asked.Org != "acme" || asked.Person != "acme/u-7" {
				t.Errorf("the model API was asked for %+v, want acme and acme/u-7", asked)
			}

			refuse = true
			resp, body, bill = buy()
			if resp.StatusCode != http.StatusPaymentRequired || !strings.Contains(body, "insufficient_balance") {
				t.Errorf("a refusal crossed as %d %q, want the 402 and its body", resp.StatusCode, body)
			}
			if _, told := bill.Nanos(); told {
				t.Error("a refusal was priced")
			}
		})
	}
}
