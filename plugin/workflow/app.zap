# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package workflow

struct backupDone {
    Name text @0
}

struct backupList {
    Backups list<bytes> @0
}

struct backupRef {
    Name text @0
}

struct backupSwitch {
    Name text       @0
    On   list<bool> @8
}

struct flowCreate {
    Name        text       @0
    Description text       @8
    Data        bytes      @16
    Enabled     list<bool> @24
    Schedule    text       @32
}

struct flowDeleted {
    ID      text @0
    Deleted bool @8
}

struct flowRealtimeOut {
    Org      text  @0
    Realtime bytes @8
}

struct flowRef {
    Flow text @0
}

struct flowRun {
    ID                 text  @0
    Flow               text  @8
    Workflow           text  @16
    Type               text  @24
    Target             text  @32
    Input              bytes @40
    Priority           i64   @48
    TimeoutSeconds     i64   @56
    MaxAttempts        i64   @64
    ReservationID      text  @72
    WhenIdleOnly       bool  @80
    Session            text  @88
    Tweaks             bytes @96
    OrgID              text  @104
    Stage              text  @112
    OpportunityID      text  @120
    PersonID           text  @128
    Action             text  @136
    Object             bytes @144
    ApprovalID         text  @152
    Approval           text  @160
    IdempotencyKey     text  @168
    FlowIdempotencyKey text  @176
}

struct flowRunCancelIn {
    ID     text @0
    Run    text @8
    Reason text @16
}

struct flowRunCanceled {
    ID     text @0
    RunID  text @8
    Status text @16
}

struct flowRunRef {
    ID text @0
}

struct flowRunView {
    ID           text  @0
    RunID        text  @8
    Type         text  @16
    Status       text  @24
    Target       text  @32
    Priority     i64   @40
    Worker       text  @48
    Attempt      i64   @56
    CreatedAt    text  @64
    CompletedAt  text  @72
    FailureCause text  @80
    Result       bytes @88
}

struct flowRuns {
    Flow           text @0
    Workflow       text @8
    Status         text @16
    Target         text @24
    Type           text @32
    Limit          i64  @40
    OpportunityID  text @48
    IdempotencyKey text @56
    Stage          text @64
}

struct flowStatus {
    Engine    text  @0
    Schema    text  @8
    Durable   bool  @16
    Scheduler bool  @17
    Realtime  bytes @24
}

struct flowTriggerRun {
    Flow               text  @0
    Input              text  @8
    Session            text  @16
    Tweaks             bytes @24
    OrgID              text  @32
    Stage              text  @40
    OpportunityID      text  @48
    PersonID           text  @56
    Action             text  @64
    Object             bytes @72
    ApprovalID         text  @80
    Approval           text  @88
    IdempotencyKey     text  @96
    FlowIdempotencyKey text  @104
}

struct flowUpdate {
    Flow        text       @0
    Name        list<text> @8
    Description list<text> @16
    Data        bytes      @24
    Locked      list<bool> @32
    Enabled     list<bool> @40
    Schedule    list<text> @48
}

struct flowWorkflow {
    ID          text  @0
    Name        text  @8
    Description text  @16
    Data        bytes @24
    Locked      bool  @32
    Enabled     bool  @33
    Schedule    text  @40
    CreatedAt   i64   @48
    UpdatedAt   i64   @56
    RunAs       text  @64
    Blocked     text  @72
}

struct flowWorkflowPage {
    Items list<bytes> @0
    Total i64         @8
    Page  i64         @16
    Size  i64         @24
    Pages i64         @32
}

struct flowWorkflows {
    Page text @0
    Size text @8
}

