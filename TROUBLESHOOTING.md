# Troubleshooting the local cloud

The local cloud is the k3s microVM that `hanzo cloud up` boots, with Cloud deployed into
it. The `hanzo` CLI drives it
([README](README.md#image-and-local-vm-runtime)); `make up` does not use it.
This page is what to check when it does not do what you expect.

**Start with `hanzo doctor`.** It reads the runtime and the cluster as they are and
answers the questions below in one screen: which image is running and whether it was
built here or pulled, whether the pod fits the node, whether its data is on a
volume, whether Cloud may make the Kubernetes requests it makes, and whether the
message bus refused a stream.

## Where things are

| | |
|---|---|
| the runtime's state | `~/.hanzo/up/`: `state` (`boot`, `starting`, `k3s`, `runtime-ready`, `cloud-starting`, `ready`, `stopped`, `down`, `error: …`), `supervisor.log`, `supervisor.pid`, `vm.pid`, `control.sock` |
| the cluster's credential | `~/.kube/hanzo.yaml` |
| the VM's disk | `~/.hanzo/vm/instances/<vm pid>/` while it runs. `hanzo cloud down --vm` saves it as `~/.hanzo/vm/checkpoints/k3s-<version>-state.ext4` and the next start resumes from that; with none saved, a start begins from `k3s-<version>-airgap.ext4`, an empty cluster |
| a local build | `bin/local/linux-<arch>/` (the binaries), `bin/local/image/` (the OCI image layout), `bin/local/runtime-<arch>.oci.tar` (the runtime image) |
| Cloud | namespace `hanzo`, Deployment `cloud`, one pod, ServiceAccount `cloud`, data on the volume claim `cloud-data` |
| `127.0.0.1:6443` | the Kubernetes API |
| `127.0.0.1:3690` | Cloud, through hanzod; `/v1/health` asked there without a bearer is `401 a bearer is required` |
| `127.0.0.1:36930` | Cloud directly: its NodePort (30080 in the guest), forwarded by `hanzo-vm` |

The commands below need `kubectl` on `PATH` (`hanzo doctor`, `hanzo cloud up` and `hanzo cloud up --local`
talk to the API directly and do not need `kubectl`). Name the local cluster every time,
so a command never reaches whatever your default kubeconfig points at:

```bash
export KUBECONFIG=~/.kube/hanzo.yaml
kubectl get pods -A
kubectl -n hanzo describe pod -l app=cloud
kubectl -n hanzo get events --sort-by=.lastTimestamp
```

`hanzo cloud up status` and `KUBECONFIG=~/.kube/hanzo.yaml kubectl -n hanzo logs deploy/cloud` do the common two of these for you. `KUBECONFIG=~/.kube/hanzo.yaml kubectl -n hanzo logs deploy/cloud`
prints the last 100 lines; a check of the whole log uses `--tail=-1`, as below.

## Verify a local build end to end

Five checks, in the order that finds a fault soonest. `hanzo cloud up --local` needs a `hanzo`
that has `up --local`; when it says it has none, see
[below](#hanzo-cloud-up---local-says-hanzo-has-no-up---local).

1. **Build this checkout and run it.**

   ```bash
   hanzo cloud up --local
   ```

   It ends by naming what it started:

   ```
   ✓ Cloud is running this checkout
     image    hanzo.local/hanzoai/cloud:<tag> (in the runtime's store; never pulled)
     source   <commit>  version v0.0.0-local.g<commit>[.dirty]
     loaded   <n> of 61 layers, …
     answers  http://127.0.0.1:36930 as v0.0.0-local.g<commit>[.dirty]
   ```

   The `answers` line is the running process stating its own version, so it is the
   proof that the pod is this build and not the one before it.

2. **Ask the runtime what it was given.**

   ```bash
   hanzo doctor
   ```

   Every line under `Local runtime: resources, image and configuration` reads `OK`.
   The six that carry the result:

   ```
   OK   image: hanzo.local/hanzoai/cloud:<tag> — built on this machine, loaded into the runtime, pull policy Never
   OK   memory request: Cloud requests 1664 MiB
   OK   data: on a volume claim: it survives `hanzo cloud down`, `hanzo cloud down --vm` / `hanzo cloud start`, and a replaced pod (`hanzo cloud reset` clears it)
   OK   kubernetes access: runs as cloud; every request Cloud makes is granted, and no more
   OK   cloud: the pod is ready
   OK   message bus: its file store is declared at 2048 MiB; no stream was refused
   ```

3. **Read the whole log and the cluster's events.** Each count is 0: no refused
   stream, no refused Kubernetes request, nothing unschedulable, nothing pulled
   (`hanzo doctor` already checks `10047` and `is forbidden` without `kubectl`; these
   inspect the full history via `kubectl`):

   ```bash
   export KUBECONFIG=~/.kube/hanzo.yaml
   KUBECONFIG=~/.kube/hanzo.yaml kubectl -n hanzo logs deploy/cloud --tail=-1 | grep -cE '10047|is forbidden|Insufficient memory'
   KUBECONFIG=~/.kube/hanzo.yaml kubectl get events -A | grep -ciE 'pulling|failedscheduling'
   ```

4. **Run the functional smoke matrix against it.**

   ```bash
   make smoke SMOKE_BASE_URL=http://127.0.0.1:36930
   ```

   Expect `32 passed, 0 failed, 32 total` (`SMOKE PASS`). Pass a bearer token to
   exercise authenticated reads end to end (`SMOKE_TOKEN=$TOKEN SMOKE_STRICT=1 make smoke SMOKE_BASE_URL=http://127.0.0.1:36930`),
   or point at production (`make smoke SMOKE_BASE_URL=https://api.hanzo.ai`).

5. **Restart it both ways.** The image tag and the data are the same afterwards.

   ```bash
   hanzo cloud down && hanzo cloud up            # Cloud back in about 13 seconds
   hanzo cloud down --vm && hanzo cloud start   # 1 to 2 minutes to stop, under 1 to resume
   hanzo doctor                     # the same image tag, the pod ready
   ```

   Let each command return before the next, and drive the runtime from one terminal.
   See [`hanzo cloud down` stopped the whole runtime](#hanzo-cloud-down-stopped-the-whole-runtime).

## I changed code and the pod does not have it

`hanzo cloud up` without `--local` deploys a published image. It does not
build this checkout, and the default image is the OSS edition, published from `main`, not a build of your local working tree. Run your tree with `hanzo cloud up --local`
([README](README.md#image-and-local-vm-runtime)), then ask what is running:

```bash
hanzo doctor     # OK image: hanzo.local/hanzoai/cloud:<tag> — built on this machine, loaded into the runtime, pull policy Never
curl -sI http://127.0.0.1:36930/v1/health | grep -i x-api-version   # v0.0.0-local.g<commit>[.dirty]
```

An image under `hanzo.local/` is a build from this machine: that name answers to no
registry, so it can only have been loaded. A version that reads `-local.` is the
same fact from the binary. Anything else is a published image.

`hanzo cloud up --local` printing `loaded 0 of 61 layers` and leaving the pod alone means the
build produced the image that is already running: your edit did not change a
binary. An unused constant does that; so does an edit under a directory no app
imports.

## The pod stays in `ContainerCreating`, "Pulling image oci.hanzo.ai/…@sha256:…"

This is `hanzo cloud up`, not `hanzo cloud up --local`, and nothing is wrong: it deploys a
published image and the node is downloading it.

- **Why the name differs from the default.** `hanzo cloud up` defaults to
  `ghcr.io/hanzoai/cloud`. `main` is a registry tag of the OSS edition, not a
  build of this checkout. The CLI resolves the tag to a digest before the cluster
  sees it, and takes it from the `oci.hanzo.ai` mirror when you are signed in. The
  pod therefore names `oci.hanzo.ai/hanzoai/cloud@sha256:<digest>`, which is the
  same image.
- **Why it takes so long.** The image is about 3 GB compressed. Measured on one
  workstation: 37 minutes, about 1.3 MB/s, for the first pull. Kubernetes reports
  nothing until the pull ends, then writes
  `Successfully pulled image … in 36m57s … Image size: 2953934592 bytes`.
- **How to see that it is moving.** The node's image store grows while it pulls:

  ```bash
  KUBECONFIG=~/.kube/hanzo.yaml kubectl get --raw /api/v1/nodes/hanzo-vm/proxy/stats/summary |
    python3 -c 'import json,sys; print(json.load(sys.stdin)["node"]["runtime"]["imageFs"]["usedBytes"] >> 20, "MiB")'
  ```

It is a real failure when the **current** pod reads `ErrImagePull` or
`ImagePullBackOff` and stays there. Then the message says which:

| the event says | do |
|---|---|
| `401 Unauthorized` from `hanzo.ai/v1/iam/registry/token` | `hanzo auth login`, then `hanzo cloud down --vm && hanzo cloud up` |
| `401`, `403` or `denied` for `ghcr.io/hanzoai/cloud` | sign in as an identity that may pull it (`gh auth login`), then `hanzo cloud down --vm && hanzo cloud up --cloud …` |
| any pull at all after `hanzo cloud up --local` | `hanzo doctor`: a local image is never pulled, so the Deployment names a published one. `hanzo cloud up --local` puts yours back |

The first two restart the runtime because the CLI hands the cluster its pull
credential once, when the runtime boots, for the registry of the image it boots
with. A runtime booted by `hanzo cloud up --local` or `hanzo cloud start` holds none. A `hanzo cloud up --local`
build needs none.

## `ErrImageNeverPull`

The Deployment names a local build (`hanzo.local/…`, pull policy `Never`) and the
node does not hold it. That is the policy working: the alternative would be a
registry's image under your build's name. It happens after `hanzo cloud reset`, which
discards the node's image store, when the Deployment is re-created by something
other than `hanzo cloud up --local`. (`hanzo cloud down --vm` keeps the store, so `hanzo cloud start`
resumes on the same image.) Run `hanzo cloud up --local`: it loads the image and then writes
the Deployment, in that order.

## `hanzo cloud up` says `already running` and the image did not change

`hanzo cloud up` changes the image only when the command names one other than its
default, or when Cloud is not deployed. On a runtime that already runs Cloud, the
default image is neither, so `hanzo cloud up` reports the runtime and changes nothing.
That includes a runtime running a `hanzo cloud up --local` build, and it is deliberate: a flag
nobody typed is not a request to replace your build with a published image.

```bash
hanzo cloud up                                                     # back to the published image
hanzo cloud up --cloud ghcr.io/hanzoai/cloud:v1.801.NNN    # a named image is applied at once
```

## `hanzo cloud up --local` says `hanzo has no up --local`

The `hanzo` you ran is older than the release that loads a local image. The check
is the CLI's own help:

```bash
hanzo --version
hanzo cloud up --help | grep -- --local     # prints nothing on a CLI without it
```

`hanzo cloud upgrade` installs a release that carries `up --local`.

A runtime the older CLI booted has to be stopped once before the newer one can
load into it (`hanzo cloud down --vm`, then `hanzo cloud up --local`). That one stop does not save the
disk, because the older supervisor does not know how.

## `hanzo cloud up --local` fails

| it says | cause | do |
|---|---|---|
| `hanzo has no up --local` | the CLI is older than the release that loads a local image | [above](#hanzo-cloud-up---local-says-hanzo-has-no-up---local): `hanzo cloud upgrade` |
| `the local build failed … Nothing was deployed` | `make local-image` failed: a compile error, or `hanzo build` of the runtime image | read the build's own output above the line; what was running still is |
| `the running runtime was started by a hanzo from before it could be given a local image` | the supervisor holding the VM is an older binary, with no control socket | `hanzo cloud down --vm`, then `hanzo cloud up --local`; that stop does not save the disk |
| `the runtime has N MiB of disk free and loading this image takes about M` | the node holds the running build and has no room for another whole one, which is what a change to a package every app imports produces | `hanzo cloud down && hanzo cloud up --local` (frees what the running build holds), or `hanzo cloud reset && hanzo cloud up --local` (an empty disk, without Cloud's data; `hanzo cloud down --vm` keeps the disk as it is), or boot a larger disk: `hanzo cloud up --local --disk-size 64GiB` |
| `the runtime has N MiB of memory and Cloud needs 3840` | the runtime was booted smaller than Cloud fits | `hanzo cloud down --vm`, then `hanzo cloud up --local --memory 4GiB` |
| `… is built for linux/amd64 and the runtime on this machine is linux/arm64` | `LOCAL_ARCH` was set to another machine's | unset it |
| `containerd refused the image` | the import failed in the guest | the message is containerd's; `~/.hanzo/up/supervisor.log` has the rest |
| `… was loaded and the pod did not come up on it: … pod cloud-… is Running: ContainersNotReady` | the new pod started and `/readyz` stays 503 | `KUBECONFIG=~/.kube/hanzo.yaml kubectl -n hanzo logs deploy/cloud`: a `subsystem ABSENT` line names the app that would not start |
| `this machine's k3s was not started by hanzo` | a host k3s holds port 6443, and the CLI cannot put an image in its store | stop it, or import the archive yourself with `sudo k3s ctr -n k8s.io images import` |

The first `hanzo cloud up --local` on a checkout compiles 148 binaries (about 2 minutes on a
32-core workstation, longer on a laptop) and the first load into a runtime sends all
of them (zstd-compressed OCI layers). After that, an unchanged tree skips
recompilation and repacking via `bin/local/.tree-<arch>.stamp`, and `hanzo cloud up --local
APP=<name>` recompiles only `cloud` plus that single app (`~1.5s`) before packing
with the cached `bin/local/pack` binary. A layer is unpacked on top of the ones
below it, so a changed app also re-unpacks the zstd layers above its own.

## The log says `insufficient storage resources available` (JetStream 10047)

A stream asked the message bus to reserve more than its file store holds. Cloud's
event stream is 8 GiB in production; the embedded bus sizes its store to the free
disk at the moment the pod starts, and until this was fixed nothing told the stream
how large that was. On a node with 3.92 GB free, every consumer of the event stream
(webhook, marketing, destination, triage) was refused and retried every two
seconds: 38,086 refused requests in two hours.

Three things now hold, and `hanzo doctor` checks the result (`message bus`):

- the runtime declares the bus's store, `CLOUD_PUBSUB_MAX_STORE` (2 GiB on the
  default disk);
- the bus states that limit on the account every client reads, so it is the number
  `AccountInfo` reports;
- a stream that reserves storage holds its production size or its share of the
  store, whichever is smaller (`sdk/bus/budget.go` in `hanzoai/cloud`): the event
  stream half, the usage stream a tenth.

If you still see the error, the pod runs a Cloud from before that change, or the
runtime was booted by an older CLI. A Cloud from before it is a published image
older than the change, or a `hanzo cloud up --local` build of a checkout whose `go.mod` pins
`github.com/hanzoai/cloud` below `v1.801.580`. Check what the bus was given, in the
whole log (the lines are written once, at start):

```bash
grep 'hanzoai/cloud ' go.mod
KUBECONFIG=~/.kube/hanzo.yaml kubectl -n hanzo logs deploy/cloud --tail=-1 | grep -E 'store_limit|Max Storage'
```

A fixed build logs `"store_limit":2147483648,"store_declared":2147483648` on the
default disk. A log with `Max Storage` and no `store_limit` is a Cloud from before
the change.

Do not answer it with a larger disk. A bigger store only moves the point at which a
production-sized reservation stops fitting.

## The log says `… is forbidden: User "system:serviceaccount:hanzo:default" cannot list …`

Cloud is running as the namespace's default account, which may do nothing. A
runtime booted by a current CLI runs it as its own account, `hanzo/cloud`, granted
the reads Cloud makes on a local runtime and nothing else:

| the request | who makes it |
|---|---|
| `pods` list and watch, cluster-wide | the KMS socket places a caller by the pod it runs in |
| `jobs` list in `hanzo` | the runner queue counts runners in flight |
| `jobs` list in `hanzo-build` | the build line is read before a build is admitted |
| `apps.hanzo.ai` list in `hanzo` | the deploy plane's health reads its own resource kind |

A local cluster has no `apps.hanzo.ai` kind, so that last read is answered `the
server could not find the requested resource` and `/v1/deploy/health` is 503. That
is the true answer on a runtime with no deploy plane, and it is not a refusal.

`hanzo doctor` asks the API server about each (`kubernetes access`). If the account
is `default`, the Deployment was written by an older CLI: run `hanzo cloud up --local` or
`hanzo cloud up` again with a current one. Do not bind `cluster-admin` to the default
account: every pod in the namespace would inherit it.

A request Cloud makes that is not in the table is refused by name. A local runtime
has no builders and no runners, so the verbs that would start one are not granted.

## `0/1 nodes are available: 1 Insufficient memory`

Two Cloud pods were on the node at once and their requests did not fit. One replica
runs, but a pod that is being replaced is still counted while its successor is
scheduled. The request used to be 2048 MiB on a 4 GiB runtime, which fits once and
not twice; it is now half of what the node does not keep for itself (1664 MiB), so
two always fit. `hanzo doctor` shows the arithmetic (`budget`, `memory request`).

If you see it now, the runtime was booted smaller than its Deployment assumes, or
something else on the node requests memory. `KUBECONFIG=~/.kube/hanzo.yaml kubectl describe node hanzo-vm`
lists every request.

## Restarting, from least to most

Each step throws away more. Take the first one that fixes it.

1. **The pod.** Same image, new process, same data:

   ```bash
   KUBECONFIG=~/.kube/hanzo.yaml kubectl -n hanzo rollout restart deployment/cloud
   ```

2. **The workload.** `hanzo cloud down` scales Cloud to zero and `hanzo cloud up` back to one, on
   the image it already names: measured, 13 seconds. `KUBECONFIG=~/.kube/hanzo.yaml kubectl -n hanzo delete deployment/cloud service/cloud` deletes the
   Deployment and Service, and `hanzo cloud up` deploys the published image again
   (`hanzo cloud up --local`, yours). The data volume is kept by all of them.

3. **The runtime.** `hanzo cloud down --vm` checkpoints the runtime disk and
   shuts down the VM (`hanzo cloud start` resumes it). `hanzo cloud reset`
   stops the VM and discards its saved disk state, including loaded images and
   Cloud's data:

   ```bash
   hanzo cloud reset         # (empty disk; keeps cached base k3s checkpoint)
   hanzo cloud up --local            # or hanzo cloud up: a published image is pulled again
   ```

4. **Everything.** When the supervisor or the VM is wedged, or a port is held by a
   process nothing owns. The saved disk goes too: a stop that saved a wedged
   runtime would resume it wedged.

   ```bash
   hanzo cloud reset || true
   pkill -f hanzo-vm 2>/dev/null || true         # frees 6443 and 36930
   rm -rf ~/.hanzo/up ~/.kube/hanzo.yaml
   rm -f ~/.hanzo/vm/checkpoints/k3s-*-state.ext4
   hanzo-vm prune                                # disks left by a VM that did not shut down
   hanzo cloud up --local
   ```

5. **The checkpoint too.** Only when the k3s image itself is suspect, or after a CLI
   upgrade that did not replace it. It is downloaded and built again on the next boot.

   ```bash
   hanzo-vm checkpoint list
   hanzo-vm checkpoint delete k3s-2.0.2-airgap   # the name the list printed
   ```

`make clean` is not on this list: it removes build artifacts in this checkout and
touches neither the runtime nor the cluster.

**Disk the runtime leaves behind.** A stopped runtime keeps one file, its saved
disk: `k3s-<version>-state.ext4` is as large as the runtime's disk on paper and
held 15 GB with one local build loaded (`hanzo-vm checkpoint list`). `hanzo cloud reset`
removes it. A CLI older than the one that fixed it also leaves a stopped VM's whole
disk in `~/.hanzo/vm/instances/` (26 GB was measured after one stop). `hanzo-vm
prune` removes those; it leaves a running VM's alone.

## `hanzo cloud down` stopped the whole runtime

It says `could not scale cloud deployment on local k3s (…); stopping the runtime
instead`, and may end with `supervisor (pid …) did not exit`. `hanzo cloud down` scales
Cloud to zero through the Kubernetes API. When the API does not answer, it stops
the runtime, without saving its disk. The API does not answer while the runtime is
still booting, so this is what a `hanzo cloud down` typed during a `hanzo cloud start` or a
`hanzo cloud up --local` in another terminal does: the boot it interrupted is left waiting for a
runtime that is gone.

The disk saved by the last `hanzo cloud down --vm` is not touched. Interrupt the waiting
command and start again; it resumes from that disk:

```bash
hanzo cloud start
```

What the runtime wrote after that save is lost. Let each command return before the
next, and drive the runtime from one terminal.

## What a local runtime does not give Cloud

Seen in `KUBECONFIG=~/.kube/hanzo.yaml kubectl -n hanzo logs deploy/cloud` on a `hanzo cloud up --local` build. `/healthz` still answers
`"status":"ok"`, and names what is absent.

| the log says | because |
|---|---|
| `[s3] S3_ADMIN_ACCESS_KEY/S3_ADMIN_SECRET_KEY are unset`, then `subsystem ABSENT` for `s3` | no object store is configured; `/v1/s3` does not answer, and the stores keep to local disk |
| `console site hanzo/hanzo-console: no such site` | no console is published into this instance; the API is served without it |
| `[o11y] deps.KMS: kms enabled but no client factory registered` | that app's own KMS client is not linked in this build; it fails closed and the rest of the fleet reads secrets over the plane |

`hanzo cloud down --vm` saves the runtime disk checkpoint so data survives a restart
(`hanzo cloud start`); `hanzo cloud reset` returns to a new, empty disk.

## The source instance (`make up`)

| symptom | do |
|---|---|
| `something else already answers on http://127.0.0.1:8080` | stop that server, or `make up UP_LISTEN=127.0.0.1:18080` |
| the boot died | read `.dev/cloud.log` (`make logs`) |
| the stores do not open | they open only with the key in `.dev/master.key` that created them |
