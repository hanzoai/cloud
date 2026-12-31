# Hanzo Cloud

[![Open in Hanzo](https://hanzo.app/badges/open-in-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/cloud&ref=main&action=open) [![Edit with Hanzo](https://hanzo.app/badges/edit-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/cloud&ref=main&action=edit) [![Deploy with Hanzo](https://hanzo.app/badges/deploy-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/cloud&ref=main&action=deploy)

The open-source Hanzo Cloud — a thin light-host Pure Native Binary PQ ZAP router (`/cloud`, ~7 MB compressed)
composing isolated per-app plugins ([HIP-0106](https://git.hanzo.ai/hanzoai/hips/src/branch/main/HIPs/hip-0106-hanzo-plugin-contract.md))
over one `/v1` origin (HTTP + `/v1/ws` native binary WebSocket + Pure-PQ binary ZAP `0x82`/`0x83`/`0x84` over TLS 1.3 `ML-KEM-1024` + `ML-DSA-65`):
embedded IAM, KMS, AI (`hanzoai/ai`), Base, S3, PubSub, Events,
Flags, Agents, Flow, Knowledge, Search, Code, Billing, Commerce, Audit, and Observability.

- **Slim layered image (~105 MB, ~3–5s pull):** Shared-core multi-call `/core` binary (1× Go runtime/SDK/SQLite — zero 139× duplication) with per-app symlinks (`/<app> -> core`) for 100% OS process isolation, `/cloud` in its own top layer, and progressive **on-demand** digest-verified downloads (`plugins.lock` cached in `/var/lib/cloud/plugins`) for specialty lazy plugins. Air-gapped deployments can use `:full` (`FLEET=full`).
- **Local loop:** `make up` runs this checkout as native loopback binaries with no VM and no Docker.

> **Full local / air-gapped stack:** Pair this server with [`hanzoai/engine`](https://github.com/hanzoai/engine) (`:1234`, local open-weight LLM serving + offline `/ui` chat) and optional [`hanzoai/iam`](https://github.com/hanzoai/iam) (`:8000`, OIDC / JWKS). Step-by-step instructions and air-gapped bundle staging live in the **[Self-Hosting & Air-Gapped Guide](https://docs.hanzo.ai/docs/self-hosting)**.

## Getting started

```bash
make setup    # tools, Go version, sign-in
make up       # this checkout on http://127.0.0.1:8080, devnet, embedded SQLite
make test     # tests, license and egress gates
make status   # is it running and answering
make down     # stop it; data in .dev/ is kept
```

`make` lists every target. `make up NETWORK=testnet` runs as testnet; `make up`
refuses mainnet. `make devnet`, `make testnet` and `make mainnet` are read-only:
networks are deployed from the production overlay, not from this repository.

### Image and local VM runtime

`make local-image` builds this checkout as an OCI image layout, which
`hanzo cloud up --local` loads into the CLI's native `hanzo-vm` microVM (see
[TROUBLESHOOTING.md](TROUBLESHOOTING.md)). The CLI does not set `CLOUD_NETWORK`
on that pod, so it runs with the mainnet setting; use `make up` for devnet.

## Local configuration

`make up` reads `.env` (gitignored) when it exists. The server it starts gets only the
variables listed in `RUN_ENV` in the `Makefile`; name any other in `PASS_ENV="A B"`.

1. **AI inference**: `AI_BASE_URL` names a local engine (default
   `http://127.0.0.1:1234/v1`), or `HANZO_API_KEY` (from <https://platform.hanzo.ai>, handed to the server only as `CLOUD_AI_API_KEY`)
   uses Hanzo's API. Without either, the copy calls nothing off your machine. A
   provider's own key reaches the server only through `PASS_ENV`.
2. **Social sign-in** (optional): `GITHUB_CLIENT_ID` / `GITHUB_CLIENT_SECRET` or
   `GOOGLE_CLIENT_ID` / `GOOGLE_CLIENT_SECRET`.
3. **Hanzo engineers** with `local-dev` KMS read grants: `make env` writes `.env`
   (mode 0600).

## Run locally

`make up` needs Go (the version in `go.mod`, 1.27.5), `openssl` and `curl`. It builds
`./bin/cloud` and the plugins of the core profile (`manifest/profile`), writes random keys to `.dev/*.key`
(mode 0600, gitignored) the first time, and serves <http://127.0.0.1:8080> with its
data in `.dev/data`. `make logs` follows it; `make down` stops it. No make target
reaches a Kubernetes cluster: `KUBECONFIG` is `/dev/null`.

Stores are encrypted at rest with SQLCipher via the pure-Go SQLite backend.
`Makefile` defaults to `CGO_ENABLED=0` so `make up` works out of the box with
no external C dependencies. Keep `.dev/master.key`: the stores open only with
the key that created them. `CLOUD_DEV_UNENCRYPTED=1` runs without a key and
says so on every boot.

Start it with `make up`. A bare `./cloud` reads an unset `CLOUD_NETWORK` as mainnet.

Check it:

```bash
curl 127.0.0.1:8080/healthz
curl 127.0.0.1:8080/v1/health
curl 127.0.0.1:8080/v1/base/health
curl 127.0.0.1:8080/v1                  # the capabilities this process serves
curl 127.0.0.1:8080/v1/openapi.json     # every route this process serves
```

### Sign in

Sign-up needs a code sent to the address. `IAM_DEV_EMAIL_OTP=1` writes the code to
the log instead of mailing it. It works only on a local copy (`CLOUD_ENV=local`).

```bash
make down; IAM_DEV_EMAIL_OTP=1 make up

# 1. ask for a code
curl -X POST http://127.0.0.1:8080/v1/iam/verification-codes \
  -d type=email -d dest=you@example.com -d applicationId=admin/hanzo-app
# 2. read it: the "body" field of the last line
grep 'iam dev OTP' .dev/cloud.log | tail -1
# 3. sign up
curl -X POST http://127.0.0.1:8080/v1/iam/signup -H 'content-type: application/json' \
  -d '{"application":"hanzo-app","organization":"hanzo","email":"you@example.com","password":"<password>","code":"<code>"}'
# 4. sign in; the session cookie lands in .dev/cookies
curl -c .dev/cookies -X POST http://127.0.0.1:8080/v1/iam/login -H 'content-type: application/json' \
  -d '{"application":"hanzo-app","organization":"hanzo","username":"you@example.com","password":"<password>","type":"login"}'
```

**An access token**, by the OAuth authorization-code flow with PKCE (application
`hanzo-app`, which has no secret):

```bash
verifier=$(openssl rand -hex 32)
challenge=$(printf %s "$verifier" | openssl dgst -sha256 -binary | openssl base64 -A | tr '+/' '-_' | tr -d '=')
code=$(curl -s -X POST http://127.0.0.1:8080/v1/iam/login -H 'content-type: application/json' \
  -d '{"application":"hanzo-app","organization":"hanzo","username":"you@example.com","password":"<password>","type":"code","clientId":"hanzo-app","redirectUri":"http://127.0.0.1/callback","codeChallenge":"'"$challenge"'","codeChallengeMethod":"S256"}' \
  | sed 's/.*"data":"\([^"]*\)".*/\1/')
TOKEN=$(curl -s -X POST http://127.0.0.1:8080/v1/iam/oauth/token \
  -d grant_type=authorization_code -d client_id=hanzo-app -d code="$code" \
  -d code_verifier="$verifier" -d redirect_uri=http://127.0.0.1/callback \
  | sed 's/.*"access_token":"\([^"]*\)".*/\1/')
```

**The first admin** is made once, with the token in the file
`find .dev/data -name setup-token` names: `POST /v1/iam/setup` with `token`,
`username`, `email` and `password` answers 201 and a `totpSecret`. An admin signs in
in two calls; the code comes from an authenticator app holding that secret, or from
`oathtool --totp -b <totpSecret>`:

```bash
curl -c .dev/admin -X POST http://127.0.0.1:8080/v1/iam/login -H 'content-type: application/json' \
  -d '{"application":"hanzo-admin","organization":"admin","username":"<username>","password":"<password>","type":"login"}'
curl -b .dev/admin -c .dev/admin -X POST http://127.0.0.1:8080/v1/iam/login -H 'content-type: application/json' \
  -d '{"type":"login","mfaType":"app","passcode":"<code>"}'
```

Use `127.0.0.1`, not `localhost`: the copy names itself by that address.

### Listeners

| env | default | serves |
|---|---|---|
| `CLOUD_LISTEN`, else `PORT` | `:8080`, every interface | HTTP API, `/v1/ws` native binary WebSocket, and console; `make up` sets `UP_LISTEN` (`127.0.0.1:8080`) |
| `CLOUD_ZAP_LISTEN` | `127.0.0.1:9653` | Pure Native Binary PQ ZAP (`0x82`/`0x83`/`0x84`, TLS 1.3 `ML-KEM-1024` + `ML-DSA-65`; legacy `zap-http*://`, `zap-stream/1`, and NIST P-256 rejected fail-closed) |

The copy `make up` starts serves `/healthz` on `UP_LISTEN`. A second copy needs its
own checkout and its own two addresses:

```bash
make up UP_LISTEN=127.0.0.1:18080 UP_ZAP_LISTEN=127.0.0.1:19653
```

### Embedded IAM, AI & KMS (OSS vs Production)

`hanzoai/cloud` ships **embedded IAM** (`plugin/iam`), **embedded KMS** (`plugin/kms`), and **AI gateway** (`plugin/ai` / `github.com/hanzoai/ai`) out of the box:

- **IAM**: password sign-in works on the copy `make up` starts. `IAM_DEV_EMAIL_OTP=1` also prints 6-digit email codes to the log (no Twilio/SMTP). Set `GITHUB_CLIENT_ID`/`GITHUB_CLIENT_SECRET` or `GOOGLE_CLIENT_ID`/`GOOGLE_CLIENT_SECRET` for social sign-in, or point `CLOUD_IAM_ISSUER` at an external [`hanzoai/iam`](https://github.com/hanzoai/iam) instance.
- **AI**: set `AI_BASE_URL` to a local `hanzo-engine` / `hanzod` (`:1234` HTTP + `/v1/ws` binary WS, or `:36901` Pure-PQ binary ZAP via `CLOUD_AI_ZAP_ADDR=zap+native+pq://...`) or `HANZO_API_KEY` for Hanzo's API. Private production inference services (`kai`, `enso`, `zen`) and commercial subsystems live in the production overlay on top of the exact same `/cloud` light host.
- **External IAM (optional):** If you prefer running standalone `hanzoai/iam` on `:8000`:

```bash
# in a checkout of github.com/hanzoai/iam (generate dev signing key + seed once, then serve on :8000)
mkdir -p .dev/keys && openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out .dev/keys/cert-dev
printf '{"organizations":[{"owner":"admin","name":"hanzo"}],"certs":[{"owner":"admin","name":"cert-dev","cryptoAlgorithm":"RS256"}],"applications":[{"owner":"admin","name":"hanzo-dev","clientId":"hanzo-dev","organization":"hanzo","enablePassword":true}]}\n' > .dev/init_data.json
IAM_DEV_HOST_RELATIVE=1 IAM_SIGNING_KEYS=.dev/keys \
  go run . serve --http http://127.0.0.1:8000 --zap 127.0.0.1:19653 --init-data .dev/init_data.json
```

`/v1/kms` refuses a request without a token. [Sign in](#sign-in) says how to
get `$TOKEN`; the organisation is the token's
`owner` claim, and no path names it:

```bash
curl -i http://127.0.0.1:8080/v1/kms/secrets                                    # refused: no token
curl -i -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/v1/kms/secrets  # 200: the secret names
```

The names open to an admin of your own organisation. In a platform organisation,
and for any secret's value, it takes a SuperAdmin or a declared grant.

To accept tokens from another IAM instead, set `CLOUD_IAM_ISSUER` to its issuer
URL. Secrets are sealed under the master key in `.dev/data/orgs/<org>/kms.db`.

### The hanzo CLI

`hanzo network use local` points the [hanzo CLI](https://github.com/hanzoai/cli)
at `http://localhost:3690`, and `make up UP_LISTEN=127.0.0.1:3690` serves there.
The CLI still does not reach it: on a loopback network it starts a separate
`host` binary that this repository does not build, and stops with
`no local cloud host` ([#4](https://github.com/hanzoai/cloud/issues/4)). Call the
HTTP API directly until then.

## The local apps

These apps run entirely on the embedded store. They are real implementations,
not proxies to a cluster — the same addresses the hosted product serves, backed
by local SQLite.

| | |
|---|---|
| `/v1/base` | collections of JSON documents — the local store, and so also the local key/value and the local SQL |
| `/v1/tasks` | durable queue with lease/ack |
| `/v1/functions` | function registry and runner *(staged — see below)* |

There is deliberately no `/v1/kv` and no `/v1/sql`. Base is already both: a
document under a collection is the key/value store, and it is SQLite underneath.
Two more doors onto one room would be two more names to keep in agreement.

`/v1/kms` is here too, serving from an embedded `luxdao/kms` — secrets belong in
KMS locally exactly as they do in production, never in an env file. Its secret
routes need a Hanzo IAM token; see [IAM and KMS](#embedded-iam-ai--kms-oss-vs-production).

Every operation is a **typed op**, which is why they need no separate
integration work: one declaration projects into the OpenAPI document, the MCP
tool surface, the CLI and the generated SDKs at once. An untyped route gets none
of those, which is the whole reason not to write one.

### MCP

`/mcp` speaks JSON-RPC 2.0 and exposes every typed op as a tool. It is built
from the same registry as the REST routes, so a tool cannot drift from the
endpoint it calls.

```bash
curl -X POST localhost:8080/mcp \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

### Namespaces

A request carrying a validated identity operates in that identity's org. `make up`
binds loopback only; put Hanzo IAM in front of a server before it listens anywhere
else.

### Functions is staged

`/v1/functions` executes code — it writes a function body to a temp file and runs
it with `node`, `python3` or `bash`. It is linked into every build but mounts
only when named, so it can never appear on a surface nobody asked for it on:

```bash
CLOUD_ENABLE_STAGED=functions   # not in the core profile make up runs
```

`iam` and `ingress` are staged the same way, for their own reasons.

## Plugins

Plugins mount from a manifest at `CLOUD_PLUGINS` and load **lazily** — the routes
exist from boot, but a plugin is built on the first request to its prefix, so a
manifest of twenty services costs nothing until they are used. `/v1/plugins`
reports which ones have actually loaded.

## Configuration

| flag | env | default | meaning |
|---|---|---|---|
| `-data-dir` | `CLOUD_DATA_DIR` | `/var/lib/cloud` | data root |
| `-listen` | `CLOUD_LISTEN` / `PORT` | `:8080` | HTTP listener |
| `-enable` | `CLOUD_ENABLE` | *(empty = all)* | subsystem allowlist |
| — | `CLOUD_ENABLE_STAGED` | — | additionally enable staged subsystems |
| — | `CLOUD_KMS_MASTER_KEY_REF` | — | base64 of 32 bytes |
| `-brand` | `CLOUD_BRAND` | `hanzo` | white-label brand |
| `-domain` | `CLOUD_DOMAIN` | `localhost:8080` | host named in the OpenAPI document |
| `-iam-issuer` | `CLOUD_IAM_ISSUER` | `http://127.0.0.1:8000` | Hanzo IAM issuer (JWKS source) |

Subsystems that talk to a service beside the binary default to this machine and
fail closed when it is not there:

| subsystem | env | default |
|---|---|---|
| `/v1/s3` | `S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY` | `127.0.0.1:9000` (a local [Hanzo S3](https://git.hanzo.ai/hanzoai/s3), or Pure-PQ ZAP `:18902` / `:18901` on `.zt`) |
| `/v1/edge/dns` | `HANZO_DNS_URL` | `http://127.0.0.1:8443` (`hanzo-dns` `.zt` + RNS discovery) |
| `/v1/exec` | `CODE_EXEC_UPSTREAM`, `CODE_EXEC_API_KEY` | `http://127.0.0.1:8100` |
| AI (code `/ask`) | `CLOUD_AI_ZAP_ADDR` | none — disabled (accepts `zap+native+pq://` or `zap+native+pq+zt://`; legacy `zap-http*://` rejected fail-closed) |

An absent service is reported, never faked:

```
s3 subsystem mounted fail-closed: S3_ACCESS_KEY/S3_SECRET_KEY not set (all ops 503 until set)
```

## Develop

Canonical git remote (over Hanzo ZT): `git@git.hanzo.zt:hanzoai/cloud.git` (GitHub is a mirror).

```bash
make build          # go build, no Rust needed; defaults to CGO_ENABLED=0 for encryption
make test           # tests, license and egress gates
make lint           # go vet and lifted doc comments
make hooks          # install the pre-push guard — do this once
```

`make hooks` points git at `.githooks`, which refuses any push to `origin`
carrying history from another remote or an import of a non-public module. It
runs git, grep and awk only.

Benchmarks for this server live in
[hanzoai/benchmarks](https://github.com/hanzoai/benchmarks).

## Licence

Apache-2.0 OR MIT, at your option. See [LICENSE](LICENSE).
