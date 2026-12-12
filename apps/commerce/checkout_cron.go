// Copyright © 2026 Hanzo AI. MIT License.

package commerce

// checkout_cron.go — Host registration for native storefront checkout:
//   1. Expired-hold recovery cron: exposes client.CommerceCheckoutRelease on
//      cloud.Plane() (callable by cron/workflows.go) AND wires the durable
//      Hanzo Tasks worker + recurring schedule via
//      billing/workflows.RegisterCheckoutRelease / ScheduleCheckoutRelease
//      ("commerce:checkout:release", every 5 minutes) once cloud.EmbeddedTasks
//      is ready.
//   2. Outbound merchant customer email approval: binds api/store.ApproveMessage
//      to Hanzo Inbox (apps/auto) strictly over cloud.Plane() via
//      client/auto.AutoInboxApprovalGate (zero cross-app Go imports), emitting
//      a decision card on first encounter, blocking dispatch while pending, and
//      consuming the signed human org-admin approval atomically once-only.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	luxlog "github.com/luxfi/log"
	"hanzo.ai/authz"
	"hanzo.ai/cloud/client"
	autopeer "hanzo.ai/cloud/client/auto"
	"hanzo.ai/cloud/sdk"
	commercestore "hanzo.ai/commerce/api/store"
	commerceworkflows "hanzo.ai/commerce/billing/workflows"
	"hanzo.ai/commerce/models/organization"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	tasksworker "hanzo.ai/tasks/pkg/sdk/worker"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	"zap-proto.io/zip"
)

const (
	checkoutCronOrg       = "hanzo"
	checkoutCronNamespace = "default"
	checkoutEngineWait    = 5 * time.Minute
)

var (
	checkoutCronMu     sync.Mutex
	checkoutCronCancel context.CancelFunc
	checkoutCronDone   chan struct{}
	checkoutCronWorker tasksworker.Worker
	checkoutCronClient tasksclient.Client

	// checkoutSweepFn runs one expired-hold + approved-mail sweep. Swappable in
	// tests without mutating global commerce state.
	checkoutSweepFn = func(ctx context.Context, now time.Time) (int, error) {
		return commercestore.SweepCheckouts(ctx, now)
	}
)

// exposeCheckoutRelease publishes the platform-only peer plane op for sweeping
// expired storefront stock holds and dispatching approved customer mail.
func exposeCheckoutRelease() {
	cloud.Plane().Post("/commerce/checkout/release", planeCheckoutRelease,
		zip.WithOperationID(client.CommerceCheckoutRelease),
		zip.WithSummary("Release expired native-checkout stock holds and dispatch human-approved customer mail"))
}

// Releases expired native-checkout StockLedger holds, cancels their payment
// intents, and dispatches customer emails that have been approved in Hanzo
// Inbox. Platform-scheduled only: non-platform callers are refused 403.
//
// A named handler, not a closure, so zipdoc can lift this prose into the registry.
func planeCheckoutRelease(ctx context.Context, _ *cloud.Unit) (*client.CheckoutReleaseOut, error) {
	if cloud.Who(ctx).Org != authz.AdminOrg {
		return nil, zip.ErrForbidden("checkout release sweep: the platform runs it")
	}
	n, err := checkoutSweepFn(ctx, time.Now())
	if err != nil {
		return nil, zip.Errorf(500, "checkout release sweep failed: %v", err)
	}
	return &client.CheckoutReleaseOut{Released: n}, nil
}

