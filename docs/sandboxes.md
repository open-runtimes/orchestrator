# Sandboxes Guide

A **sandbox** is a live, isolated workspace you drive from the outside: create one, run commands in it, read and write its files, tear it down. Where a [job](jobs.md) runs to completion and a [deployment](deployments.md) serves traffic under a stable name, a sandbox does neither — it sits there and waits for you. It is the shape an agent, a notebook kernel, or an interactive build wants.

Every create declares the complete sandbox pod shape. If an operator has configured an exactly matching warm [pool](pools.md), the service claims one of its bare pods; otherwise it creates the same pod directly. Pool IDs and availability are invisible to callers: capacity can improve startup latency, but cannot change a request or make a valid create fail.

One thing to know before anything else: **exec and files are not part of this API.** They are an HTTP contract served *inside* the sandbox, reached at the sandbox's own URL. This API creates, inspects, and tears down sandboxes; it never sits between you and your commands. See [the sandbox contract](#the-sandbox-contract).

- [Endpoints](#endpoints)
- [The sandbox contract](#the-sandbox-contract)
- [Artifacts](#artifacts)
  - [Mounting a filesystem image](#mounting-a-filesystem-image)
- [Ports](#ports)
- [Persistence](#persistence)
- [Isolation](#isolation)
- [Lifecycle](#lifecycle)
- [Limits](#limits)
- [Error responses](#error-responses)
- [Complete example](#complete-example)
- [Sandbox pools](#sandbox-pools)
- [Design notes](#design-notes)

## Endpoints

| | | |
| --- | --- | --- |
| `POST` | `/v1/sandbox` | Create a sandbox → `201` |
| `GET` | `/v1/sandbox` | List live sandboxes → `200` |
| `GET` | `/v1/sandbox/{id}` | One sandbox's status → `200` |
| `DELETE` | `/v1/sandbox/{id}` | Tear it down → `204` |
| `POST` | `/v1/sandbox/{id}/stop` | [Stop](#stop-and-resume) it: save its filesystem, then tear it down → `200`; with `?wait=false`, `202` once accepted |
| `POST` | `/v1/sandbox/{id}/save` | [Save](#forking) its filesystem while it keeps running → `200` |

All of them require `Authorization: Bearer <API key>` when one is configured, and take `Content-Type: application/json` on writes. Unknown fields in a body are rejected rather than ignored, so a typo fails loudly instead of silently creating a sandbox with defaults.

There is no exec or files endpoint here, and there never will be — see [the sandbox contract](#the-sandbox-contract).

### Create a sandbox

```bash
curl -X POST http://localhost:8080/v1/sandbox \
  -H "Content-Type: application/json" \
  -d '{"image":"python:3.12-slim","port":3000,"cpu":1,"memory":512,"idleTimeoutSeconds":900}'
```

```json
{
  "id": "sbx-3f9c1a02",
  "status": "ready",
  "url": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com"
}
```

`201 Created`, and the URL is live when you receive it — there is no per-sandbox gateway route to wait on. The call is synchronous because a claim is sub-second; there is no async variant and no callback.

**Treat the URL as a secret.** Anyone who can reach it can run commands in the sandbox, so its hostname is an unguessable 128-bit token rather than your `id` — don't log it, and don't hand it to anyone you wouldn't hand a shell. `DELETE` invalidates it immediately: the proxy stops routing to a pod the moment it is marked for deletion, so the URL fails while the pod is still terminating, and dies with the token when it goes.

| Field | Type | Default | Notes |
| --- | --- | --- | --- |
| `image` | string | — | **Required.** Any runtime image; the sandbox agent is installed into it. |
| `port` | int | — | **Required.** Where the sandbox contract is served. |
| `cpu`, `memory` | number, int | platform default | Size the workload container. These fields participate in exact pool matching. |
| `runtimeClass` | string | platform default | Isolation tier (`runc` \| `gvisor` \| `kata`). |
| `volumes` | array | — | Attach existing storage. Same [schema](#persistence) as an operator pool. |
| `id` | string | generated | Caller-chosen stable API path. Generated as `sbx-{8 hex}` when omitted. **Not** the address. |
| `command` | string | sandbox agent | What the claim execs. With none, the installed [agent](#the-sandbox-contract) serves the contract. |
| `environment` | object | — | Environment variables for the workload. The cluster's own (`KUBERNETES_SERVICE_HOST`, `KUBERNETES_PORT_*` and service links) are not passed to it. |
| `ports` | int[] | — | Extra ports this sandbox serves, each addressable at its own hostname. See [ports](#ports). |
| `artifacts` | array | — | Materialized into the workspace before the sandbox reports ready. Same schema as [job artifacts](jobs.md#artifacts), except [`mount`](jobs.md#mount-artifact). See [artifacts](#artifacts). |
| `timeoutSeconds` | int | `300` | Bounds each request to the sandbox's URL. `0` means **no bound**, for sessions meant to outlive one. Max `3600`. |
| `idleTimeoutSeconds` | int | `0` | Tear the sandbox down after this long with no traffic. `0` = live until `DELETE`. |
| `persist` | string | — | An `s3://` object this sandbox restores its filesystem from when it starts and saves it to when it [stops](#stop-and-resume). Kubernetes backend only. |
| `idleAction` | string | `delete` | What `idleTimeoutSeconds` does: `delete`, or `stop` (save first; needs `persist`). |
| `previewToken` | string | minted | The [preview token](#preview-urls) to serve this sandbox under: 32 lowercase hex characters. Pass the one a stopped sandbox had to keep its preview links working on resume. |
| `callback` | object | — | `{"url", "key"}`: where each teardown is [reported](#end-callbacks), signed with `key`. |
| `placementKey` | string | — | With `sandbox.workload.pinNodes`, sandboxes with the same key prefer the same nodes ([pinning](operations.md#resource-model)). Soft, and only for a sandbox no warm pool serves. |

The response is a **sandbox status**, the same shape every read returns:

| Field | Type | Notes |
| --- | --- | --- |
| `id` | string | The one you passed, or the generated one. |
| `status` | string | `creating` \| `ready` \| `failed` \| `deleting` — see [lifecycle](#lifecycle). |
| `url` | string | The sandbox's address on its primary port. Absent when nothing is serving. |
| `urls` | object | Every requested port it serves, keyed by port number as a string. |
| `previewUrls` | object | Public preview addresses of its extra ports, keyed by port number. Never the primary port. Absent without a [preview domain](#preview-urls) or extra ports. |
| `previewUrl` | string | Public preview address of any port, with `{port}` where the port goes: every port the sandbox listens on is served, declared or not, except the primary. Absent without a [preview domain](#preview-urls). |
| `image`, `cpu`, `memory` | string, number, int | The requested shape it is running in. |
| `error` | string | Why it failed, when it did. |

### Direct creation and warm matching

```bash
curl -X POST http://localhost:8080/v1/sandbox \
  -H "Content-Type: application/json" \
  -d '{"image": "python:3.12-slim", "port": 3000, "runtimeClass": "gvisor"}'
```

```json
{
  "id": "sbx-3f9c1a02",
  "status": "ready",
  "url": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com"
}
```

This request is the API in every case. An exact operator pool match may make it sub-second. With no match—or when a matching `reject` pool is exhausted—the pod is created, scheduled, pulled if needed, and then claimed directly. The response deliberately does not reveal which path won.

A create that fails or is abandoned takes its pod with it, including one abandoned by a client that hung up: the removal runs on a context of its own, precisely because the caller's is the one that just died. A create that dies with its replica instead is caught by a sweep, which discards pods that never reached a claim once they are older than any live create could be.

### Read, list, and delete

```bash
curl http://localhost:8080/v1/sandbox/py-3f9c1a02     # one sandbox's status
curl http://localhost:8080/v1/sandbox                  # {"sandboxes": [ … ]}
curl -X DELETE http://localhost:8080/v1/sandbox/py-3f9c1a02   # 204
```

State is reconstructed from the backend on every read — nothing about a sandbox lives in service memory — so a control-plane restart leaves live sandboxes serving and answering. A `DELETE` is idempotent from the caller's point of view only in that a gone sandbox is `404`; teardown itself is immediate.

## The sandbox contract

**Your image does not have to implement it.** The [`open-runtimes/sandbox`](https://github.com/open-runtimes/sandbox) agent is a static binary, and the orchestrator copies it into every sandbox's workspace at pod creation — the same mechanism that installs the pool shim. A sandbox pool over `node:22-slim`, `python:3.12-slim`, or a distroless image serves the contract with nothing added to the image and no `command` declared:

```yaml
sandbox:
  pools:
    - id: node
      image: node:22-slim   # implements nothing; the agent supplies the contract
      port: 3000
```

A create call may set `command` to run an image that serves the contract itself or wrap the agent; it wins over the installed agent. These are the three routes it answers on the primary port:

| | |
| --- | --- |
| `POST /execute` | `{"command", "timeoutSeconds"}` → `{"exitCode", "stdout", "stderr", "durationMillis", "truncated"}` |
| `GET\|PUT\|DELETE /files/{path}` | whole-file read / write / remove, relative to the workspace |
| `GET /healthz` | readiness — the pool's probe subject |

That split is deliberate. It keeps the control plane off the data path, so a long exec is not killed by an orchestrator rolling restart and a large file upload is not a shared-fate bottleneck. And because the agent is installed rather than baked in, "bring your own image" costs nothing: a computer-use image, a JVM with a warm classloader, or an image that also speaks a protocol we have never heard of all work — the last of those by declaring its own `command`.

### Running commands

```bash
curl -X POST http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com/execute \
  -H "Content-Type: application/json" \
  -d '{"command": "python -c \"print(2+2)\"", "timeoutSeconds": 30}'
```

```json
{"exitCode": 0, "stdout": "4\n", "stderr": "", "durationMillis": 41}
```

For the reference image: commands run in the worker container — same image, same filesystem, same [isolation tier](#isolation) — with the workspace as the working directory. Output is capped at 1 MiB per stream, past which `truncated` is `true`; beyond that, write to a file and read it back.

Note the two timeouts. The one in the body is the agent's bound on the command; the sandbox's own `timeoutSeconds` bounds the HTTP request carrying it. A command that outlives the request bound is cut by the proxy whatever the agent was told.

### Files

```bash
curl -X PUT  http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com/files/main.py --data-binary @main.py
curl         http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com/files/out.json
```

Paths are relative to the workspace; `..` and absolute paths are `400`. `GET` on a directory lists it as JSON — including the machinery's own `.pool/` and `.sandbox-agent`, which share the workspace volume. Ignore them; they are inert once the sandbox is serving.

## Artifacts

For anything bulkier than a `PUT`, declare [artifacts](jobs.md#artifacts) at create time — the bulk-in path, materialized into the workspace by the sidecar before the sandbox reports ready:

```bash
curl -X POST http://localhost:8080/v1/sandbox \
  -H "Content-Type: application/json" \
  -d '{
    "image": "python:3.12-slim", "port": 3000, "cpu": 1, "memory": 512,
    "artifacts": [
      {"id": "code", "type": "download", "in": "https://acme.test/repo.tar.gz", "out": "repo.tar.gz"},
      {"id": "unpack", "type": "unarchive", "in": "repo.tar.gz", "out": ".", "depends": "code"}
    ]
  }'
```

Artifacts run in the **pre phase only**: a post-phase artifact (one depending on the `"workload"` sentinel) never runs, because a sandbox has no teardown phase to run it in. To keep a workspace across sandboxes, [sync a writable mount](#keeping-a-workspace-across-sandboxes) rather than snapshotting on the way out.

### Mounting a filesystem image

A [`mount`](jobs.md#mount-artifact) puts a tar archive, squashfs image, or erofs image into the workspace — read-only, or `writable` with an overlay whose size you cap. Squashfs and erofs mount without extraction; tar is accepted as a compatibility path and is extracted into a private lower directory first. For a large read-mostly tree, the image formats retain the `O(1)` startup advantage.

Mount capability is part of the fixed shape. An operator can warm that shape:

```yaml
sandbox:
  pools:
    - id: restore
      image: python:3.12-slim
      port: 3000
      cpu: 1
      memory: 512
      mounts: true
```

```jsonc
{
  "image": "python:3.12-slim", "port": 3000, "cpu": 1, "memory": 512,
  "artifacts": [
    {"id": "img",  "type": "download", "in": "s3://acme/base.erofs", "out": "base.erofs"},
    {"id": "tree", "type": "mount", "in": "base.erofs", "out": "work",
     "writable": true, "size": 512, "depends": "img"}
  ]
}
```

The mount is established after the image is materialized and **before** the workload is signalled, so it is in place when your command first runs. A mount that fails poisons the pod: the sandbox is `failed` with the reason and nothing starts.

If no mount-capable pool matches, the pod is built directly and the capability is inferred from the artifacts exactly as it is for a [job](jobs.md#mount-artifact) or a [revision](deployments.md#the-request-spec).

**Why it is a pool dimension.** Mounting needs `CAP_SYS_ADMIN` and a loop device, and the mount has to cross from the sidecar that makes it into the container that reads it — so the sidecar runs **privileged as root** and the workspace carries mount propagation. Those are properties of a pod, and a warm pod is built long before a claim arrives. A mount request only matches a pool with `mounts: true`; otherwise it creates the capable pod directly.

[Pooled deployment revisions](pools.md) follow the same rules over the same machinery, and directly created [deployment revisions](deployments.md#the-request-spec) and [jobs](jobs.md#mount-artifact) mount too.

**What that costs.** A privileged container sits in every mounting pod, beside whatever the sandbox runs. If the sandbox is running code you do not trust, that is a boundary you should not lean on: keep untrusted work away from mounts and treat mounting capacity as trusted infrastructure — or enable the [node mount agent](operations.md), which performs the mount from the node so no container in the pod is privileged. The Docker backend cannot do it at all — sibling containers do not share a mount namespace — and says so rather than failing at claim time. Artifacts keep their own time budget even when the sandbox's requests are unbounded, so `"timeoutSeconds": 0` never means an unbounded download.

If materialization fails, the sandbox is `failed` with the reason and no URL, and its pod is **poisoned** — discarded and replaced, never handed to another sandbox.

### Keeping a workspace across sandboxes

A `writable` mount is scratch by default: the overlay's upper layer is RAM, and it dies with the pod. Give it a `sync` destination and that layer is restored on the way in and pushed on the way out, so the next sandbox opens the workspace where the last one left it.

```jsonc
{
  "image": "python:3.12-slim", "port": 3000, "cpu": 1, "memory": 512,
  "artifacts": [
    {"id": "img",  "type": "download", "in": "s3://acme/base.erofs", "out": "base.erofs"},
    {"id": "tree", "type": "mount", "in": "base.erofs", "out": "work", "depends": "img",
     "writable": true, "size": 512,
     "sync": "s3://acme/workspaces/user-42.tgz",
     "syncIntervalSeconds": 30}
  ]
}
```

Only the **delta** travels. The image stays the base and the upper layer holds exactly what the workload created or changed, so a 2 GiB base with a 40 MiB working set moves 40 MiB, not 2 GiB. A synced upper lives on the workspace volume rather than tmpfs, so it does not count against the pod's memory.

`syncIntervalSeconds` is how much a crash may cost — 60 by default, 5 at the least. The delta is pushed on that interval, during a [stop](#stop-and-resume) beside the filesystem's save (a stop succeeds only once both are stored), and once more after the sandbox stops serving, which is why that last push is an optimisation rather than a promise: if the pod is killed outright you lose an interval, not the session. A push is skipped when nothing changed, so an idle sandbox costs a directory walk rather than an upload.

What it is not:

- **Not atomic.** The workload keeps writing while the delta is archived, so an interval push is a crash-consistent restore point, not a snapshot. The final one runs when nothing is serving, so it is clean.
- **Not shared.** Two live sandboxes syncing to the same destination will overwrite each other, last push wins. One destination, one sandbox at a time.
- **Not a filesystem.** Nothing is written through to the destination as it happens; a reader elsewhere sees the last push.
- **Not fine-grained.** Each push carries the whole delta, which grows with the session. A long-lived workspace that writes a lot is the case this does least well.

A workspace that has no base needs no image: leave out `in` and the writable mount starts from what its target already holds (an empty tree, unless artifacts wrote there first), with every session's changes on top.

A restored tree is made writable to whoever the workload runs as, since the sidecar unpacks it as root and cannot know the image's uid. A destination with nothing at it yet is a first session, not an error; a destination that exists and cannot be read **fails the mount**, so a workspace we merely failed to read is never overwritten by an empty one.

#### Layered sync

A `sync` destination that ends in `/` keeps each session as a **layer** instead of one archive:

```text
s3://acme/workspaces/user-42/manifest.json            {"layers": ["<sha256>", ...]}, oldest first
s3://acme/workspaces/user-42/layers/<sha256>.erofs    one session's upper layer
```

A push snapshots the upper layer into an erofs image (on the node, through the mount agent, which can read the overlay's opaque-directory markers), uploads it, and then rewrites the manifest to the layers the session restored plus its own; the manifest is written last, so a push cut short leaves the previous one whole. A resume downloads the manifest and its layers and stacks them in the overlay above the image, newest on top. Nothing is unpacked, so resuming a workspace of a hundred thousand files costs a download and a loop mount per layer. Deletions travel as overlay whiteouts, so a file removed in one session stays removed above the layers that had it.

Layers a manifest no longer names (each push replaces its session's layer) are left for the bucket's lifecycle rules to expire. A manifest names at most 61 layers (a workspace's 64 mounts, less the writable mount's own three); a push that would go past that fails and leaves the last manifest in place, so until layers are squashed a workspace stops saving after 61 sessions that changed something.

`sync` requires `writable` — there is nothing to sync from a read-only mount — and works the same way for [pooled revisions](pools.md), directly created [deployment revisions](deployments.md#the-request-spec), and [jobs](jobs.md#mount-artifact).

## Ports

A sandbox serves its requested primary port—the contract—and any extra ports you declare at create time. Each gets its own hostname, so a dev server, a language server, or a terminal socket is reachable alongside `/execute`:

```bash
curl -X POST http://localhost:8080/v1/sandbox \
  -H "Content-Type: application/json" \
  -d '{"image":"python:3.12-slim","port":3000,"cpu":1,"memory":512,"ports":[5173,9229]}'
```

```json
{
  "id": "sbx-3f9c1a02",
  "status": "ready",
  "url": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com",
  "urls": {
    "3000": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com",
    "5173": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f-5173.sandboxes.example.com",
    "9229": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f-9229.sandboxes.example.com"
  }
}
```

Read the addresses out of `urls`; don't build them. Ports are **not** a pool dimension the way [`volumes`](#persistence) and [`runtimeClass`](#isolation) are: a container may bind a port at any time, so nothing about the warm pod fixes them. Nothing needs to be listening when you create the sandbox either — start the dev server from an `/execute` call later and its URL begins working.

Two rules the platform enforces:

- **Only declared ports are reachable.** The port travels in the hostname; the proxy turns it into a hint the sidecar checks against the claim, and the dial happens on loopback inside that sandbox's own pod. A port you did not declare is `404`, and a hint a client sets by hand is discarded.
- **The port shares the token's DNS label** (`s-{token}-5173`), rather than nesting as `s-5173.{token}`. A wildcard certificate covers exactly one label, so the flat form is reachable under one `*.{domain}` cert while the nested form would need a certificate per sandbox.

Readiness is the primary port's alone: a secondary port that never comes up does not fail the sandbox, and traffic to it counts as activity for the [idle timeout](#lifecycle) like any other request. `8000` and `8001` belong to the sidecar and are refused.

### Preview URLs

`urls` are agent-side addresses: they share the sandbox's capability token, so anyone holding `s-{token}-5173` can strip the port and reach `/execute`. They are for whoever drives the sandbox, not for sharing.

To share a dev server, configure a **preview domain** (`SANDBOX_PREVIEW_DOMAIN`, chart `sandbox.preview.domain`). Every sandbox is then also given a second, independent 128-bit **preview token**, and every port it listens on gets a public address under it. Ports need not be declared: a dev server started from an exec is reachable as soon as it listens. Nor does it need `--host 0.0.0.0`: on Kubernetes the sidecar shares the sandbox's network namespace and dials loopback, falling back from `127.0.0.1` to `[::1]` when refused, so a server bound to `localhost` (which Node and Bun often resolve to `::1` alone) is served too. On the Docker backend the sidecar is a separate container, so a server there must still bind all interfaces. `previewUrl` is the template; `previewUrls` lists the declared extra ports filled in:

```json
{
  "url": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.internal",
  "previewUrl": "https://p-0b6d2e1f9a8c7d3e4f5a6b7c8d9e0f1a-{port}.preview.example.com",
  "previewUrls": {
    "5173": "https://p-0b6d2e1f9a8c7d3e4f5a6b7c8d9e0f1a-5173.preview.example.com"
  }
}
```

- **A preview URL never reaches the agent.** The proxy serves preview hosts on a listener of its own (`PREVIEW_PORT`, default 8082) behind its own route. That listener resolves only `p-` hosts, only against the preview token, and only hosts that name a port; the sidecar then refuses the primary port and its own ports (`8000`, `8001`), and serves any other port the sandbox listens on. An agent host sent to it, or the agent token spelled as a preview token, is `404`.
- **Nothing about the agent URL can be derived from it.** The two tokens are minted separately and live on separate pod labels.
- **It is still a capability for what the sandbox serves.** Anyone with a preview link can change its port and reach every other port the sandbox listens on, so treat it like any unlisted link. Responses carry `X-Robots-Tag: noindex, nofollow`, and `DELETE` kills it with the pod.
- **Put it on a domain of its own.** It serves arbitrary sandbox content to the public, so it should not share a registrable domain (or cookies) with anything you run.

Traffic on a preview URL counts as activity for the idle timeout, like any other request.

#### Previews behind a gateway check

The `p-` URL is reachable by anyone holding it, for every port the sandbox listens on. To publish only the ports a user chose, put a check in front of the preview listener (`SANDBOX_PREVIEW_FORWARDED=true`, chart `sandbox.preview.forwarded`). The gateway asks an auth service (Traefik ForwardAuth) about each request's host. The service answers with the sandbox's preview token in `X-Sandbox-Token` and the port in `X-Sandbox-Port`, and the gateway copies both onto the request, replacing whatever the visitor sent. The proxy then routes by those two headers instead of the host and drops the token before the request reaches the sandbox. A request without both, a `p-` host included, is `404`. The host is the auth service's to choose: Appwrite's edge, for example, answers only for `{unique}-{port}.{domain}` hosts minted when a port is exposed through its API.

The headers are the credential, so the chart requires `sandbox.preview.httpRoute.filters` (the ForwardAuth middleware) and admits the preview port from `sandbox.preview.networkPolicy.gatewayNamespace` alone. Use the preview token and preview label as before: the primary port and the sidecar's ports stay refused.

WebSocket traffic (terminals, LSP) upgrades cleanly through the proxy. Create those sandboxes with `"timeoutSeconds": 0` — the per-request bound applies to an upgraded connection like any other request, so at the default it would cut the session after five minutes. `0` removes the bound for that sandbox. The same bound decides how long a rolling restart waits for that session before giving up on it, capped by the pod's `PROXY_MAX_DRAIN_SECONDS`.

## Persistence

The workspace is ephemeral: an `emptyDir` that dies with the sandbox. Two opt-ins buy durability:

- **`artifacts`** — bulk in, per sandbox, at create time ([above](#artifacts)).
- **`volumes`** — an existing K8s PVC, the same schema jobs and deployments take. Attach-only: the orchestrator never creates, sizes, or deletes the storage.

  | Field | Type | Notes |
  | --- | --- | --- |
  | `source` | string | **Required.** An existing PVC name (a Docker volume name on the Docker backend). |
  | `path` | string | **Required.** Absolute mount path inside the container. |
  | `subPath` | string | Mount only this subdirectory of the volume. On Docker this needs Engine API 1.45 (Docker 26) or newer; an older daemon refuses the request instead of mounting the whole volume. |
  | `readonly` | bool | Mount read-only. |

`volumes` is always a request field and also participates in exact pool matching. A warm pod cannot have storage attached after creation, so an operator only gets a warm hit by declaring that identical volume shape:

```yaml
# values.yaml — operator config, not an API call
sandbox:
  pools:
    - id: py
      image: python:3.12-slim
      port: 3000
      cpu: 1
      memory: 512
      volumes:
        - source: agent-scratch
          path: /data
          subPath: tenant-a   # optional: mount a subdirectory of the volume
```

If that operator shape is absent, the requested pod is created directly. Storage is never silently dropped.

### Stop and resume

A sandbox created with `persist` can be stopped and started again with its files where it left them. The whole writable filesystem is kept — the workspace, the home directory, and whatever was installed into the image's own paths (`apt install`, `pip install`, global npm packages) — but not memory: running processes do not survive a stop, so a resumed sandbox starts its dev server again.

```bash
# Create, naming where its filesystem lives between runs.
curl -sX POST http://localhost:8080/v1/sandbox -H 'Content-Type: application/json' -d '{
  "id": "agent-42", "image": "node:22-slim", "port": 3000, "cpu": 1, "memory": 1024,
  "persist": "s3://sandboxes/agent-42.tar",
  "idleTimeoutSeconds": 900, "idleAction": "stop"
}'

# Stop: the save is confirmed before the pod goes.
curl -sX POST http://localhost:8080/v1/sandbox/agent-42/stop
# {"etag":"\"9b2cf535f27731c974343645a3985328\"","size":48211968}

# Resume: create it again with the same persist object (and the same
# previewToken, to keep its preview links).
```

A stop waits for the save, which grows with what the sandbox changed: tens of seconds for a few hundred MB. A caller that would rather not hold the request open asks with `?wait=false`: the stop is checked as it would be (`404` gone, `409` not persistent) and answered `202 {"state":"stopping"}` at once, and the save and teardown follow in the background. The `sandbox.stopped` [end callback](#end-callbacks) reports the save. A save that fails leaves the sandbox running and posts no callback; a second stop while one is saving is accepted and does nothing, and a waiting stop is refused `409`. The save runs in the service replica that accepted it, so a replica restart abandons it; the sandbox keeps running until it is stopped again or its idle timeout ends it.

Before the final capture the sandbox stops taking requests (new ones get 503) and waits up to 10 seconds for the ones in flight. The capture is the filesystem as it stands at that point. A process still writing after it, such as a long exec or a background job, is not paused, and anything it writes later is lost when the pod is deleted.

How it works:

- **The sandbox agent does the capture, from inside the sandbox.** Under gVisor the root filesystem's writes live in the sandbox's own memory-backed overlay, which nothing on the host can read as files. The agent records what the image contained when it starts, and a save archives what changed since — new and modified files plus a list of deletions — rather than the whole image.
- **Restore happens before the sandbox reports `ready`**, so the first command sees the restored files. A `persist` object that does not exist yet is a first run, not an error.
- **The sandbox never holds S3 credentials.** The claim carries a GET and a PUT [grant](jobs.md#artifacts) for exactly the `persist` object and its delta, and the agent asks the workload sidecar for a pre-signed URL over loopback (`SANDBOX_PERSIST_ENDPOINT`). Nothing outside the pod can ask, and nothing else in the bucket can be reached. The object must name an S3 profile the sandboxes service has, or the create fails `400`.
- **A stop that cannot save does not tear down.** It fails, and the sandbox keeps running so the caller can retry rather than lose the files. An idle `stop` that fails retries on the next tick of the idle rule.
- **Resume is a create.** The orchestrator keeps no record of a stopped sandbox: the `persist` object *is* the stopped sandbox. A resumed sandbox gets a new agent URL (the old one died with its pod) and can be served by a warm pod like any other create.
- **Saves after the first are deltas.** Next to the `persist` object the agent keeps a delta, the same key with `.delta` appended: what changed since the full capture in `persist`. A save rewrites only the delta, and a resume applies `persist` and then the delta. When the delta would grow to half of `persist`, the save writes a new full capture instead, and the old delta is never applied again. A sandbox's storage is both objects.
- **Mounts are not captured.** What a claim's [mounts](#keeping-a-workspace-across-sandboxes) occupy in the workspace (each target and the files the sidecar keeps beside it) is passed to the agent in `SANDBOX_PERSIST_EXCLUDE`, added to any exclusions the request's own environment sets. The sidecar makes the mounts again on every claim, and a synced mount saves its own tree, so capturing them too would put the mount's whole tree in every save.
- **The workspace is a link.** Under gVisor or Kata, the workload sees the volume at `/sandbox`, and the agent makes `/workspace` a link to `/sandbox/workspace` (`SANDBOX_WORKSPACE_TARGET`). What the pod runs the sandbox with (the agent and the shim) stays at the volume's root, while the shim's FIFO and log sit in a volume of their own (`POOL_SHIM_DIR`), shared between the sidecar and the workload even when the node agent serves the workspace, out of the user's files, and a capture leaves it out. A mount with `"out": "workspace"` is the workspace users see, while under gVisor a mount on the volume's root itself would not show. Artifact paths still resolve in the workspace users see, so `"out": "repo.tar.gz"` is `/workspace/repo.tar.gz` and a mount's `in` is found there too; only a mount's `out` is relative to the volume, which is how `workspace` names the workspace itself. What artifacts write there before the mount is the mount's base, under its saved layers, rather than hidden by it. The sandbox's command starts in the workspace. A capture saved before the link restores its `/workspace` files into the link's target. Under runc the root is read-only, so the volume stays at `/workspace`.
- **`DELETE` does not save**, and nothing deletes the `persist` object or its delta. Their lifetime belongs to the caller.

The agent also saves on its own every few minutes while the sandbox runs, so a node failure costs that interval rather than the session.

### Forking

A persistent sandbox can be forked: a new sandbox starts from its files as they are now, and the two go their own ways. The orchestrator keeps no record of a stopped sandbox, so a fork is three steps the caller takes, of which only the first is the orchestrator's:

1. **Save the source** with `POST /v1/sandbox/{id}/save`. It captures the filesystem as a stop does (the data plane stops taking requests, waits up to 10 seconds for writes in flight, the agent saves, and synced mounts flush) and then reopens, so the source keeps running with its processes. A stopped source needs no save: its `persist` object already holds its files.
2. **Copy what the source keeps** to the fork's own destination: the `persist` object, its `.delta` when there is one, and for a [layered](#keeping-a-workspace-across-sandboxes) workspace mount its `manifest.json` and the `layers/` it names (layers are content-addressed, so they can be shared or copied as they are). Copy the layers before the manifest.
3. **Create the fork** with the copies as its `persist` and mount `sync`, as a resume would.

`409` when the sandbox is not persistent, while a stop or another save of it runs, or when its sidecar predates saves (start it again on a current one); `404` when it is gone; `400` on the Docker backend, which keeps nothing. A stop that arrives while a save runs is refused `409`, waiting or not, rather than accepted and dropped. A process that keeps writing through the save is not paused, as with a stop, and the agent's background saves may write the `persist` object or its delta again after the save returns: copy them promptly, or accept the later state.

### End callbacks

With a `callback`, every teardown — `DELETE`, a stop, or the idle timeout — posts one [CloudEvent](callbacks.md), signed in `X-Signature-256` with the callback's `key`:

| `type` | When |
| --- | --- |
| `sandbox.stopped` | Saved, then torn down. `data.saved` is the capture. |
| `sandbox.deleted` | Torn down without a save. |

```json
{"id": "agent-42", "reason": "idle", "startedAt": "2026-12-09T10:00:00Z", "endedAt": "2026-12-09T10:41:12Z",
 "saved": {"etag": "\"9b2c…\"", "size": 48211968}}
```

`reason` is `idle` or `deleted`. `startedAt` and `endedAt` bound how long it ran, which is what a caller meters. Delivery is best-effort with a few retries, so treat it as a prompt to reconcile, not a ledger. The callback URL is kept on the pod's stored spec; its key, a secret, is kept apart from it.

## Isolation

Every sandbox request names its isolation tier (`runc` | `gvisor` | `kata`). Runtime class is fixed at pod creation and therefore part of the exact warm-pool shape; a different or absent operator shape simply takes the direct path.

Untrusted, model-generated code is the expected workload here, so `gvisor` or `kata` is the right default for a sandbox pool even though `runc` is the platform default. See [operations](operations.md#isolation-tiers) for mapping tiers to your cluster's RuntimeClasses.

## Lifecycle

| `status` | Meaning |
| --- | --- |
| `creating` | Claimed; artifacts materializing |
| `ready` | Contract served at its URL |
| `failed` | Artifacts failed, or the image never became ready |
| `deleting` | Teardown in progress |

A create returns once the sandbox is `ready` or `failed`; `creating` is what a concurrent read sees in between. There is no path back from `failed` — create another.

`idleTimeoutSeconds` tears the sandbox down after that long with no traffic (`0` = live until `DELETE`); with `idleAction: stop` it [saves](#stop-and-resume) first. Traffic on any port counts. It is request-time policy and is never changed by pool selection.

As with Revision claims, a used pod is **never reused** — teardown discards it and the pool replenishes with a fresh one.

## Limits

| | |
| --- | --- |
| `id` length | 63 characters (an RFC-1123 label) |
| `ports` per sandbox | 16 |
| `artifacts` per sandbox | 64 |
| `timeoutSeconds` | `0` (unbounded) to `3600`; default `300` |
| `idleTimeoutSeconds` | `0` (until `DELETE`) or any positive expiry |
| Reserved ports | `8000`, `8001` (the sidecar), and the requested primary port |
| `mount` artifacts | Inferred from the request and included in pool matching. Never on the Docker backend |
| `/execute` output | 1 MiB per stream, then `truncated` (reference agent) |

Concurrent sandboxes are bounded by cluster capacity, not pool size. Exhausted warm capacity falls back to direct creation.

## Error responses

All errors return JSON:

```json
{
  "error": "port 8000 is reserved by the sandbox sidecar"
}
```

| Status | Meaning |
| --- | --- |
| 400 | Invalid request — malformed JSON, unknown field, or failed validation; the message names the offending field |
| 401 | Missing or invalid API key |
| 404 | Sandbox not found |
| 409 | A sandbox with this `id` is already live |
| 415 | `Content-Type` is not `application/json` |
| 500 | Internal error |

A `failed` sandbox is **not** an error response: the create returns `201` with `"status": "failed"` and an `error` field, because the sandbox exists as a record you can read and delete. Errors above mean nothing was created.

Inside the sandbox, the contract has its own responses — `400` for a path outside the workspace, `404` for a missing file, and the agent's own codes for `/execute`. Those come from the image, not from this API.

## Complete example

An agent workspace: code in via artifacts, a dev server on its own hostname, an unbounded session, then teardown.

```bash
# 1. Create. timeoutSeconds 0 because the agent holds a long-lived connection.
curl -sX POST http://localhost:8080/v1/sandbox \
  -H "Content-Type: application/json" \
  -d '{
    "id": "agent-run-42",
    "image": "python:3.12-slim",
    "port": 3000,
    "cpu": 1,
    "memory": 512,
    "ports": [5173],
    "timeoutSeconds": 0,
    "idleTimeoutSeconds": 900,
    "artifacts": [
      {"id": "code", "type": "download", "in": "https://acme.test/app.tar.gz", "out": "app.tar.gz"},
      {"id": "unpack", "type": "unarchive", "in": "app.tar.gz", "out": ".", "depends": "code"}
    ]
  }'
```

```json
{
  "id": "agent-run-42",
  "status": "ready",
  "url": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com",
  "urls": {
    "3000": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com",
    "5173": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f-5173.sandboxes.example.com"
  }
}
```

```bash
SBX=http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com

# 2. Run something. The code from the artifacts is already in the workspace.
curl -sX POST $SBX/execute -H "Content-Type: application/json" \
  -d '{"command": "python -m pytest -q", "timeoutSeconds": 120}'

# 3. Write a file in, read a result out.
curl -sX PUT $SBX/files/config.json --data-binary @config.json
curl -s $SBX/files/report.xml -o report.xml

# 4. Start the dev server; its hostname begins working when it binds.
curl -sX POST $SBX/execute -H "Content-Type: application/json" \
  -d '{"command": "nohup npm run dev -- --port 5173 &"}'
curl -s http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f-5173.sandboxes.example.com/

# 5. Done. This invalidates the URL along with the pod.
curl -sX DELETE http://localhost:8080/v1/sandbox/agent-run-42
```

Had step 5 never come, `idleTimeoutSeconds: 900` would have collected it fifteen minutes after the last request on any port.

## Sandbox pools

Sandbox pools are **operator configuration**, not API resources. There is no `/v1/sandbox-pool` endpoint and no pool field in sandbox requests or responses. Adding, resizing, or removing a pool is a config change and rollout.

Pools use the same exact fixed-shape key and claim/direct fallback semantics as Revision pools: image, port, CPU, memory, runtime class, volumes, mount capability, and termination grace must match. Command, environment, artifacts, extra ports, and timeouts are late-bound request fields. Shapes must be unique and command/environment defaults are rejected. A `reject` pool declines an exhausted warm acquisition; it does not return `429` to the caller. The sandbox fleet remains separate because its pods carry a different routing and lifecycle contract:

```yaml
sandbox:
  enabled: true                     # serves /v1/sandbox and owns claimed-sandbox lifecycle
  domain: sandboxes.example.com     # needs a wildcard DNS record for *.sandboxes.example.com
  pools:
    - id: py
      image: python:3.12-slim         # any runtime image; the agent is installed
      port: 3000                      # where the agent listens
      cpu: 1
      memory: 512
      size: 4
      runtimeClass: gvisor
  proxy:
    enabled: true
```

The generic `pool-controller` reconciles the unclaimed bare pods behind these pools. `sandbox-service` only claims them and retains sandbox-specific lifecycle such as idle expiry.

The **sandbox proxy** is the component every sandbox request passes through: one wildcard `HTTPRoute` for `*.{domain}` sends traffic to it, and it resolves the sandbox from the capability token in the request's `Host`.

It is deliberately its own component rather than a mode of the [deployments activator](deployments.md), because the two differ everywhere it matters: the proxy is permanently on the request path (so it scales with sandbox traffic, including file transfers, not with cold starts), it reads pods and nothing else — no Secrets, no scale writes — and it never raises anything, since a sandbox is a claimed pod. Separate components keep those blast radii, RBAC grants, and scaling knobs separate.

See [operations](operations.md#sandboxes) for the full deployment picture, and [observability](observability.md#pools) for the `kind="sandbox"` warm-pool series.

### The Docker backend

Sandboxes also run on the Docker development backend, so you can build against the API without a cluster. Each sandbox is a container running the pool's image, fronted by a sidecar, sharing a workspace volume; the sandbox proxy runs inside the sandboxes service itself and serves sandboxes on its own data port (`DATA_PORT`, default 8081), so URLs carry that port (`http://s-{token}.sandboxes.test:8081`). The all-in-one `orchestrator` image serves both data planes on one such listener, picking by hostname, so give sandboxes and deployments distinct domains there; run as separate services on one host and each needs its own `DATA_PORT` instead.

```yaml
# docker-compose / env for the sandboxes service
ORCHESTRATOR_BACKEND: docker
SANDBOX_DOMAIN: sandboxes.test   # the domain sandbox URLs are minted under
SANDBOX_PREVIEW_DOMAIN: sandboxes.test # optional: preview URLs on the same listener; the p- prefix tells them apart
SANDBOX_POOLS_JSON: '[{"id":"py","image":"node:22-slim","port":3000,"cpu":1,"memory":512}]' # optional; Kubernetes only
DOCKER_NETWORK: orchestrator   # recommended: keeps sandboxes off the default bridge
```

Everything in this guide works there — the contract, artifacts, extra ports, idle teardown, `status`/`list` reconstruction after a restart — with two honest exceptions:

- **No warm pool.** Docker always creates the complete requested shape directly; `sandbox.pools` has no latency effect there.
- **No mounts.** The `mount` artifact needs a mount shared from the sidecar into the workload, which pod containers get through propagation on a shared volume and sibling Docker containers do not. A mount is a `400` here even on a pool with `mounts: true`.
- **No isolation tiers.** `gvisor` and `kata` are RuntimeClasses, which Docker has no equivalent of. A sandbox here has ordinary container isolation, so **do not run untrusted code on it** — that is what the Kubernetes backend and a gVisor pool are for.

One environment note: the service reaches sandboxes by container address, so it must run where those are routable — beside the daemon, or on a host whose engine routes to containers (OrbStack does, Docker Desktop does not). This is the same constraint the Docker deployments backend already has.

## Design notes

Not part of the API contract — the reasoning behind the shape above.

### Why the agent is installed rather than required of the image

The contract has to be served from inside the sandbox (see below), but requiring
it of the *image* would have made every pool image a custom build. So the agent
is installed instead: `ghcr.io/open-runtimes/sandbox` runs as an init container
with its command replaced by

```
cp /usr/local/bin/sandbox /workspace/.sandbox-agent
```

and the claim then execs that path. Plain `cp` — no shell, no mkdir — so the
publishing image needs to contain nothing but the binary and a `cp`, and the
destination sits at the workspace root for the same reason.

Distributing it as an image rather than a fetched artifact is the point: the tag
(or digest, via `images.sandboxAgent.ref`) IS the version pin, the registry
verifies the bytes, the kubelet caches it per node instead of per pod, and an
air-gapped install mirrors it like any other image. The alternative we tried —
vendoring the release tarball into our own image at build time — needed a fetch
script, hand-maintained SHA-256 digests, and a build-time network call, to end up
in the same place.

### Why exec and files live inside the sandbox

The alternatives are both worse. Through the control plane: `sandbox-service` is stateless with N replicas and is rolling-restarted on every deploy, so a long exec dies every time we ship; every tenant's file uploads share those replicas; and streaming stdout gains a hop of buffering. Through our own sidecar: the sidecar and worker are different containers sharing only the workspace `emptyDir`, not a process or mount namespace — so the sidecar cannot run the worker image's interpreter or see a worker-only volume mount. Fixing that means either a resident supervisor in `cmd/pool-shim` (it `syscall.Exec`s the payload as PID 1 and dies with it, so this is an inversion plus a socket protocol) or backend-native exec (`pods/exec` + Docker exec: two exec implementations, two file-copy implementations, and `pods/exec` RBAC we would rather not grant).

Putting the contract in the image costs none of that and buys bring-your-own-image. The cost is a contract to version and a reference image to maintain.

### Routing: wildcard, not per-sandbox routes

Deployment Revisions use stable Services and a deployment HTTPRoute, which is fine for long-lived services. It does not extend to sandboxes, for two reasons — and the second is disqualifying:

1. **Churn.** Thousands of sandboxes with minute-scale lifetimes means a gateway config recompute and xDS push per create and per delete.
2. **Programming latency.** A new HTTPRoute is not live until the gateway programs it, often seconds. We would return a URL that 503s for longer than the sub-second claim took — negating the entire reason to use a warm pool.

So sandboxes get one wildcard HTTPRoute backed by the sandbox proxy, which resolves the sandbox by Host. No per-sandbox Service, route, or endpoint flip; nothing to churn; creates as fast as the claim.

### The URL is a capability

With a wildcard route and no per-sandbox auth, **reaching a sandbox's URL is sufficient to execute code in it.** The URL is the credential, so it has to be unguessable — and the `id` cannot serve, because a caller-chosen `my-agent-sandbox` is guessable no matter how much entropy our generator has.

So the host carries its own 16-byte token, independent of the id:

```
POST /v1/sandbox  {"id": "my-agent", ...}
  → {"id": "my-agent", "url": "http://s-9f3c1a04b7e28d65f1024c8ba3e7d95f.sandboxes.example.com"}

/v1/sandbox/my-agent                # stable, caller-chosen, idempotent
s-9f3c…95f.sandboxes.example.com    # unguessable, the capability
```

The token is also the routing key: warm pods are labelled with it on claim, so the proxy's lookup stays as cheap as keying on the id would have been. It lives only as that label — never in an annotation, a log line, or an event payload — so `DELETE` invalidates it along with the pod, and a leaked URL is dead on teardown.

One module renders that hostname and reads it back (`internal/sandbox`, `Addressing`), so the writer cannot drift from the reader, and the `s-` prefix is an enforced invariant rather than a convention: a host that merely shares the domain is not a sandbox and is not resolved as one.

[Preview URLs](#preview-urls) are the first step toward that: a second token, on a second listener, that can never reach the primary port, so the address that is meant to be shared is never the one that runs code.

Proxy authentication — a per-sandbox bearer token the proxy requires — remains the stronger answer and stays open. It decouples addressability from authorization outright, and the proxy is the right place for it since it is already the only thing on the path. Worth doing if sandboxes ever hold tenant data.

### Deliberately out of scope

**Memory snapshots.** [Stop and resume](#stop-and-resume) keeps the filesystem, not running processes. gVisor can checkpoint a whole sandbox, but restoring one has no supported Kubernetes path yet and a checkpoint only restores under the same `runsc` build, so it would pin sandboxes to node images.

**Per-sandbox managed storage.** A PVC per sandbox means owning its lifecycle, quota and cleanup, and a live pod's mounts cannot be changed at claim time, so it could never be served warm. [Stop and resume](#stop-and-resume) takes the cheaper shape instead: S3 as the store, restored into the pod and saved out of it by the agent, with no PVC to own. Pool `volumes` still attach storage whose lifecycle someone else owns. See also [sandbox mounts and shutdown artifacts](design/sandbox-mounts-and-shutdown-artifacts.md).

**A sandbox network policy.** Untrusted code with default-open egress is the real exposure. The workload-namespace policy blocks the cloud metadata endpoint and default-denies ingress, but a sandbox-specific default-deny egress is a platform concern spanning pools and deployments too — its own change, not this one.

**Lifecycle callbacks beyond the end.** Creation is synchronous and sub-second, and what happens *inside* a sandbox is between you and the contract, so the only event is its [end](#end-callbacks): an idle teardown happens with no request to answer.
