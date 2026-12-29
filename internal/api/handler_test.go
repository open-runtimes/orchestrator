package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"orchestrator/internal/apperrors"
	"orchestrator/internal/artifact"
	"orchestrator/internal/health"
	"orchestrator/internal/job"
	"orchestrator/internal/observability"
	"orchestrator/internal/testutil"
	"strings"
	"testing"
)

func TestRoutePattern(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /v1/jobs/{jobId}", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /internal/jobs/{jobId}/artifact", func(http.ResponseWriter, *http.Request) {})

	tests := []struct{ method, target, want string }{
		{"GET", "/livez", "/livez"},
		{"GET", "/v1/jobs/abc123", "/v1/jobs/{jobId}"},
		{"POST", "/internal/jobs/abc-def-build/artifact", "/internal/jobs/{jobId}/artifact"},
		{"GET", "/.env", "other"},
		{"GET", "/wp-includes/wlwmanifest.xml", "other"},
		{"DELETE", "/v1/jobs/abc123", "other"}, // 405: no route for this method
	}

	for _, tt := range tests {
		req := httptest.NewRequestWithContext(t.Context(), tt.method, tt.target, nil)
		got := routePattern(mux, req)
		if got != tt.want {
			t.Errorf("routePattern(%s %s) = %q, want %q", tt.method, tt.target, got, tt.want)
		}
	}
}

func TestParseSandboxRejectsPublicPoolSelection(t *testing.T) {
	t.Parallel()
	_, err := parseSandbox([]byte(`{"image":"node:22-slim","port":3000,"pool":"py"}`))
	if err == nil {
		t.Fatal("pool must be an unknown API field")
	}
}

func TestSandboxPoolRoutesAreAbsent(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	registerSandboxRoutes(mux, func(h http.Handler) http.Handler { return h }, nil)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/sandbox-pool", nil)
	if got := routePattern(mux, request); got != "other" {
		t.Fatalf("removed sandbox pool route matched %q", got)
	}
}

// The probes are mounted for every plane by registerHealthRoutes, so they are
// tested through the mux rather than through a handler method.
func TestHealthRoutes(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	registerHealthRoutes(mux, health.NewChecker(nil)) // no orchestrator: live, but not ready

	tests := []struct {
		target string
		code   int
		status health.Status
	}{
		{"/livez", http.StatusOK, health.StatusHealthy},
		{"/readyz", http.StatusServiceUnavailable, health.StatusUnhealthy},
	}
	for _, tt := range tests {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.target, nil))

		if w.Code != tt.code {
			t.Errorf("%s: expected status %d, got %d", tt.target, tt.code, w.Code)
		}
		var response health.Response
		json.NewDecoder(w.Body).Decode(&response)
		if response.Status != tt.status {
			t.Errorf("%s: expected %s, got %s", tt.target, tt.status, response.Status)
		}
	}
}

func TestHandler_CreateJob_InvalidJSON(t *testing.T) {
	t.Parallel()
	handler := &Handler{}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/jobs", bytes.NewBufferString("invalid json"))
	w := httptest.NewRecorder()

	handler.CreateJob(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestMiddleware_Logging(t *testing.T) {
	t.Parallel()
	called := false
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	handler := loggingMiddleware(inner)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if !called {
		t.Error("Inner handler was not called")
	}
}

func TestMiddleware_Recovery(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("test panic")
	})

	handler := recoveryMiddleware(inner)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()

	// Should not panic
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("Expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// Every error the API emits must be {"error": ...} JSON — including the
// stdlib mux's plain-text 404/405 fallbacks and the 415 content-type reject.
func TestMiddleware_JSONErrorShapes(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/things", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"ok": "yes"})
	})
	handler := contentTypeMiddleware(jSONErrorMiddleware(mux))

	cases := []struct {
		name, method, path, contentType string
		wantCode                        int
		wantAllow                       bool
	}{
		{"unknown route", http.MethodGet, "/nope", "", http.StatusNotFound, false},
		{"wrong method", http.MethodDelete, "/v1/things", "", http.StatusMethodNotAllowed, true},
		{"bad content type", http.MethodPost, "/v1/things", "text/plain", http.StatusUnsupportedMediaType, false},
	}
	for _, tc := range cases {
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, bytes.NewBufferString("{}"))
		if tc.contentType != "" {
			req.Header.Set("Content-Type", tc.contentType)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != tc.wantCode {
			t.Errorf("%s: status = %d, want %d", tc.name, w.Code, tc.wantCode)
		}
		if got := w.Header().Get("Content-Type"); got != "application/json" {
			t.Errorf("%s: Content-Type = %q, want application/json", tc.name, got)
		}
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["error"] == "" {
			t.Errorf("%s: body %q is not an {\"error\": ...} object (%v)", tc.name, w.Body.String(), err)
		}
		if tc.wantAllow && w.Header().Get("Allow") == "" {
			t.Errorf("%s: 405 lost its Allow header", tc.name)
		}
	}

	// Handler-written success responses pass through untouched.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/things", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"ok"`)) {
		t.Errorf("success passthrough broken: %d %s", w.Code, w.Body.String())
	}
}

