package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"orchestrator/internal/artifact"
	"orchestrator/internal/workload"
	"strconv"
	"strings"
	"time"
)

// persistTarget is the claim's persist object and what pre-signs it. Set by
// the claim before the workload is signalled, so the agent can restore from it
// as soon as it starts.
type persistTarget struct {
	url    string
	signer artifact.Signer
	// agent is the workload's own address: host:port of the claim's primary.
	agent string
	// delta is whether the claim carries grants for the delta object: one
	// from a control plane before deltas does not, and the delta route then
	// answers 404, so the agent keeps every capture in the persist object.
	delta bool
}

// armPersist records the claim's persist object. A claim without one leaves
// both persist routes answering 404.
func (p *Proxy) armPersist(req workload.ClaimRequest) {
	if req.Persist == "" {
		return
	}
	p.persist.Store(&persistTarget{
		url:    req.Persist,
		signer: &artifact.GrantSigner{Endpoint: p.cfg.PresignEndpoint, Grants: req.S3Grants},
		agent:  net.JoinHostPort(p.cfg.TargetHost, strconv.Itoa(req.Port)),
		delta: req.S3Grants["GET "+workload.PersistDelta(req.Persist)] != "" &&
			req.S3Grants["PUT "+workload.PersistDelta(req.Persist)] != "",
	})
}

// handlePersistPresign answers the workload's request for a transfer URL
// (POST workload.PersistPresignPath). Only the pod itself may ask: the URL
// reaches the sandbox's own capture and nothing else, but it is the
// workload's to use, so a caller from outside the pod is refused.
func (p *Proxy) handlePersistPresign(w http.ResponseWriter, r *http.Request) {
	p.presignPersist(w, r, false)
}

// handlePersistDeltaPresign answers the same for the claim's delta object
// (POST workload.PersistDeltaPresignPath).
func (p *Proxy) handlePersistDeltaPresign(w http.ResponseWriter, r *http.Request) {
	p.presignPersist(w, r, true)
}

// presignPersist pre-signs the persist object, or its delta, for the workload.
func (p *Proxy) presignPersist(w http.ResponseWriter, r *http.Request, delta bool) {
	if !fromLoopback(r) {
		http.Error(w, "persist URLs are served to the pod only", http.StatusForbidden)
		return
	}
	target := p.persist.Load()
	if target == nil {
		http.Error(w, "this sandbox is not persistent", http.StatusNotFound)
		return
	}
	object := target.url
	if delta {
		if !target.delta {
			http.Error(w, "this sandbox has no delta object", http.StatusNotFound)
			return
		}
		object = workload.PersistDelta(target.url)
	}
	var ask workload.PersistPresign
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&ask); err != nil {
		http.Error(w, "decode request: "+err.Error(), http.StatusBadRequest)
		return
	}
	method := strings.ToUpper(ask.Method)
	if method != http.MethodGet && method != http.MethodPut {
		http.Error(w, "method must be GET or PUT", http.StatusBadRequest)
		return
	}
	signed, err := target.signer.Sign(r.Context(), method, object)
	if err != nil {
		http.Error(w, "presign: "+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, workload.PersistURL{URL: signed})
}

// handlePersistSave asks the workload for a final capture and relays its
// answer (POST workload.PersistSavePath). The control plane calls it before
// deleting a sandbox it is stopping, with the pod's claim token: a save writes
// over the sandbox's only copy, so it is not left open to the cluster.
func (p *Proxy) handlePersistSave(w http.ResponseWriter, r *http.Request) {
	p.capture(w, r, true)
}

// handlePersistCheckpoint captures the workload as a save does, then reopens
// the data plane (POST workload.PersistCheckpointPath): the sandbox keeps
// running, and its persist object holds the state it had, for a fork to
// start from.
func (p *Proxy) handlePersistCheckpoint(w http.ResponseWriter, r *http.Request) {
	p.capture(w, r, false)
}

// capture runs a save. A final one leaves the data plane closed, since the
// pod is about to go; any capture that fails, and every checkpoint, reopens
// it.
func (p *Proxy) capture(w http.ResponseWriter, r *http.Request, final bool) {
	if !p.pool.authorized(r) {
		http.Error(w, "invalid claim token", http.StatusUnauthorized)
		return
	}
	target := p.persist.Load()
	if target == nil {
		http.Error(w, "this sandbox is not persistent", http.StatusNotFound)
		return
	}
	p.saving.Lock()
	defer p.saving.Unlock()
	if p.saved.Load() {
		http.Error(w, "this sandbox has been saved for the last time", http.StatusConflict)
		return
	}
	// Quiesce first: the capture must be the last state anyone wrote, so the
	// data plane stops admitting requests and the writes in flight finish
	// before it runs. Reads are not waited for: a followed stream would hold
	// every save for the whole wait.
	started := time.Now()
	p.draining.Store(true)
	p.awaitIdle(r.Context(), p.quiesceWait)
	quiesced := time.Since(started)
	// The caller's deadline bounds the save; a disconnect cancels it.
	saved, status, err := p.save(r.Context(), target.agent)
	slog.Info("Sandbox saved", "final", final, "quiesce", quiesced, "total", time.Since(started), "error", err)
	if err == nil && final {
		p.saved.Store(true)
	} else if !p.closing.Load() {
		p.draining.Store(false)
	}
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

// save runs the agent's capture and the flush of the claim's synced mounts at
// once: they save different trees, the root filesystem and the workspace.
// Flushing here, rather than when the pod is torn down, also means a stop
// succeeds only once the workspace is in storage, so the sandbox it resumes as
// never mounts the layers from before this session. Each part logs how long
// it took.
func (p *Proxy) save(ctx context.Context, agent string) (*workload.Saved, int, error) {
	flushed := make(chan error, 1)
	go func() {
		runner := p.mounts.Load()
		if runner == nil {
			flushed <- nil
			return
		}
		started := time.Now()
		err := runner.Flush(ctx)
		slog.Info("Workspace saved", "duration", time.Since(started), "error", err)
		flushed <- err
	}()

	started := time.Now()
	saved, status, err := saveWorkload(ctx, agent)
	if err == nil {
		slog.Info("Root filesystem saved", "duration", time.Since(started), "size", saved.Size)
	}
	if flushErr := <-flushed; flushErr != nil && err == nil {
		return nil, http.StatusBadGateway, flushErr
	}
	return saved, status, err
}

// quiesceWait bounds how long a save waits for in-flight writes to finish.
// A write still running after it (a long exec) is not waited for: the save
// captures the filesystem as it then stands.
const quiesceWait = 10 * time.Second

// awaitIdle waits until no write is being proxied, at most wait or until ctx
// ends.
func (p *Proxy) awaitIdle(ctx context.Context, wait time.Duration) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for p.writing.Load() > 0 {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
	}
}

// saveWorkload POSTs the agent's persist route and decodes its result. The
// status is what to answer the caller with when it fails.
func saveWorkload(ctx context.Context, agent string) (*workload.Saved, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+agent+workload.AgentPersistPath, nil)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, http.StatusBadGateway, &saveError{status: resp.StatusCode, body: strings.TrimSpace(string(body))}
	}
	var saved workload.Saved
	if err := json.NewDecoder(resp.Body).Decode(&saved); err != nil {
		return nil, http.StatusBadGateway, err
	}
	return &saved, http.StatusOK, nil
}

type saveError struct {
	status int
	body   string
}

func (e *saveError) Error() string {
	return "workload save failed with status " + strconv.Itoa(e.status) + ": " + e.body
}

// fromLoopback reports whether a request came from inside the pod.
func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
