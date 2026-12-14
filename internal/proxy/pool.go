package proxy

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"orchestrator/internal/artifact"
	"orchestrator/internal/sidecar"
	"orchestrator/internal/workload"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// shimOpenTimeout bounds how long a claim waits for the shim's read end of
// the FIFO to appear. If it never does, the shim isn't running and the pod
// must be poisoned rather than left half-claimed.
const shimOpenTimeout = 10 * time.Second

// pool is the claim surface armed by Config.ClaimToken: the proxy starts with
// no target and accepts exactly one activation. Kubernetes normally resolves
// races before this request with an atomic metadata reservation; the sidecar's
// gate remains the final defense against duplicate activation. See claim.go.
type pool struct {
	token     string // bearer token required on workload.ClaimPath
	workspace string // shared volume: artifacts materialize here
	shimDir   string // the shim's FIFO lives here; the workspace when unset

	claimed atomic.Bool                         // claim gate: the first CAS wins, forever
	state   atomic.Pointer[workload.ClaimState] // published record; written only by the claim winner
}

func newPool(cfg Config) *pool {
	pl := &pool{token: cfg.ClaimToken, workspace: cfg.Workspace, shimDir: cmp.Or(cfg.ShimDir, cfg.Workspace)}
	pl.state.Store(&workload.ClaimState{})
	return pl
}

func (pl *pool) snapshot() workload.ClaimState { return *pl.state.Load() }

func (pl *pool) publish(s workload.ClaimState) { pl.state.Store(&s) }

// authorized checks Authorization: Bearer <token> in constant time.
func (pl *pool) authorized(r *http.Request) bool {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	return ok && strings.EqualFold(scheme, "Bearer") &&
		subtle.ConstantTimeCompare([]byte(token), []byte(pl.token)) == 1
}

// handleClaim accepts the claim (POST workload.ClaimPath): 401 bad token, 409
// already claimed or poisoned, 400 undecodable claim, 422 artifacts or shim
// signaling failed (poisoned), 200 claimed and signaled.
func (p *Proxy) handleClaim(w http.ResponseWriter, r *http.Request) {
	pl := p.pool
	if !pl.authorized(r) {
		http.Error(w, "invalid claim token", http.StatusUnauthorized)
		return
	}
	// This pod is being torn down. A claim accepted now would hand its caller a
	// workload that is about to vanish, so it is refused the way a racing loser
	// is: 409, and the backend tries another warm pod.
	if p.closing.Load() {
		writeClaimState(w, http.StatusConflict, workload.ClaimState{Failed: true, Error: "pod is shutting down"})
		return
	}
	// Exactly-one: the first request flips the flag and wins; every later
	// request — even while the winner is still materializing artifacts, and
	// forever once claimed or poisoned — gets 409 and retries another pod.
	if !pl.claimed.CompareAndSwap(false, true) {
		writeClaimState(w, http.StatusConflict, pl.snapshot())
		return
	}
	var req workload.ClaimRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// The claim is spent: a pod is never resold, so an undecodable claim
		// poisons it and replenishment replaces it.
		pl.publish(workload.ClaimState{Claimed: true, Failed: true, Error: "decode claim: " + err.Error()})
		writeClaimState(w, http.StatusBadRequest, pl.snapshot())
		return
	}
	pl.publish(workload.ClaimState{Claimed: true, ClaimID: req.ClaimID})
	if err := p.claim(r.Context(), req); err != nil {
		pl.publish(workload.ClaimState{Claimed: true, ClaimID: req.ClaimID, Failed: true, Error: err.Error()})
		writeClaimState(w, http.StatusUnprocessableEntity, pl.snapshot())
		return
	}
	writeClaimState(w, http.StatusOK, pl.snapshot())
}

// handleClaimState reports the authoritative claim record (GET
// workload.ClaimStatePath) — the backends' reconcile / orphan-GC source of truth.
// Unauthenticated by design: it leaks only a claim id.
func (p *Proxy) handleClaimState(w http.ResponseWriter, _ *http.Request) {
	writeClaimState(w, http.StatusOK, p.pool.snapshot())
}

func writeClaimState(w http.ResponseWriter, status int, s workload.ClaimState) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(s)
}