func TestMiddleware_ContentType(t *testing.T) {
	t.Parallel()
	called := false
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	handler := contentTypeMiddleware(inner)

	// Test with wrong content type
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/test", bytes.NewBufferString("{}"))
	req.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("Expected status %d, got %d", http.StatusUnsupportedMediaType, w.Code)
	}

	// Test with correct content type
	called = false
	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/test", bytes.NewBufferString("{}"))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if !called {
		t.Error("Inner handler was not called")
	}
}

func TestMiddleware_CORS(t *testing.T) {
	t.Parallel()
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := cORSMiddleware(inner)

	// Test OPTIONS preflight
	req := httptest.NewRequestWithContext(t.Context(), http.MethodOptions, "/test", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected status %d, got %d", http.StatusOK, w.Code)
	}

	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("Expected CORS header")
	}
}

func TestHandler_CreateJob_MissingID(t *testing.T) {
	t.Parallel()
	handler := &Handler{}

	body := `{"image": "alpine"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/jobs", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.CreateJob(w, req)

	// Should fail because svc is nil, but first let's check the request parses
	if w.Code == http.StatusBadRequest {
		var resp map[string]string
		json.NewDecoder(w.Body).Decode(&resp)
		if resp["error"] == "" {
			t.Error("Expected error message")
		}
	}
}

func TestHandler_CreateJob_MissingImage(t *testing.T) {
	t.Parallel()
	handler := &Handler{}

	body := `{"id": "test-job"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/jobs", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.CreateJob(w, req)

	// Will fail at service level since svc is nil
	if w.Code != http.StatusInternalServerError {
		t.Logf("Status: %d", w.Code)
	}
}

func TestHandler_CreateJob_EmptyBody(t *testing.T) {
	t.Parallel()
	handler := &Handler{}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/jobs", bytes.NewBufferString(""))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.CreateJob(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandler_CreateJob_MalformedJSON(t *testing.T) {
	t.Parallel()
	handler := &Handler{}

	body := `{"id": "test", "image": alpine}` // missing quotes around alpine
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/jobs", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	handler.CreateJob(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status %d, got %d", http.StatusBadRequest, w.Code)
	}

	var resp map[string]string
	json.NewDecoder(w.Body).Decode(&resp)
	if resp["error"] == "" {
		t.Error("Expected error message in response")
	}
}

