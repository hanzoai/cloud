# LLM.md — forge

The deployment's client for its Factory (the forge). Cross-cutting rules stay in the root LLM.md.

## Identity: Hanzo IAM, and nothing else

The forge credential is this deployment's own IAM identity. `Source.Client` (`source.go`, `iam_source.go`):

1. Exchanges the pod's projected ServiceAccount assertion (`HANZO_SA_TOKEN`) at IAM (`HANZO_IAM_URL`, RFC 7523 `jwt-bearer`) asking `scope=forge.Scope`:
   `write:admin write:organization write:repository write:issue read:user`.
   `secret.WorkloadToken` refuses a token IAM did not grant every scope asked (`secret.ErrScope`): IAM drops a scope its application does not declare, and a token left with no forge scope is read by the forge as unscoped.
2. Asks `GET /v1/identity-authority` with that bearer and requires `{"authority":"hanzo-iam","issuer":…}` with the issuer trusted against `HANZO_IAM_ISSUER`. 401/403 is `ErrCredentialRejected`; any other non-200, another authority or another issuer is an error.
3. Holds the client for `min(5m, expiry − 30s)`; `Invalidate` drops it after a 401.

There is no stored forge token, no KMS read of a credential, no environment token, no auth mode, no fallback when the forge does not answer as IAM, and no `/v1/user` admission probe. KMS is read for the host key pin (`HostKeyRef`) alone, non-fatally. No projected assertion is `ErrNoIdentity` (a local or dev Cloud): the runner queue (`apps/platform`) and the visibility audit (`apps/projects`) say so once at info.

Every request presents `Authorization: Bearer <jwt>`, git transport the same JWT as the Basic password. What it may do is the forge's to enforce: token scope ∩ account ceiling (`write:admin` only for a site administrator) ∩ resource permission. `Sudo` requires the account to be a site administrator.

## What the forge makes of the token (hanzo-inc/git #45)

The forge resolves an application token (`type: application`, `sub: <appOwner>/<appName>`) to a bot account it makes on first sight, named `<appName>` (or `<appName>-<4 hex>` when taken), and reads every bit of authority from the token: its forge scopes (none ⇒ `write:repository,write:package`), and site administrator iff `owner == "admin"` and the scope names `all`, `read:admin` or `write:admin`. There is no account to seed and no `login_name` binding.

This client needs site administrator: every user-facing call is Sudo (`forge.go`), and runners, jobs and `/admin/users` are `write:admin`. Under #45 its token must therefore carry `owner == "admin"`. That is not cloud's SuperAdmin rule (`sdk/auth_identity.go` `sudo`): there the predicate is the person's home org, and a machine is never one.

## What must change outside this repo, in order

1. **Before this change ships (universe, no IAM code).** The application `hanzo-cloud` (org `hanzo`, `app: cloud` in `charts/app/values/hanzo/iam-provision.yaml`) declares `scopes:`: the five in `Scope`, plus `openid profile email offline_access`, which its browser and device sign-ins ask (a declared list is the application's ceiling for every grant). IAM supports this today (`pkg/provision` `App.Scopes`, `internal/oidc/forgescope.go` `machineScope`). Without it IAM drops every forge scope and `secret.WorkloadToken` refuses the token (`ErrScope`). A forge before #45 resolves `admin/hanzo-cloud` by `login_name` to its site-admin account, so this change works there.
2. **Before #45 ships (IAM code, then universe).** A machine token's `owner` is its application's `Organization` (`internal/oidc/jwt.go` `Signer.Sign`), and `publicTokenEndpointForbidden` refuses every public grant, the `jwt-bearer` workload grant included, to an application whose organization is reserved (`admin`). No IAM release mints a token #45 reads as site administrator. The IAM change: admit the workload grant (not `client_credentials`, not `password`) for an `admin`-org application when `IAM_WORKLOADS` names that exact ServiceAccount with org `admin` and the application declares `jwt-bearer` and `scopes`. It lifts an invariant IAM states on purpose; it is a CTO decision. Then universe maps one ServiceAccount to `admin` in `IAM_WORKLOADS`; the client id IAM derives is `admin-<sa>`, a new registration in org `admin` (the existing `hanzo-cloud` serves org `hanzo`), with grants `client_credentials` + `urn:ietf:params:oauth:grant-type:jwt-bearer` and `scopes:` the five in `Scope`. A pod mounts only its own ServiceAccount's token: mapping `hanzo:cloud` itself to `admin` moves every token the cloud pod mints into org `admin`, and one that names no scope (the KMS boot login) carries every declared scope, `write:admin` with it, so #45 reads it as site administrator too. A dedicated forge ServiceAccount needs the cloud pod to request that account's token (TokenRequest), which this client does not do today.
3. **#45.** Its migration 349 deletes the account the stored token and `login_name` named, and the forge then answers 403 to every Sudo and `write:admin` call from a token whose `owner` is not `admin` (`ErrCredentialRejected`).

## Builds (`apps/platform`)

An estate build's `factory-identity` init container runs `cloud secret token --out /run/hanzo/factory/token --scope "read:repository read:package"` (`factory_identity.go` `buildScope`), so the solve holds a short-lived JWT that may clone and read packages and nothing else; a token carrying exactly those scopes is also confined to reads on this deployment's own surfaces (`sdk/repo_scope.go`). It needs, in universe: a ServiceAccount in `hanzo-build` named by `CLOUD_FACTORY_BUILD_SA` and mapped in `IAM_WORKLOADS`; the application `<org>-<sa>` with grants `client_credentials` and `jwt-bearer` and `scopes: [read:repository, read:package]`; and `CLOUD_FACTORY_TOKEN_IMAGE` pinned by digest to a `cmd/mint` index that knows `--scope`.

The build token stays out of the `admin` org. The solve runs tenant code, and a token with `owner == "admin"` and `read:admin` is, to #45, a site administrator that reads every private repository on the forge; `read:admin` also takes it out of `repo_scope` confinement. Reading another org's private source is that org's grant to the build bot (forge team read access, given by the site-admin client), not site administrator on the build.

This lane is the one `CLOUD_FACTORY_BUILD_AUTH=iam` selects, as universe sets it for production (the chart and the LAN fleet). Any other value still hands the solve the `forge-token` / `forge-registry-token` Secrets (`apps/platform/k8s.go` `forgeTokenSecret`, `registryTokenSecret`), which universe no longer declares; that lane goes with the one build job template (`buildJobSpec`).

## Still not IAM-native

- `member.go` `Provision` / `Enroll` / `Account` make and find forge accounts through `/admin/users` with a `login_name` binding (and a seat marker) and a throwaway password. #45 resolves people by their IAM link alone, so an account made here is one no sign-in reaches. Callers: `apps/git/link.go`, `apps/git/workspace.go`, `apps/task/source.go`.
- `login.go` `Caller` maps a person to a forge login by verified email, and user-facing calls Sudo as that login with the site-admin token. Presenting the person's own IAM token (RFC 8693 exchange, `aud` the forge) removes Sudo, the email mapping and most of the site-admin need.

## Tests

`sdk/forgetest` stands a forge and its IAM up on one loopback server: it mints `forgetest.Token` for the projected assertion it writes, grants the scope asked, and answers `/v1/identity-authority`; every other request reaches the test's handler. Tests point `CLOUD_FACTORY_HOST` (or a `Source.Host`) at it and assert `forgetest.Bearer`.
