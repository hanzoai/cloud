# Hanzo Cloud

[![Open in Hanzo](https://hanzo.app/badges/open-in-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/cloud&ref=main&action=open) [![Edit with Hanzo](https://hanzo.app/badges/edit-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/cloud&ref=main&action=edit) [![Deploy with Hanzo](https://hanzo.app/badges/deploy-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/cloud&ref=main&action=deploy)

The open-source Hanzo Cloud — a thin light-host ZAP router (`/cloud`, ~7 MB compressed)
composing isolated per-app plugins ([HIP-0106](https://github.com/hanzoai/hips/blob/main/HIPs/hip-0106-hanzo-plugin-contract.md))
over one `/v1` origin: embedded IAM, KMS, AI (`hanzoai/ai`), Base, S3, PubSub, Events,
Flags, Agents, Flow, Knowledge, Search, Code, Billing, Commerce, Audit, and Observability.

- **Slim layered image (~105 MB, ~3–5s pull):** Shared-core multi-call `/core` binary (1× Go runtime/SDK/SQLite — zero 139× duplication) with per-app symlinks (`/<app> -> core`) for 100% OS process isolation, `/cloud` in its own top layer, and progressive **on-demand** digest-verified downloads (`plugins.lock` cached in `/var/lib/cloud/plugins`) for specialty lazy plugins. Air-gapped deployments can use `:full` (`FLEET=full`).
- **Two fast local loops:** `make up` pulls the slim image from `oci.hanzo.ai/hanzoai/cloud:main` (or `ghcr.io/hanzoai/cloud:main`); `make local` builds this checkout into a ~95 MB zstd OCI image (`make local APP=iam` rebuilds 1 app in ~3s); `make boot` runs native loopback binaries with zero VM or Docker.

> **Full local / air-gapped stack:** Pair this server with [`hanzoai/engine`](https://github.com/hanzoai/engine) (`:1234`, local open-weight LLM serving + offline `/ui` chat) and optional [`hanzoai/iam`](https://github.com/hanzoai/iam) (`:8000`, OIDC / JWKS). Step-by-step instructions and air-gapped bundle staging live in the **[Self-Hosting & Air-Gapped Guide](https://docs.hanzo.ai/docs/self-hosting)**.

## Canonical §6 Lifecycle & Fast Local DX

Lifecycle and local cluster management follows the canonical Hanzo CLI contract (see [TROUBLESHOOTING.md](TROUBLESHOOTING.md) for diagnostics and measured inner-loop timings):

| Target | Command | Behavior |
|---|---|---|
| `make local` | `hanzo up --local --no-ui` | Build slim multi-call `/core` + `/cloud` zstd OCI layout (`cmd/pack`, ~95 MB; `FLEET=full` adds `/ext`), load into local runtime (~2.4s no-op when clean) |
| `make env` | KMS → `.env` (mode `0600`) | Fetch `local-dev/*` OAuth secrets for Hanzo engineers (auto-sourced by `make up` / `make local` / `make boot`) |
| `make local APP=<name>` | `APP=<name> hanzo up --local --no-ui` | Fast single-app inner loop: recompile only `cloud` + `<name>`, repack, and roll out (~3.5s build) |
| `make doctor` | `hanzo doctor --offline` | Verify local runtime resources, loaded image, RBAC, volume claim, and bus store |
| `make smoke` | `./plugin/smoke` | Run the 32-probe functional smoke matrix against `SMOKE_BASE_URL` (default `http://127.0.0.1:36930`) |
| `make up` | `hanzo up --cloud <image>` | Bring up local Hanzo Cloud stack from published image |
| `make down` | `hanzo down` | Tear down local workload while keeping shared k3s runtime warm (~13s `down && up`) |
| `make start` | `hanzo up --no-ui --cloud <image>` | Start this repo's Cloud workload on shared runtime |
| `make stop` | `hanzo k8s delete ...` | Stop Cloud workload without stopping runtime |
| `make start-vm` | `hanzo start` | Start local microVM / k3s runtime |
| `make stop-vm` | `hanzo stop` | Checkpoint runtime disk and shut down local microVM / k3s runtime |
| `make reset-vm` | `hanzo reset` | Stop runtime and discard saved disk checkpoint (returns to empty disk) |
| `make dev` | `hanzo dev` | Launch Hanzo Dev coding session |
| `make debug` | `hanzo dev --debug` | Launch Hanzo Dev session with debug logging |
| `make logs` | `hanzo k8s logs ...` | Stream Cloud workload logs |
| `make clean` | `rm -rf bin dist .compose` | Remove build artifacts only (preserves local data/runtime state) |

## Local Dev Quickstart (OSS & Out-of-the-Box Agentic Stack)

Run the full local stack (IAM, AI, Agents, Flow, Base, Knowledge, Search, Flags, Events, KMS) with `hanzo up` (or `make local`):

1. **AI inference** — pick any one:
   - Set `HANZO_API_KEY` (one key for 500+ models from <https://platform.hanzo.ai>), **or**
   - Set `AI_BASE_URL` (for local Ollama, Zen, or `hanzod` at `http://127.0.0.1:3690/v1`), **or**
   - Set `OPENAI_API_KEY` / `ANTHROPIC_API_KEY` (also supports `OPENROUTER_API_KEY`, `GEMINI_API_KEY`, `GROQ_API_KEY`).
   `hanzo up` forwards these env vars into the local `cloud` pod automatically, and fresh local dev orgs are admitted without 402 billing gates (`IAM_DEV_BOOTSTRAP=1`, strictly non-production).
2. **Local IAM** — password login + 6-digit email OTP (logged directly in `[iam]` pod logs) work out of the box with zero OAuth setup.
   - To enable social sign-in locally, optionally set `GITHUB_CLIENT_ID` / `GITHUB_CLIENT_SECRET` (and/or `GOOGLE_CLIENT_ID` / `GOOGLE_CLIENT_SECRET`) with IdP callback URL `http://127.0.0.1:36930/v1/iam/oauth/callback` (and `http://localhost:36930/v1/iam/oauth/callback`).
3. **Hanzo engineers** with `/local-dev` KMS read grants just run:
   ```bash
   make env && make up
   ```

## Run locally (host loopback: `make boot`)

Requires Go 1.27.1 and `openssl`.

```bash
git clone https://github.com/hanzoai/cloud && cd cloud
make boot
```

This builds `./bin/cloud` and core plugins, writes a random key to `.dev/master.key` (mode 0600,
gitignored) the first time, and serves <http://127.0.0.1:8080> with its data in
`.dev/data` (`make dev-stop` stops it).

Stores are encrypted at rest with SQLCipher via the pure-Go SQLite backend.
`Makefile` defaults to `CGO_ENABLED=0` so `make boot` works out of the box with
no external C dependencies. Keep `.dev/master.key`: the stores open only with
the key that created them. `CLOUD_DEV_UNENCRYPTED=1` runs without a key and
says so on every boot.

The same run without make, for a launcher script:

```bash
CGO_ENABLED=0 go build -o cloud ./cmd/cloud
mkdir -p .dev && (umask 077 && openssl rand -base64 32 > .dev/master.key)
CLOUD_LISTEN=127.0.0.1:8080 CLOUD_DATA_DIR=.dev/data CLOUD_ENABLE_STAGED=functions \
  CLOUD_KMS_MASTER_KEY_REF=$(cat .dev/master.key) ./cloud
```

Check it:

```bash
curl 127.0.0.1:9090/healthz
curl -X POST 127.0.0.1:8080/v1/base/collections/notes -d '{"doc":{"title":"hello"}}'
curl 127.0.0.1:8080/v1/base/collections/notes
curl 127.0.0.1:8080/v1                  # the capabilities this process serves
curl 127.0.0.1:8080/v1/openapi.json     # every route this process serves
```

### Multi-Arch OCI & Compose Verification
The `compose.yml` configuration has been verified for multi-architecture (`amd64` and `arm64`) deployments using `ghcr.io/hanzoai/cloud-oss:main`. Persistent volumes mounted at `/v1/base` correctly survive container restarts (`docker compose restart`), and robust healthchecks are configured to ensure clean startup.

### Listeners

| env | default | serves |
|---|---|---|
| `CLOUD_LISTEN`, else `PORT` | `:8080`, every interface | HTTP API and console; `make dev` sets `127.0.0.1:$(PORT)` |
| `CLOUD_HEALTH_LISTEN` | `127.0.0.1:9090` | `/healthz`, `/readyz`, `/metrics` |
| `CLOUD_ZAP_LISTEN` | `127.0.0.1:9653` | ZAP, the same routes as HTTP |

A second cloud on the same machine needs its own address for all three:

```bash
CLOUD_HEALTH_LISTEN=127.0.0.1:19090 CLOUD_ZAP_LISTEN=127.0.0.1:19653 make dev PORT=18080
```

### Embedded IAM, AI & KMS (OSS vs Production)

`hanzoai/cloud` ships **embedded IAM** (`plugin/iam`), **embedded KMS** (`plugin/kms`), and **AI gateway** (`plugin/ai` / `github.com/hanzoai/ai`) out of the box:

- **IAM**: password sign-in and 6-digit email OTP (logged to `[iam]` stdout in local dev — no Twilio/SMTP required) work immediately. Set `GITHUB_CLIENT_ID`/`GITHUB_CLIENT_SECRET` or `GOOGLE_CLIENT_ID`/`GOOGLE_CLIENT_SECRET` for social sign-in, or point `CLOUD_IAM_ISSUER` at an external [`hanzoai/iam`](https://github.com/hanzoai/iam) instance.
- **AI**: configure any backend key (`HANZO_API_KEY`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY`, `GEMINI_API_KEY`, `GROQ_API_KEY`) or local `AI_BASE_URL` (Ollama / Zen / `hanzod`). Private production inference services (`kai`, `enso`, `zen`) and commercial subsystems live in `hanzo-inc/cloud` on top of the exact same `/cloud` light host.
- **External IAM (optional):** If you prefer running standalone `hanzoai/iam` on `:8000`:

```bash
# in a checkout of github.com/hanzoai/iam (generate dev signing key + seed once, then serve on :8000)
mkdir -p .dev/keys && openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out .dev/keys/cert-dev
printf '{"organizations":[{"owner":"admin","name":"hanzo"}],"certs":[{"owner":"admin","name":"cert-dev","cryptoAlgorithm":"RS256"}],"applications":[{"owner":"admin","name":"hanzo-dev","clientId":"hanzo-dev","organization":"hanzo","enablePassword":true}]}\n' > .dev/init_data.json
IAM_DEV_HOST_RELATIVE=1 IAM_SIGNING_KEYS=.dev/keys \
  go run . serve --http http://127.0.0.1:8000 --zap 127.0.0.1:19653 --init-data .dev/init_data.json
```

`/v1/base` needs no token. `/v1/kms/orgs/{org}/secrets` does: without one it
answers 403 `no validated principal`. With a token from that IAM it works for
the org in the token's `owner` claim:

```bash
curl -H "Authorization: Bearer $TOKEN" 127.0.0.1:8080/v1/kms/orgs/<org>/secrets \
  -d '{"name":"API_KEY","env":"dev","value":"example"}'
curl -H "Authorization: Bearer $TOKEN" '127.0.0.1:8080/v1/kms/orgs/<org>/secrets/API_KEY?env=dev'
```

To accept tokens from another IAM instead, set `CLOUD_IAM_ISSUER` to its issuer
URL. Secrets are sealed under the master key in `.dev/data/orgs/<org>/kms.db`.

### The hanzo CLI

`hanzo network use local` points the [hanzo CLI](https://github.com/hanzoai/cli)
at `http://localhost:3690`, and `make dev PORT=3690` serves there.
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

`/v1/kms` is here too, serving from an embedded `luxfi/kms` — secrets belong in
KMS locally exactly as they do in production, never in an env file. Its secret
routes need a Hanzo IAM token; see [IAM and KMS](#iam-and-kms).

Every operation is a **typed op**, which is why they need no separate
integration work: one declaration projects into the OpenAPI document, the MCP
tool surface, the CLI and the generated SDKs at once. An untyped route gets none
of those, which is the whole reason not to write one.

```bash
curl -X POST 127.0.0.1:8080/v1/base/collections/notes -d '{"doc":{"title":"hello"}}'
curl 127.0.0.1:8080/v1/base/collections/notes
```

### MCP

`/mcp` speaks JSON-RPC 2.0 and exposes every typed op as a tool. It is built
from the same registry as the REST routes, so a tool cannot drift from the
endpoint it calls.

```bash
curl -X POST localhost:8080/mcp \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

### Namespaces

A request carrying a validated identity operates in that identity's org. A
request without one operates in the **local namespace**, keyed by the empty
string — a key no real org can ever equal, so the two can never collide. That is
what lets the edition be useful with no identity provider running.

It also means an unauthenticated caller who can reach the port can read and write
the local namespace. `make dev` binds loopback for exactly that reason. Put
Hanzo IAM in front of it before it listens anywhere else.

### Functions is staged

`/v1/functions` executes code — it writes a function body to a temp file and runs
it with `node`, `python3` or `bash`. It is linked into every build but mounts
only when named, so it can never appear on a surface nobody asked for it on:

```bash
CLOUD_ENABLE_STAGED=functions ./cloud     # make dev does this for you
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
| `/v1/s3` | `S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY` | `127.0.0.1:9000` (a local [Hanzo S3](https://github.com/hanzoai/s3)) |
| `/v1/dns` | `HANZO_DNS_URL` | `http://127.0.0.1:8443` |
| `/v1/exec` | `CODE_EXEC_UPSTREAM`, `CODE_EXEC_API_KEY` | `http://127.0.0.1:8100` |
| AI (code `/ask`) | `CLOUD_AI_ZAP_ADDR` | none — disabled |

An absent service is reported, never faked:

```
s3 subsystem mounted fail-closed: S3_ACCESS_KEY/S3_SECRET_KEY not set (all ops 503 until set)
```

## Develop

```bash
make build          # go build, no Rust needed; defaults to CGO_ENABLED=0 for encryption
make test           # go test ./...
make native         # optional: cargo build the Rust flag evaluator
CGO_ENABLED=1 make build TAGS=flags_native  # it links over cgo; see below
make hooks          # install the pre-push guard — do this once
```

`make hooks` points git at `.githooks`, which refuses any push to `origin`
carrying history from another remote or an import of a non-public module. It
runs git, grep and awk only.

The flag evaluator is Rust linked over cgo, so `TAGS=flags_native` needs
`CGO_ENABLED=1`, and the Makefile stops rather than quietly building without
it. A cgo build links ordinary SQLite and cannot encrypt, so that binary starts
only with `CLOUD_DEV_UNENCRYPTED=1`. To keep encryption, link libsqlcipher as
well: `CGO_ENABLED=1 make build TAGS=flags_native,libsqlite3`, with
`CGO_CFLAGS` and `CGO_LDFLAGS` pointing at it.

Benchmarks for this server live in
[hanzoai/benchmarks](https://github.com/hanzoai/benchmarks).

## Licence

Apache-2.0 OR MIT, at your option. See [LICENSE](LICENSE).
