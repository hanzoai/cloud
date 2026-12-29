package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOnlyApprovalIsProjected(t *testing.T) {
	root := t.TempDir()
	peer := &client{App: "auto", Ops: []op{
		{Name: "AutoEventDeliver", Ref: "client.AutoEventDeliver"},
		{Name: "AutoToolRun", Ref: "client.AutoToolRun"},
	}}
	if err := emitApproval(root, peer); err == nil {
		t.Fatal("missing approval accepted")
	}
	peer.Ops = append(peer.Ops, op{Name: "AutoApprovalConsume", Ref: "client.AutoApprovalConsume", In: "client.ApprovalConsumeIn", Out: "client.ApprovalConsumeOut"})
	if err := emitApproval(root, peer); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, "client", "approval", "consume.go"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if strings.Count(src, "func ") != 1 || !strings.Contains(src, "func AutoApprovalConsume(") || strings.Contains(src, "AutoEventDeliver") || strings.Contains(src, "AutoToolRun") || strings.Contains(src, `"hanzo.ai/cloud/client/auto"`) {
		t.Fatalf("expected a single standalone approval client, got %s", src)
	}
}
