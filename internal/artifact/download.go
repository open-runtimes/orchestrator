package artifact

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const defaultDownloadTimeoutSeconds = 300 // 5 minutes

// Download downloads a file from a URL.
type Download struct {
	ID             string            `json:"id"`
	In             string            `json:"in"`  // URL to download from
	Out            string            `json:"out"` // Path to write to
	Depends        string            `json:"depends,omitempty"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"` // Bounds the whole download, retries included, in seconds (default 300)
	Headers        map[string]string `json:"headers,omitempty"`

	signer Signer // injected by the runner for s3:// URLs
}

// HTTPStatusError is a download response outside 2xx. Callers that treat a
// missing object as "nothing there yet" branch on StatusCode.
type HTTPStatusError struct {
	StatusCode int

	retryAfter time.Duration
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("download failed with status %d", e.StatusCode)
}

func (e *HTTPStatusError) status() (int, time.Duration) { return e.StatusCode, e.retryAfter }

func (a *Download) ArtifactID() string   { return a.ID }
func (a *Download) ArtifactType() string { return "download" }
func (a *Download) DependsOn() string    { return a.Depends }

// SetSigner satisfies signable.
func (a *Download) SetSigner(s Signer) { a.signer = s }

// Apply downloads a file from a URL. A transient failure, in the presign or
// the download, is retried; the timeout bounds the whole download, retries
// included.
func (a *Download) Apply(ctx context.Context, root *os.Root) *Result {
	if err := root.MkdirAll(filepath.Dir(a.Out), 0o755); err != nil {
		return &Result{Status: "failed", Error: fmt.Errorf("failed to create directory: %w", err)}
	}

	timeoutSecs := a.TimeoutSeconds
	if timeoutSecs <= 0 {
		timeoutSecs = defaultDownloadTimeoutSeconds
	}
	timeout := time.Duration(timeoutSecs) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := &http.Client{Timeout: timeout}

	err := retryTransfer(ctx, a.ID, defaultTransferRetries, func() error { return a.fetch(ctx, client, root) })
	if err != nil {
		return &Result{Status: "failed", Error: err}
	}
	return &Result{Status: "success"}
}

// fetch makes one attempt at the download. The file appears at Out only when
// it is complete; a failed attempt removes what it wrote.
func (a *Download) fetch(ctx context.Context, client *http.Client, root *os.Root) error {
	req, err := buildRequest(ctx, http.MethodGet, a.In, nil, 0, a.signer, client.Timeout)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	for key, value := range a.Headers {
		req.Header.Set(key, value)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to download file: %w", redactTransferError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %w", ErrDownloadHTTPError, &HTTPStatusError{StatusCode: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header)})
	}

	tmpName := a.Out + ".partial"
	file, err := root.Create(tmpName)
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}
	defer func() {
		file.Close()
		_ = root.Remove(tmpName) // no-op after the rename; removes debris on failure
	}()

	written, err := io.Copy(file, resp.Body)
	if err != nil {
		return fmt.Errorf("failed to write file: %w", err)
	}

	if err := file.Sync(); err != nil {
		return fmt.Errorf("failed to sync file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("failed to close file: %w", err)
	}

	if err := root.Rename(tmpName, a.Out); err != nil {
		return fmt.Errorf("failed to move file into place: %w", err)
	}

	slog.Debug("Downloaded file", "bytes", written, "path", filepath.Join(root.Name(), a.Out))
	return nil
}
