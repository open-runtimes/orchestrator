package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/url"
	"orchestrator/internal/apperrors"
	"orchestrator/internal/artifact"
	"orchestrator/internal/cloudevent"
	"orchestrator/internal/workload"
	"time"
)

// Idle actions: what an idle timeout does to a sandbox.
const (
	// IdleDelete tears the sandbox down, the only behaviour before
	// persistence. The default.
	IdleDelete = "delete"
	// IdleStop saves the sandbox's filesystem to its persist destination,
	// then tears it down: its caller can start a new sandbox from the same
	// destination and find its files where it left them.
	IdleStop = "stop"
)

// Reasons a sandbox ended, as its end callback reports them.
const (
	ReasonIdle    = "idle"    // its idle timeout passed
	ReasonDeleted = "deleted" // its caller deleted (or stopped) it
)

// Callback event types. Every teardown the service performs posts exactly one.
const (
	EventStopped = "sandbox.stopped" // saved, then torn down
	EventDeleted = "sandbox.deleted" // torn down without a save
)

const eventSource = "orchestrator/sandbox"

// Callback is where a sandbox's end is reported.
type Callback struct {
	URL string `json:"url"`
	// Key signs each event (HMAC-SHA256 of the body in X-Signature-256). A
	// secret, so it is kept off the stored spec.
	Key string `json:"key,omitempty"`
}

// Ended is the data of an end callback: what ended, why, how long it ran, and
// for a stopped sandbox, the capture it left behind.
type Ended struct {
	ID        string          `json:"id"`
	Reason    string          `json:"reason"`
	StartedAt time.Time       `json:"startedAt,omitzero"`
	EndedAt   time.Time       `json:"endedAt"`
	Saved     *workload.Saved `json:"saved,omitempty"`
}

// Notifier posts end callbacks. Delivery is best-effort and off the caller's
// path: a missed callback costs the caller a reconcile, never a teardown.
type Notifier struct {
	Sender *cloudevent.Sender
	// Attempts and Backoff bound the retries of one event.
	Attempts int
	Backoff  time.Duration
}

// NewNotifier returns a notifier with the defaults the service runs with.
func NewNotifier() *Notifier {
	return &Notifier{Sender: cloudevent.NewSender(10 * time.Second), Attempts: 3, Backoff: 2 * time.Second}
}

// Ended reports one sandbox's end to its callback, if it has one.
func (n *Notifier) Ended(cb *Callback, ended Ended) {
	if n == nil || cb == nil || cb.URL == "" {
		return
	}
	eventType := EventDeleted
	if ended.Saved != nil {
		eventType = EventStopped
	}
	if ended.EndedAt.IsZero() {
		ended.EndedAt = time.Now().UTC()
	}
	event := cloudevent.New(eventType, eventSource, ended.ID, eventID(), ended)
	go func() {
		ctx := context.Background()
		for attempt := 1; ; attempt++ {
			err := n.Sender.Send(ctx, cb.URL, event, cb.Key)
			if err == nil {
				return
			}
			if attempt >= n.Attempts || cloudevent.IsClientError(err) {
				slog.Warn("Sandbox end callback failed", "sandboxId", ended.ID, "type", eventType, "error", err)
				return
			}
			time.Sleep(n.Backoff * time.Duration(attempt))
		}
	}()
}

func eventID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// validatePersistence checks the persistence and callback fields of a request.
func validatePersistence(req *Request) error {
	if req.Persist != "" {
		if err := artifact.ValidatePersistURL(req.Persist); err != nil {
			return apperrors.Validation("persist", err.Error())
		}
	}
	switch req.IdleAction {
	case "", IdleDelete:
	case IdleStop:
		if req.Persist == "" {
			return apperrors.Validation("idleAction", "idleAction stop needs a persist destination to save to")
		}
	default:
		return apperrors.Validation("idleAction", "idleAction must be delete or stop")
	}
	if req.PreviewToken != "" && !IsToken(req.PreviewToken) {
		return apperrors.Validation("previewToken", "previewToken must be 32 lowercase hex characters")
	}
	if req.Callback != nil {
		u, err := url.Parse(req.Callback.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return apperrors.Validation("callback.url", "callback url must be an http or https URL")
		}
	}
	return nil
}
