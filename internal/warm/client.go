package warm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"orchestrator/internal/artifact"
	"orchestrator/internal/claim"
	"orchestrator/internal/config"
	"orchestrator/internal/workload"
	"strconv"
	"strings"
	"time"
)

// Client is the sidecar-facing HTTP surface — the claim POST plus the probes
// the control loops and status derivation rely on. Factored behind an
// interface so unit tests can fake pods' sidecars: fake-clientset pods have no
// reachable IPs.
type Client interface {
	// Claim POSTs the payload to the pod's sidecar with the pod's bearer
	// token. 409 → claim.ErrConflict; 422 → *claim.Poison.
	Claim(ctx context.Context, podIP, token string, req *workload.ClaimRequest) error
	// State reads the sidecar's authoritative claim record — the poison and
	// orphan-GC source of truth.
	State(ctx context.Context, podIP string) (*workload.ClaimState, error)
	// Ready reports the sidecar's /ready gate: warm-ready before a claim,
	// serving-ready after.
	Ready(ctx context.Context, podIP string) bool
	// Requests reads the sidecar's cumulative accepted-request counter — the
	// idle-teardown signal (a zero delta across a window means idle).
	Requests(ctx context.Context, podIP string) (int64, error)
	// Save asks the claimed workload for a final filesystem capture through
	// its sidecar, authenticated with the pod's bearer token, and waits for
	// the upload to finish.
	Save(ctx context.Context, podIP, token string) (*workload.Saved, error)
	// Checkpoint asks for a capture as Save does, but the workload keeps
	// serving once it is uploaded.
	Checkpoint(ctx context.Context, podIP, token string) (*workload.Saved, error)
}

// saveTimeout bounds a save: a walk of the sandbox's filesystem plus an
// upload of what changed, which a large workspace takes minutes over.
const saveTimeout = 15 * time.Minute

// httpClient talks to sidecar admin ports directly by pod IP.
type httpClient struct {
	client *http.Client
	poster claim.Poster
	s3     func() config.S3Profiles // per claim, so a rotated secret file applies; the pod never sees the keys
}

func newHTTPClient() *httpClient {
	return &httpClient{
		client: &http.Client{Timeout: 10 * time.Second},
		poster: claim.NewPoster(),
		s3:     config.LoadS3Profiles,
	}
}

// AdminURL addresses the sidecar admin port on a pod.
func adminURL(podIP, path string) string {
	return "http://" + net.JoinHostPort(podIP, strconv.Itoa(workload.DefaultAdminPort)) + path
}

func (c *httpClient) Claim(ctx context.Context, podIP, token string, req *workload.ClaimRequest) error {
	granted := *req
	profiles := c.s3()
	granted.S3Grants = artifact.GrantsFor(req.Artifacts, profiles)
	if req.Persist != "" {
		granted.S3Grants = granted.S3Grants.Merge(artifact.PersistGrants(req.Persist, profiles))
	}
	return c.poster.Post(ctx, claim.Unit{Addr: podIP, Token: token}, &granted)
}

func (c *httpClient) State(ctx context.Context, podIP string) (*workload.ClaimState, error) {
	var state workload.ClaimState
	if err := c.getJSON(ctx, adminURL(podIP, workload.ClaimStatePath), &state); err != nil {
		return nil, err
	}
	return &state, nil
}

func (c *httpClient) Ready(ctx context.Context, podIP string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, adminURL(podIP, "/ready"), nil)
	if err != nil {
		return false
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (c *httpClient) Requests(ctx context.Context, podIP string) (int64, error) {
	var stats struct {
		Requests int64 `json:"requests"`
	}
	if err := c.getJSON(ctx, adminURL(podIP, "/stats"), &stats); err != nil {
		return 0, err
	}
	return stats.Requests, nil
}

func (c *httpClient) Save(ctx context.Context, podIP, token string) (*workload.Saved, error) {
	return c.capture(ctx, podIP, token, workload.PersistSavePath)
}

func (c *httpClient) Checkpoint(ctx context.Context, podIP, token string) (*workload.Saved, error) {
	return c.capture(ctx, podIP, token, workload.PersistCheckpointPath)
}

// capture POSTs one of the sidecar's capture routes and decodes what it saved.
func (c *httpClient) capture(ctx context.Context, podIP, token, path string) (*workload.Saved, error) {
	ctx, cancel := context.WithTimeout(ctx, saveTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, adminURL(podIP, path), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	// The request's own context bounds it; the shared client's 10s would cut
	// every save short.
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &CaptureError{Status: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
	var saved workload.Saved
	if err := json.NewDecoder(resp.Body).Decode(&saved); err != nil {
		return nil, fmt.Errorf("save: %w", err)
	}
	return &saved, nil
}

// CaptureError is a capture the sidecar refused or failed, with its status.
type CaptureError struct {
	Status int
	Body   string
}

func (e *CaptureError) Error() string {
	return fmt.Sprintf("save: status %d: %s", e.Status, e.Body)
}

func (c *httpClient) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
