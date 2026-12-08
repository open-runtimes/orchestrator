package artifact

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"orchestrator/internal/backoff"
	"strconv"
	"time"
)

// defaultTransferRetries is how many times a download or upload is retried
// after a transient failure, so four attempts in all.
const defaultTransferRetries = 3

// Variables only so tests can shorten the waits; production never writes them.
//
//nolint:gochecknoglobals // overridden in tests, like s3Now.
var (
	// transferBackoff spaces the attempts at about 1s, 2s, 4s before jitter.
	transferBackoff = backoff.Config{Initial: time.Second, Max: 10 * time.Second}

	// maxRetryAfter caps the wait a 429 or 503 asks for with Retry-After, so a
	// server cannot park the artifact for longer than the retry is worth.
	maxRetryAfter = 30 * time.Second
)

// statusError is a non-2xx answer from the far side of a transfer: the object
// store, the download host, or the presign service.
type statusError interface {
	error
	status() (code int, retryAfter time.Duration)
}

// retryTransfer runs attempt until it succeeds, fails in a way another try
// cannot fix, or has been retried retries times. It never waits past ctx's
// deadline: when the next attempt could not start before it, the last error is
// returned at once. If ctx ends first, its error is returned. Each attempt must leave nothing behind when it fails.
func retryTransfer(ctx context.Context, artifactID string, retries int, attempt func() error) error {
	for n := 1; ; n++ {
		err := attempt()
		if err == nil {
			if n > 1 {
				slog.Info("Transfer succeeded after retry", "artifactId", artifactID, "attempt", n)
			}
			return nil
		}
		if !transient(err) {
			return err
		}
		if ctx.Err() != nil {
			return interrupted(ctx, err)
		}
		if n > retries {
			return fmt.Errorf("%w (after %d attempts)", err, n)
		}
		wait := retryDelay(n, err)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait {
			return fmt.Errorf("%w (after %d attempts)", err, n)
		}
		slog.Warn("Transfer failed, retrying", "artifactId", artifactID, "attempt", n, "backoff", wait, "error", err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return interrupted(ctx, err)
		case <-timer.C:
		}
	}
}

// interrupted is the error of a transfer whose context ended before it could
// retry: the cancellation or timeout, so the artifact is reported as that and
// not as the failure it was about to retry. The last attempt's error stays in
// the message only, since its code would otherwise win the classification.
func interrupted(ctx context.Context, err error) error {
	if errors.Is(err, ctx.Err()) {
		return err
	}
	return fmt.Errorf("%w (last attempt: %v)", ctx.Err(), err) //nolint:errorlint // %v on purpose: see above.
}

// retryDelay is how long to wait after the nth failed attempt: what the server
// asked for, capped, or else exponential backoff with equal jitter so pods that
// failed together do not retry together.
func retryDelay(n int, err error) time.Duration {
	if se, ok := errors.AsType[statusError](err); ok {
		if _, after := se.status(); after > 0 {
			return min(after, maxRetryAfter)
		}
	}
	d := backoff.Exponential(n, transferBackoff)
	return d/2 + rand.N(d/2+1)
}

// transient reports whether err is worth another attempt: a 429 or 5xx, or a
// network failure (a DNS, dial or TLS timeout, a refused, reset or dropped
// connection, an unreachable network). Any other status, and any local failure
// such as a full disk or a missing grant, is final.
func transient(err error) bool {
	if se, ok := errors.AsType[statusError](err); ok {
		code, _ := se.status()
		return code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
	}
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		return !dnsErr.IsNotFound
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// parseRetryAfter reads a Retry-After header, in seconds or as an HTTP date.
// Absent or unparseable is zero, which leaves the wait to backoff.
func parseRetryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return max(time.Duration(secs)*time.Second, 0)
	}
	if at, err := http.ParseTime(v); err == nil {
		return max(time.Until(at), 0)
	}
	return 0
}
