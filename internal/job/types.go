package job

import (
	"orchestrator/internal/artifact"
	"orchestrator/internal/lifecycle"
	"orchestrator/internal/volume"
)

// Request represents a request to create a new job
type Request struct {
	ID             string            `json:"id"`
	Meta           map[string]string `json:"meta"`
	Image          string            `json:"image"`
	Command        string            `json:"command"`
	CPU            float64           `json:"cpu"`
	Memory         int               `json:"memory"`
	Environment    map[string]string `json:"environment"`
	TimeoutSeconds int               `json:"timeoutSeconds"`
	Workspace      string            `json:"workspace,omitempty"` // Working directory and mount path (default: /workspace)
	Artifacts      artifact.Set      `json:"artifacts,omitempty"`
	Volumes        []volume.Volume   `json:"volumes,omitempty"` // existing Docker volumes / K8s PVCs mounted into the worker
	Callback       *Callback         `json:"callback,omitempty"`
	// PlacementKey, when the service pins nodes (KUBE_WORKLOAD_PIN_NODES),
	// prefers the same few nodes for every pod created with the same key, so
	// what a node kept from the last one (images, cached artifacts) is reused.
	// Soft: a full node never blocks the pod. Empty pins nothing.
	PlacementKey string `json:"placementKey,omitempty"`
	// Labels are attached to the job's resources (Kubernetes Job and pod
	// labels, Docker container labels) as job.label.<key>, so operators can
	// select and group jobs by what the caller knows about them. Unlike
	// Meta, they are not echoed in callbacks.
	Labels map[string]string `json:"labels,omitempty"`

	// ArtifactToken authenticates the sidecar's posts to the internal artifact
	// endpoint. Set by the Service, never by API clients — json:"-" keeps it
	// off the wire, so it can't round-trip through the API.
	ArtifactToken string `json:"-"`

	// RequestID is the correlation ID of the API request that created the
	// job, recorded on its resources (LabelRequestID). Set by the Service
	// from the request context, never from the body.
	RequestID string `json:"-"`
}

// LabelPrefix namespaces caller-supplied labels on job resources.
const LabelPrefix = "job.label."

// LabelRequestID is the annotation (Kubernetes) or label (Docker) that
// records the creating request's correlation ID.
const LabelRequestID = "job.request-id"

// ResourceLabels returns the caller's labels keyed as they appear on job
// resources.
func (r *Request) ResourceLabels() map[string]string {
	if len(r.Labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(r.Labels))
	for k, v := range r.Labels {
		out[LabelPrefix+k] = v
	}
	return out
}

// Parse decodes an API request body, rejecting unknown fields — a typo'd
// field name must fail loudly, not silently run with defaults. Strictness
// belongs at the API edge only: stored specs (labels, annotations) decode
// leniently so version skew never strands them.
func Parse(data []byte) (*Request, error) {
	var r Request
	if err := artifact.UnmarshalStrict(data, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Callback represents callback configuration for a job
type Callback struct {
	URL    string   `json:"url"`
	Events []string `json:"events"`
	Key    string   `json:"key,omitempty"` // HMAC signing key
}

// Response represents the response when a job is created
type Response struct {
	ID    string `json:"id"`
	State string `json:"status"` // "accepted"
}

// StatusResponse represents the current status of a job
type StatusResponse struct {
	ID       string `json:"id"`
	State    string `json:"status"`
	ExitCode *int   `json:"exitCode,omitempty"`
	Error    string `json:"error,omitempty"`
}

// ListResponse represents the response for listing jobs
type ListResponse struct {
	Jobs []StatusResponse `json:"jobs"`
}

// ArtifactReport is posted by the sidecar to report the result of a single artifact operation.
// The orchestrator uses it to construct and dispatch the corresponding CloudEvent.
// Where that event goes — URL, signing key, event filter, meta — is the job's
// own callback configuration, looked up by the service; nothing in the report
// can choose it. (Older sidecars still send those fields; they are ignored.)
type ArtifactReport struct {
	JobID   string `json:"jobId"`
	ID      string `json:"id"`
	Type    string `json:"type"`
	Status  string `json:"status"`
	Content any    `json:"content,omitempty"`
	// FailureReason carries an artifact.CodeError from new sidecars. Older
	// sidecars send diagnostic prose; the callback builder normalizes it.
	FailureReason string `json:"failureReason,omitempty"`
	// FailureMessage is the human-readable detail for this specific failure —
	// the offending path, status code, or decoder complaint.
	FailureMessage string `json:"failureMessage,omitempty"`

	// What the artifact turned out to be, sniffed from its header. Two axes:
	// Format is the container, Compression the codec inside it. Empty when
	// the artifact was never read far enough to tell.
	Format      string `json:"format,omitempty"`
	Compression string `json:"compression,omitempty"`

	DurationSeconds float64 `json:"durationSeconds"`
}

// State constants, shared with pkg/lifecycle.
const (
	StateAccepted  = lifecycle.StateAccepted
	StateRunning   = lifecycle.StateRunning
	StateCompleted = lifecycle.StateCompleted
	StateFailed    = lifecycle.StateFailed
	StateCancelled = lifecycle.StateCancelled
)
