# LLM.md — apps/deploy

Guidance for apps/deploy. Moved from the root LLM.md; cross-cutting rules stay in the root.

## CD keeps apps and releases in SQL (`/v1/cd`)

An app is a set of Kubernetes objects in one namespace. A release is that whole set under a
number that only rises. Both are rows in the platform's SQL (`store.go`: `deploy_apps`,
`deploy_releases`; app `cd` in `manifest/sql.go`). No git tree, file or custom resource says
what should run.

- `POST /v1/cd/applications/{name}/adopt` records live objects as release 1 and the app's probes.
- `POST …/releases` takes images by container (pinned by digest), whole objects, or both, and
  merges them into the newest release (`releases.go`).
- `GET …/releases` is the history. `POST …/sync` with `{"revision": "n"}` is the rollback: a new
  release of what release n declared.
- Every write is SuperAdmin.

Any replica takes a write: a pending row, then a bus wake (`deploy.reconcile.trigger`). One
replica, the holder of the `deploy:gitops-reconcile` lease, does the work (`engine.go`), and
passes over every app each five minutes in case a wake was lost. `startEngine` runs from `Use`
only, so a test that mounts the routes starts no leader.

A roll (`roll.go`):

1. `admit` refuses a Secret, an object outside the app's namespace, one another app or controller
   owns, an image with no digest, and a workload that selects another live workload's pods.
2. Every object is sent as a dry run. One refusal and nothing is written.
3. Services, config and the rest are written, then workloads one at a time, each healthy before
   the next.
4. The app's probes are asked throughout and for 30 s after. Four misses in a row, an unhealthy
   workload or 15 minutes (counted from the row, so a new leader does not restart it) fails the
   release.
5. A failed release writes the current one back and records why.

Between releases the leader reapplies the current one, which undoes hand edits, unless a
workload carries the annotation `hanzo.ai/hold`. CD deletes nothing: an object dropped from a
release stays in the cluster. It acts as the account
`system:serviceaccount:hanzo-cd:hanzocd-application-controller`, whose RBAC is in universe.

`GET /v1/cd/applications` answers for the caller. A tenant reads its own `hanzo.ai/v1` App CRs and
sites; a platform SuperAdmin also reads the apps above (`TestApplicationsDoesNotWidenForATenant`).
`GET /v1/cd` is the platform view of the same rows.

Tests: `go test ./apps/deploy`, and on Postgres `scripts/postgres.sh go test -race ./apps/deploy`.

## What is live, and what ran for a ref

- `GET /v1/ci/runs/{owner}/{repo}?ref=` (`apps/ci/ref.go`): the ref (branch, tag, sha;
  empty = default branch) is resolved to a commit, then every Actions run on that commit
  is read live from Hanzo Factory (`factory.Client.Runs`, `Jobs`, in `factory/actions.go`) with
  jobs and steps. Factory tags are not on GitHub, so this is the only place a tag's CI is
  visible. The answer's `state` is the one word for "is this ref green?": `failed` when
  any job or run in the latest attempt of any workflow (grouped by workflow and ref;
  highest run number, then attempt, wins) has a conclusion other than success or skipped;
  else `running` for any `in_progress`, else `queued` for any `queued`/`waiting`, else
  `passed`; `none` when nothing ran. A completed run with no conclusion is `failed`:
  green has to be proven. Each job carries `runner`, Hanzo Factory's `runner_name`, empty
  until a runner takes it. Scope is `factory.Org(owner)` == the caller's org (SuperAdmin
  reads any), refused 403 before Hanzo Factory is asked; the read is the machine client, so the gate is the closed
  namespace table, not Hanzo Factory ACL. `/v1/ci/runs` itself is still the hanzo.ai/ci board
  snapshot (no jobs, no ref filter).

## A rollback is a sync to an earlier revision (#432)

There is no rollback address. The application's sync takes an optional body
`{"revision": "..."}`; empty syncs to what is declared, anything else is the rollback and must
come from the application's own history. Every kind resolves through `resolve.go`:

- CD app: a release number. SuperAdmin only.
- App CR: no history, so a revision is 409.
- Site, `site-<slug>` (sites.go): the caller's org's sites, read for the caller from the
  projects app over the plane (`projects_site_apps`, `projects_site_rollback`). A site
  only syncs to a revision: one of the releases its live deployments were kept as
  (apps/projects record.go), which it then serves again. A validated member of the site's
  org may roll it back (the projects app already lets them publish it and activate its
  releases); a SuperAdmin acting in the org may too. The `site-` prefix exists because site
  slugs and CD app names collide (`hanzo-studio` is both).

A key limit's `deploy` kind names the writes (sdk/grant.go): `deploy:rollback` for a sync
with a revision, `deploy:sync` for one without. `product:deploy,deploy:rollback` is the
least a key can hold and still undo a bad site deploy: this console's reads and the
rollback, no other capability (the boundary refuses `/v1/project`, so no new deploy).

