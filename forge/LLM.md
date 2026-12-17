# LLM.md — forge

The deployment's client for its Factory (the forge). Cross-cutting rules stay in the root LLM.md.

## Identity: Hanzo IAM, and nothing else

The forge credential is this deployment's own IAM identity. `Source.Client` (`source.go`, `iam_source.go`):

1. Exchanges the pod's projected ServiceAccount assertion (`HANZO_SA_TOKEN`) at IAM (`HANZO_IAM_URL`, RFC 7523 `jwt-bearer`) asking `scope=forge.Scope`, `write:repository write:organization write:issue read:user`, with `resource=` the forge's origin (`forge.Resource`, `https://git.hanzo.ai` in production; RFC 8707), which IAM writes as the token's `aud`.
   `secret.WorkloadToken` refuses a token IAM did not grant every scope asked (`secret.ErrScope`): IAM strips a scope its application does not declare, and a token left with no forge scope is read by the forge as unscoped.
2. Asks `GET /v1/identity-authority` with that bearer and requires `{"authority":"hanzo-iam","issuer":…}` with the issuer trusted against `HANZO_IAM_ISSUER`. That is the whole admission. 401/403 is `ErrCredentialRejected`; any other non-200, another authority or another issuer is an error.
3. Holds the client for `min(5m, expiry − 30s)`; `Invalidate` drops it after a 401.

There is no stored forge token, no KMS read of a credential, no environment token, no auth mode, no fallback when the forge does not answer as IAM, and no `/v1/user` probe. KMS is read for the host key pin (`HostKeyRef`) alone, non-fatally. No projected assertion is `ErrNoIdentity` (a local or dev Cloud): the runner queue (`apps/platform`) and the visibility audit (`apps/projects`) say so once at info.

Every request presents `Authorization: Bearer <jwt>`, git transport the same JWT as the Basic password. A refusal is the forge's 403/404 on the call itself.

## What the forge makes of the token

The token is an application token: `type: application`, `sub: admin/hanzo-cloud` (the application's id), `owner: hanzo` (its organization, the `IAM_WORKLOADS` org of `hanzo:cloud`), `scope` as asked and declared, `aud` the forge. The forge resolves it to the bot account linked to that subject (hanzo-inc/git #45; its migration links the account this deployment already acts as, with its team grants backfilled) and takes its authority from the token's scope and that account's team grants, organization by organization. No program is a site administrator: IAM refuses every machine grant to an application of the reserved `admin` org (`publicTokenEndpointForbidden`), so no application token has `owner: admin`. Nothing here asks for `all` or an `:admin` scope.

## What IAM must declare (universe, not here; no IAM code change)

`charts/app/values/hanzo/iam-provision.yaml`, application `cloud` (`hanzo-cloud`, org `hanzo`; `IAM_WORKLOADS` unchanged) declares `scopes:` `write:repository`, `write:organization`, `write:issue`, `read:user`, plus `openid profile email offline_access`, which its browser and device sign-ins ask (a declared list is the application's ceiling for every grant). Undeclared, IAM strips the forge scopes and this client refuses the token, so the declaration ships before this client. The build reader's application declares `read:repository`, `read:package` (below).

## What stops working without site administrator

These calls need a site administrator and the forge refuses them to this client:

- `Client.As` (Sudo), which every user-facing call makes (`forge.go`, `doc.go`). Sudo acts as a person; under IAM the person's own token is that, through a token exchange with `aud` the forge, which removes Sudo and the email-to-login mapping (`login.go` `Caller`) together.
- `/admin/actions/jobs` and `/admin/actions/runners` (`runner.go`; the runner queue, `apps/ci`, `apps/git` actions). The organization's own `/orgs/{org}/actions/...` endpoints are what a team grant reaches.
- `/admin/users` (`member.go` `Provision`, `Enroll`, `Account`), which make and find accounts by a `login_name` binding with a throwaway password. Accounts are IAM's: the forge makes a person's on their first sign-in and links it to their subject. Callers: `apps/git/link.go`, `apps/git/workspace.go`, `apps/task/source.go`.

## Team grants (follow-up)

The bot's authority in an organization is a team grant. An organization this client creates (`repo.go` `EnsureOrg`, `EnsurePrivateOrg`, `CreateOrg`) has the bot as its owner, the forge's rule for a creator. The other platform bots, the build reader above all, are granted at that same moment: after the read-back, a read team (`member.go` `teamNamed`) and the reader bot as its member. That is two calls plus knowing the reader bot's login, which the forge derives from its subject (`<appName>`, or a suffixed name when taken); a grant keyed on the IAM subject would remove the name lookup. Not done here.

## Builds (`apps/platform`)

An estate build's `factory-identity` init container runs `cloud secret token --out /run/hanzo/factory/token --scope "read:repository read:package" --resource <forge origin>` (`factory_identity.go` `buildScope`, `tokenCommand`), so the solve holds a short-lived JWT for the forge that may clone and read packages and nothing else. `read:package` is used: the same token is the solve's `REGISTRY_TOKEN` for the forge's registry. A token carrying exactly those scopes is also confined to reads on this deployment's own surfaces (`sdk/repo_scope.go`). It needs, in universe: a ServiceAccount in `hanzo-build` named by `CLOUD_FACTORY_BUILD_SA` and mapped in `IAM_WORKLOADS` to `hanzo`; the application `hanzo-<sa>` with grants `client_credentials` and `urn:ietf:params:oauth:grant-type:jwt-bearer` and `scopes: [read:repository, read:package]`; `CLOUD_FACTORY_TOKEN_IMAGE` pinned by digest to a `cmd/mint` index that knows `--scope` and `--resource`; and, on the forge, a read team grant to its bot in each organization it clones from. No forge-side role is asked for: a 401/403 from the forge is the answer.

This lane is the one `CLOUD_FACTORY_BUILD_AUTH=iam` selects, as universe sets it for production (the chart and the LAN fleet). Any other value still hands the solve the `forge-token` / `forge-registry-token` Secrets (`apps/platform/k8s.go` `forgeTokenSecret`, `registryTokenSecret`), which universe no longer declares; that lane goes with the one build job template (`buildJobSpec`).

## Tests

`sdk/forgetest` stands a forge and its IAM up on one loopback server: it mints `forgetest.Token` for the projected assertion it writes, grants the scope asked, and answers `/v1/identity-authority`; every other request reaches the test's handler. Tests point `CLOUD_FACTORY_HOST` (or a `Source.Host`) at it and assert `forgetest.Bearer`.
