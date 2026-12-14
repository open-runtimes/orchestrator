// Package workload is the contract every process shares with the workload
// sidecar: the ports it listens on, the environment a backend stamps into it,
// the headers it honours, the claim endpoints and their payloads, and the line
// the shim reads. It is the vocabulary of talking TO a workload — the sidecar
// that implements it is internal/proxy, and nothing here imports it.
//
// Kept apart from that implementation on purpose: twelve packages need these
// names and exactly one runs the sidecar, so the contract must not drag a
// reverse proxy, a readiness prober and an artifact runner along with it.
package workload

import (
	"orchestrator/internal/artifact"
)

// The claim protocol — the contract between the pool backends (which POST
// claims), the sidecar (which defensively accepts exactly one activation), and
// the pool-shim (which it signals over the FIFO). Kubernetes serializes claims
// first with a resource-version-guarded metadata reservation. See docs/pools.md.
const (
	// EnvClaimToken arms pool mode: when set, the sidecar starts unclaimed
	// (no proxy target, not ready) and exposes the claim endpoints, requiring
	// this bearer token. API auth is NOT bypassable in-cluster: without the
	// token the surface is 401.
	EnvClaimToken = "POOL_CLAIM_TOKEN"

	// ClaimPath accepts the claim: POST, Authorization: Bearer <token>.
	// 401 bad token; 409 already claimed (the racing loser retries the next
	// warm pod); 422 artifacts failed (the pod is poisoned — never claimable
	// again, reported failed until discarded); 200 claimed and signaled.
	ClaimPath = "/activate" // stable in-pod wire path; not part of the public API
	// ClaimStatePath reports the sidecar's claim state: GET → ClaimState.
	// The reconcile / orphan-GC source of truth.
	ClaimStatePath = "/activation" // stable in-pod wire path

	// ShimFIFOName is the FIFO (relative to the shared workspace) the shim
	// blocks on; the sidecar writes one ShimExec JSON line to trigger the exec.
	ShimFIFOName = ".pool-exec.fifo"
	// ShimLogName is the shim's own log (relative to the shared workspace),
	// kept off the workload's output stream.
	ShimLogName = ".pool-shim.log"
	// EnvShimFIFOOwner is the uid the shim hands its FIFO to when it runs as
	// root: the FIFO is 0600, and the sidecar opening its write end runs as
	// that uid. Unset when both run as the same user.
	EnvShimFIFOOwner = "POOL_SHIM_FIFO_OWNER"
	// EnvShimPrewarm names a program the shim execs at once, before any
	// claim, to do its start-up work while the pod waits. That program then
	// reads the claim from the FIFO, named to it in EnvShimFIFO, in the
	// shim's place: it runs the payload, or execs it as the shim would.
	EnvShimPrewarm = "POOL_SHIM_PREWARM"
	EnvShimFIFO    = "POOL_SHIM_FIFO"

	// HeaderPort names which of the claim's ports a request is for. Set by the
	// sandbox proxy from the request's hostname and NEVER trusted from a client
	// — the edge strips any inbound copy. The port is dialed on loopback inside
	// the claimed pod, so it can only ever reach that pod's own listeners: the
	// ports the claim declared, or any of them when the claim set AnyPort.
	HeaderPort = "X-Sandbox-Port"
)

// ClaimRequest is what a pool backend POSTs to claim the pod.
type ClaimRequest struct {
	ClaimID     string            `json:"activationId"` // stable wire key for rolling sidecar compatibility
	Command     string            `json:"command"`
	Environment map[string]string `json:"environment,omitempty"`
	// WorkDir is where the command starts, as the workload container sees
	// it. Empty is the workspace as the sidecar sees it, which is the same
	// path unless the workload mounts the volume elsewhere.
	WorkDir string `json:"workDir,omitempty"`
	// ArtifactDir is the directory of the workspace, relative to it, that
	// the claim's artifact paths resolve in; empty is the workspace itself.
	// A mount's out stays relative to the workspace, so a mount can be this
	// directory.
	ArtifactDir               string       `json:"artifactDir,omitempty"`
	Artifacts                 artifact.Set `json:"artifacts,omitempty"`
	Port                      int          `json:"port"` // the container port the claim serves — the proxy target + readiness subject
	Concurrency               int          `json:"concurrency,omitempty"`
	ReadinessPath             string       `json:"readinessPath,omitempty"`
	ReadinessPeriodMillis     int          `json:"readinessPeriodMillis,omitempty"`
	ReadinessTimeoutMillis    int          `json:"readinessTimeoutMillis,omitempty"`
	ReadinessFailureThreshold int          `json:"readinessFailureThreshold,omitempty"`
	// Ports are additional ports the workload serves, reachable via HeaderPort.
	// Only Port is probed for readiness: a secondary port may come up late (a
	// dev server started from an exec) without ever failing the sandbox.
	Ports []int `json:"ports,omitempty"`
	// AnyPort makes every port of the workload reachable via HeaderPort, not
	// only Ports: a sandbox serves whatever its user starts, on whatever port.
	// The primary port and the sidecar's own ports stay out of reach. A sidecar
	// that predates the field ignores it and serves the declared Ports only.
	AnyPort bool `json:"anyPort,omitempty"`
	// TimeoutSeconds bounds each proxied request. Nil leaves the sidecar's own
	// configured default in place; a value of 0 is an EXPLICIT "no bound", for
	// sessions that are meant to outlive any timeout — a WebSocket terminal, a
	// language server, a long stream. The pointer is what separates "the caller
	// did not say" from "the caller said unbounded"; artifact materialization
	// keeps the sidecar's budget either way.
	TimeoutSeconds *int `json:"timeoutSeconds,omitempty"`
	// S3Grants let the claimed pod have its artifacts' s3:// URLs pre-signed:
	// the claimant mints them as the claim is sent, so a warm pod holds no key.
	S3Grants artifact.Grants `json:"s3Grants,omitempty"`
	// Persist is the s3:// object the workload's filesystem capture lives in.
	// The claimant grants it GET and PUT; the sidecar serves those to the
	// workload at PersistPresignPath. Empty for a sandbox that is not kept.
	Persist string `json:"persist,omitempty"`
}

// ClaimState is the sidecar's authoritative claim record.
type ClaimState struct {
	Claimed bool   `json:"claimed"`
	ClaimID string `json:"activationId,omitempty"`
	Failed  bool   `json:"failed,omitempty"` // artifacts/signal failed; pod is poisoned
	Error   string `json:"error,omitempty"`
}

// ShimExec is the single JSON line written to the shim FIFO.
type ShimExec struct {
	Command     string            `json:"command"`
	Environment map[string]string `json:"environment,omitempty"`
	WorkDir     string            `json:"workDir,omitempty"`
}
