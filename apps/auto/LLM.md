# LLM.md — apps/auto

Guidance for apps/auto. Read it before changing the approval step.

## An approval step is a decision by a person, and a decision is a record (CBE-09, #1126)

`core.wait_for_approval` used to be a bare engine signal. Any JSON body to
`POST /v1/auto/runs/:id/resume` released it, and the only caller the route admitted was the run's
own person, so the automation's identity approved its own wait. It is now an approval REQUEST
(`approval.go`, table `automations_approvals`) that one authorized human decides.

- **The workflow writes the request** when it reaches the step (`RequestApprovalActivity`,
  idempotent per (org, run, step)) and awaits its decision IN THE STORE (`AwaitApprovalActivity`, a
  bounded poll of the row, `approval_flow.go`), not on a signal: the tasks engine this ships on
  replays a workflow per task and does not deliver signals into the replay, so a signal could never
  carry the decision. The activity re-reads the row and recomputes the digest from the step the
  workflow is parked on; a row altered since the request (digest, policy version, target) fails the
  run closed. Denial and expiry end the run FAILED; the effect behind the step never runs. A parked
  run holds no worker goroutine and survives a restart: request, expiry and decision are rows.
- **A request is bound to** the operation, the actor (the run's own identity: its person, else its
  flow's person), the org, the target (`flows/<flow>/runs/<run>/steps/<step>`), the parameters (the
  step's input and every step after it, which is the effect being approved), the expiry
  (`ttl_seconds`, default 1 day, at most 7) and `approvalPolicyVersion`. The approver is shown a
  sha256 of the canonical JSON of those and must present it back.
- **Who decides** (`approverFor`, the one place): a PERSON as the identity boundary attested it
  (`principal.Minted`: `Kind == Person`, `Stable`, no `Agent` (delegated run token), no `Act` (support
  session); `IsApp` refuses an application) who is an admin of THIS org (`principal.IsOrgAdmin`).
  A step's `approver` narrows that to one person, who must still be an org admin. Platform authority
  (`principal.Super`) is NOT enough: operating in a customer's org is not that org's approval. The
  requester is never the approver: not the run's person, not who pressed Run (`FlowRun.Actor`), not
  the flow's person, not the request's actor, whatever their admin bit. No attested principal, no
  decision (the rule fails closed).
- **One guarded update** decides (`DecideApproval`): `status='pending' AND expires_at>now AND
  policy_version=<current> AND params_digest=<presented>`. First decision wins; every later one is 409.
  Raising `approvalPolicyVersion` voids every open request.
- **The wire**: `?approval=<id>&digest=<sha256>[&decision=deny]`; none presented answers an
  authorized caller 428 with the request (the only way to learn the id and digest, so no extra
  route). 403 requester/app/delegate, 404 an ordinary member or another org's run, 409 wrong id,
  digest, policy or already decided, 410 expired. The body stays an arbitrary JSON note
  (`payload` in the step's output beside `approved`, `by`, `approval`).
- **Direct invocation** (`core.wait_for_approval` through MCP/tools) refuses: there is no run, requester
  or approver to decide. It used to answer `{"approved": true}`.

Not covered: approvals are per step of a run, not a reusable grant; the `hanzo` CLI/console do not yet
render the 428 card; who counts as an org admin is IAM's `X-User-IsOrgAdmin`, minted by the boundary.
