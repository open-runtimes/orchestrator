// Package kubernetes implements the sandbox.Orchestrator interface using the
// Kubernetes API. The shared warm package supplies claim and lifecycle
// primitives, while the standalone pool-controller owns bare inventory.
// What a SANDBOX adds on top of a claimed pod is
// small on purpose: a capability token stamped as a label, and the addresses
// that token resolves to. There is no per-sandbox Service or route; the sandbox
// edge resolves the token from the request's Host behind one wildcard route,
// so a create is as fast as the claim and a delete churns nothing.
// See docs/sandboxes.md.
package kubernetes

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"orchestrator/internal/apperrors"
	"orchestrator/internal/claim"
	"orchestrator/internal/kube"
	"orchestrator/internal/pool"
	"orchestrator/internal/sandbox"
	"orchestrator/internal/warm"
	"orchestrator/internal/workload"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

// Label and annotation contract for sandbox pods. Deliberately distinct from
// the Revision pool keys: two consumers share the pool-controller binary, and
// each per-kind instance must see exactly its own pods.
const (
	LabelPoolID    = "sandbox.pool"
	LabelSandboxID = "sandbox.id"
	// LabelToken carries the capability token the edge routes by. It is the
	// credential, so it lives only here — never in an annotation, a log line,
	// or an event payload — and dies with the pod on teardown.
	LabelToken = "sandbox.token"
	// LabelPreviewToken carries the token the preview listener routes by. It
	// reaches only declared extra ports, never the agent, but it is still a
	// credential for whatever those ports serve: same rules as LabelToken.
	LabelPreviewToken = "sandbox.preview-token"

	AnnotationSpec = "sandbox.spec"

	ManagedByValue = "sandbox-service"
)

func naming() warm.Naming {
	return warm.Naming{
		ManagedBy:  ManagedByValue,
		Kind:       sandbox.MetricKind,
		Pool:       LabelPoolID,
		Claim:      LabelSandboxID,
		Spec:       AnnotationSpec,
		NamePrefix: "sbx",
		SecretName: "sandbox-claim-key",
	}
}

// Orchestrator implements sandbox.Orchestrator using Kubernetes.
type Orchestrator struct {
	client kubernetes.Interface
	warm   *warm.Manager
	cfg    Config
	addr   sandbox.Addressing
	// preview renders the public preview URLs; a zero Domain renders none.
	preview sandbox.Addressing
}

// NewOrchestrator creates a Kubernetes sandbox orchestrator.
func NewOrchestrator(_ context.Context, cfg Config) (*Orchestrator, error) {
	cfg.applyDefaults()
	cs, err := kube.NewClient(cfg.Kubeconfig, cfg.Context, cfg.Metrics)
	if err != nil {
		return nil, err
	}
	return wireOrchestrator(cs, cfg, nil), nil
}

// wireOrchestrator wires an Orchestrator around an injected client (tests pass
// a fake, and tune the warm layer: a fake sidecar client, since fake-clientset
// pods have no reachable IPs, and shorter waits). cfg must already have
// defaults applied.
func wireOrchestrator(cs kubernetes.Interface, cfg Config, tune func(*warm.Config)) *Orchestrator {
	warmCfg := cfg.warmConfig()
	warmCfg.Pin = kube.NewPin(cs, cfg.PinNodes, cfg.NodeSelector, cfg.Tolerations)
	if tune != nil {
		tune(&warmCfg)
	}
	return &Orchestrator{
		client: cs,
		warm:   warm.New(cs, cfg.Pools, warmCfg),
		cfg:    cfg,
		addr:   cfg.addressing(),

		preview: cfg.previewAddressing(),
	}
}

// NewPoolManager builds the shared warm-pod contract for sandbox pools. The
// sandbox service uses it to claim pods; pool-controller uses it to maintain
// the same inventory independently.
func NewPoolManager(client kubernetes.Interface, cfg Config) *warm.Manager {
	cfg.applyDefaults()
	return warm.New(client, cfg.Pools, cfg.warmConfig())
}

// Start verifies the claim contract and runs only claimed-sandbox lifecycle.
// Bare warm inventory is reconciled by the standalone pool-controller.
func (o *Orchestrator) Start(ctx context.Context) error {
	return o.warm.RunClaims(ctx, func(ctx context.Context, _, sandboxID string) error {
		return o.Delete(ctx, sandboxID)
	})
}

