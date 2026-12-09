package sandbox

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"orchestrator/internal/apperrors"
	"orchestrator/internal/cloudevent"
	"orchestrator/internal/workload"
	"strings"
	"testing"
	"time"
)

const resumedPreview = "0123456789abcdef0123456789abcdef"

func TestValidatePersistence(t *testing.T) {
	t.Parallel()
	valid := map[string]Request{
		"plain":            {},
		"persist":          {Persist: "s3://bucket/key.tar"},
		"stop on idle":     {Persist: "s3://bucket/key.tar", IdleAction: IdleStop},
		"delete on idle":   {IdleAction: IdleDelete},
		"resumed preview":  {PreviewToken: resumedPreview},
		"https callback":   {Callback: &Callback{URL: "https://cloud.test/v1/sandboxes/callback", Key: "k"}},
		"plain callback":   {Callback: &Callback{URL: "http://cloud:80/hook"}},
		"upper-case s3url": {Persist: "S3://bucket/key.tar"},
	}
	for name, req := range valid {
		t.Run("valid "+name, func(t *testing.T) {
			if err := validatePersistence(&req); err != nil {
				t.Fatalf("want valid, got %v", err)
			}
		})
	}

	invalid := map[string]struct {
		req   Request
		field string
	}{
		"http persist":          {Request{Persist: "https://bucket/key.tar"}, "persist"},
		"credentialed persist":  {Request{Persist: "s3://p:secret@bucket/key.tar"}, "persist"},
		"persist without key":   {Request{Persist: "s3://bucket/"}, "persist"},
		"stop without persist":  {Request{IdleAction: IdleStop}, "idleAction"},
		"unknown idle action":   {Request{IdleAction: "pause"}, "idleAction"},
		"short preview":         {Request{PreviewToken: "abc"}, "previewToken"},
		"upper-case preview":    {Request{PreviewToken: strings.ToUpper(resumedPreview)}, "previewToken"},
		"callback without host": {Request{Callback: &Callback{URL: "https:///hook"}}, "callback.url"},
		"callback scheme":       {Request{Callback: &Callback{URL: "ftp://cloud/hook"}}, "callback.url"},
	}
	for name, tc := range invalid {
		t.Run("invalid "+name, func(t *testing.T) {
			err := validatePersistence(&tc.req)
			var appErr *apperrors.Error
			if !errors.As(err, &appErr) || appErr.Field != tc.field {
				t.Fatalf("want a validation error on %s, got %v", tc.field, err)
			}
		})
	}
}

// A resumed sandbox keeps its preview links: the caller hands back the preview
// token it was given, and only the agent token is new.
func TestCreate_KeepsAResumedPreviewToken(t *testing.T) {
	t.Parallel()
	svc, orch := testService()
	req := standardRequest()
	req.PreviewToken = resumedPreview
	if _, err := svc.Create(t.Context(), req); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if orch.last.PreviewToken != resumedPreview {
		t.Fatalf("preview token: got %q, want the resumed %q", orch.last.PreviewToken, resumedPreview)
	}
	if orch.last.Token == resumedPreview || !IsToken(orch.last.Token) {
		t.Fatalf("agent token: got %q, want a freshly minted one", orch.last.Token)
	}
}

func TestCreate_RejectsInvalidPersistence(t *testing.T) {
	t.Parallel()
	svc, orch := testService()
	req := standardRequest()
	req.IdleAction = IdleStop
	if _, err := svc.Create(t.Context(), req); err == nil {
		t.Fatal("want idleAction stop without persist to be refused")
	}
	if orch.last != nil {
		t.Fatal("an invalid request reached the backend")
	}
}

func TestRecorded_DropsPreviewTokenAndCallbackKey(t *testing.T) {
	t.Parallel()
	req := &Request{
		Image:        "img",
		Port:         3000,
		Persist:      "s3://bucket/key.tar",
		IdleAction:   IdleStop,
		PreviewToken: resumedPreview,
		Callback:     &Callback{URL: "https://cloud.test/hook", Key: "signing-secret"},
	}
	rec := req.Recorded(req.Shape())
	encoded := marshalJSON(t, rec)
	for _, secret := range []string{resumedPreview, "signing-secret"} {
		if strings.Contains(encoded, secret) {
			t.Errorf("Recorded() JSON leaks %q", secret)
		}
	}
	if rec.Persist != req.Persist || rec.IdleAction != IdleStop || rec.Callback == nil || rec.Callback.URL != req.Callback.URL {
		t.Errorf("Recorded() lost what teardown needs: %s", encoded)
	}
	if req.Callback.Key != "signing-secret" {
		t.Error("Recorded() mutated the request's callback")
	}
}

func TestNotifier_PostsSignedEndEvents(t *testing.T) {
	t.Parallel()
	type received struct {
		event     cloudevent.Event
		signature string
	}
	got := make(chan received, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event cloudevent.Event
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		got <- received{event, r.Header.Get("X-Signature-256")}
	}))
	t.Cleanup(srv.Close)
	n := &Notifier{Sender: cloudevent.NewSender(time.Second), Attempts: 1}
	cb := &Callback{URL: srv.URL, Key: "k"}

	n.Ended(cb, Ended{ID: "sbx-1", Reason: ReasonIdle})
	deleted := <-got
	if deleted.event.Type != EventDeleted || deleted.signature == "" {
		t.Fatalf("idle teardown: got type %q signature %q, want %s signed", deleted.event.Type, deleted.signature, EventDeleted)
	}

	n.Ended(cb, Ended{ID: "sbx-1", Reason: ReasonDeleted, Saved: &workload.Saved{ETag: "e", Size: 1}})
	if stopped := <-got; stopped.event.Type != EventStopped {
		t.Fatalf("saved teardown: got type %q, want %s", stopped.event.Type, EventStopped)
	}

	// No callback, no post.
	n.Ended(nil, Ended{ID: "sbx-2"})
	n.Ended(&Callback{}, Ended{ID: "sbx-2"})
	select {
	case r := <-got:
		t.Fatalf("posted without a callback: %+v", r.event)
	case <-time.After(50 * time.Millisecond):
	}
}
