package sandbox

import (
	"context"
	"orchestrator/internal/workload"
)

// Orchestrator materializes sandboxes on a backend. The backend is the source
// of truth: a claimed pod carries its sandbox id and capability token as
// labels and its spec as an annotation, so Status, List, and a service restart
// reconstruct everything by listing pods — the service holds nothing.
type Orchestrator interface {
	// Start reconciles existing warm/claimed pods and begins the
	// leader-elected replenishment and reaping loops.
	Start(ctx context.Context) error

	// Create claims a warm pod, materializes the request's artifacts on it, and
	// returns once the sandbox's contract is being served at its URL. Matching
	// warm capacity is an optimization; a valid request can always start cold.
	Create(ctx context.Context, req *Request) (*Status, error)

	// Status returns one sandbox's state, derived from the backend.
	Status(ctx context.Context, id string) (*Status, error)

	// List returns every live sandbox.
	List(ctx context.Context) ([]Status, error)

	// Delete tears the sandbox down, invalidating its URL. Its pod is
	// discarded (never reused) and the slot replenished off the request path.
	Delete(ctx context.Context, id string) error

	// Stop asks a persistent sandbox's agent for a final capture, waits for
	// its upload, then deletes it as Delete does. A failed save leaves the
	// sandbox running. Without wait it returns nil once the stop is accepted
	// (the sandbox exists and can be saved), and the save and teardown run
	// off the request, reported by the sandbox's end callback.
	Stop(ctx context.Context, id string, wait bool) (*workload.Saved, error)

	// Ready checks that the backend is reachable.
	Ready(ctx context.Context) error

	// Close releases orchestrator resources.
	Close() error
}

// Saver is a backend that can save a persistent sandbox's filesystem to its
// persist destination while it keeps running, which is how a sandbox is
// forked. Kept apart from Orchestrator so the core lifecycle stays small; a
// save while the sandbox is stopping is refused.
type Saver interface {
	Save(ctx context.Context, id string) (*workload.Saved, error)
}
