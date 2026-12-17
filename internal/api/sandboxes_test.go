package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"orchestrator/internal/apperrors"
	"orchestrator/internal/sandbox"
	"orchestrator/internal/workload"
	"testing"
)

// stoppingOrchestrator is a backend with one sandbox, "agent", that is
// persistent unless notPersistent is set.
type stoppingOrchestrator struct {
	notPersistent           bool
	stopped, deleted, saved int
}

func (*stoppingOrchestrator) Start(context.Context) error { return nil }
func (*stoppingOrchestrator) Create(context.Context, *sandbox.Request) (*sandbox.Status, error) {
	return &sandbox.Status{}, nil
}
func (*stoppingOrchestrator) Status(context.Context, string) (*sandbox.Status, error) {
	return &sandbox.Status{}, nil
}
func (*stoppingOrchestrator) List(context.Context) ([]sandbox.Status, error) { return nil, nil }
func (o *stoppingOrchestrator) Delete(context.Context, string) error {
	o.deleted++
	return nil
}
func (o *stoppingOrchestrator) Stop(_ context.Context, id string, wait bool) (*workload.Saved, error) {
	if o.notPersistent {
		return nil, apperrors.Conflict("sandbox " + id + " is not persistent")
	}
	o.stopped++
	if !wait {
		return nil, nil //nolint:nilnil // accepted, as the backend answers a stop that does not wait
	}
	return &workload.Saved{ETag: "etag", Size: 42}, nil
}
func (o *stoppingOrchestrator) Save(_ context.Context, id string) (*workload.Saved, error) {
	if o.notPersistent {
		return nil, apperrors.Conflict("sandbox " + id + " is not persistent")
	}
	o.saved++
	return &workload.Saved{ETag: "etag", Size: 42}, nil
}
func (*stoppingOrchestrator) Ready(context.Context) error { return nil }
func (*stoppingOrchestrator) Close() error                { return nil }

func serveSandbox(t *testing.T, orch *stoppingOrchestrator, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	registerSandboxRoutes(mux, func(h http.Handler) http.Handler { return h }, sandbox.NewService(orch, nil, nil))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, target, nil))
	return rec
}

func TestStopSandbox_SavesAndAnswersWhatWasSaved(t *testing.T) {
	t.Parallel()
	orch := &stoppingOrchestrator{}

	rec := serveSandbox(t, orch, http.MethodPost, "/v1/sandbox/agent/stop")

	if rec.Code != http.StatusOK || orch.stopped != 1 || orch.deleted != 0 {
		t.Fatalf("stop: got %d (stopped %d, deleted %d), want 200 after one stop", rec.Code, orch.stopped, orch.deleted)
	}
	var saved workload.Saved
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil || saved.ETag != "etag" || saved.Size != 42 {
		t.Fatalf("stop body: got %s (%v)", rec.Body, err)
	}
}

func TestStopSandbox_NoWaitAcceptsAndAnswersStopping(t *testing.T) {
	t.Parallel()
	orch := &stoppingOrchestrator{}

	rec := serveSandbox(t, orch, http.MethodPost, "/v1/sandbox/agent/stop?wait=false")

	if rec.Code != http.StatusAccepted || orch.stopped != 1 || orch.deleted != 0 {
		t.Fatalf("stop: got %d (stopped %d, deleted %d), want 202 after one accepted stop", rec.Code, orch.stopped, orch.deleted)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["state"] != sandbox.StateStopping {
		t.Fatalf("stop body: got %s (%v)", rec.Body, err)
	}
}

func TestStopSandbox_NoWaitNonPersistentConflicts(t *testing.T) {
	t.Parallel()
	orch := &stoppingOrchestrator{notPersistent: true}
	if rec := serveSandbox(t, orch, http.MethodPost, "/v1/sandbox/agent/stop?wait=false"); rec.Code != http.StatusConflict {
		t.Fatalf("stop non-persistent: got %d, want 409", rec.Code)
	}
}

func TestDeleteSandbox_DeletesWithoutSaving(t *testing.T) {
	t.Parallel()
	orch := &stoppingOrchestrator{}
	if rec := serveSandbox(t, orch, http.MethodDelete, "/v1/sandbox/agent"); rec.Code != http.StatusNoContent || orch.deleted != 1 || orch.stopped != 0 {
		t.Fatalf("delete: got %d (stopped %d, deleted %d), want 204 after one delete", rec.Code, orch.stopped, orch.deleted)
	}
}

func TestStopSandbox_NonPersistentSandboxConflicts(t *testing.T) {
	t.Parallel()
	orch := &stoppingOrchestrator{notPersistent: true}
	if rec := serveSandbox(t, orch, http.MethodPost, "/v1/sandbox/agent/stop"); rec.Code != http.StatusConflict || orch.deleted != 0 {
		t.Fatalf("stop non-persistent: got %d (deleted %d), want 409 and the sandbox kept", rec.Code, orch.deleted)
	}
}

func TestParseSandboxAcceptsPersistence(t *testing.T) {
	t.Parallel()
	req, err := parseSandbox([]byte(`{"image":"node:22-slim","port":3000,
		"persist":"s3://bucket/agent.tar","idleAction":"stop",
		"previewToken":"0123456789abcdef0123456789abcdef",
		"callback":{"url":"https://cloud.test/hook","key":"k"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.Persist != "s3://bucket/agent.tar" || req.IdleAction != sandbox.IdleStop || req.PreviewToken == "" || req.Callback == nil || req.Callback.Key != "k" {
		t.Fatalf("parsed: %+v", req)
	}
}

func TestSaveSandbox_SavesWithoutStopping(t *testing.T) {
	t.Parallel()
	orch := &stoppingOrchestrator{}

	// Test for SUCCESS
	rec := serveSandbox(t, orch, http.MethodPost, "/v1/sandbox/agent/save")
	if rec.Code != http.StatusOK {
		t.Fatalf("save: got %d %s, want 200", rec.Code, rec.Body)
	}
	if orch.saved != 1 || orch.stopped != 0 || orch.deleted != 0 {
		t.Fatalf("save: got %d saves, %d stops, %d deletes; want one save only", orch.saved, orch.stopped, orch.deleted)
	}

	// Test for FAILURE
	orch.notPersistent = true
	if rec := serveSandbox(t, orch, http.MethodPost, "/v1/sandbox/agent/save"); rec.Code != http.StatusConflict {
		t.Fatalf("save not persistent: got %d, want 409", rec.Code)
	}
}