func TestHandler_GetJob_EmptyID(t *testing.T) {
	t.Parallel()
	handler := &Handler{}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/jobs/", nil)
	w := httptest.NewRecorder()

	handler.GetJob(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandler_DeleteJob_EmptyID(t *testing.T) {
	t.Parallel()
	handler := &Handler{}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/jobs/", nil)
	w := httptest.NewRecorder()

	handler.DeleteJob(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestMiddleware_ContentType_EmptyBodyAllowed(t *testing.T) {
	t.Parallel()
	called := false
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	handler := contentTypeMiddleware(inner)

	// GET requests don't need content-type
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if !called {
		t.Error("Inner handler should be called for GET requests")
	}
}

// callbackOrchestrator is a job.Orchestrator that knows one job and its
// callback destination; everything else is unused by the artifact endpoint.
type callbackOrchestrator struct {
	jobID string
	dest  *job.CallbackDest
}

func (o *callbackOrchestrator) Start(context.Context) error             { return nil }
func (o *callbackOrchestrator) Run(context.Context, *job.Request) error { return nil }
func (o *callbackOrchestrator) Stop(context.Context, string) error      { return nil }
func (o *callbackOrchestrator) Status(_ context.Context, jobID string) (*job.StatusResponse, error) {
	return nil, apperrors.NotFound("job", jobID)
}
func (o *callbackOrchestrator) List(context.Context) ([]job.StatusResponse, error) { return nil, nil }
func (o *callbackOrchestrator) ActiveJobs() int64                                  { return 0 }
func (o *callbackOrchestrator) Ready(context.Context) error                        { return nil }
func (o *callbackOrchestrator) Close() error                                       { return nil }
func (o *callbackOrchestrator) Callback(_ context.Context, jobID string) (*job.CallbackDest, error) {
	if jobID != o.jobID {
		return nil, apperrors.NotFound("job", jobID)
	}
	return o.dest, nil
}

func reportHandler(dest *job.CallbackDest) (*Handler, *[]*job.CallbackEnvelope) {
	var sent []*job.CallbackEnvelope
	callbacks := &job.CallbackEmitter{}
	callbacks.Register(func(e *job.CallbackEnvelope) { sent = append(sent, e) })
	svc := job.NewService(&callbackOrchestrator{jobID: "job-123", dest: dest}, nil, "")
	return &Handler{svc: svc, callbacks: callbacks}, &sent
}

func postReport(t *testing.T, h *Handler, jobID string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/jobs/"+jobID+"/artifact", bytes.NewReader(body))
	req.SetPathValue("jobId", jobID)
	w := httptest.NewRecorder()
	h.ReportArtifact(w, req)
	return w
}

func TestHandler_ReportArtifact(t *testing.T) {
	t.Parallel()
	handler, sent := reportHandler(&job.CallbackDest{
		URL:  "http://callbacks.test/hook",
		Key:  "job-key",
		Meta: map[string]string{"projectId": "p1"},
	})

	body, _ := json.Marshal(job.ArtifactReport{ID: "a1", Type: "upload", Status: "success"})
	w := postReport(t, handler, "job-123", body)

	if w.Code != http.StatusAccepted {
		t.Errorf("Expected status %d, got %d", http.StatusAccepted, w.Code)
	}
	if len(*sent) != 1 {
		t.Fatalf("Expected 1 report, got %d", len(*sent))
	}
	e := (*sent)[0]
	if e.CallbackURL != "http://callbacks.test/hook" || e.SigningKey != "job-key" {
		t.Errorf("delivered to %q signed with %q, want the job's callback", e.CallbackURL, e.SigningKey)
	}
	r := testutil.WireData(t, e.Payload)
	if r["jobId"] != "job-123" {
		t.Errorf("Expected jobId 'job-123', got %v", r["jobId"])
	}
	if r["artifactId"] != "a1" {
		t.Errorf("Expected artifactId 'a1', got %v", r["artifactId"])
	}
	if r["status"] != "success" {
		t.Errorf("Expected status 'success', got %v", r["status"])
	}
	if meta, _ := r["meta"].(map[string]any); meta["projectId"] != "p1" {
		t.Errorf("Expected the job's meta, got %v", r["meta"])
	}
}

// A report says what happened, never where it goes: a destination, signing
// key, filter or meta in the body is ignored in favour of the job's own.
func TestHandler_ReportArtifact_IgnoresDestinationInBody(t *testing.T) {
	t.Parallel()
	handler, sent := reportHandler(&job.CallbackDest{
		URL:  "http://callbacks.test/hook",
		Key:  "job-key",
		Meta: map[string]string{"projectId": "p1"},
	})

	body := []byte(`{"id":"a1","type":"read","status":"success",
		"callbackUrl":"http://elsewhere.test/hook","callbackKey":"other-key",
		"callbackEvents":["orchestrator.job.artifact"],"meta":{"projectId":"p2"}}`)
	if w := postReport(t, handler, "job-123", body); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusAccepted)
	}

	if len(*sent) != 1 {
		t.Fatalf("Expected 1 callback, got %d", len(*sent))
	}
	e := (*sent)[0]
	if e.CallbackURL != "http://callbacks.test/hook" || e.SigningKey != "job-key" {
		t.Errorf("delivered to %q signed with %q, want the job's callback", e.CallbackURL, e.SigningKey)
	}
	if meta, _ := testutil.WireData(t, e.Payload)["meta"].(map[string]any); meta["projectId"] != "p1" {
		t.Errorf("meta = %v, want the job's", meta)
	}
}

func TestHandler_ReportArtifact_UnknownJob(t *testing.T) {
	t.Parallel()
	handler, sent := reportHandler(&job.CallbackDest{URL: "http://callbacks.test/hook"})

	body := []byte(`{"id":"a1","type":"read","status":"success","callbackUrl":"http://elsewhere.test/hook"}`)
	if w := postReport(t, handler, "job-999", body); w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
	}
	if len(*sent) != 0 {
		t.Errorf("sent %d callbacks for an unknown job, want none", len(*sent))
	}
}

func TestHandler_ReportArtifact_JobWithoutCallback(t *testing.T) {
	t.Parallel()
	handler, sent := reportHandler(nil)

	body := []byte(`{"id":"a1","type":"read","status":"success","callbackUrl":"http://elsewhere.test/hook"}`)
	if w := postReport(t, handler, "job-123", body); w.Code != http.StatusAccepted {
		t.Errorf("status = %d, want %d", w.Code, http.StatusAccepted)
	}
	if len(*sent) != 0 {
		t.Errorf("sent %d callbacks for a job without one, want none", len(*sent))
	}
}

func TestHandler_ReportArtifact_BodyTooLarge(t *testing.T) {
	t.Parallel()
	handler, sent := reportHandler(&job.CallbackDest{URL: "http://callbacks.test/hook"})

	body := []byte(`{"id":"a1","type":"read","status":"success","content":"` + strings.Repeat("x", maxArtifactReportSize) + `"}`)
	if w := postReport(t, handler, "job-123", body); w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
	}
	if len(*sent) != 0 {
		t.Errorf("sent %d callbacks for an oversized report, want none", len(*sent))
	}
}

