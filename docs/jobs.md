# Jobs Guide

A **job** runs a container to completion: the orchestrator pulls your image, materializes input artifacts into a shared workspace, runs your command, processes output artifacts, and reports everything to your [callback](callbacks.md). Jobs survive orchestrator restarts — in-flight work is resumed, not lost.

Base URL: `http://localhost:8080` (default). When an API key is configured, send `Authorization: Bearer <key>`. Request bodies with unknown fields are rejected with `400` naming the field — a typo never silently runs with defaults.

## Endpoints

### Create Job

```
POST /v1/jobs
```

**Request Body:**

```json
{
  "id": "my-job-123",
  "meta": {
    "userId": "user-456",
    "requestId": "req-789"
  },
  "image": "alpine:latest",
  "command": "sh -c 'echo hello > /workspace/output.txt'",
  "cpu": 0.5,
  "memory": 512,
  "environment": {
    "MY_VAR": "value"
  },
  "timeoutSeconds": 300,
  "workspace": "/workspace",
  "artifacts": [...],
  "callback": {...},
  "labels": {
    "project": "p1"
  }
}
```

**Response:** `202 Accepted`

```json
{
  "id": "my-job-123",
  "status": "accepted"
}
```

On Kubernetes, a regular init container prepares input artifacts once. A failed
preparation fails the Job without starting the worker or retrying until its deadline.
A native sidecar establishes mounts before execution and processes outputs after
SIGTERM when the worker exits. The Job deadline still bounds execution and mount retries.

