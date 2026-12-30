package cloud

// The audit spool — what keeps a trail outage from refusing every request.
//
// AU-5 stands: a security-relevant request is recorded before it runs, and a request
// whose record cannot be made DURABLE is refused. What changes is what "durable"
// asks of the trail. The chain is one SQLite file held by one process, so a request
// refused whenever that holder was stalled or restarting refused every audited
// request in the deployment, free models included (503 audit_unavailable). Now a
// record the holder cannot take is enqueued on the ONE embedded Tasks engine
// (EmbeddedTasks, the unified durable queue — there is no second one), whose
// workflow appends it to the chain with retry until the holder answers. The request
// is accepted once the record is durably queued, and refused (503) only when it
// cannot be.
//
// ONE RECORD, ONE EXECUTION. The workflow id is the request id and the record's
// result, and ExecuteWorkflow is idempotent on the id, so a record enqueued twice is
// one execution. The activity may still run twice if the holder commits and its
// answer is lost, so it asks the chain for the record (same instant, request id,
// action and result) before appending and treats a hit as done.
//
// ORDER. The chain orders by commit, so a spooled record lands after records the
// holder took while it was behind it. Every record carries the time of the action it
// describes, stamped before it was queued and kept by the holder, so the timeline is
// intact and the hash chain still detects deletion or alteration.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	luxlog "lux.network/log"

	"hanzo.ai/cloud/sdk/audit"
	tasksclient "hanzo.ai/tasks/pkg/sdk/client"
	"hanzo.ai/tasks/pkg/sdk/temporal"
	tasksworker "hanzo.ai/tasks/pkg/sdk/worker"
	"hanzo.ai/tasks/pkg/sdk/workflow"
	tasksengine "hanzo.ai/tasks/pkg/tasks"
)

const auditQueue = "audit-append"

// errSpoolNotReady means the embedded engine is not installed (it is installed after
// the app is mounted): the record cannot be made durable and the request is refused.
var errSpoolNotReady = errors.New("audit spool: tasks engine not ready")

// spoolEngine is the engine the spool rides; a package var ONLY so a test can hand it
// one of its own (mirrors apps/git tasksEngineOverride).
var spoolEngine = EmbeddedTasks

// spoolRecorder is the recorder the drain appends to: the one AuditTrail was built on.
var spoolRecorder atomic.Pointer[audit.Recorder]

// spool is the process's durable client for the audit queue.
type spool struct {
	mu     sync.Mutex
	eng    *tasksengine.Embedded
	cli    tasksclient.Client
	worker tasksworker.Worker
}

var auditSpool = &spool{}

// RegisterAuditSpoolRecorder binds rec as the drain target for the durable
// audit spool and eagerly starts the audit-append worker if the embedded tasks
// engine is already ready.
func RegisterAuditSpoolRecorder(rec *audit.Recorder) {
	spoolRecorder.Store(rec)
	if rec != nil {
		startAuditSpool()
	}
}

// startAuditSpool eagerly starts the audit-append worker once both the embedded
// tasks engine and the audit recorder are installed, so surviving
// AuditAppendWorkflow runs drain immediately after a process restart instead of
// waiting for a future primary write failure to lazily dial the queue.
// Idempotent and fail-soft when either prerequisite is absent.
func startAuditSpool() {
	if spoolRecorder.Load() == nil || spoolEngine() == nil {
		return
	}
	if _, err := auditSpool.client(); err != nil && !errors.Is(err, errSpoolNotReady) {
		luxlog.Default().Warn("audit spool: eager worker start failed; will retry on enqueue", "err", err)
	}
}

func (s *spool) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.worker != nil {
		s.worker.Stop()
		s.worker = nil
	}
	if s.cli != nil {
		s.cli.Close()
		s.cli = nil
	}
	s.eng = nil
}