// Create claims an exact-shape warm pod when one is configured, otherwise
// creates the same bare pod directly. Pool choice never changes the request.
func (o *Orchestrator) Create(ctx context.Context, req *sandbox.Request) (*sandbox.Status, error) {
	shape := req.Shape()
	var p *pool.Pool
	if req.Pool != "" {
		if p = o.warm.Pool(req.Pool); p == nil {
			// Configuration can roll between API matching and acquisition. Treat
			// that exactly like no match: direct creation preserves the request.
			req.Pool = ""
		}
	}
	if existing, err := o.warm.Claimed(ctx, "", req.ID); err != nil {
		return nil, err
	} else if len(existing) > 0 {
		return nil, apperrors.Conflict("sandbox " + req.ID + " already exists")
	}

	// Claim a warm pod, or — with no pool behind this sandbox — create the one
	// pod it needs and claim that. The second path skips the warm pass and the
	// burst policy: there is no standing capacity to scan, and the pod is
	// labeled with the sandbox's own id so it is never offered to another claim.
	var pod *corev1.Pod
	var err error
	binding := warm.Binding{
		Spec:   req.Recorded(shape),
		Labels: tokenLabels(req),
	}
	if p == nil {
		pod, err = o.warm.CreateClaimed(ctx, &shape, req.ID, claimRequest(&shape, req), binding)
	} else {
		pod, err = o.warm.Claim(ctx, p, claimRequest(&p.Spec, req), binding)
		if errors.Is(err, apperrors.ErrExhausted) {
			// A transparent pool only improves latency. In particular, a reject
			// burst policy must not turn an otherwise valid request into a 429.
			pod, err = o.warm.CreateClaimed(ctx, &shape, req.ID, claimRequest(&shape, req), binding)
		}
	}
	if err != nil {
		if poison, ok := errors.AsType[*claim.Poison](err); ok {
			// Artifact materialization failed: the pod is poisoned and this
			// sandbox has failed. No URL — nothing is serving. The pod is
			// discarded either way: a declared pool's control loop drops it, and
			// CreateClaimed drops the one it created.
			return &sandbox.Status{
				ID: req.ID, PoolID: req.Pool,
				State: sandbox.StateFailed, Error: poison.Msg,
			}, nil
		}
		return nil, err
	}
	return o.awaitServing(ctx, &shape, req, pod)
}

// tokenLabels stamps a claimed pod with the tokens the proxies route by. A
// request with no preview token (a caller that bypasses the service) gets no
// preview label, so nothing can address it publicly.
func tokenLabels(req *sandbox.Request) map[string]string {
	labels := map[string]string{LabelToken: req.Token}
	if req.PreviewToken != "" {
		labels[LabelPreviewToken] = req.PreviewToken
	}
	return labels
}

// claimRequest maps the sandbox onto the sidecar claim protocol. The command
// falls back from the request to the pool to the installed agent — so the usual
// case is that nobody names one, and the image serves the contract by running
// the agent the shim dropped in its workspace.
func claimRequest(p *pool.Spec, req *sandbox.Request) *workload.ClaimRequest {
	return &workload.ClaimRequest{
		ClaimID:     req.ID,
		Command:     cmp.Or(req.Command, p.Command, agentPath),
		Environment: req.Environment,
		Artifacts:   req.Artifacts,
		Port:        p.Port,
		Ports:       req.Ports,
		// A sandbox serves whatever its user starts: every port of the workload
		// is reachable, not only the declared ones.
		AnyPort:        true,
		TimeoutSeconds: req.TimeoutSeconds,
	}
}

// awaitServing waits for the sandbox's sidecar to report the workload serving,
// so a 201 means the URL is live. Never ready in time → the sandbox is torn
// down and reported failed.
func (o *Orchestrator) awaitServing(ctx context.Context, p *pool.Spec, req *sandbox.Request, pod *corev1.Pod) (*sandbox.Status, error) {
	status := &sandbox.Status{
		ID:     req.ID,
		PoolID: req.Pool,
		URL:    o.addr.URL(req.Token),
		URLs:   o.addr.URLs(req.Token, p.Port, req.Ports),

		PreviewURLs: o.preview.PortURLs(req.PreviewToken, req.Ports),
		PreviewURL:  o.preview.PortURLTemplate(req.PreviewToken),

		Image:  p.Image,
		CPU:    p.CPU,
		Memory: p.Memory,
	}
	unserved, err := o.warm.Await(ctx, pod)
	if err != nil {
		// The wait itself broke — a cancelled request, a lost API server — so no
		// URL was ever handed out and nothing may be left holding the pod. Await
		// deletes it when the workload merely fails to serve in time; this is the
		// same rule for the case where we stop waiting. A sandbox with no pool
		// behind it may have no idle timeout to collect it later.
		o.warm.Discard(ctx, pod.Name)
		return nil, err
	}
	if unserved != "" {
		// warm deleted the pod, so the token it carried is gone with it — the
		// failed sandbox has no URL because nothing is serving.
		return &sandbox.Status{
			ID: req.ID, PoolID: req.Pool, State: sandbox.StateFailed, Error: unserved,
		}, nil
	}
	status.State = sandbox.StateReady
	return status, nil
}

