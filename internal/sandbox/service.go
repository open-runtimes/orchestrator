package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"orchestrator/internal/apperrors"
	"orchestrator/internal/artifact"
	"orchestrator/internal/deployment"
	"orchestrator/internal/observability"
	"orchestrator/internal/pool"
	"orchestrator/internal/workload"
	"regexp"
	"strings"
	"time"
)

// MaxTimeoutSeconds is the largest per-request timeout a sandbox accepts. A
// claim's artifacts are bounded by the same value, so it also sizes how long a
// create may take to answer.
const MaxTimeoutSeconds = 3600

// Validation limits, shared scale with the deployments service.
const (
	maxIDLength    = 63
	maxTimeoutSecs = MaxTimeoutSeconds
	maxArtifacts   = 64
	defaultTimeout = 300
	maxPorts       = 16
	// inlinePrefix keeps generated ids independent of operator pool identities.
	inlinePrefix = "sbx"

	// tokenBytes sizes the capability token in the hostname. 128 bits, because
	// reaching the URL is sufficient to execute code inside the sandbox — the
	// 32-bit ids that address claims would be guessable.
	tokenBytes = 16
)

var idPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// Service manages sandboxes. Stateless — pools come from config, and all
// sandbox state lives in the backend.
type Service struct {
	orchestrator Orchestrator
	metrics      *observability.Metrics // may be nil in tests
	pools        []pool.Pool
}

// NewService creates a sandbox service over the configured sandbox pools.
func NewService(orchestrator Orchestrator, metrics *observability.Metrics, pools []pool.Pool) *Service {
	return &Service{
		orchestrator: orchestrator,
		metrics:      metrics,
		pools:        pools,
	}
}

// Create validates the complete request, mints the capability token its
// hostname carries, and acquires a matching warm or direct pod — blocking
// until the sandbox's contract is served.
func (s *Service) Create(ctx context.Context, req *Request) (*Status, error) {
	if err := s.validateSource(req); err != nil {
		return nil, err
	}
	if err := workload.NormalizeEnv(req.Environment); err != nil {
		return nil, err
	}
	shape := req.Shape()
	req.Pool = ""
	p := pool.Match(s.pools, &shape)
	if p != nil {
		req.Pool = p.ID
	}
	// Generated ids no longer reveal (or depend on) an operator pool name.
	if req.ID == "" {
		id, err := generateID(inlinePrefix)
		if err != nil {
			return nil, apperrors.Internal("sandbox.generateID", err)
		}
		req.ID = id
	}
	if err := s.validate(req, &shape); err != nil {
		return nil, err
	}
	if err := validatePersistence(req); err != nil {
		return nil, err
	}
	token, err := mintToken()
	if err != nil {
		return nil, apperrors.Internal("sandbox.mintToken", err)
	}
	req.Token = token
	// A second, independent token for the public preview hosts. Minted for
	// every sandbox, cheap as it is, so one created without a preview domain
	// configured still carries one if the domain is added while it runs. A
	// caller resuming a kept sandbox hands back the one it was given, so the
	// preview links it shared keep working.
	if req.PreviewToken == "" {
		previewToken, err := mintToken()
		if err != nil {
			return nil, apperrors.Internal("sandbox.mintToken", err)
		}
		req.PreviewToken = previewToken
	}

	// The sandbox's URL is a secret, so it is never logged — the id is.
	logger := slog.With("poolId", req.Pool, "sandboxId", req.ID)
	start := time.Now()
	s.metrics.RecordPoolClaimStarted(ctx, MetricKind, req.Pool)
	status, err := s.orchestrator.Create(ctx, req)
	success := err == nil && status != nil && status.State != StateFailed
	s.metrics.RecordPoolClaimFinished(ctx, MetricKind, req.Pool, success, time.Since(start).Seconds())
	if err != nil {
		logger.Error("Sandbox creation failed", "error", err)
		return nil, err
	}
	logger.Info("Sandbox created", "status", status.State)
	return status, nil
}

// Status returns one sandbox.
func (s *Service) Status(ctx context.Context, id string) (*Status, error) {
	return s.orchestrator.Status(ctx, id)
}

// List returns the live sandboxes.
func (s *Service) List(ctx context.Context) ([]Status, error) {
	return s.orchestrator.List(ctx)
}

// Delete tears a sandbox down. Its URL dies with it: the token lives only as a
// label on the pod being deleted, so a leaked URL is dead on teardown.
//
// A synced mount flushes its delta on the way out, which is best-effort by
// design — the sync runs continuously, so missing the flush costs an interval
// rather than the session, and there is nothing here for a caller to wait on.
func (s *Service) Delete(ctx context.Context, id string) error {
	if err := s.orchestrator.Delete(ctx, id); err != nil {
		return err
	}
	slog.Info("Sandbox deleted", "sandboxId", id)
	return nil
}

// Stop saves a persistent sandbox's filesystem to its persist destination,
// then tears it down. The save is confirmed before the pod goes: a stop that
// cannot save fails and leaves the sandbox running, so its caller can retry
// rather than lose the files.
//
// Without wait it returns nil once the backend has accepted the stop, and the
// caller learns of its end from the sandbox.stopped callback.
func (s *Service) Stop(ctx context.Context, id string, wait bool) (*workload.Saved, error) {
	saved, err := s.orchestrator.Stop(ctx, id, wait)
	if err != nil {
		return nil, err
	}
	if saved == nil {
		slog.Info("Sandbox stop accepted", "sandboxId", id)
		return nil, nil //nolint:nilnil // accepted: the save runs in the background
	}
	slog.Info("Sandbox stopped", "sandboxId", id, "size", saved.Size)
	return saved, nil
}

