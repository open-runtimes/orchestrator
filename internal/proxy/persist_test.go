package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"orchestrator/internal/artifact"
	"orchestrator/internal/workload"
	"testing"
	"time"
)

const testPersist = "s3://bucket/sandboxes/sbx-1.tar"

// presignService stands in for the jobs-service grant redemption: it signs
// whatever it is asked for, so a test sees which method and object reached it.
func presignService(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			URL    string `json:"url"`
			Grant  string `json:"grant"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Grant == "" {
			http.Error(w, "bad presign", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"url": "https://signed/" + req.Method + "/" + req.URL})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// persistProxy starts a pool proxy and claims it for a persistent sandbox
// whose agent is backend.
func persistProxy(t *testing.T, backend *httptest.Server) *Proxy {
	t.Helper()
	return persistProxyWith(t, backend, artifact.Grants{
		"GET " + testPersist:            "grant-get",
		"PUT " + testPersist:            "grant-put",
		"GET " + testPersist + ".delta": "grant-delta-get",
		"PUT " + testPersist + ".delta": "grant-delta-put",
	})
}

// persistProxyWith arms a persistent claim carrying grants.
func persistProxyWith(t *testing.T, backend *httptest.Server, grants artifact.Grants) *Proxy {
	t.Helper()
	cfg := poolConfig(t)
	cfg.PresignEndpoint = presignService(t).URL
	execCh := shimReader(t, cfg.Workspace)
	p := startProxy(t, cfg)
	status := postActivate(t, p, testClaimToken, workload.ClaimRequest{
		ClaimID:  "act-persist",
		Command:  "agent",
		Port:     backendPort(t, backend),
		Persist:  testPersist,
		S3Grants: grants,
	})
	if status != http.StatusOK {
		t.Fatalf("persistent claim: got %d, want 200", status)
	}
	<-execCh
	return p
}

func postJSON(t *testing.T, url, token string, body any) (int, []byte) {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func TestPersistPresign(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(backend.Close)
	p := persistProxy(t, backend)
	url := localURL(t, p.AdminAddr(), workload.PersistPresignPath)

	for _, method := range []string{"GET", "put"} {
		status, body := postJSON(t, url, "", workload.PersistPresign{Method: method})
		if status != http.StatusOK {
			t.Fatalf("presign %s: got %d %s, want 200", method, status, body)
		}
		var signed workload.PersistURL
		if err := json.Unmarshal(body, &signed); err != nil {
			t.Fatalf("decode %q: %v", body, err)
		}
		want := "https://signed/" + map[string]string{"GET": "GET", "put": "PUT"}[method] + "/" + testPersist
		if signed.URL != want {
			t.Fatalf("presign %s: got %q, want %q", method, signed.URL, want)
		}
	}

	if status, _ := postJSON(t, url, "", workload.PersistPresign{Method: "DELETE"}); status != http.StatusBadRequest {
		t.Fatalf("presign DELETE: got %d, want 400", status)
	}
}

// The delta route signs the persist object's delta, and nothing else.
func TestPersistDeltaPresign(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(backend.Close)
	p := persistProxy(t, backend)
	url := localURL(t, p.AdminAddr(), workload.PersistDeltaPresignPath)

	status, body := postJSON(t, url, "", workload.PersistPresign{Method: "PUT"})
	if status != http.StatusOK {
		t.Fatalf("presign delta: got %d %s, want 200", status, body)
	}
	var signed workload.PersistURL
	if err := json.Unmarshal(body, &signed); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	if want := "https://signed/PUT/" + testPersist + ".delta"; signed.URL != want {
		t.Fatalf("presign delta: got %q, want %q", signed.URL, want)
	}
}

// A claim from a control plane before deltas carries no delta grants: the
// route answers 404, which tells the agent to keep every capture whole.
func TestPersistDeltaPresignWithoutDeltaGrants(t *testing.T) {
	backend := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(backend.Close)
	p := persistProxyWith(t, backend, artifact.Grants{
		"GET " + testPersist: "grant-get",
		"PUT " + testPersist: "grant-put",
	})
	url := localURL(t, p.AdminAddr(), workload.PersistDeltaPresignPath)
	if status, body := postJSON(t, url, "", workload.PersistPresign{Method: "GET"}); status != http.StatusNotFound {
		t.Fatalf("presign delta without grants: got %d %s, want 404", status, body)
	}
}

func TestPersistRoutesNotArmedWithoutPersist(t *testing.T) {
	p := startProxy(t, poolConfig(t))
	if status, _ := postJSON(t, localURL(t, p.AdminAddr(), workload.PersistPresignPath), "", workload.PersistPresign{Method: "GET"}); status != http.StatusNotFound {
		t.Fatalf("presign unarmed: got %d, want 404", status)
	}
	if status, _ := postJSON(t, localURL(t, p.AdminAddr(), workload.PersistDeltaPresignPath), "", workload.PersistPresign{Method: "GET"}); status != http.StatusNotFound {
		t.Fatalf("delta presign unarmed: got %d, want 404", status)
	}
	if status, _ := postJSON(t, localURL(t, p.AdminAddr(), workload.PersistSavePath), testClaimToken, nil); status != http.StatusNotFound {
		t.Fatalf("save unarmed: got %d, want 404", status)
	}
}

func TestPersistSave(t *testing.T) {
	var calls int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != workload.AgentPersistPath {
			http.NotFound(w, r)
			return
		}
		calls++
		_ = json.NewEncoder(w).Encode(workload.Saved{ETag: "abc", Size: 7})
	}))
	t.Cleanup(backend.Close)
	p := persistProxy(t, backend)
	url := localURL(t, p.AdminAddr(), workload.PersistSavePath)

	// Test for FAILURE: a save overwrites the only copy, so it needs the claim token.
	if status, _ := postJSON(t, url, "wrong", nil); status != http.StatusUnauthorized {
		t.Fatalf("save with bad token: got %d, want 401", status)
	}
	if calls != 0 {
		t.Fatalf("agent called %d times without a valid token", calls)
	}

	// Test for SUCCESS
	status, body := postJSON(t, url, testClaimToken, nil)
	if status != http.StatusOK {
		t.Fatalf("save: got %d %s, want 200", status, body)
	}
	var saved workload.Saved
	if err := json.Unmarshal(body, &saved); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	if saved.ETag != "abc" || saved.Size != 7 || calls != 1 {
		t.Fatalf("save: got %+v after %d calls, want etag abc size 7 after 1", saved, calls)
	}
	// The capture is final: the data plane stays closed after it.
	if !p.draining.Load() {
		t.Fatal("data plane still admits requests after the final save")
	}
	if status := getStatus(t, localURL(t, p.DataAddr(), "/")); status != http.StatusServiceUnavailable {
		t.Fatalf("data request after save: got %d, want 503", status)
	}
}

func TestPersistCheckpoint_ReopensTheDataPlane(t *testing.T) {
	var calls int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != workload.AgentPersistPath {
			http.NotFound(w, r)
			return
		}
		calls++
		_ = json.NewEncoder(w).Encode(workload.Saved{ETag: "abc", Size: 7})
	}))
	t.Cleanup(backend.Close)
	p := persistProxy(t, backend)
	url := localURL(t, p.AdminAddr(), workload.PersistCheckpointPath)

	// Test for FAILURE: a checkpoint writes over the only copy, so it needs the claim token.
	if status, _ := postJSON(t, url, "wrong", nil); status != http.StatusUnauthorized {
		t.Fatalf("checkpoint with bad token: got %d, want 401", status)
	}

	// Test for SUCCESS
	status, body := postJSON(t, url, testClaimToken, nil)
	if status != http.StatusOK || calls != 1 {
		t.Fatalf("checkpoint: got %d %s after %d calls, want 200 after 1", status, body, calls)
	}
	if p.draining.Load() {
		t.Fatal("data plane left closed after a checkpoint")
	}

	// A final save closes it for good, and no checkpoint reopens it.
	if status, _ := postJSON(t, localURL(t, p.AdminAddr(), workload.PersistSavePath), testClaimToken, nil); status != http.StatusOK {
		t.Fatalf("final save: got %d, want 200", status)
	}
	if status, _ := postJSON(t, url, testClaimToken, nil); status != http.StatusConflict {
		t.Fatalf("checkpoint after the final save: got %d, want 409", status)
	}
	if !p.draining.Load() {
		t.Fatal("a checkpoint reopened a sandbox saved for the last time")
	}
}

func TestPersistSaveRelaysAgentFailure(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "disk full", http.StatusInsufficientStorage)
	}))
	t.Cleanup(backend.Close)
	p := persistProxy(t, backend)

	status, body := postJSON(t, localURL(t, p.AdminAddr(), workload.PersistSavePath), testClaimToken, nil)
	if status != http.StatusBadGateway || !bytes.Contains(body, []byte("disk full")) {
		t.Fatalf("failed save: got %d %q, want 502 naming the agent's error", status, body)
	}
	// The pod is kept after a failed save, so it serves again.
	if p.draining.Load() {
		t.Fatal("data plane left closed after a failed save")
	}
}

func getStatus(t *testing.T, url string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// A save waits for writes in flight, but not for a reader held open: a
// followed output stream would otherwise hold every stop for the whole wait.
func TestPersistSaveWaitsForWritesNotReads(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case workload.AgentPersistPath:
			_ = json.NewEncoder(w).Encode(workload.Saved{ETag: "abc"})
		case "/stream":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(backend.Close)
	p := persistProxy(t, backend)
	p.quiesceWait = 5 * time.Second
	waitReady(t, p)
	save := localURL(t, p.AdminAddr(), workload.PersistSavePath)

	// A followed stream stays open across the save.
	streamReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, localURL(t, p.DataAddr(), "/stream"), nil)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := http.DefaultClient.Do(streamReq)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	t.Cleanup(func() { _ = stream.Body.Close() })
	if stream.StatusCode != http.StatusOK {
		t.Fatalf("open stream: got %d, want 200", stream.StatusCode)
	}

	// Test for SUCCESS: the open reader does not hold the save.
	began := time.Now()
	if status, body := postJSON(t, save, testClaimToken, nil); status != http.StatusOK {
		t.Fatalf("save: got %d %s", status, body)
	}
	if took := time.Since(began); took > 500*time.Millisecond {
		t.Fatalf("save waited %v for an open reader", took)
	}
}

// A write in flight is still waited for, so the capture holds what it wrote.
func TestPersistSaveWaitsForAWriteInFlight(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case workload.AgentPersistPath:
			_ = json.NewEncoder(w).Encode(workload.Saved{ETag: "abc"})
		case "/write":
			time.Sleep(300 * time.Millisecond)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(backend.Close)
	p := persistProxy(t, backend)
	p.quiesceWait = 5 * time.Second
	waitReady(t, p)
	save := localURL(t, p.AdminAddr(), workload.PersistSavePath)
	wrote := make(chan time.Time, 1)
	go func() {
		writeReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, localURL(t, p.DataAddr(), "/write"), nil)
		if err != nil {
			return
		}
		if resp, err := http.DefaultClient.Do(writeReq); err == nil {
			_ = resp.Body.Close()
		}
		wrote <- time.Now()
	}()
	waitFor(t, "the write in flight", func() bool { return p.writing.Load() > 0 })
	if status, body := postJSON(t, save, testClaimToken, nil); status != http.StatusOK {
		t.Fatalf("save during a write: got %d %s", status, body)
	}
	savedAt := time.Now()
	if finished := <-wrote; finished.After(savedAt) {
		t.Fatalf("save answered at %v, before the write finished at %v", savedAt, finished)
	}
}

// An upgraded connection counts as a write: a websocket terminal opens with a
// GET, then writes through its tunnel for as long as it stays open.
func TestPersistSaveCountsAnUpgradeAsAWrite(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = rw.Flush()
		<-release
	}))
	t.Cleanup(backend.Close)
	p := persistProxy(t, backend)
	waitReady(t, p)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", p.DataAddr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, "GET /terminal HTTP/1.1\r\nHost: sandbox\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read handshake: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: got %d, want 101", resp.StatusCode)
	}

	// Test for SUCCESS: the open tunnel is counted, so a save waits for it.
	if got := p.writing.Load(); got != 1 {
		t.Fatalf("writes in flight: got %d, want 1", got)
	}
}
