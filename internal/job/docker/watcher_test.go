package docker

import (
	"context"
	"orchestrator/internal/job"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// fakeWatcher replays a fixed sequence of events with no Docker daemon.
type fakeWatcher struct {
	events []job.Signal
}

func (f *fakeWatcher) Watch(_ context.Context, _, _ string, _ time.Duration, emit func(job.Signal)) {
	for _, e := range f.events {
		emit(e)
	}
}

// blockingWatcher blocks until ctx is cancelled.
type blockingWatcher struct{}

func (b *blockingWatcher) Watch(ctx context.Context, _, _ string, _ time.Duration, _ func(job.Signal)) {
	<-ctx.Done()
}

// captureListener records all emitted job events.
type captureListener struct {
	mu     sync.Mutex
	events []*job.CallbackEnvelope
}

func (c *captureListener) record(e *job.CallbackEnvelope) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
}

func (c *captureListener) all() []*job.CallbackEnvelope {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := make([]*job.CallbackEnvelope, len(c.events))
	copy(result, c.events)
	return result
}

func (c *captureListener) types() []string {
	all := c.all()
	types := make([]string, len(all))
	for i, e := range all {
		types[i] = e.Payload.Type
	}
	return types
}

// --- tests ---

func TestExitReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		exitCode  int
		oomKilled bool
		want      string
	}{
		{"oom kill", 137, true, job.ExitReasonOOM},
		{"plain failure", 1, false, ""},
		{"sigkill without oom", 137, false, ""},
		{"child oom survived by entrypoint", 0, true, ""},
	}
	for _, tt := range tests {
		if got := exitReason(tt.exitCode, tt.oomKilled); got != tt.want {
			t.Errorf("%s: exitReason(%d, %v) = %q, want %q", tt.name, tt.exitCode, tt.oomKilled, got, tt.want)
		}
	}
}

func TestLifecycle_HappyPath(t *testing.T) {
	t.Parallel()
	ctrl := job.NewMemoryStore[dockerHandle]()
	_ = ctrl.Reserve("job-1")
	ctrl.Commit("job-1", dockerHandle{}, nil)
	emitter := &job.CallbackEmitter{}
	capture := &captureListener{}
	emitter.Register(capture.record)
	dest := &job.CallbackDest{URL: "http://example.com/cb"}

	w := &fakeWatcher{events: []job.Signal{
		job.Started{},
		job.Exited{ExitCode: 0, Duration: 2 * time.Second},
		job.Completed{},
	}}
	w.Watch(t.Context(), "sc-1", "wk-1", 0, func(s job.Signal) {
		_ = ctrl.Apply("job-1", s)
		job.EmitCallback(emitter, "job-1", "", "alpine:latest", dest, s)
	})

	entry, _ := ctrl.Get("job-1")
	if entry.State != job.StateCompleted {
		t.Errorf("want StateCompleted, got %s", entry.State)
	}
	if entry.ExitCode == nil || *entry.ExitCode != 0 {
		t.Errorf("want exit code 0, got %v", entry.ExitCode)
	}
	got := capture.types()
	want := []string{job.CallbackTypeStart, job.CallbackTypeExit, job.CallbackTypeComplete}
	if len(got) != len(want) {
		t.Fatalf("want events %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event[%d]: want %s, got %s", i, want[i], got[i])
		}
	}
}

func TestLifecycle_WorkerFailure(t *testing.T) {
	t.Parallel()
	ctrl := job.NewMemoryStore[dockerHandle]()
	_ = ctrl.Reserve("job-1")
	ctrl.Commit("job-1", dockerHandle{}, nil)
	emitter := &job.CallbackEmitter{}
	capture := &captureListener{}
	emitter.Register(capture.record)
	dest := &job.CallbackDest{URL: "http://example.com/cb"}

	w := &fakeWatcher{events: []job.Signal{
		job.Started{},
		job.Exited{ExitCode: 1, Duration: time.Second},
	}}
	w.Watch(t.Context(), "sc-1", "wk-1", 0, func(s job.Signal) {
		_ = ctrl.Apply("job-1", s)
		job.EmitCallback(emitter, "job-1", "", "alpine:latest", dest, s)
	})

	entry, _ := ctrl.Get("job-1")
	if entry.State != job.StateFailed {
		t.Errorf("want StateFailed, got %s", entry.State)
	}
	if entry.ExitCode == nil || *entry.ExitCode != 1 {
		t.Errorf("want exit code 1, got %v", entry.ExitCode)
	}
	got := capture.types()
	if len(got) != 2 || got[0] != job.CallbackTypeStart || got[1] != job.CallbackTypeExit {
		t.Errorf("want [start, exit], got %v", got)
	}
}