// Save captures a persistent sandbox's filesystem to its persist destination
// and leaves it running. A caller forks the sandbox by saving it, copying the
// persist object (and its delta), and creating a new sandbox from the copy.
func (s *Service) Save(ctx context.Context, id string) (*workload.Saved, error) {
	saver, ok := s.orchestrator.(Saver)
	if !ok {
		return nil, apperrors.Validation("persist", "this backend cannot save a running sandbox")
	}
	saved, err := saver.Save(ctx, id)
	if err != nil {
		return nil, err
	}
	slog.Info("Sandbox saved", "sandboxId", id, "size", saved.Size)
	return saved, nil
}

// validateSource validates the complete pod shape every caller submits. Pools
// are matched later and never change what the caller asked to run.
func (s *Service) validateSource(req *Request) error {
	if req.Image == "" {
		return apperrors.Validation("image", "image is required")
	}
	if req.Port <= 0 || req.Port > 65535 {
		return apperrors.Validation("port", "port is required and must be 1-65535")
	}
	// An unknown tier would resolve to no RuntimeClassName at all, which means a
	// sandbox that asked to be isolated would quietly run with the platform
	// default. For untrusted code that is the worst possible failure mode, so it
	// is a rejection.
	if !deployment.ValidRuntimeClass(req.RuntimeClass) {
		return apperrors.Validation("runtimeClass",
			fmt.Sprintf("unknown isolation tier %q (want runc, gvisor or kata)", req.RuntimeClass))
	}
	if req.CPU < 0 {
		return apperrors.Validation("cpu", "cpu must not be negative")
	}
	if req.Memory < 0 {
		return apperrors.Validation("memory", "memory must not be negative")
	}
	for i := range req.Volumes {
		if err := req.Volumes[i].Validate(fmt.Sprintf("volumes[%d]", i)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) validate(req *Request, shape *pool.Spec) error {
	// No command check: a sandbox whose pool names none runs the agent the
	// backend installs into its workspace, which is the point — the image is
	// just a runtime, and it serves the contract without implementing it.
	if req.ID != "" {
		if len(req.ID) > maxIDLength {
			return apperrors.Validation("id", fmt.Sprintf("sandbox ID exceeds maximum length of %d", maxIDLength))
		}
		if !idPattern.MatchString(req.ID) {
			return apperrors.Validation("id", "sandbox ID must be an RFC-1123 label (lowercase alphanumeric, interior hyphens)")
		}
	}
	// An omitted timeout takes the default; an explicit 0 is left alone, because
	// it means "no bound" — overwriting it would cut the long-lived sessions
	// (terminals, language servers) that ask for it.
	switch {
	case req.TimeoutSeconds == nil:
		req.TimeoutSeconds = new(defaultTimeout)
	case *req.TimeoutSeconds < 0 || *req.TimeoutSeconds > maxTimeoutSecs:
		return apperrors.Validation("timeoutSeconds",
			fmt.Sprintf("timeout must be between 0 (no bound) and %d seconds", maxTimeoutSecs))
	}
	if req.IdleTimeoutSeconds < 0 {
		return apperrors.Validation("idleTimeoutSeconds", "idle timeout must be non-negative")
	}
	if err := validatePorts(req.Ports, shape.Port); err != nil {
		return err
	}
	if len(req.Artifacts) > maxArtifacts {
		return apperrors.Validation("artifacts", fmt.Sprintf("artifacts exceed maximum of %d", maxArtifacts))
	}
	for i, a := range req.Artifacts {
		if err := artifact.Validate(i, a); err != nil {
			return err
		}
	}
	return nil
}

// validatePorts checks the extra ports a sandbox asks for. The sidecar's own
// data and admin ports are refused: they are the machinery's, and exposing the
// admin one would hand out the claim surface and the request counters.
func validatePorts(ports []int, primary int) error {
	if len(ports) > maxPorts {
		return apperrors.Validation("ports", fmt.Sprintf("ports exceed maximum of %d", maxPorts))
	}
	seen := make(map[int]bool, len(ports))
	for _, port := range ports {
		switch {
		case port < 1 || port > 65535:
			return apperrors.Validation("ports", fmt.Sprintf("port %d is out of range (1-65535)", port))
		case port == workload.DefaultProxyPort || port == workload.DefaultAdminPort:
			return apperrors.Validation("ports", fmt.Sprintf("port %d is reserved by the sandbox sidecar", port))
		case port == primary:
			return apperrors.Validation("ports", fmt.Sprintf("port %d is the pool's own port and is always served", port))
		case seen[port]:
			return apperrors.Validation("ports", fmt.Sprintf("duplicate port %d", port))
		}
		seen[port] = true
	}
	return nil
}

// generateID mints a collision-resistant RFC-1123 sandbox id. It is an
// identifier, not a credential — see mintToken for the credential.
func generateID(poolID string) (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := poolID + "-" + hex.EncodeToString(b)
	if len(id) > maxIDLength {
		// Truncation can strand a leading hyphen (invalid RFC-1123 label) if
		// the cut lands inside the pool id at a hyphen boundary.
		id = strings.TrimLeft(id[len(id)-maxIDLength:], "-")
	}
	return id, nil
}

// mintToken mints the sandbox's capability token: the leading DNS label of its
// hostname, and the only thing standing between a stranger and code execution
// inside the sandbox. Independent of the id, which is caller-choosable.
func mintToken() (string, error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
