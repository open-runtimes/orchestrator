package workload

import "strconv"

// Persistence: a sandbox that keeps its filesystem across a stop. The agent
// inside the workload captures what changed since the image and restores it on
// the next boot; the sidecar holds the S3 grants for the one object that
// capture lives in, so the workload never holds a key. See docs/sandboxes.md.
const (
	// EnvPersistEndpoint tells the workload where to ask for transfer URLs.
	// Set only on a claim that names a persist destination: its absence means
	// the sandbox is not persistent and the agent restores nothing.
	EnvPersistEndpoint = "SANDBOX_PERSIST_ENDPOINT"

	// EnvPersistExclude lists, comma-separated and relative to the root,
	// paths the agent neither captures nor restores. The control plane adds
	// what the claim's mounts occupy: the sidecar makes those again on every
	// claim, and a synced mount saves its own tree.
	EnvPersistExclude = "SANDBOX_PERSIST_EXCLUDE"

	// PersistPresignPath answers POST PersistPresign with PersistURL: a
	// pre-signed URL for the claim's persist object. Loopback only — it is
	// the workload's, not the control plane's — and 404 when the claim names
	// no destination.
	PersistPresignPath = "/persist/presign"

	// PersistDeltaPresignPath answers like PersistPresignPath for the claim's
	// delta object (PersistDelta): what changed since the capture in the
	// persist object, which the agent saves over and over without rewriting
	// the whole capture. A workload that gets 404 here keeps every capture
	// in the persist object.
	PersistDeltaPresignPath = "/persist/delta/presign"

	// PersistSavePath asks the workload for a final capture and waits for its
	// upload: POST, Authorization: Bearer <claim token> → Saved. The control
	// plane calls it before deleting a sandbox it is stopping.
	PersistSavePath = "/persist/save"

	// PersistCheckpointPath asks for a capture as PersistSavePath does, but
	// the sandbox keeps running: the data plane is reopened once the upload
	// is done. The control plane calls it to fork a running sandbox, whose
	// persist object then holds the state the fork starts from. A sidecar
	// from before checkpoints answers 404.
	PersistCheckpointPath = "/persist/checkpoint"

	// AgentPersistPath is the workload contract the sidecar forwards a save
	// to: POST on the claim's primary port → Saved.
	AgentPersistPath = "/persist"
)

// PersistEndpoint is the EnvPersistEndpoint value: the sidecar's admin port on
// the pod's own loopback. The workload appends PersistPresignPath's last
// segment to it.
func PersistEndpoint() string {
	return "http://127.0.0.1:" + strconv.Itoa(DefaultAdminPort) + "/persist"
}

// PersistDelta is the delta object that goes with a persist object: the same
// key with ".delta" appended.
func PersistDelta(persist string) string {
	return persist + ".delta"
}

// PersistPresign asks for a transfer URL: GET restores, PUT saves.
type PersistPresign struct {
	Method string `json:"method"`
}

// PersistURL is a pre-signed URL for the claim's persist object.
type PersistURL struct {
	URL string `json:"url"`
}

// Saved is the result of a capture: the object's ETag and size in bytes.
type Saved struct {
	ETag string `json:"etag"`
	Size int64  `json:"size"`
}