func TestLifecycle_SidecarCrashBeforeWorker(t *testing.T) {
	t.Parallel()
	ctrl := job.NewMemoryStore[dockerHandle]()
	_ = ctrl.Reserve("job-1")
	ctrl.Commit("job-1", dockerHandle{}, nil)
	emitter := &job.CallbackEmitter{}
	capture := &captureListener{}
	emitter.Register(capture.record)
	dest := &job.CallbackDest{URL: "http://example.com/cb"}

	w := &fakeWatcher{events: []job.Signal{
		job.Failed{Reason: "sidecar exited before inputs completed"},
	}}
	w.Watch(t.Context(), "sc-1", "wk-1", 0, func(s job.Signal) {
		_ = ctrl.Apply("job-1", s)
		job.EmitCallback(emitter, "job-1", "", "alpine:latest", dest, s)
	})

	entry, _ := ctrl.Get("job-1")
	if entry.State != job.StateFailed {
		t.Errorf("want StateFailed, got %s", entry.State)
	}
	if entry.ExitCode == nil || *entry.ExitCode != -1 {
		t.Errorf("want exit code -1, got %v", entry.ExitCode)
	}
	got := capture.types()
	if len(got) != 1 || got[0] != job.CallbackTypeExit {
		t.Errorf("want [exit], got %v", got)
	}
}

func TestLifecycle_LogDelivered(t *testing.T) {
	t.Parallel()
	ctrl := job.NewMemoryStore[dockerHandle]()
	_ = ctrl.Reserve("job-1")
	ctrl.Commit("job-1", dockerHandle{}, nil)
	emitter := &job.CallbackEmitter{}
	capture := &captureListener{}
	emitter.Register(capture.record)
	dest := &job.CallbackDest{URL: "http://example.com/cb"}

	// No event filter = all events allowed
	w := &fakeWatcher{events: []job.Signal{
		job.Started{},
		job.LogLine{Stream: "stdout", Lines: []string{"hello", "world"}},
		job.Exited{ExitCode: 0},
	}}
	w.Watch(t.Context(), "sc-1", "wk-1", 0, func(s job.Signal) {
		_ = ctrl.Apply("job-1", s)
		job.EmitCallback(emitter, "job-1", "", "alpine:latest", dest, s)
	})

	got := capture.types()
	want := []string{job.CallbackTypeStart, job.CallbackTypeLog, job.CallbackTypeExit}
	if len(got) != len(want) {
		t.Fatalf("want events %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event[%d]: want %s, got %s", i, want[i], got[i])
		}
	}
}

func TestLifecycle_LogSkippedWhenNoCallback(t *testing.T) {
	t.Parallel()
	ctrl := job.NewMemoryStore[dockerHandle]()
	_ = ctrl.Reserve("job-1")
	ctrl.Commit("job-1", dockerHandle{}, nil)
	emitter := &job.CallbackEmitter{}
	capture := &captureListener{}
	emitter.Register(capture.record)

	w := &fakeWatcher{events: []job.Signal{
		job.Started{},
		job.LogLine{Stream: "stdout", Lines: []string{"hello"}},
		job.Exited{ExitCode: 0},
	}}
	w.Watch(t.Context(), "sc-1", "wk-1", 0, func(s job.Signal) {
		_ = ctrl.Apply("job-1", s)
		job.EmitCallback(emitter, "job-1", "", "alpine:latest", nil, s)
	})

	for _, e := range capture.all() {
		if e.Payload.Type == job.CallbackTypeLog {
			t.Error("log event should not be emitted when no callback is configured")
		}
	}
}

func TestLifecycle_LogSkippedWhenFilteredOut(t *testing.T) {
	t.Parallel()
	ctrl := job.NewMemoryStore[dockerHandle]()
	_ = ctrl.Reserve("job-1")
	ctrl.Commit("job-1", dockerHandle{}, nil)
	emitter := &job.CallbackEmitter{}
	capture := &captureListener{}
	emitter.Register(capture.record)
	dest := &job.CallbackDest{URL: "http://example.com/cb", Events: []string{job.CallbackTypeStart, job.CallbackTypeExit}}

	w := &fakeWatcher{events: []job.Signal{
		job.Started{},
		job.LogLine{Stream: "stderr", Lines: []string{"warning"}},
		job.Exited{ExitCode: 0},
	}}
	w.Watch(t.Context(), "sc-1", "wk-1", 0, func(s job.Signal) {
		_ = ctrl.Apply("job-1", s)
		job.EmitCallback(emitter, "job-1", "", "alpine:latest", dest, s)
	})

	for _, e := range capture.all() {
		if e.Payload.Type == job.CallbackTypeLog {
			t.Error("log event should not be emitted when not in callback filter")
		}
	}
}

