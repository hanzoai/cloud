# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package ci

struct EventsQuery {
    Repo  text @0
    State text @8
    Limit i64  @16
}

struct Executions {
    Executions list<bytes> @0
    Repos      i64         @8
    Orgs       list<text>  @16
    FetchedAt  bytes       @24
    Stale      bool        @32
    SourceErr  text        @40
}

struct ReleasesQuery {
    Service text @0
    Commit  text @8
}

struct ReleasesResponse {
    Installed bool        @0
    Reason    text        @8
    Live      list<bool>  @16
    Releases  list<bytes> @24
}

struct RunArtifacts {
    RunID     i64         @0
    Org       text        @8
    Repo      text        @16
    SHA       text        @24
    Total     i64         @32
    Artifacts list<bytes> @40
}

struct RunCompletedEventIn {
    RunID      i64  @0
    Attempt    i64  @8
    Org        text @16
    Repo       text @24
    Ref        text @32
    SHA        text @40
    Workflow   text @48
    Status     text @56
    Conclusion text @64
    Actor      text @72
    URL        text @80
    DurationMs i64  @88
}

struct RunCompletedReceipt {
    Event          text @0
    IdempotencyKey text @8
    Org            text @16
    Repo           text @24
    RunID          i64  @32
    Attempt        i64  @40
    SHA            text @48
    Conclusion     text @56
    Provenance     text @64
    Duplicate      bool @72
    DeliveryState  text @80
    MatchedFlows   i64  @88
    LastError      text @96
}

struct RunDetail {
    ID         i64         @0
    Number     i64         @8
    Org        text        @16
    Repo       text        @24
    Workflow   text        @32
    Title      text        @40
    Event      text        @48
    Ref        text        @56
    SHA        text        @64
    Status     text        @72
    Conclusion text        @80
    Attempt    i64         @88
    Actor      text        @96
    URL        text        @104
    StartedAt  bytes       @112
    EndedAt    bytes       @120
    DurationMs i64         @128
    Verdict    text        @136
    JobsCount  i64         @144
    Jobs       list<bytes> @152
}

struct RunEventsResponse {
    Events    list<bytes> @0
    Pending   i64         @8
    Delivered i64         @16
}

struct RunJobs {
    RunID   i64         @0
    Org     text        @8
    Repo    text        @16
    Verdict text        @24
    Total   i64         @32
    Jobs    list<bytes> @40
}

struct RunLogs {
    RunID i64         @0
    Org   text        @8
    Repo  text        @16
    Jobs  list<bytes> @24
    More  i64         @32
}

struct RunLogsRef {
    ID   text @0
    Repo text @8
    Job  text @16
}

struct RunRef {
    ID   text @0
    Repo text @8
}

struct RunnersQuery {
    Label          text @0
    Status         text @8
    IncludeOffline bool @16
}

struct RunnersResponse {
    Runners   list<bytes> @0
    Total     i64         @8
    Online    i64         @16
    Busy      i64         @24
    Idle      i64         @32
    Capacity  i64         @40
    FetchedAt bytes       @48
}

struct RunsQuery {
    Org        text @0
    Repo       text @8
    Ref        text @16
    SHA        text @24
    Status     text @32
    Conclusion text @40
    Limit      i64  @48
}

interface ci {
    # Returns persisted durable ci.run.completed events and their
    # delivery receipts for the caller's organization.
    get_ci_events(req: EventsQuery) returns (rep: RunEventsResponse)
    # Returns deployment and rollback state linked to CI builds by
    # delegating to apps/deploy over the canonical ZAP peer plane.
    get_ci_releases(req: ReleasesQuery) returns (rep: ReleasesResponse)
    # Returns live runner inventory, labels, online/busy status, and capacity
    # directly from the Forge. Propagates Forge errors explicitly as 502/503.
    get_ci_runners(req: RunnersQuery) returns (rep: RunnersResponse)
    # Lists recent builds across the caller's authorized namespaces, newest
    # first, with optional org, repo, ref, sha, status, conclusion, and limit
    # filters. Upstream Forge failures propagate explicitly as 502/503 instead of
    # returning a misleading empty list.
    get_ci_runs(req: RunsQuery) returns (rep: Executions)
    # Returns detailed metadata, timing, verdict, and matrix jobs for one CI run.
    get_ci_runs_by_id(req: RunRef) returns (rep: RunDetail)
    # Returns Forge run artifacts plus commit-linked OCI digest, SBOM,
    # and provenance metadata for one CI run.
    get_ci_runs_by_id_artifacts(req: RunRef) returns (rep: RunArtifacts)
    # Returns the matrix jobs and per-step execution results for one CI run.
    get_ci_runs_by_id_jobs(req: RunRef) returns (rep: RunJobs)
    # Returns bounded build/job logs and extracted failure lines for one CI run.
    # Returns an explicit error when the requested job or its logs are unavailable.
    get_ci_runs_by_id_logs(req: RunLogsRef) returns (rep: RunLogs)
    # Verifies webhook HMAC or principal provenance, enforces
    # replay protection and run_id:attempt:sha idempotency, durably records the
    # ci.run.completed event, and dispatches it immediately to Hanzo Auto.
    post_ci_events_run_completed(req: RunCompletedEventIn) returns (rep: RunCompletedReceipt)
}

# ---------------------------------------------------------------------
# 9 op(s) here. What follows is what this schema does not carry.
#
# dropped (4) — the value does not cross, and nothing fails:
#   Executions.FetchedAt  time.Time  (empty message)
#   RunDetail.EndedAt  time.Time  (empty message)
#   RunDetail.StartedAt  time.Time  (empty message)
#   RunnersResponse.FetchedAt  time.Time  (empty message)
#
# opaque (12) — crosses, arrives without its name:
#   Executions.Executions  ci.Execution (list element)
#   Executions.FetchedAt  time.Time
#   ReleasesResponse.Releases  client.DeployRelease (list element)
#   RunArtifacts.Artifacts  ci.ArtifactDetail (list element)
#   RunDetail.EndedAt  time.Time
#   RunDetail.Jobs  ci.JobDetail (list element)
#   RunDetail.StartedAt  time.Time
#   RunEventsResponse.Events  ci.RunEventRecord (list element)
#   RunJobs.Jobs  ci.JobDetail (list element)
#   RunLogs.Jobs  ci.JobLogDetail (list element)
#   RunnersResponse.FetchedAt  time.Time
#   RunnersResponse.Runners  ci.RunnerDetail (list element)
#
# renamed (1) — spelled differently here than on every other surface:
#   post_ci_events_run-completed  ->  post_ci_events_run_completed
