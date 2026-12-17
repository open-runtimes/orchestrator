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
	"maps"
	"orchestrator/internal/apperrors"
	"orchestrator/internal/artifact"
	"orchestrator/internal/claim"
	"orchestrator/internal/config"
	"orchestrator/internal/kube"
	"orchestrator/internal/pool"
	"orchestrator/internal/sandbox"
	"orchestrator/internal/warm"
	"orchestrator/internal/workload"
	"path"
	"strings"
	"sync"
	"time"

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
	// AnnotationCallbackKey carries the key the end callback is signed with,
	// kept off the spec because it is a secret (jobs keep theirs the same way).
	AnnotationCallbackKey = "sandbox.callback-key"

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
	// notifier posts each sandbox's end to its callback.
	notifier *sandbox.Notifier
	// profiles reads the S3 profiles a persist destination must name.
	profiles func() config.S3Profiles
	// saving holds the ids of sandboxes whose idle or async stop is saving
	// off the reaper's (or the request's) path, so a slow upload neither
	// stalls anything nor starts twice.
	saving sync.Map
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

		notifier: cmp.Or(cfg.Notifier, sandbox.NewNotifier()),
		profiles: config.LoadS3Profiles,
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
		return o.idle(ctx, sandboxID)
	})
}

// Create claims an exact-shape warm pod when one is configured, otherwise
// creates the same bare pod directly. Pool choice never changes the request.
func (o *Orchestrator) Create(ctx context.Context, req *sandbox.Request) (*sandbox.Status, error) {
	// A destination no profile can grant would only fail once the agent asks
	// to restore from it, with the sandbox already claimed.
	if req.Persist != "" && artifact.PersistGrants(req.Persist, o.profiles()) == nil {
		return nil, apperrors.Validation("persist", "persist names no configured S3 profile")
	}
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
		Spec:        req.Recorded(shape),
		Labels:      tokenLabels(req),
		Annotations: callbackAnnotations(req),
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

// callbackAnnotations keeps the callback's signing key beside the spec, which
// carries its URL.
func callbackAnnotations(req *sandbox.Request) map[string]string {
	if req.Callback == nil || req.Callback.Key == "" {
		return nil
	}
	return map[string]string{AnnotationCallbackKey: req.Callback.Key}
}

// claimRequest maps the sandbox onto the sidecar claim protocol. The command
// falls back from the request to the pool to the installed agent — so the usual
// case is that nobody names one, and the image serves the contract by running
// the agent the shim dropped in its workspace.
func claimRequest(p *pool.Spec, req *sandbox.Request) *workload.ClaimRequest {
	env := req.Environment
	if req.Persist != "" {
		// The agent restores the sandbox's filesystem as it starts, from the
		// sidecar this tells it to ask.
		env = maps.Clone(req.Environment)
		if env == nil {
			env = map[string]string{}
		}
		env[workload.EnvPersistEndpoint] = workload.PersistEndpoint()
		if exclude := persistExclude(p, req.Artifacts); len(exclude) > 0 {
			// Added to what the caller excludes, never in place of it.
			if own := env[workload.EnvPersistExclude]; own != "" {
				exclude = append([]string{own}, exclude...)
			}
			env[workload.EnvPersistExclude] = strings.Join(exclude, ",")
		}
	}
	return &workload.ClaimRequest{
		ClaimID:     req.ID,
		Command:     cmp.Or(req.Command, p.Command, agentIn(p)),
		WorkDir:     workspaceIn(p),
		ArtifactDir: artifactDir(p),
		Environment: env,
		Persist:     req.Persist,
		Artifacts:   req.Artifacts,
		Port:        p.Port,
		Ports:       req.Ports,
		// A sandbox serves whatever its user starts: every port of the workload
		// is reachable, not only the declared ones.
		AnyPort:        true,
		TimeoutSeconds: req.TimeoutSeconds,
	}
}

// persistExclude is what the claim's mounts occupy, relative to the root the
// agent captures. The sidecar makes all of it again when it mounts, and a
// synced mount saves its tree itself, so the agent capturing it too would
// only make every save and restore carry the mount's whole tree. A linked
// sandbox also leaves out the files the pod keeps beside its workspace, both
// where they are and where a capture saved before the link held them, so an
// older capture does not restore them into the workspace.
func persistExclude(p *pool.Spec, artifacts []artifact.Artifact) []string {
	volume := volumeIn(p)
	var out []string
	if linked(p) {
		for _, name := range volumeFiles() {
			out = append(out,
				strings.TrimPrefix(path.Join(volume, name), "/"),
				strings.TrimPrefix(path.Join(workspacePath, name), "/"),
			)
		}
	}
	for _, a := range artifacts {
		if m, ok := a.(*artifact.Mount); ok {
			for _, p := range m.Footprint() {
				out = append(out, strings.TrimPrefix(path.Join(volume, p), "/"))
			}
		}
	}
	return out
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
	return o.end(ctx, id, sandbox.ReasonDeleted)
}

// stopTimeout bounds a stop that runs off its request, as the agent bounds
// its own background captures.
const stopTimeout = 15 * time.Minute

// Stop saves a persistent sandbox's filesystem, then deletes it. Without wait
// it accepts the stop and runs it off the request: what can be refused (a
// sandbox that is gone, or has nowhere to save) is refused here, and the save
// and teardown follow in the background, as an idle stop's do, ending in the
// sandbox.stopped callback. A save that fails keeps the pod.
//
// One stop saves a sandbox at a time, whichever started it: a waiting stop
// that finds another saving is refused, and one that does not wait is
// accepted and does nothing more.
func (o *Orchestrator) Stop(ctx context.Context, id string, wait bool) (*workload.Saved, error) {
	pods, err := o.claimed(ctx, id)
	if err != nil {
		return nil, err
	}
	if o.spec(&pods[0]).Persist == "" {
		return nil, apperrors.Conflict("sandbox " + id + " is not persistent: create it with persist to stop it")
	}
	if held, busy := o.saving.LoadOrStore(id, struct{}{}); busy {
		// A checkpoint leaves the sandbox running, so a stop that found one
		// would never happen: refuse it, and let the caller stop it again.
		if held == checkpointing {
			return nil, apperrors.Conflict("sandbox " + id + " is being saved: stop it once the save is done")
		}
		if wait {
			return nil, apperrors.Conflict("sandbox " + id + " is already stopping")
		}
		return nil, nil //nolint:nilnil // accepted: the stop already saving answers for this one
	}
	if wait {
		defer o.saving.Delete(id)
		return o.saveAndRemove(ctx, pods, sandbox.ReasonDeleted)
	}
	// The request ends with the 202; the save must not.
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
	go func() {
		defer cancel()
		defer o.saving.Delete(id)
		if _, err := o.saveAndRemove(bg, pods, sandbox.ReasonDeleted); err != nil {
			slog.Warn("Stop failed; the sandbox is kept", "sandboxId", id, "error", err)
		}
	}()
	return nil, nil //nolint:nilnil // accepted: nothing is saved yet, the callback reports it
}

// checkpointing marks a sandbox in saving whose capture is a Save, not a stop.
const checkpointing = "checkpoint"

// Save captures a persistent sandbox's filesystem without stopping it: the
// sidecar quiesces writes, the agent saves, and the data plane reopens. It
// shares the stop's lock, so a save and a stop never capture at once.
func (o *Orchestrator) Save(ctx context.Context, id string) (*workload.Saved, error) {
	pods, err := o.claimed(ctx, id)
	if err != nil {
		return nil, err
	}
	if o.spec(&pods[0]).Persist == "" {
		return nil, apperrors.Conflict("sandbox " + id + " is not persistent: create it with persist to save it")
	}
	if _, busy := o.saving.LoadOrStore(id, checkpointing); busy {
		return nil, apperrors.Conflict("sandbox " + id + " is already being saved")
	}
	defer o.saving.Delete(id)
	return o.warm.Checkpoint(ctx, &pods[0])
}

// idle is the idle timeout's teardown: a stop for a sandbox that asked for
// one, a delete otherwise. The reaper visits claims one at a time, so a stop
// saves in the background and returns at once; a stop whose save fails keeps
// the pod, and the next tick of the idle rule tries again.
func (o *Orchestrator) idle(ctx context.Context, id string) error {
	pods, err := o.claimed(ctx, id)
	if err != nil {
		return err
	}
	if spec := o.spec(&pods[0]); spec.IdleAction == sandbox.IdleStop && spec.Persist != "" {
		if _, busy := o.saving.LoadOrStore(id, struct{}{}); busy {
			return nil
		}
		go func() {
			defer o.saving.Delete(id)
			if _, err := o.saveAndRemove(ctx, pods, sandbox.ReasonIdle); err != nil {
				slog.Warn("Idle stop failed; the sandbox is kept and retried", "sandboxId", id, "error", err)
			}
		}()
		return nil
	}
	return o.end(ctx, id, sandbox.ReasonIdle)
}

func (o *Orchestrator) saveAndRemove(ctx context.Context, pods []corev1.Pod, reason string) (*workload.Saved, error) {
	pod := &pods[0]
	if o.spec(pod).Persist == "" {
		return nil, apperrors.Conflict("sandbox " + pod.Labels[LabelSandboxID] + " is not persistent: create it with persist to stop it")
	}
	saved, err := o.warm.Save(ctx, pod)
	if err != nil {
		return nil, err
	}
	if err := o.remove(ctx, pods, reason, saved); err != nil {
		return nil, err
	}
	return saved, nil
}

// end deletes a sandbox's pods and reports it.
func (o *Orchestrator) end(ctx context.Context, id, reason string) error {
	pods, err := o.claimed(ctx, id)
	if err != nil {
		return err
	}
	return o.remove(ctx, pods, reason, nil)
}

func (o *Orchestrator) claimed(ctx context.Context, id string) ([]corev1.Pod, error) {
	pods, err := o.warm.Claimed(ctx, "", id)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, apperrors.NotFound("sandbox", id)
	}
	return pods, nil
}

// remove deletes the pods, then posts the end callback once.
func (o *Orchestrator) remove(ctx context.Context, pods []corev1.Pod, reason string, saved *workload.Saved) error {
	for i := range pods {
		if err := o.warm.Delete(ctx, pods[i].Name); err != nil {
			return err
		}
	}
	pod := &pods[0]
	spec := o.spec(pod)
	if spec.Callback == nil {
		return nil
	}
	started, _ := time.Parse(time.RFC3339Nano, pod.Annotations[warm.AnnotationReservedAt])
	o.notifier.Ended(&sandbox.Callback{URL: spec.Callback.URL, Key: pod.Annotations[AnnotationCallbackKey]}, sandbox.Ended{
		ID:        pod.Labels[LabelSandboxID],
		Reason:    reason,
		StartedAt: started,
		Saved:     saved,
	})
	return nil
}

// spec reads the request a claimed pod was created from.
func (o *Orchestrator) spec(pod *corev1.Pod) sandbox.Request {
	var spec sandbox.Request
	if err := o.warm.Spec(pod, &spec); err != nil {
		slog.Warn("Undecodable sandbox spec on pod", "pod", pod.Name, "error", err)
	}
	return spec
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
