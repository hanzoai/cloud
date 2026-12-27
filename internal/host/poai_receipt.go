package host

import (
	"context"

	cloud "hanzo.ai/cloud/sdk"
	"zap-proto.io/zip"
)

// poaiReceiptHook returns the lightweight App.OnResult hook installed beside
// app.Authorize(rule) in buildApp. It emits structured PoAI compute-op receipts
// for succeeded billable/compute operations when a sink is configured via
// cloud.SetPoAIReceiptSink, and is a zero-overhead no-op otherwise.
func poaiReceiptHook() func(context.Context, zip.Op, error) {
	return cloud.EmitPoAIReceipt
}
