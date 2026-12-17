package kubernetes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"orchestrator/internal/apperrors"
	"orchestrator/internal/cloudevent"
	"orchestrator/internal/config"
	"orchestrator/internal/sandbox"
	"orchestrator/internal/warm"
	"orchestrator/internal/workload"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

const testPersist = "s3://bucket/sandboxes/agent.tar"

type endEvent struct {
	Type      string        `json:"type"`
	Data      sandbox.Ended `json:"data"`
	signature string
}

// persistOrchestrator is a test orchestrator with an S3 profile to grant a
// persist destination from and a callback receiver.
func persistOrchestrator(t *testing.T) (*Orchestrator, *fakeSidecar, *sandbox.Callback, <-chan endEvent) {
	t.Helper()
	o, _, sidecar, cb, events := persistCluster(t)
	return o, sidecar, cb, events
}

func persistCluster(t *testing.T) (*Orchestrator, *fake.Clientset, *fakeSidecar, *sandbox.Callback, <-chan endEvent) {
	t.Helper()
	o, cs, sidecar := newTestOrchestrator(t, testPool("py"))
	o.profiles = func() config.S3Profiles {
		return config.S3Profiles{"": {Endpoint: "https://s3.test", Region: "us-east-1", AccessKeyID: "AK", SecretAccessKey: "SK"}}
	}
	o.notifier = &sandbox.Notifier{Sender: cloudevent.NewSender(time.Second), Attempts: 1}
	events := make(chan endEvent, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event endEvent
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		event.signature = r.Header.Get("X-Signature-256")
		events <- event
	}))
	t.Cleanup(srv.Close)
	addPod(t, cs, warmPodFixture(o, "py", "sbx-py-aaaaa", "10.0.0.1"))
	return o, cs, sidecar, &sandbox.Callback{URL: srv.URL, Key: "callback-secret"}, events
}

func persistentRequest(cb *sandbox.Callback) *sandbox.Request {
	req := request("agent")
	req.Persist = testPersist
	req.Callback = cb
	return req
}

func nextEvent(t *testing.T, events <-chan endEvent) endEvent {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("no end callback")
		return endEvent{}
	}
}