// activate materializes the payload onto the pod: artifacts into the
// workspace, one workload.ShimExec line down the FIFO, then the late-bound data
// plane. Any error poisons the pod (the caller publishes it).
func (p *Proxy) claim(ctx context.Context, req workload.ClaimRequest) error {
	// Artifacts keep a bound even when the requests they serve do not: an
	// unbounded claim means long-lived SESSIONS, not an unbounded download.
	timeoutSeconds := int(p.cfg.Timeout / time.Second)
	if req.TimeoutSeconds != nil && *req.TimeoutSeconds > 0 {
		timeoutSeconds = *req.TimeoutSeconds
	}

	// A mount needs a privileged sidecar and a propagating workspace, which are
	// pod properties fixed when the warm pod was created. The API rejects a
	// mount against a pool without the capability; refusing it here too means a
	// workload never starts believing it got something it did not.
	if artifact.HasMount(req.Artifacts) && !p.cfg.Mounts {
		return errors.New("this pool cannot mount: set mounts on the pool to give its pods the capability")
	}

	// Same materialization path as the job sidecar's pre phase: pre-job
	// artifacts in dependency order against the shared workspace. No report
	// sink — the claim response is the result.
	var opts []sidecar.Option
	if req.ArtifactDir != "" {
		if !filepath.IsLocal(req.ArtifactDir) {
			return fmt.Errorf("artifact directory %q is not inside the workspace", req.ArtifactDir)
		}
		opts = append(opts, sidecar.WithArtifactDir(req.ArtifactDir))
	}
	runner := p.newRunner(req.ClaimID, p.pool.workspace, timeoutSeconds, req.S3Grants, opts...)
	if err := runner.RunPre(ctx, req.Artifacts); err != nil {
		return err
	}

	// Mounts come after the images they mount are materialized and before the
	// workload is signalled, so the exec'd payload finds them in place. The
	// runner is kept for shutdown: bidirectional propagation means an
	// unreleased mount outlives this pod on its node.
	if err := runner.Mount(ctx, req.Artifacts); err != nil {
		return err
	}
	p.mounts.Store(runner)
	// Teardown may have begun while this claim was materializing, and release
	// runs exactly once. If it already ran, undo what we just did rather than
	// leave a propagated mount on the node.
	if p.closing.Load() {
		return errors.Join(errors.New("pod began shutting down while the claim was materializing"), runner.Release())
	}

	// Before the signal: the agent restores its filesystem as it starts, so
	// the persist routes must already answer.
	p.armPersist(req)

	if err := p.pool.signalShim(ctx, workload.ShimExec{
		Command:     req.Command,
		Environment: req.Environment,
		WorkDir:     cmp.Or(req.WorkDir, p.pool.workspace),
	}); err != nil {
		return err
	}

	p.arm(req)
	return nil
}

// arm late-binds the data plane onto the claimed workload: reverse target
// TargetHost:Port (plus any secondary ports), the claim's per-request timeout,
// and the readiness prober
// — from here /ready means the workload serves.
func (p *Proxy) arm(req workload.ClaimRequest) {
	cfg := p.cfg
	cfg.Target = net.JoinHostPort(cfg.TargetHost, strconv.Itoa(req.Port))
	// A claim that states its timeout wins, including a 0 that asks for no
	// bound at all — the reason this is a pointer.
	if req.TimeoutSeconds != nil {
		cfg.Timeout = time.Duration(*req.TimeoutSeconds) * time.Second
	}
	cfg.Concurrency = req.Concurrency
	if req.ReadinessPath != "" {
		cfg.ReadinessPath = req.ReadinessPath
	}
	if req.ReadinessPeriodMillis > 0 {
		cfg.ReadinessPeriod = time.Duration(req.ReadinessPeriodMillis) * time.Millisecond
	}
	if req.ReadinessTimeoutMillis > 0 {
		cfg.ReadinessTimeout = time.Duration(req.ReadinessTimeoutMillis) * time.Millisecond
	}
	if req.ReadinessFailureThreshold > 0 {
		cfg.ReadinessFailureThreshold = req.ReadinessFailureThreshold
	}
	// Secondary ports are addressable but never probed — see workload.ClaimRequest.Ports.
	cfg.ExtraPorts = req.Ports
	cfg.AnyPort = req.AnyPort
	b := newBinding(cfg)
	p.bind.Store(b)
	go b.prober.run(p.runCtx)
}

// signalShim writes the single workload.ShimExec JSON line that turns the idle shim
// into the workload.
func (pl *pool) signalShim(ctx context.Context, payload workload.ShimExec) error {
	fifo, err := pl.openFIFO(ctx)
	if err != nil {
		return fmt.Errorf("open shim FIFO: %w", err)
	}
	defer fifo.Close()
	if err := json.NewEncoder(fifo).Encode(payload); err != nil {
		return fmt.Errorf("write shim exec: %w", err)
	}
	return nil
}

// openFIFO opens the shim's FIFO write-only. A plain blocking open would
// hang forever if the shim is gone, so open O_NONBLOCK — which fails until a
// reader exists — and retry briefly; no reader within shimOpenTimeout means
// the shim isn't there.
func (pl *pool) openFIFO(ctx context.Context) (*os.File, error) {
	path := filepath.Join(pl.shimDir, workload.ShimFIFOName)
	deadline := time.Now().Add(shimOpenTimeout)
	for {
		fifo, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil || time.Now().After(deadline) {
			return fifo, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
