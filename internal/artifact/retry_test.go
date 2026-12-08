package artifact

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"orchestrator/internal/backoff"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fastRetries shortens the wait between transfer attempts for one test.
func fastRetries(t *testing.T) {
	t.Helper()
	setTransferBackoff(t, backoff.Config{Initial: time.Millisecond, Max: 4 * time.Millisecond})
}

func setTransferBackoff(t *testing.T, cfg backoff.Config) {
	t.Helper()
	prev := transferBackoff
	transferBackoff = cfg
	t.Cleanup(func() { transferBackoff = prev })
}

// flakyServer answers its first failures requests with fail, and every later
// one with body. It counts the requests it saw.
func flakyServer(t *testing.T, failures int32, fail http.HandlerFunc, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= failures {
			fail(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

// dropConnection closes the connection without an answer, as a reset or a
// load balancer giving up would.
func dropConnection(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func readOut(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func TestDownload_RetriesServerError(t *testing.T) {
	fastRetries(t)
	srv, requests := flakyServer(t, 1, status(http.StatusServiceUnavailable), "payload")
	dir := t.TempDir()

	res := (&Download{ID: "d", In: srv.URL, Out: "out.bin"}).Apply(t.Context(), workspace(t, dir))
	if res.Error != nil {
		t.Fatalf("Apply() error = %v", res.Error)
	}
	if got := readOut(t, dir, "out.bin"); got != "payload" {
		t.Errorf("downloaded %q, want payload", got)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("server saw %d requests, want 2", n)
	}
}

// A 429 is waited out for as long as Retry-After says, not the much shorter
// backoff.
func TestDownload_HonoursRetryAfter(t *testing.T) {
	fastRetries(t)
	var first, second time.Time
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			first = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		second = time.Now()
		_, _ = w.Write([]byte("payload"))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()

	res := (&Download{ID: "d", In: srv.URL, Out: "out.bin"}).Apply(t.Context(), workspace(t, dir))
	if res.Error != nil {
		t.Fatalf("Apply() error = %v", res.Error)
	}
	if got := readOut(t, dir, "out.bin"); got != "payload" {
		t.Errorf("downloaded %q, want payload", got)
	}
	if n := requests.Load(); n != 2 {
		t.Fatalf("server saw %d requests, want 2", n)
	}
	if gap := second.Sub(first); gap < 900*time.Millisecond {
		t.Errorf("retried %s after a Retry-After of 1s", gap)
	}
}

func TestDownload_RetryAfterIsCapped(t *testing.T) {
	fastRetries(t)
	prev := maxRetryAfter
	maxRetryAfter = 10 * time.Millisecond
	t.Cleanup(func() { maxRetryAfter = prev })
	srv, requests := flakyServer(t, 1, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}, "payload")

	start := time.Now()
	res := (&Download{ID: "d", In: srv.URL, Out: "out.bin"}).Apply(t.Context(), workspace(t, t.TempDir()))
	if res.Error != nil {
		t.Fatalf("Apply() error = %v", res.Error)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("download took %s; a Retry-After of an hour must be capped", took)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("server saw %d requests, want 2", n)
	}
}

func TestDownload_RetriesDroppedConnection(t *testing.T) {
	fastRetries(t)
	srv, requests := flakyServer(t, 1, dropConnection, "payload")
	dir := t.TempDir()

	res := (&Download{ID: "d", In: srv.URL, Out: "out.bin"}).Apply(t.Context(), workspace(t, dir))
	if res.Error != nil {
		t.Fatalf("Apply() error = %v", res.Error)
	}
	if got := readOut(t, dir, "out.bin"); got != "payload" {
		t.Errorf("downloaded %q, want payload", got)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("server saw %d requests, want 2", n)
	}
}

// A connection that drops halfway through the body is retried from the start,
// and the half that arrived is not left behind or prepended.
func TestDownload_RetriesTruncatedBody(t *testing.T) {
	fastRetries(t)
	srv, requests := flakyServer(t, 1, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("half of the"))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}, "the whole payload")
	dir := t.TempDir()

	res := (&Download{ID: "d", In: srv.URL, Out: "out.bin"}).Apply(t.Context(), workspace(t, dir))
	if res.Error != nil {
		t.Fatalf("Apply() error = %v", res.Error)
	}
	if got := readOut(t, dir, "out.bin"); got != "the whole payload" {
		t.Errorf("downloaded %q, want the whole payload", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "out.bin.partial")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("partial file left behind: %v", err)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("server saw %d requests, want 2", n)
	}
}

// A 404 is the answer, not a fault: one request, and the message the caller
// maps to a user-facing reason is unchanged.
func TestDownload_ClientErrorIsFinal(t *testing.T) {
	fastRetries(t)
	srv, requests := flakyServer(t, 100, status(http.StatusNotFound), "")
	dir := t.TempDir()

	res := (&Download{ID: "d", In: srv.URL, Out: "out.bin"}).Apply(t.Context(), workspace(t, dir))
	if res.Error == nil {
		t.Fatal("a 404 must fail the download")
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
	if code := FailureCode("download", res.Error); code != ErrDownloadHTTPError {
		t.Errorf("code = %s, want %s", code, ErrDownloadHTTPError)
	}
	if msg := FailureMessage(res.Error); msg != "download failed with status 404" {
		t.Errorf("message = %q", msg)
	}
	if _, err := os.Stat(filepath.Join(dir, "out.bin")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("out.bin exists after a failed download: %v", err)
	}
}

func TestDownload_StopsAtRetryLimit(t *testing.T) {
	fastRetries(t)
	srv, requests := flakyServer(t, 100, status(http.StatusBadGateway), "")
	dir := t.TempDir()

	res := (&Download{ID: "d", In: srv.URL, Out: "out.bin"}).Apply(t.Context(), workspace(t, dir))
	if res.Error == nil {
		t.Fatal("a server that never recovers must fail the download")
	}
	if n := requests.Load(); n != defaultTransferRetries+1 {
		t.Errorf("server saw %d requests, want %d", n, defaultTransferRetries+1)
	}
	var statusErr *HTTPStatusError
	if !errors.As(res.Error, &statusErr) || statusErr.StatusCode != http.StatusBadGateway {
		t.Errorf("error = %v, want the last 502", res.Error)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("workspace holds %d entries after the download failed, want none", len(entries))
	}
}

// Cancelling the artifact ends the wait between attempts; nothing more is sent.
func TestDownload_CancelledContextStopsRetrying(t *testing.T) {
	setTransferBackoff(t, backoff.Config{Initial: 20 * time.Second, Max: 20 * time.Second})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv, requests := flakyServer(t, 100, func(w http.ResponseWriter, _ *http.Request) {
		time.AfterFunc(50*time.Millisecond, cancel)
		w.WriteHeader(http.StatusServiceUnavailable)
	}, "")

	start := time.Now()
	res := (&Download{ID: "d", In: srv.URL, Out: "out.bin"}).Apply(ctx, workspace(t, t.TempDir()))
	if res.Error == nil {
		t.Fatal("a cancelled download must fail")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("cancel took %s to stop the retry wait", took)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
	assertCanceled(t, "download", res.Error)
}

func TestUpload_CancelledContextStopsRetrying(t *testing.T) {
	setTransferBackoff(t, backoff.Config{Initial: 20 * time.Second, Max: 20 * time.Second})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv, requests := flakyServer(t, 100, func(w http.ResponseWriter, _ *http.Request) {
		time.AfterFunc(50*time.Millisecond, cancel)
		w.WriteHeader(http.StatusServiceUnavailable)
	}, "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	res := (&Upload{ID: "u", In: "in.txt", Out: srv.URL}).Apply(ctx, workspace(t, dir))
	if res.Error == nil {
		t.Fatal("a cancelled upload must fail")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("cancel took %s to stop the retry wait", took)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
	assertCanceled(t, "upload", res.Error)
}

// assertCanceled checks a transfer cancelled between attempts reports the
// cancellation, not the failure it was waiting to retry.
func assertCanceled(t *testing.T, kind string, err error) {
	t.Helper()
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if code := FailureCode(kind, err); code != ErrArtifactCanceled {
		t.Errorf("code = %s, want %s", code, ErrArtifactCanceled)
	}
}

// The download's timeout covers its retries: a wait that would outlast it is
// not started.
func TestDownload_RetriesStayWithinTimeout(t *testing.T) {
	setTransferBackoff(t, backoff.Config{Initial: 20 * time.Second, Max: 20 * time.Second})
	srv, requests := flakyServer(t, 100, status(http.StatusServiceUnavailable), "")

	start := time.Now()
	res := (&Download{ID: "d", In: srv.URL, Out: "out.bin", TimeoutSeconds: 2}).Apply(t.Context(), workspace(t, t.TempDir()))
	if res.Error == nil {
		t.Fatal("expected the 503 to fail the download")
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("download gave up after %s; it should not wait past its 2s timeout", took)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
}

// presignService answers its first failures redemptions with fail, then signs
// every URL to target.
func presignService(t *testing.T, failures int32, fail http.HandlerFunc, target string) (*GrantSigner, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= failures {
			fail(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(presignResponse{URL: target})
	}))
	t.Cleanup(srv.Close)
	return &GrantSigner{Endpoint: srv.URL, Grants: Grants{"GET s3://bucket/k": "g"}}, &requests
}

func TestDownload_RetriesPresignServerError(t *testing.T) {
	fastRetries(t)
	objects, _ := flakyServer(t, 0, nil, "object")
	signer, presigns := presignService(t, 1, status(http.StatusServiceUnavailable), objects.URL)
	dir := t.TempDir()

	a := &Download{ID: "d", In: "s3://bucket/k", Out: "out.bin"}
	a.SetSigner(signer)
	if res := a.Apply(t.Context(), workspace(t, dir)); res.Error != nil {
		t.Fatalf("Apply() error = %v", res.Error)
	}
	if got := readOut(t, dir, "out.bin"); got != "object" {
		t.Errorf("downloaded %q, want object", got)
	}
	if n := presigns.Load(); n != 2 {
		t.Errorf("presign service saw %d requests, want 2", n)
	}
}

// The production failure: the presign service did not answer within the
// signer's own client timeout.
func TestDownload_RetriesPresignTimeout(t *testing.T) {
	fastRetries(t)
	objects, _ := flakyServer(t, 0, nil, "object")
	signer, presigns := presignService(t, 1, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}, objects.URL)
	signer.Client = &http.Client{Timeout: 100 * time.Millisecond}
	dir := t.TempDir()

	a := &Download{ID: "d", In: "s3://bucket/k", Out: "out.bin"}
	a.SetSigner(signer)
	if res := a.Apply(t.Context(), workspace(t, dir)); res.Error != nil {
		t.Fatalf("Apply() error = %v", res.Error)
	}
	if got := readOut(t, dir, "out.bin"); got != "object" {
		t.Errorf("downloaded %q, want object", got)
	}
	if n := presigns.Load(); n != 2 {
		t.Errorf("presign service saw %d requests, want 2", n)
	}
}

func TestDownload_PresignRefusalIsFinal(t *testing.T) {
	fastRetries(t)
	signer, presigns := presignService(t, 100, status(http.StatusForbidden), "")

	a := &Download{ID: "d", In: "s3://bucket/k", Out: "out.bin"}
	a.SetSigner(signer)
	if res := a.Apply(t.Context(), workspace(t, t.TempDir())); res.Error == nil {
		t.Fatal("a refused grant must fail the download")
	}
	if n := presigns.Load(); n != 1 {
		t.Errorf("presign service saw %d requests, want 1", n)
	}
}

func TestUpload_RetriesTooManyRequests(t *testing.T) {
	fastRetries(t)
	srv, requests := flakyServer(t, 1, status(http.StatusTooManyRequests), "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	if res := (&Upload{ID: "u", In: "in.txt", Out: srv.URL}).Apply(t.Context(), workspace(t, dir)); res.Error != nil {
		t.Fatalf("Apply() error = %v", res.Error)
	}
	if n := requests.Load(); n != 2 {
		t.Errorf("server saw %d requests, want 2", n)
	}
}

func TestUpload_ClientErrorIsFinal(t *testing.T) {
	fastRetries(t)
	srv, requests := flakyServer(t, 100, status(http.StatusForbidden), "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	if res := (&Upload{ID: "u", In: "in.txt", Out: srv.URL}).Apply(t.Context(), workspace(t, dir)); res.Error == nil {
		t.Fatal("a 403 must fail the upload")
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
}

func TestTransient(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"dns timeout", &net.DNSError{Err: "i/o timeout", Name: "codeload.github.com", IsTimeout: true}, true},
		{"dns no such host", &net.DNSError{Err: "no such host", Name: "nowhere.invalid", IsNotFound: true}, false},
		{"connection refused", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, true},
		{"network unreachable", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}, true},
		{"429", &HTTPStatusError{StatusCode: http.StatusTooManyRequests}, true},
		{"500", &uploadError{statusCode: http.StatusInternalServerError}, true},
		{"402", &HTTPStatusError{StatusCode: http.StatusPaymentRequired}, false},
		{"presign 403", &presignStatusError{statusCode: http.StatusForbidden}, false},
		{"disk full", &fs.PathError{Op: "write", Path: "out", Err: syscall.ENOSPC}, false},
		{"no grant", errors.New("no S3 grant for GET s3://b/k"), false},
	}
	for _, tt := range tests {
		if got := transient(tt.err); got != tt.want {
			t.Errorf("transient(%s) = %v, want %v", tt.name, got, tt.want)
		}
	}
}