func TestCreate_PersistArmsTheClaim(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, _ := persistOrchestrator(t)
	if _, err := o.Create(t.Context(), persistentRequest(cb)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	claim := sidecar.last
	if claim.Persist != testPersist {
		t.Errorf("claim persist: got %q, want %q", claim.Persist, testPersist)
	}
	if claim.Environment[workload.EnvPersistEndpoint] != workload.PersistEndpoint() {
		t.Errorf("claim environment: got %v, want %s set", claim.Environment, workload.EnvPersistEndpoint)
	}
}

func TestCreate_KeepsTheCallbackKeyOffTheSpec(t *testing.T) {
	t.Parallel()
	o, cs, _, cb, _ := persistCluster(t)
	if _, err := o.Create(t.Context(), persistentRequest(cb)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	pod := getPod(t, cs, "sbx-py-aaaaa")
	if pod.Annotations[AnnotationCallbackKey] != cb.Key {
		t.Errorf("callback key annotation: got %v", pod.Annotations)
	}
	if strings.Contains(pod.Annotations[AnnotationSpec], cb.Key) {
		t.Error("the stored spec leaks the callback key")
	}
	if !strings.Contains(pod.Annotations[AnnotationSpec], cb.URL) {
		t.Error("the stored spec lost the callback URL teardown needs")
	}
}

func TestCreate_PersistNoProfileGrantsIsRefused(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, _ := persistOrchestrator(t)
	req := persistentRequest(cb)
	req.Persist = "s3://unknown@bucket/agent.tar"
	_, err := o.Create(t.Context(), req)
	var appErr *apperrors.Error
	if !errors.As(err, &appErr) || appErr.Field != "persist" {
		t.Fatalf("want a validation error on persist, got %v", err)
	}
	if sidecar.last != nil {
		t.Fatal("a destination nothing can grant still claimed a pod")
	}
}

func TestStop_SavesThenDeletesAndReportsStopped(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, events := persistOrchestrator(t)
	if _, err := o.Create(t.Context(), persistentRequest(cb)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	saved, err := o.Stop(t.Context(), "agent", true)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if saved.ETag != "etag-10.0.0.1" || sidecar.saves["10.0.0.1"] != 1 {
		t.Fatalf("save: got %+v after %d saves", saved, sidecar.saves["10.0.0.1"])
	}
	if _, err := o.Status(t.Context(), "agent"); !errors.Is(err, apperrors.ErrNotFound) {
		t.Fatalf("want the stopped sandbox gone, got %v", err)
	}

	event := nextEvent(t, events)
	if event.Type != sandbox.EventStopped || event.Data.ID != "agent" || event.Data.Saved == nil || event.Data.Saved.ETag != saved.ETag {
		t.Fatalf("end callback: got %+v", event)
	}
	if event.Data.StartedAt.IsZero() || event.signature == "" {
		t.Fatalf("end callback: want startedAt and a signature, got %+v", event)
	}
}

func TestStop_FailedSaveKeepsTheSandbox(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, events := persistOrchestrator(t)
	if _, err := o.Create(t.Context(), persistentRequest(cb)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	sidecar.saveErr = errors.New("agent unreachable")

	if _, err := o.Stop(t.Context(), "agent", true); err == nil {
		t.Fatal("want the failed save reported")
	}
	if _, err := o.Status(t.Context(), "agent"); err != nil {
		t.Fatalf("a stop that could not save must leave the sandbox running: %v", err)
	}
	select {
	case event := <-events:
		t.Fatalf("callback posted for a sandbox that did not end: %+v", event)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestStop_NotPersistentConflicts(t *testing.T) {
	t.Parallel()
	o, sidecar, _, _ := persistOrchestrator(t)
	if _, err := o.Create(t.Context(), request("agent")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := o.Stop(t.Context(), "agent", true); !errors.Is(err, apperrors.ErrConflict) {
		t.Fatalf("want a conflict stopping a sandbox with nowhere to save, got %v", err)
	}
	if len(sidecar.saves) != 0 {
		t.Fatal("a save was attempted without a persist destination")
	}
}

func TestStopNoWait_AcceptsThenSavesAndReportsStopped(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, events := persistOrchestrator(t)
	if _, err := o.Create(t.Context(), persistentRequest(cb)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if _, err := o.Stop(t.Context(), "agent", false); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// The save runs off the request; its end callback follows it.
	event := nextEvent(t, events)
	if event.Type != sandbox.EventStopped || event.Data.Reason != sandbox.ReasonDeleted || event.Data.Saved == nil {
		t.Fatalf("end callback: got %+v", event)
	}
	sidecar.mu.Lock()
	saves := sidecar.saves["10.0.0.1"]
	sidecar.mu.Unlock()
	if saves != 1 {
		t.Fatalf("async stop: got %d saves, want 1", saves)
	}
	if _, err := o.Status(t.Context(), "agent"); !errors.Is(err, apperrors.ErrNotFound) {
		t.Fatalf("want the stopped sandbox gone, got %v", err)
	}
}

func TestStopNoWait_RefusesWhatStopRefuses(t *testing.T) {
	t.Parallel()
	o, sidecar, _, _ := persistOrchestrator(t)
	if _, err := o.Stop(t.Context(), "missing", false); !errors.Is(err, apperrors.ErrNotFound) {
		t.Fatalf("want not found for a sandbox that does not exist, got %v", err)
	}
	if _, err := o.Create(t.Context(), request("agent")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := o.Stop(t.Context(), "agent", false); !errors.Is(err, apperrors.ErrConflict) {
		t.Fatalf("want a conflict stopping a sandbox with nowhere to save, got %v", err)
	}
	if len(sidecar.saves) != 0 {
		t.Fatal("a save was attempted without a persist destination")
	}
}

func TestStopNoWait_AlreadySavingIsNotStartedTwice(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, _ := persistOrchestrator(t)
	created, err := o.Create(t.Context(), persistentRequest(cb))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	o.saving.Store(created.ID, struct{}{})

	if _, err := o.Stop(t.Context(), "agent", false); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	sidecar.mu.Lock()
	defer sidecar.mu.Unlock()
	if len(sidecar.saves) != 0 {
		t.Fatalf("a second stop saved while one was running: %v", sidecar.saves)
	}
}

func TestStop_WaitingStopRefusedWhileAnotherSaves(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, _ := persistOrchestrator(t)
	created, err := o.Create(t.Context(), persistentRequest(cb))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	o.saving.Store(created.ID, struct{}{})

	if _, err := o.Stop(t.Context(), "agent", true); !errors.Is(err, apperrors.ErrConflict) {
		t.Fatalf("want a conflict while another stop saves, got %v", err)
	}
	sidecar.mu.Lock()
	defer sidecar.mu.Unlock()
	if len(sidecar.saves) != 0 {
		t.Fatalf("a second stop saved while one was running: %v", sidecar.saves)
	}
}

func TestDelete_ReportsDeleted(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, events := persistOrchestrator(t)
	if _, err := o.Create(t.Context(), persistentRequest(cb)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := o.Delete(t.Context(), "agent"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(sidecar.saves) != 0 {
		t.Fatal("a plain delete saved the sandbox")
	}
	if event := nextEvent(t, events); event.Type != sandbox.EventDeleted || event.Data.Reason != sandbox.ReasonDeleted {
		t.Fatalf("end callback: got %+v", event)
	}
}

// idleTeardown runs the idle rule over the orchestrator's single sandbox until
// it passes its timeout.
func idleTeardown(t *testing.T, o *Orchestrator, sidecar *fakeSidecar) {
	t.Helper()
	sidecar.mu.Lock()
	sidecar.requests["10.0.0.1"] = 3
	sidecar.reportClaims = true
	sidecar.mu.Unlock()
	c := o.warm.Controller(warm.NewIdleReaper(o.warm, func(ctx context.Context, _, id string) error {
		return o.idle(ctx, id)
	}).Hooks())
	t0 := time.Now()
	c.Now = func() time.Time { return t0 }
	c.TickClaims(t.Context())
	c.Now = func() time.Time { return t0.Add(61 * time.Second) }
	c.TickClaims(t.Context())
}

func TestIdle_StopActionSavesFirst(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, events := persistOrchestrator(t)
	req := persistentRequest(cb)
	req.IdleTimeoutSeconds = 60
	req.IdleAction = sandbox.IdleStop
	if _, err := o.Create(t.Context(), req); err != nil {
		t.Fatalf("Create: %v", err)
	}

	idleTeardown(t, o, sidecar)

	// The save runs off the reaper's path; its end callback follows it.
	event := nextEvent(t, events)
	if event.Type != sandbox.EventStopped || event.Data.Reason != sandbox.ReasonIdle {
		t.Fatalf("end callback: got %+v", event)
	}
	sidecar.mu.Lock()
	defer sidecar.mu.Unlock()
	if sidecar.saves["10.0.0.1"] != 1 {
		t.Fatalf("idle stop: got %d saves, want 1", sidecar.saves["10.0.0.1"])
	}
}

func TestIdle_StopAlreadySavingIsNotStartedTwice(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, _ := persistOrchestrator(t)
	req := persistentRequest(cb)
	req.IdleTimeoutSeconds = 60
	req.IdleAction = sandbox.IdleStop
	created, err := o.Create(t.Context(), req)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	o.saving.Store(created.ID, struct{}{})

	idleTeardown(t, o, sidecar)

	sidecar.mu.Lock()
	defer sidecar.mu.Unlock()
	if len(sidecar.saves) != 0 {
		t.Fatalf("a second idle stop saved while one was running: %v", sidecar.saves)
	}
}

func TestIdle_DefaultActionDeletesWithoutSaving(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, events := persistOrchestrator(t)
	req := persistentRequest(cb)
	req.IdleTimeoutSeconds = 60
	if _, err := o.Create(t.Context(), req); err != nil {
		t.Fatalf("Create: %v", err)
	}

	idleTeardown(t, o, sidecar)

	if len(sidecar.saves) != 0 {
		t.Fatal("an idle delete saved the sandbox")
	}
	event := nextEvent(t, events)
	if event.Type != sandbox.EventDeleted || event.Data.Reason != sandbox.ReasonIdle {
		t.Fatalf("end callback: got %+v", event)
	}
	if !strings.Contains(event.Data.ID, "agent") {
		t.Fatalf("end callback id: got %q", event.Data.ID)
	}
}

func TestSave_CapturesAndKeepsTheSandboxRunning(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, events := persistOrchestrator(t)
	if _, err := o.Create(t.Context(), persistentRequest(cb)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	saved, err := o.Save(t.Context(), "agent")
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if saved.ETag != "etag-10.0.0.1" || sidecar.checkpoints != 1 {
		t.Fatalf("save: got %+v after %d checkpoints, want one checkpoint", saved, sidecar.checkpoints)
	}
	if _, err := o.Status(t.Context(), "agent"); err != nil {
		t.Fatalf("a saved sandbox must keep running: %v", err)
	}
	select {
	case event := <-events:
		t.Fatalf("callback posted for a sandbox that did not end: %+v", event)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestSave_RefusesWhatCannotBeSaved(t *testing.T) {
	t.Parallel()
	o, _, cb, _ := persistOrchestrator(t)
	if _, err := o.Save(t.Context(), "missing"); !errors.Is(err, apperrors.ErrNotFound) {
		t.Fatalf("missing sandbox: want not found, got %v", err)
	}
	req := persistentRequest(cb)
	req.Persist = ""
	req.IdleAction = ""
	if _, err := o.Create(t.Context(), req); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := o.Save(t.Context(), "agent"); !errors.Is(err, apperrors.ErrConflict) {
		t.Fatalf("not persistent: want conflict, got %v", err)
	}
}

func TestSave_RefusedWhileAStopSaves(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, _ := persistOrchestrator(t)
	if _, err := o.Create(t.Context(), persistentRequest(cb)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	o.saving.Store("agent", struct{}{})

	if _, err := o.Save(t.Context(), "agent"); !errors.Is(err, apperrors.ErrConflict) {
		t.Fatalf("want conflict while another capture runs, got %v", err)
	}
	if sidecar.checkpoints != 0 {
		t.Fatalf("checkpointed %d times while a stop was saving", sidecar.checkpoints)
	}
}

func TestStopNoWait_RefusedWhileASaveRuns(t *testing.T) {
	t.Parallel()
	o, sidecar, cb, _ := persistOrchestrator(t)
	if _, err := o.Create(t.Context(), persistentRequest(cb)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	o.saving.Store("agent", checkpointing)

	// A checkpoint leaves the sandbox running, so accepting the stop would drop it.
	if _, err := o.Stop(t.Context(), "agent", false); !errors.Is(err, apperrors.ErrConflict) {
		t.Fatalf("want conflict while a save runs, got %v", err)
	}
	if sidecar.saves["10.0.0.1"] != 0 {
		t.Fatal("a refused stop saved")
	}
}
