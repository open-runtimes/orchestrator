package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"orchestrator/internal/artifact"
	"orchestrator/internal/workload"
	"testing"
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