`placementKey` (optional) sends jobs with the same key to the same few nodes when
`jobs.workload.pinNodes` is set, so a rebuild finds the images it pulled last time
([pinning](operations.md#resource-model)). It is a preference, never a requirement.

`labels` (optional) are set on the job's resources as `job.label.<key>`: Kubernetes
Job and pod labels, or Docker labels on the worker container. Use them to select and
group jobs, for example `kubectl get pods -l job.label.project=p1`. Keys and values
follow Kubernetes label syntax: alphanumeric at both ends, with `-`, `_` and `.`
allowed in between. A key is at most 53 characters (63 including the prefix), a value
at most 63, and a job has at most 16 labels. Labels are not included in callbacks; use
`meta` for values the callback receiver needs.

**Request ID:** every API response carries an `X-Request-Id` header. A caller may send
its own `X-Request-Id` (up to 128 characters from `A-Z a-z 0-9 . _ : -`) and it is
kept; otherwise one is generated. The ID appears as `request.id` in the request log
line and in the log line for a created job, and is recorded on the job as the
`job.request-id` annotation (Kubernetes Job and pod) or label (Docker worker
container). When the request has a W3C `traceparent` header, its trace ID is logged as
`trace.id`.

`timeoutSeconds` (default 1800) also sets the Kubernetes Job's active deadline,
covering scheduling, setup, and execution. This also bounds mount failures in the
resident sidecar, which restarts even with the Job's retry limit set to zero. At the deadline,
Kubernetes terminates the pod; shutdown processing is limited by its termination
grace period. Workloads that need lengthy setup must include it in their timeout.

### Get Job Status

```
GET /v1/jobs/{jobId}
```

**Response:**

```json
{
  "id": "my-job-123",
  "status": "completed",
  "exitCode": 0
}
```

Status values: `accepted`, `running`, `completed`, `failed`, `cancelled`

The worker's exit decides the terminal status — code 0 is `completed`, anything else `failed` — and it decides it as soon as the worker exits, while post-job artifacts may still be uploading. Both backends answer the same way, and so does the callback for that exit. Status never moves backwards.

### List Jobs

```
GET /v1/jobs
```

**Response:**

```json
{
  "jobs": [
    {"id": "job-1", "status": "running"},
    {"id": "job-2", "status": "completed", "exitCode": 0}
  ]
}
```

### Cancel Job

```
DELETE /v1/jobs/{jobId}
```

**Response:** `204 No Content`

### Health Checks

```
GET /livez   # Liveness probe
GET /readyz  # Readiness probe (checks backend connectivity — Docker daemon or K8s API server)
```

## Artifacts

Artifacts handle file operations before and after job execution. An artifact runs **before** the job by default, or **after** the job if it depends on `"job"` (directly or transitively).

### Artifact Types

| Type | Description |
|------|-------------|
| `download` | Download file from URL |
| `clone` | Materialize the tree at a git ref |
| `write` | Write inline content |
| `unarchive` | Extract a tar (plain/gzip/zstd/lz4), squashfs, or erofs archive |
| `mount` | Mount a tar archive, squashfs image, or erofs image into the workspace |
| `upload` | Upload a file, or a directory, to a URL |
| `read` | Include file contents in callback event |
| `archive` | Create tar, squashfs, or erofs archive |
| `list` | List files with glob pattern exclusions |
| `stat` | Include a file's size (bytes) in callback event |

### Common Fields

All artifacts use standardized `in` and `out` fields:

| Field | Description |
|-------|-------------|
| `id` | Unique artifact identifier (required) |
| `in` | Input - source URL, path, or content depending on type |
| `out` | Output - destination URL or path depending on type |
| `depends` | ID of artifact to wait for, or `"job"` for post-job execution |

### Clone Artifact

Materialize the tree at a git ref — for repositories whose provider hands out no archive URLs, where a `download` + `unarchive` chain has nothing to fetch. The clone is shallow, single-ref, and tagless, and the `.git` directory is removed after checkout: the workspace receives the tree, not a repository.

```json
{
  "id": "source",
  "type": "clone",
  "in": "https://git.example.com/acme/app.git",
  "out": "src",
  "ref": "main",
  "subdir": "packages/web",
  "headers": {"Authorization": "Bearer <token>"}
}
```

- `in` - Repository URL, http or https (required). Must not carry credentials — pass an `Authorization` header instead, so the token never rides a string that errors and logs echo verbatim.
- `out` - Directory to materialize the tree into (required). The tree is merged into whatever the directory already holds — directory meets directory merges, a same-named file is replaced, and everything else is left alone — the way `unarchive` extracts into an existing directory. The clone itself runs in a scratch directory, so a failed clone leaves the destination untouched.
- `ref` - Branch name, tag name, or full 40-hex commit hash (optional; defaults to the remote's default branch). A name is resolved as a branch first and a tag second. A commit hash reaches any commit the server is willing to serve — git forges generally allow reachable commits, not just branch and tag tips.
- `subdir` - Keep only this subdirectory of the tree (optional). A subdir that matches nothing fails rather than succeeding with the wrong tree, the same contract `unarchive`'s `subdir` keeps.
- `headers` - Headers sent with every git request (optional), typically `Authorization`
- `timeoutSeconds` - Timeout for the whole clone (default 300)

### Download Artifact

Download a file from a URL:

```json
{
  "id": "model-weights",
  "type": "download",
  "in": "https://example.com/weights.bin",
  "out": "models/weights.bin"
}
```

- `in` - URL to download from (required)
- `out` - Path to write to (required)
- `headers` - Headers sent with the request (optional)
- `timeoutSeconds` - Timeout for the whole download, retries included (default 300)

A transient failure is retried up to three times, with exponential backoff and jitter: a network error (a DNS, dial or TLS timeout, a refused, reset or dropped connection), a `429` (waiting out its `Retry-After`, capped at 30 seconds) or a `5xx`, whether it came from the download or from redeeming an [S3 grant](#s3-urls). Any other `4xx` fails the artifact at once. A failed attempt leaves nothing at `out`.

### Write Artifact

Write inline content to a file:

```json
{
  "id": "config",
  "type": "write",
  "in": "{\"key\": \"value\"}",
  "out": "config.json"
}
```

- `in` - Content to write (required)
- `out` - Path to write to (required)

### Unarchive Artifact

Extract an archive — tar (plain, gzip-, zstd-, or lz4-compressed), squashfs, or erofs — detected automatically from the archive's magic bytes. This materializes the files into the workspace. (To expose any of these through the common mount lifecycle, use the Mount artifact; tar is still extracted internally, while squashfs and erofs are mounted in place.)

```json
{
  "id": "code",
  "type": "unarchive",
  "in": "code.tar.gz",
  "out": "src"
}
```

This extracts `code.tar.gz` into the `src/` directory.

**Options:**
- `in` - Archive file to extract (required)
- `out` - Destination directory (required)
- `subdir` - Extract only this subdirectory from the archive (optional; `./` prefixes and trailing slashes are normalized)
- `strip` - Drop the first path component of every entry (optional)
- `symlinkPolicy` - Preserve symlink targets verbatim with `preserve` (default), or omit links resolving outside the destination with `contained` (optional). Neither mode permits later archive entries to write through a symlinked parent.
- `writable` - Open the destination to any user: directories `0777`, files `0666`, the execute bit kept, symlinks untouched (optional, default `0755`/`0644`). Covers everything under `out`, including what was there before. Set it when the tree is packed into an image a non-root workload will write to through a writable `mount`: an image is mounted with the modes it stores, unlike a tar, which `mount` opens itself.

Git-forge archive downloads wrap the tree in a single root directory whose name varies by provider (GitHub uses `repo-main/`, Gitea uses `repo/`). Set `strip` to unwrap it without knowing its name:

```json
{
  "id": "extract-code",
  "type": "unarchive",
  "in": "repo.tar.gz",
  "out": "code",
  "strip": true,
  "depends": "download-code"
}
```

With `strip`, `subdir` is resolved against the unwrapped tree. If `strip` or `subdir` filtering leaves nothing to extract — `strip` on a flat archive with no wrapper directory, or a `subdir` that matches no entries — the artifact fails rather than succeeding with an empty destination. Combining both is useful for extracting specific folders from a forge archive:

```json
{
  "artifacts": [
    {
      "id": "download-template",
      "type": "download",
      "in": "https://github.com/org/templates/archive/main.tar.gz",
      "out": "templates.tar.gz"
    },
    {
      "id": "extract-nextjs",
      "type": "unarchive",
      "in": "templates.tar.gz",
      "out": "code",
      "subdir": "nextjs",
      "strip": true,
      "depends": "download-template"
    }
  ]
}
```

This downloads the templates repo archive and extracts only the `nextjs/` subdirectory into `code/`, dropping the archive's root folder (`templates-main/`). For backward compatibility, a tar's root folder is also implicitly prepended to `subdir` when `strip` is not set — but new callers should be explicit.

Often chained with a download:

```json
{
  "artifacts": [
    {
      "id": "download-code",
      "type": "download",
      "in": "https://example.com/code.tar.gz",
      "out": "code.tar.gz"
    },
    {
      "id": "extract-code",
      "type": "unarchive",
      "in": "code.tar.gz",
      "out": "src",
      "depends": "download-code"
    }
  ]
}
```

### Mount Artifact

Mount a tar archive, squashfs image, or erofs image read-only into the workspace; the format is detected automatically from magic bytes. Squashfs and erofs are loop-mounted directly. Tar archives (plain, gzip-, zstd-, or lz4-compressed) are the compatibility path: they are extracted into a private lower directory and bind-mounted at the destination, giving callers one lifecycle at the cost of tar's extraction time and disk usage.

```json
{
  "id": "dataset",
  "type": "mount",
  "in": "dataset.sqfs",
  "out": "mnt/dataset"
}
```

This mounts `dataset.sqfs` at `mnt/dataset/` in the workspace, visible to the worker for its whole run and unmounted afterwards. The same request can name `dataset.tar` or `dataset.tar.gz` without changing the artifact chain.

Set `writable: true` to give the worker a writable copy-on-write view: the read-only image or extracted tar tree becomes the lower layer of an overlay whose upper layer lives on a tmpfs. The source is never modified; writes land in RAM (counted against the pod's memory limit) and are discarded when the job ends. Use `size` to cap that tmpfs in MiB — an overrun then fails with a disk-full error instead of OOM-killing the pod.

```json
{
  "id": "dataset",
  "type": "mount",
  "in": "dataset.sqfs",
  "out": "mnt/dataset",
  "writable": true,
  "size": 512
}
```

**Options:**
- `in` - Tar archive, squashfs image, or erofs image to mount (required, unless `writable`: a writable mount with no `in` starts from what `out` already holds, usually an empty tree)
- `out` - Mount point directory in the workspace (required)
- `writable` - Overlay a writable layer on the image (optional, default read-only)
- `size` - Cap the writable overlay in MiB (optional, writable only; 0/omitted = kernel default of half of RAM)
- `sync` - URL to keep the writable layer at across runs (optional, writable only). The delta is restored before the worker starts and pushed while it runs; see [keeping a workspace](sandboxes.md#keeping-a-workspace-across-sandboxes) for what that does and does not promise.
- `syncIntervalSeconds` - How often to push the delta (optional, `sync` only; default 60, minimum 5)

> **Every workload kind.** Mounts work for jobs, [deployment revisions](deployments.md#the-request-spec), including [pooled revisions](pools.md), and [sandboxes](sandboxes.md#mounting-a-filesystem-image) alike. A directly created revision infers the capability from its artifacts; a pool has to declare `mounts: true`, because its pods stand warm long before the claim arrives.

> **Operator note:** Mounting activates automatically for any job whose artifacts include a `mount` entry — no configuration required. By default such jobs run their sidecar privileged with mount propagation, including tar-backed mounts, because the final bind or overlay mount needs `CAP_SYS_ADMIN`. With the [node mount agent](operations.md) enabled (`mountAgent.enabled`) the mount happens on the node instead, and no container in the job pod is privileged; the same switch covers deployments and sandboxes. Image-backed mounts also require the matching kernel module on nodes (`squashfs` or `erofs`; `overlay` is required for every writable mount). Privilege is added only to the sidecar of jobs that mount — never to the worker, and never to other jobs. Loop devices are a finite per-node resource, so a node running many image mounts at once may need `max_loop` raised; a job that cannot get one fails with `no free loop device`.

### Upload Artifact

Upload a file to a presigned URL:

```json
{
  "id": "result",
  "type": "upload",
  "in": "output.tar.gz",
  "out": "https://storage.example.com/presigned-upload-url",
  "depends": "job"
}
```

- `in` - Path to read from (required)
- `out` - URL to upload to (required)
- `timeoutSeconds` - Timeout for each attempt (default 300)
- `retries` - How many times a transient failure is retried (default 3), on the same terms as a download

An `out` ending in `/` uploads the directory `in` instead: each regular file under it goes to `out` plus its path, eight at a time, and any one failing fails the artifact. Symlinks are skipped, and so is any file or directory whose name matches a glob in `excludes`:

```json
{"id": "site", "type": "upload", "in": "site", "out": "s3://sites/abc/", "excludes": [".env*", "node_modules", ".git"]}
```

### S3 URLs

`download` and `upload` also take `s3://bucket/key` URLs. The S3 keys (`jobs.s3` in the chart) stay in the service: no pod, sidecar or worker, ever holds one. The service gives each pod a grant per transfer its artifacts make (`GET` for a download, `PUT` for an upload, both for a synced mount), and the sidecar redeems it at `ARTIFACT_ENDPOINT` for a URL pre-signed for 15 minutes, right before the transfer. A grant names one object and one method, so a leaked one reaches nothing else, except a directory upload's, which names the `out` prefix and covers every key below it; rotating the profile's secret key revokes every grant minted from it. Deployments and sandboxes work the same way, against their own plane's service.

To use a second store, configure a named profile (`jobs.s3.profiles.<name>`) and put its name in the URL:

```json
[
  {"id": "in",  "type": "download", "in": "s3://inputs/data.tar", "out": "data.tar"},
  {"id": "out", "type": "upload", "in": "result.tar", "out": "s3://archive@results/result.tar", "depends": "job"}
]
```

Outside the chart, the default profile reads `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY`, `S3_REGION`, `S3_ENDPOINT` and `S3_FORCE_PATH_STYLE`. `S3_PROFILES=archive` adds a profile that reads the same variables as `S3_ARCHIVE_*`.

Profile names are lower-case letters, digits and underscores, starting with a letter; a URL naming anything else fails validation.

**A profile is not an access boundary.** Whoever can call the API can name any configured profile, against any bucket its keys reach, and every sidecar the service starts receives every profile's keys. The service's API key is the only boundary. Give a store that only some callers may use its own service, never just a profile, and keep profile names out of anything a tenant can influence.

### Read Artifact

Include file contents in the callback event:

```json
{
  "id": "metrics",
  "type": "read",
  "in": "metrics.json",
  "format": "json",
  "depends": "job"
}
```

- `in` - Path to read from (required)
- `format` - `text` (default) or `json` (optional)

The file contents are included in the `orchestrator.job.artifact` event's `content` field — always a raw string by default. With `format: "json"` the contents are delivered as the decoded JSON value, and the artifact fails if the file is not valid JSON.

### Archive Artifact

Create a tar, squashfs, or erofs archive from a file or directory:

```json
{
  "id": "archive",
  "type": "archive",
  "in": "output",
  "out": "output.tar.gz",
  "format": "tar",
  "compression": "gzip",
  "level": 5,
  "depends": "job"
}
```

- `in` - Source file or directory (required)
- `out` - Destination archive path (required)
- `format` - Container format, one of `"tar"`, `"squashfs"`, or `"erofs"` (required)
- `compression` - Compression algorithm. `tar`: `gzip`, `zstd`, `lz4`, or `lz4hc` (defaults to none); `squashfs`: `gzip`, `zstd`, `lz4`, or `lz4hc` (always compressed, defaults to `gzip`); `erofs`: `lz4` or `lz4hc` (defaults to none; compressed erofs also packs small files into a shared fragment area and dedupes identical data). `lz4hc` is the LZ4 high-compression encoder: better ratio for more compress-time CPU, identical decompression (optional)
- `level` - gzip compression level, `1`-`9`. Only valid when `compression` is `gzip` (optional)
- `blockSize` - squashfs block size in bytes, a power of 2 from `4096` (4 KiB) to `1048576` (1 MiB). Only valid for `squashfs`; defaults to `1048576` (optional)

Create a squashfs archive with zstd compression:

```json
{
  "id": "archive",
  "type": "archive",
  "in": "output",
  "out": "output.sqfs",
  "format": "squashfs",
  "compression": "zstd",
  "depends": "job"
}
```

### List Artifact

List files in a directory, optionally recursively, with glob pattern exclusions. Returns the list of file paths in the callback event.

```json
{
  "id": "file-manifest",
  "type": "list",
  "in": "output",
  "recursive": true,
  "excludes": ["node_modules", ".git", "*.log"],
  "depends": "job"
}
```

**Options:**
- `in` - Directory to list (required)
- `recursive` - Recurse into subdirectories (default: `true`)
- `excludes` - Glob patterns to exclude (matches file/directory names)

The artifact event content will be an array of relative file paths:

```json
{
  "type": "orchestrator.job.artifact",
  "data": {
    "artifactId": "file-manifest",
    "artifactType": "list",
    "status": "success",
    "content": [
      "src/main.go",
      "src/utils/helper.go",
      "package.json"
    ]
  }
}
```

### Artifact Dependencies

Use `depends` to chain artifacts. The dependent artifact waits for its dependency to complete.

**Pre-job chaining** (download then extract):

```json
{
  "artifacts": [
    {
      "id": "download",
      "type": "download",
      "in": "https://example.com/code.tar.gz",
      "out": "code.tar.gz"
    },
    {
      "id": "extract",
      "type": "unarchive",
      "in": "code.tar.gz",
      "out": "code",
      "depends": "download"
    }
  ]
}
```

**Post-job chaining** (archive then upload):

```json
{
  "artifacts": [
    {
      "id": "archive",
      "type": "archive",
      "in": "build",
      "out": "build.tar.gz",
      "format": "tar",
      "compression": "gzip",
      "depends": "job"
    },
    {
      "id": "upload",
      "type": "upload",
      "in": "build.tar.gz",
      "out": "https://storage.example.com/upload",
      "depends": "archive"
    }
  ]
}
```

Post-job artifacts wait briefly (a few seconds) for their source file to appear, then fail — the worker has already exited, so a file that isn't there yet will never be. Make sure the worker writes its outputs before exiting.

## Callbacks

Add a `callback` to receive lifecycle events — container started, log batches, per-artifact results, and the final exit — as signed CloudEvents:

```json
{
  "callback": {
    "url": "https://your-service.example.com/webhook",
    "key": "your-hmac-secret",
    "events": ["orchestrator.job.exit", "orchestrator.job.artifact"]
  }
}
```

Event schemas, the envelope format, and signature verification live in the [callbacks guide](callbacks.md).

## Complete Example

```json
{
  "id": "video-transcode-001",
  "meta": {
    "userId": "user-123",
    "projectId": "proj-456"
  },
  "image": "ffmpeg:latest",
  "command": "ffmpeg -i /workspace/input.mp4 -c:v libx264 /workspace/output.mp4",
  "cpu": 4,
  "memory": 4096,
  "timeoutSeconds": 3600,
  "artifacts": [
    {
      "id": "source-video",
      "type": "download",
      "in": "https://storage.example.com/videos/source.mp4",
      "out": "input.mp4"
    },
    {
      "id": "transcoded-video",
      "type": "upload",
      "in": "output.mp4",
      "out": "https://storage.example.com/upload/output.mp4?signature=...",
      "depends": "job"
    }
  ],
  "callback": {
    "url": "https://api.example.com/webhooks/jobs",
    "key": "whsec_abc123",
    "events": ["orchestrator.job.exit", "orchestrator.job.artifact"]
  }
}
```

## Error Responses

All errors return JSON:

```json
{
  "error": "Job not found"
}
```

| Status | Meaning |
|--------|---------|
| 400 | Invalid request — malformed JSON, unknown field, or failed validation; the message names the offending field |
| 401 | Missing or invalid API key |
| 404 | Job not found |
| 409 | Job with this ID already exists |
| 415 | `Content-Type` is not `application/json` |
| 500 | Internal error |
