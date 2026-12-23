# LLM.md — apps/compute

Guidance for apps/compute. Moved from the root LLM.md; cross-cutting rules stay in the root.

## Ownership and runtime

Cloud mounts Compute in process. The native backend owns tenant records and
uses the DigitalOcean driver for live resources. The provider registry stores
org-scoped account metadata and KMS references. Check the configured backend
and the operation's driver before promising support for an account.

The legacy HTTP adapter and SQLite importer refer to a former service named
Visor. They are unrelated to the gVisor-derived container runtime. Preserve
`COMPUTE_BACKEND=visor`, the legacy URL fallback and v1 source labels until
their readers migrate. The helper in `fleet/managed.go` can mint credentials over HTTP.
Verify its callers separately before removing the legacy settings.

## Inventory

Keep tenant scope on every query. Managed and attached clusters share a
display, but detaching a cluster and destroying one have different effects.
Expose failed dependencies in `degraded`. An empty result from an unavailable
source cannot establish that no machines exist.

The legacy nodes endpoint returns a bare object containing `nodes`. Decoding
an old envelope into `legacyNodesResponse` leaves a nil slice. Preserve the
distinction from a valid empty array. See `TestK8sNodesRefusesTheOldEnvelope`
and `TestMachinesDropDOKSNodesOnSkew`.

## Machine relay

Native ComputerAction currently returns 503. The rollback adapter translates
the old HTTP service's 404/405 to 503. A future relay must validate the tenant,
machine binding and approval before contacting hanzod.

1. Resolve the machine by `(owner, name)` from the validated principal's org;
   an id owned by another tenant is the same 404 as a missing machine. Refuse
   with 409 when the machine has no bound agent / no local hanzod.
2. Open the existing ZeroTier/fabric path to that machine's local hanzod
   (`127.0.0.1:3690`) and forward the body plus the approval header to
   `POST /v1/computer` (no action in the path) or `/v1/computer/{action}`.
3. Answer with hanzod's **status, Content-Type and body bytes verbatim**.
   Re-check the read/act split and reject an act without approval (defence in
   depth). Audit `(org, machine, action, decision, status)` but **never** log
   args, screen pixels, typed text or credentials. Map tunnel failure to 502
   and a machine timeout to 504.
4. Keep the read/act vocabulary in step with hanzod v0.5.2. Cloud's copy is
   `computerReadActions` in computer.go; everything not in that set — including
   an unknown action — requires approval evidence.

## Fleet reservations hold a device, by its id

A reservation (`/v1/compute/fleet/reservations`) and a job's target (`gpu`) name a machine by the id the
device registry issued it (`dev_…`), never by what its owner calls it: a name is display and two machines
may carry one. `deviceOf` asks the registry for exactly one device of the org and refuses (400) anything
else, a registry that cannot answer is 503, and nothing falls back to a name. Only the device's owner may
hold it, or an org admin for a machine of the org's fleet (`mayReserve`); a person's private machine is
theirs alone, an org admin's included. The workflow gate reads the same id off a queue
(`queue:dev_….p2`, `gpu:dev_…`); a worker claiming the shared lane claims under its device id once linked,
which its token's owner must own (403 otherwise); a worker with no id is an unlinked machine and nothing
holds it. A reservation check that errors refuses targeted work (503); only an app that is not part of the deployment
lets it through.