// The largest read a sidecar can make fits in a report, even when every byte
// of it needs escaping in JSON.
func TestHandler_ReportArtifact_LargestRead(t *testing.T) {
	t.Parallel()
	handler, sent := reportHandler(&job.CallbackDest{URL: "http://callbacks.test/hook"})

	body, err := json.Marshal(job.ArtifactReport{ID: "a1", Type: "read", Status: "success", Content: strings.Repeat("\x01", artifact.MaxReadBytes)})
	if err != nil {
		t.Fatal(err)
	}
	if w := postReport(t, handler, "job-123", body); w.Code != http.StatusAccepted {
		t.Errorf("status = %d, want %d", w.Code, http.StatusAccepted)
	}
	if len(*sent) != 1 {
		t.Errorf("sent %d callbacks, want 1", len(*sent))
	}
}

func TestHandler_ReportArtifact_InvalidJSON(t *testing.T) {
	t.Parallel()
	handler := &Handler{callbacks: &job.CallbackEmitter{}}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/jobs/job-123/artifact", bytes.NewBufferString("invalid"))
	req.SetPathValue("jobId", "job-123")
	w := httptest.NewRecorder()

	handler.ReportArtifact(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandler_ReportArtifact_MissingJobID(t *testing.T) {
	t.Parallel()
	handler := &Handler{callbacks: &job.CallbackEmitter{}}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/jobs//artifact", bytes.NewBufferString("{}"))
	// No SetPathValue — jobId will be empty string
	w := httptest.NewRecorder()

	handler.ReportArtifact(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestArtifactauthMiddleware(t *testing.T) {
	t.Parallel()

	newMux := func(apiKey string) *http.ServeMux {
		mux := http.NewServeMux()
		mw := ArtifactauthMiddleware(apiKey)
		mux.Handle("POST /internal/jobs/{jobId}/artifact", mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		})))
		return mux
	}

	tests := []struct {
		name   string
		apiKey string
		header string
		want   int
	}{
		{"no auth header", "api-key", "", http.StatusUnauthorized},
		{"malformed header", "api-key", "Basic abc", http.StatusUnauthorized},
		{"wrong token", "api-key", "Bearer nope", http.StatusUnauthorized},
		{"token for another job", "api-key", "Bearer " + job.ArtifactToken("api-key", "other-job"), http.StatusUnauthorized},
		{"valid token", "api-key", "Bearer " + job.ArtifactToken("api-key", "job-123"), http.StatusAccepted},
		{"auth disabled", "", "", http.StatusAccepted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/jobs/job-123/artifact", bytes.NewBufferString("{}"))
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			w := httptest.NewRecorder()
			newMux(tt.apiKey).ServeHTTP(w, req)
			if w.Code != tt.want {
				t.Errorf("Expected status %d, got %d", tt.want, w.Code)
			}
		})
	}
}