interface workflow {
    # Cancels a queued or running execution in the caller's org by id.
    # Already-completed runs return 409 Conflict; another tenant's run returns 404.
    cancelFlowRun(req: flowRunCancelIn) returns (rep: flowRunCanceled)
    # Deletes one of the caller's flows, disarms any durable schedule,
    # and removes its run records. Ownership is verified first; a foreign id
    # answers 404 and deletes nothing.
    delete_flows_by_flow(req: flowRef) returns (rep: flowDeleted)
    # Returns the canonical ZAP realtime subscription descriptor (/v1/zap +
    # /v1/ws) for durable flow and run events in the caller's validated org.
    # Fails closed with 403 when the caller lacks a validated org identity.
    getFlowEvents() returns (rep: flowRealtimeOut)
    # Inspects one durable run in the caller's org by id, including its closed
    # lifecycle status, target device, claiming worker, failure cause, and completed
    # JSON result (redacted for sealed eval.* runs).
    getFlowRun(req: flowRunRef) returns (rep: flowRunView)
    # Returns the canonical ZAP realtime subscription descriptor for
    # durable flow run events (canonical alias of GET /v1/flows/events).
    getFlowRunEvents() returns (rep: flowRealtimeOut)
    # Lists the scheduled backups: what each saves, whether it is on, its last run and
    # the size of the copy it last checked. A SuperAdmin's alone.
    get_admin_workflow_backup() returns (rep: backupList)
    # Lists the caller's flows, newest first, paged. The store is the org's
    # own — the page can only ever hold the caller's flows.
    get_flows(req: flowWorkflows) returns (rep: flowWorkflowPage)
    # Reads one of the caller's flows — the full record, graph included. A
    # flow outside the caller's org answers 404, indistinguishable from one that
    # does not exist.
    get_flows_by_flow(req: flowRef) returns (rep: flowWorkflow)
    # Lists recorded executions on /v1/flow/runs (and /v1/flows/runs):
    # - Pass `?flow=wf_...` to read one saved flow's durable ledger rows and recent traces.
    # - Omit `flow` to list all durable async runs in the caller's org (optionally narrowed
    # by closed `status`, `target` device id or `"any"`, `type`, and `limit`).
    get_flows_runs(req: flowRuns)
    # Names the engine and reports whether the caller's org store and shared
    # durable scheduler are open. Durable is measured by opening the store, never assumed.
    get_flows_status() returns (rep: flowStatus)
    # Patches one of the caller's flows: name, description, graph,
    # locked, enabled, or schedule — only the stated fields move. A locked flow
    # refuses every edit but unlocking. Any change moves updated_at, so an
    # approval granted on the previous version no longer binds. Updating enabled,
    # schedule, or a trigger node synchronizes the durable hanzoai/tasks schedule.
    patch_flows_by_flow(req: flowUpdate) returns (rep: flowWorkflow)
    # Starts one backup now, whether it is on or off. While one is already running no
    # second one starts. A SuperAdmin's alone.
    post_admin_workflow_backup_by_name_run(req: backupRef) returns (rep: backupDone)
    # Creates a flow in the caller's org. The org comes from the
    # validated principal — there is no field by which a caller could place a flow
    # in another org. A graph, when given, must be a hanzo.flow/v1 document. If
    # enabled (or carrying an enabled cron/schedule trigger node), its durable
    # hanzoai/tasks schedule is armed immediately.
    post_flows(req: flowCreate) returns (rep: flowWorkflow)
    # Disables one of the caller's flows and disarms any durable
    # hanzoai/tasks schedule registered for it.
    post_flows_by_flow_disable(req: flowRef) returns (rep: flowWorkflow)
    # Enables one of the caller's flows and arms a durable hanzoai/tasks
    # schedule inside the caller's org shard whenever the flow carries a cron or
    # schedule trigger.
    post_flows_by_flow_enable(req: flowRef) returns (rep: flowWorkflow)
    # Executes the flow addressed by the URL path synchronously and
    # returns its trace. Supports the same durable idempotency, stage uniqueness,
    # and approval gates as POST /v1/flows/runs.
    post_flows_by_flow_run(req: flowTriggerRun)
    # Executes work on the unified /v1/flow/runs (and /v1/flows/runs) surface:
    # - When `flow` (wf_...) is present, runs that saved hanzo.flow/v1 graph
    # synchronously in Go and returns its trace.
    # - When `flow` is omitted and `type` (or async target/options) is present,
    # enqueues a durable async run onto the shared engine for any eligible org
    # device or a pinned `target` (`dev_...` from `GET /v1/devices`).
    post_flows_runs(req: flowRun)
    # Turns one backup on or off. Off holds across restarts until it is turned on again;
    # a run in progress finishes. A SuperAdmin's alone.
    put_admin_workflow_backup_by_name(req: backupSwitch) returns (rep: backupDone)
}

# ---------------------------------------------------------------------
# 18 op(s) here. What follows is what this schema does not carry.
#
# opaque (6) — crosses, arrives without its name:
#   backupList.Backups  cron.Backup (list element)
#   flowRealtimeOut.Realtime  zap.Realtime
#   flowRun.Object  flow.flowObject
#   flowStatus.Realtime  zap.Realtime
#   flowTriggerRun.Object  flow.flowObject
#   flowWorkflowPage.Items  flow.flowWorkflow (list element)