// Status returns one sandbox's state, derived from its claimed pod.
func (o *Orchestrator) Status(ctx context.Context, id string) (*sandbox.Status, error) {
	pods, err := o.warm.Claimed(ctx, "", id)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, apperrors.NotFound("sandbox", id)
	}
	status := o.statusFromPod(&pods[0])
	return &status, nil
}

// List returns every live sandbox — one per claimed pod.
func (o *Orchestrator) List(ctx context.Context) ([]sandbox.Status, error) {
	pods, err := o.warm.Claimed(ctx, "", "")
	if err != nil {
		return nil, err
	}
	statuses := make([]sandbox.Status, 0, len(pods))
	for i := range pods {
		statuses = append(statuses, o.statusFromPod(&pods[i]))
	}
	return statuses, nil
}

// statusFromPod reconstructs a sandbox from its claimed pod: the labels carry
// the id and the token its URL is built from, and warm derives the phase — all
// this package adds is the addresses and its own vocabulary.
func (o *Orchestrator) statusFromPod(pod *corev1.Pod) sandbox.Status {
	obs := o.warm.Observe(pod)
	token := pod.Labels[LabelToken]
	// The extra ports come off the stored spec, the primary off the pool — so a
	// reconstructed sandbox advertises exactly the addresses it was created with.
	var spec sandbox.Request
	if err := o.warm.Spec(pod, &spec); err != nil {
		slog.Warn("Undecodable sandbox spec on pod; extra ports unknown", "pod", pod.Name, "error", err)
	}
	status := sandbox.Status{
		ID:     obs.ClaimID,
		PoolID: obs.PoolID,
		URL:    o.addr.URL(token),
		State:  sandboxState(obs.Phase),
		Error:  obs.Error,
	}
	if spec.Port > 0 {
		status.URLs = o.addr.URLs(token, spec.Port, spec.Ports)
	}
	status.PreviewURLs = o.preview.PortURLs(pod.Labels[LabelPreviewToken], spec.Ports)
	status.PreviewURL = o.preview.PortURLTemplate(pod.Labels[LabelPreviewToken])
	// Recorded at create, so this describes the pod that is running rather than
	// whatever its pool says today — the pool may have been re-imaged or removed
	// since. Absent for a sandbox created before the shape was recorded.
	status.Image, status.CPU, status.Memory = spec.Image, spec.CPU, spec.Memory
	return status
}

// sandboxState names a phase in the sandbox vocabulary.
func sandboxState(phase warm.Phase) string {
	switch phase {
	case warm.PhaseServing:
		return sandbox.StateReady
	case warm.PhaseFailed:
		return sandbox.StateFailed
	case warm.PhaseTerminating:
		return sandbox.StateDeleting
	case warm.PhaseStarting:
	}
	return sandbox.StateCreating
}

// Delete tears the sandbox down by deleting its pod — which also destroys the
// only copy of its capability token, so a leaked URL dies with it. The slot is
// replenished by the control loop, off this path.
func (o *Orchestrator) Delete(ctx context.Context, id string) error {
	pods, err := o.warm.Claimed(ctx, "", id)
	if err != nil {
		return err
	}
	if len(pods) == 0 {
		return apperrors.NotFound("sandbox", id)
	}
	for i := range pods {
		if err := o.warm.Delete(ctx, pods[i].Name); err != nil {
			return err
		}
	}
	return nil
}

// Ready checks that the K8s API server is reachable.
func (o *Orchestrator) Ready(ctx context.Context) error { return o.warm.Ready(ctx) }

// Close stops the control loop, leaving the pods to Kubernetes.
func (o *Orchestrator) Close() error {
	o.warm.Stop()
	return nil
}

// Verify Orchestrator implements sandbox.Orchestrator.
var _ sandbox.Orchestrator = (*Orchestrator)(nil)