// registerCheckoutReleaseOnEngine registers the commerce:checkout:release
// durable workflow + activity on eng and schedules its recurring 5-minute run.
func registerCheckoutReleaseOnEngine(ctx context.Context, eng *tasksengine.Embedded, release func(context.Context) (int, error)) (tasksworker.Worker, tasksclient.Client, error) {
	view := eng.View(tasksengine.Org(checkoutCronOrg))
	if err := view.RegisterNamespace(tasksengine.Namespace{
		NamespaceInfo: tasksengine.NamespaceInfo{Name: checkoutCronNamespace},
	}); err != nil {
		return nil, nil, fmt.Errorf("register tasks namespace: %w", err)
	}
	cli, err := tasksclient.Dial(tasksclient.Options{
		Address:   eng.Address(),
		Namespace: checkoutCronNamespace,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("dial tasks engine: %w", err)
	}
	w := tasksworker.New(cli, commerceworkflows.TaskQueue, tasksworker.Options{})
	commerceworkflows.RegisterCheckoutRelease(w, release)
	if err := w.Start(); err != nil {
		cli.Close()
		return nil, nil, fmt.Errorf("start checkout release worker: %w", err)
	}
	if err := commerceworkflows.ScheduleCheckoutRelease(ctx, cli); err != nil {
		w.Stop()
		cli.Close()
		return nil, nil, err
	}
	return w, cli, nil
}

// startCheckoutReleaseCron waits asynchronously for cloud.EmbeddedTasks() (wired
// after UseAll) and registers the recurring expired-hold recovery cron on the
// host's durable Hanzo Tasks engine. Fail-soft when no tasks engine is wired.
func startCheckoutReleaseCron(lg luxlog.Logger) {
	stopCheckoutReleaseCron()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	checkoutCronMu.Lock()
	checkoutCronCancel = cancel
	checkoutCronDone = done
	checkoutCronMu.Unlock()

	go func() {
		defer close(done)
		waitCtx, waitCancel := context.WithTimeout(ctx, checkoutEngineWait)
		eng := cloud.WaitEmbeddedTasks(waitCtx)
		waitCancel()
		if eng == nil {
			if ctx.Err() == nil && lg != nil {
				lg.Warn("commerce: embedded tasks engine not ready — checkout release cron idle", "waited", checkoutEngineWait)
			}
			return
		}
		w, cli, err := registerCheckoutReleaseOnEngine(ctx, eng, func(actCtx context.Context) (int, error) {
			return checkoutSweepFn(actCtx, time.Now())
		})
		if err != nil {
			if ctx.Err() == nil && lg != nil {
				lg.Error("commerce: register checkout release cron failed", "err", err)
			}
			return
		}
		checkoutCronMu.Lock()
		if ctx.Err() != nil {
			checkoutCronMu.Unlock()
			w.Stop()
			cli.Close()
			return
		}
		checkoutCronWorker = w
		checkoutCronClient = cli
		checkoutCronMu.Unlock()
		if lg != nil {
			lg.Info("commerce: expired-hold checkout release cron registered",
				"id", commerceworkflows.CheckoutReleaseID,
				"cron", commerceworkflows.CheckoutReleaseCron,
				"queue", commerceworkflows.TaskQueue)
		}
	}()
}

// stopCheckoutReleaseCron stops the durable checkout release worker and client
// cleanly so no goroutines leak across host restarts or tests.
func stopCheckoutReleaseCron() {
	checkoutCronMu.Lock()
	cancel := checkoutCronCancel
	done := checkoutCronDone
	w := checkoutCronWorker
	cli := checkoutCronClient
	checkoutCronCancel = nil
	checkoutCronDone = nil
	checkoutCronWorker = nil
	checkoutCronClient = nil
	checkoutCronMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	checkoutCronMu.Lock()
	if w == nil {
		w = checkoutCronWorker
		checkoutCronWorker = nil
	}
	if cli == nil {
		cli = checkoutCronClient
		checkoutCronClient = nil
	}
	checkoutCronMu.Unlock()
	if w != nil {
		w.Stop()
	}
	if cli != nil {
		cli.Close()
	}
}

// inboxApproveMessage is commerce's host-wired api/store.ApproveMessage handler.
// Every outbound merchant customer email (order confirmation, shipment tracking)
// calls this hook over cloud.Plane() into apps/auto (Hanzo Inbox):
//   - First call creates ONE org- and digest-bound Inbox decision card and
//     returns (false, nil), blocking dispatch until a signed human org admin
//     approves it in Hanzo Inbox.
//   - Once approved, the next call atomically consumes the approval
//     (approved -> consumed) and returns (true, nil) exactly once.
//   - Subsequent calls, concurrent race losers, denied/expired cards, or
//     tampered payload digests always return false.
func inboxApproveMessage(ctx context.Context, org *organization.Organization, action, digest, key string) (bool, error) {
	if org == nil || strings.TrimSpace(org.Name) == "" {
		return false, nil
	}
	action = strings.TrimSpace(action)
	digest = strings.TrimSpace(digest)
	key = strings.TrimSpace(key)
	if action == "" || digest == "" || key == "" {
		return false, nil
	}

	title := fmt.Sprintf("Approve customer email (%s)", key)
	summary := fmt.Sprintf("Outbound merchant customer communication (%s) for org %s awaiting human approval.", key, org.Name)
	meta := map[string]string{
		"org": org.Name,
	}
	if msg, ok := commercestore.OutboundMessageFrom(ctx); ok {
		if subj := strings.TrimSpace(msg.Subject); subj != "" {
			title = "Approve customer email: " + subj
			meta["subject"] = subj
		}
		if to := strings.TrimSpace(msg.To); to != "" {
			meta["to"] = to
			summary = fmt.Sprintf("Send %q to %s (key: %s)", strings.TrimSpace(msg.Subject), to, key)
		}
	}

	tctx := cloud.For(ctx, org.Name)
	out, err := autopeer.AutoInboxApprovalGate(tctx, &client.InboxApprovalGateIn{
		Key:           key,
		Scope:         action,
		PayloadDigest: digest,
		Title:         title,
		Summary:       summary,
		Why:           "Outbound merchant customer emails must be approved in Hanzo Inbox before dispatch.",
		Agent:         "commerce",
		Metadata:      meta,
	})
	if err != nil || out == nil {
		return false, err
	}
	return out.Approved, nil
}
