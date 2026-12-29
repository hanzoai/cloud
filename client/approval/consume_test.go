package approval_test

import (
	"context"
	"testing"
	"time"

	"hanzo.ai/cloud/client"
	"hanzo.ai/cloud/client/approval"
	"hanzo.ai/cloud/client/auto"
	"hanzo.ai/cloud/sdk"
	"hanzo.ai/cloud/sdk/kit"
	"zap-proto.io/zip"
)

// Compare both generated paths against one co-resident handler. A caller
// named only in the payload cannot authorize the operation.
func TestApprovalCallerParity(t *testing.T) {
	t.Setenv("ZIP_RUNTIME_DIR", kit.Sockets(t))
	app := zip.New(zip.Config{AppName: auto.App, DisableStartupMessage: true})
	want := client.ApprovalConsumeIn{Operation: "flow.run", Digest: "digest", Actor: "requester", Target: "stage", IdempotencyKey: "retry"}
	app.Post("/auto/approval/consume", func(ctx context.Context, in *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error) {
		org, subject, err := cloud.RequireCaller(ctx)
		if err != nil {
			return nil, err
		}
		if *in != want {
			t.Errorf("request changed: %+v", in)
		}
		return &client.ApprovalConsumeOut{OrgID: org, Principal: subject, Status: "consumed", ReceiptID: "receipt", PayloadHash: in.Digest}, nil
	}, zip.WithOperationID(client.AutoApprovalConsume))
	sock := zip.SocketPath(auto.App)
	done := make(chan error, 1)
	go func() { done <- app.Listen(sock) }()
	t.Cleanup(func() {
		_ = app.Shutdown()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("plane did not stop")
		}
	})
	deadline := time.After(5 * time.Second)
	for zip.Serving(auto.App) == nil {
		select {
		case <-deadline:
			t.Fatal("plane unavailable")
		case <-time.After(5 * time.Millisecond):
		}
	}
	type consume func(context.Context, *client.ApprovalConsumeIn) (*client.ApprovalConsumeOut, error)
	for _, call := range []consume{auto.AutoApprovalConsume, approval.AutoApprovalConsume} {
		in := want
		if _, err := call(cloud.ForCaller(t.Context(), "tenant", ""), &in); err == nil {
			t.Fatal("org without authenticated subject was accepted")
		}
		got, err := call(cloud.ForCaller(t.Context(), "tenant", "executor"), &in)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || got.OrgID != "tenant" || got.Principal != "executor" || got.ReceiptID != "receipt" || got.Status != "consumed" || got.PayloadHash != want.Digest {
			t.Fatalf("bad receipt %+v", got)
		}
	}
}