func TestSplitLinesPreservesBlankLines(t *testing.T) {
	t.Parallel()

	got := splitLines("one\n\nthree\n")
	want := []string{"one", "", "three"}
	if len(got) != len(want) {
		t.Fatalf("want %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line[%d]: want %q, got %q", i, want[i], got[i])
		}
	}
}

func TestLifecycle_ResumeNoStarted(t *testing.T) {
	t.Parallel()
	// Simulate a resumed job: worker was already running, so Watch emits
	// Exited without a leading Started.
	ctrl := job.NewMemoryStore[dockerHandle]()
	_ = ctrl.Reserve("job-1")
	ctrl.Commit("job-1", dockerHandle{}, nil)
	_ = ctrl.Apply("job-1", job.Started{})
	emitter := &job.CallbackEmitter{}
	capture := &captureListener{}
	emitter.Register(capture.record)
	dest := &job.CallbackDest{URL: "http://example.com/cb"}

	w := &fakeWatcher{events: []job.Signal{
		job.Exited{ExitCode: 0, Duration: 5 * time.Second},
	}}
	w.Watch(t.Context(), "sc-1", "wk-1", 0, func(s job.Signal) {
		_ = ctrl.Apply("job-1", s)
		job.EmitCallback(emitter, "job-1", "", "alpine:latest", dest, s)
	})

	entry, _ := ctrl.Get("job-1")
	if entry.State != job.StateCompleted {
		t.Errorf("want StateCompleted, got %s", entry.State)
	}
	for _, e := range capture.all() {
		if e.Payload.Type == job.CallbackTypeStart {
			t.Error("start event should not be emitted for resumed job")
		}
	}
	types := capture.types()
	if len(types) != 1 || types[0] != job.CallbackTypeExit {
		t.Errorf("want [exit] event, got %v", types)
	}
}

func TestLifecycle_ContextCancelled(t *testing.T) {
	t.Parallel()
	ctrl := job.NewMemoryStore[dockerHandle]()
	_ = ctrl.Reserve("job-1")
	ctrl.Commit("job-1", dockerHandle{}, nil)
	emitter := &job.CallbackEmitter{}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&blockingWatcher{}).Watch(ctx, "sc-1", "wk-1", 0, func(s job.Signal) {
			_ = ctrl.Apply("job-1", s)
			job.EmitCallback(emitter, "job-1", "", "alpine:latest", nil, s)
		})
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Watch did not return after context cancellation")
	}
}

func TestTruncateDetail(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		s    string
		max  int
		want string
	}{
		{"under the cap", "short", 10, "short"},
		{"exactly at the cap", "12345", 5, "12345"},
		{"ascii over the cap", "1234567890", 5, "12345"},
		{"cut lands mid-rune", "abécd", 3, "ab"}, // é is 2 bytes starting at index 2
		{"cut lands on a rune boundary", "abécd", 4, "abé"},
		{"multibyte only", "日本語", 4, "日"}, // 3-byte runes; 4 cuts mid-second
	}
	for _, tt := range tests {
		got := truncateDetail(tt.s, tt.max)
		if got != tt.want {
			t.Errorf("%s: truncateDetail(%q, %d) = %q, want %q", tt.name, tt.s, tt.max, got, tt.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s: truncateDetail(%q, %d) = %q is not valid UTF-8", tt.name, tt.s, tt.max, got)
		}
	}
}

// The daemon reports a time it never set as the zero year; that must not
// become a window starting in year 1.
func TestSidecarWindow(t *testing.T) {
	started, finished := sidecarWindow("2026-12-15T07:43:27.1234Z", "0001-01-01T00:00:00Z")
	if started.IsZero() || started.Nanosecond() != 123400000 {
		t.Errorf("startedAt = %v, want 07:43:27.1234", started)
	}
	if !finished.IsZero() {
		t.Errorf("finishedAt = %v, want zero for an unset time", finished)
	}
}