func TestMiddleware_RequestID(t *testing.T) {
	t.Parallel()
	var seen string
	handler := requestIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = observability.RequestID(r.Context())
	}))

	t.Run("keeps a valid caller ID", func(t *testing.T) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/jobs", nil)
		req.Header.Set(observability.RequestIDHeader, "req-abc.1")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if seen != "req-abc.1" {
			t.Errorf("context ID: got %q", seen)
		}
		if got := w.Header().Get(observability.RequestIDHeader); got != "req-abc.1" {
			t.Errorf("response header: got %q", got)
		}
	})

	for name, header := range map[string]string{"missing": "", "malformed": "bad id\r\n"} {
		t.Run(name+" ID is replaced", func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/jobs", nil)
			if header != "" {
				req.Header[observability.RequestIDHeader] = []string{header}
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if !observability.ValidRequestID(seen) || seen == header {
				t.Errorf("context ID: got %q", seen)
			}
			if got := w.Header().Get(observability.RequestIDHeader); got != seen {
				t.Errorf("response header %q does not match context ID %q", got, seen)
			}
		})
	}
}

// runRecorder is a job.Orchestrator that keeps the request it was asked to run.
type runRecorder struct {
	callbackOrchestrator
	ran *job.Request
}

func (o *runRecorder) Run(_ context.Context, req *job.Request) error {
	o.ran = req
	return nil
}

func TestHandler_CreateJob_RecordsRequestIDAndLabels(t *testing.T) {
	t.Parallel()
	orch := &runRecorder{}
	h := &Handler{svc: job.NewService(orch, nil, "")}
	handler := requestIDMiddleware(http.HandlerFunc(h.CreateJob))

	body := `{"id":"job-1","image":"alpine","labels":{"project":"p1","resource-type":"functions"}}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/jobs", strings.NewReader(body))
	req.Header.Set(observability.RequestIDHeader, "req-42")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if orch.ran == nil {
		t.Fatal("job was not run")
	}
	if orch.ran.RequestID != "req-42" {
		t.Errorf("RequestID: got %q", orch.ran.RequestID)
	}
	if orch.ran.Labels["project"] != "p1" || orch.ran.Labels["resource-type"] != "functions" {
		t.Errorf("Labels: got %v", orch.ran.Labels)
	}
}

func TestHandler_CreateJob_RequestIDNotSettableFromBody(t *testing.T) {
	t.Parallel()
	h := &Handler{svc: job.NewService(&runRecorder{}, nil, "")}
	body := `{"id":"job-1","image":"alpine","requestId":"spoofed"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/jobs", strings.NewReader(body))
	w := httptest.NewRecorder()
	h.CreateJob(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown field, got %d", w.Code)
	}
}