func (s *spool) client() (tasksclient.Client, error) {
	eng := spoolEngine()
	if eng == nil {
		return nil, errSpoolNotReady
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cli != nil && s.eng == eng {
		return s.cli, nil
	}
	if s.worker != nil {
		s.worker.Stop()
		s.worker = nil
	}
	if s.cli != nil {
		s.cli.Close()
		s.cli = nil
	}
	cli, err := tasksclient.Dial(tasksclient.Options{Address: eng.Address(), Namespace: "default"})
	if err != nil {
		return nil, fmt.Errorf("audit spool: dial engine: %w", err)
	}
	w := tasksworker.New(cli, auditQueue, tasksworker.Options{})
	w.RegisterWorkflow(AuditAppendWorkflow)
	w.RegisterActivity(AuditAppendActivity)
	if err := w.Start(); err != nil {
		cli.Close()
		return nil, fmt.Errorf("audit spool: worker start: %w", err)
	}
	s.eng, s.cli, s.worker = eng, cli, w
	return cli, nil
}

// enqueue makes rec durable for the drain. It returns nil only once the engine holds it.
func (s *spool) enqueue(ctx context.Context, rec audit.Record) error {
	cli, err := s.client()
	if err != nil {
		return err
	}
	id := "audit.append:" + spoolKey(rec)
	_, err = cli.ExecuteWorkflow(ctx, tasksclient.StartWorkflowOptions{ID: id, TaskQueue: auditQueue}, AuditAppendWorkflow, rec)
	return err
}

// A request ID can be reused. Include the server stamp and operation while
// keeping client text and principal names out of Tasks metadata.
func spoolKey(rec audit.Record) string {
	if rec.RequestID == "" {
		return uuid.NewString()
	}
	data, _ := json.Marshal(spoolIdentity(rec))
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func spoolIdentity(rec audit.Record) [6]string {
	return [6]string{rec.Time.UTC().Format(time.RFC3339Nano), rec.RequestID, rec.Action, rec.Outcome.Result, rec.Actor.Org, rec.Actor.Sub}
}

// AuditAppendWorkflow drains one spooled record into the chain, retrying until the
// holder takes it. Exported for worker registration; not called directly.
func AuditAppendWorkflow(ctx workflow.Context, rec audit.Record) error {
	actCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    30 * time.Second, // unlimited attempts: the record is owed
		},
	})
	return workflow.ExecuteActivity(actCtx, AuditAppendActivity, rec).Get(actCtx, nil)
}

// AuditAppendActivity appends rec to the chain unless the chain already holds it.
// Exported for worker registration; not called directly.
func AuditAppendActivity(ctx context.Context, rec audit.Record) error {
	r := spoolRecorder.Load()
	if r == nil {
		return errors.New("audit spool: no recorder")
	}
	if err := r.WriteError(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	rows, _, err := r.Query(ctx, audit.Filter{Since: rec.Time, Until: rec.Time, Limit: 1000})
	if err != nil {
		return err
	}
	id := spoolIdentity(rec)
	for _, row := range rows {
		if spoolIdentity(row) == id {
			return nil
		}
	}
	_, err = r.Append(ctx, rec)
	return err
}

// auditWriteTimeout bounds the primary trail write in appendRecord before
// falling back to the durable Tasks spool. Without an explicit cap, a ZAP or
// FastHTTP request whose context carries no deadline can block for minutes on
// a stalled SQL transaction or index fault instead of failing over promptly.
var auditWriteTimeout = 5 * time.Second

// appendRecord is the trail write of every audited request: the chain first, and the
// spool when the chain cannot take the record. Critical security mutations pass
// sync=true to force an immediate synchronous database commit; high-frequency
// read/authz/non-critical audit events pass sync=false to enqueue through the
// durable WAL batcher (<100 µs hot path, <= 5ms flush). The error is the chain's,
// returned only when the record is durable nowhere.
func appendRecord(ctx context.Context, rec *audit.Recorder, r audit.Record, sync bool) error {
	r.Time = time.Now().UTC()
	wctx, wcancel := context.WithTimeout(ctx, auditWriteTimeout)
	var err error
	if sync {
		_, err = rec.AppendSync(wctx, r)
	} else {
		err = rec.AppendAsync(wctx, r)
	}
	wcancel()
	if err == nil {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if qerr := auditSpool.enqueue(qctx, r); qerr != nil {
		return errors.Join(err, qerr)
	}
	return nil
}
