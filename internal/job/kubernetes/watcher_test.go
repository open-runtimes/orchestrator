package kubernetes

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"orchestrator/internal/job"
	"orchestrator/internal/testutil"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

// jobTracker unit tests — drive applyPodState directly with crafted Pod
// objects to pin down each edge of the state machine without needing an
// informer.

func TestJobTracker_NodeLostAfterStart(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)

	tr := newJobTracker(w, &watchConfig{
		jobID: "node-lost-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	// First, pod reaches Running — should emit Started.
	tr.handleUpdate(t.Context(), podWithWorkerRunning())
	capture.assertHasType(t, job.CallbackTypeStart)

	// Then the node is lost: pod.Phase=Failed, worker container status may
	// still show Running (stale) — we must still emit Failed (mapped to
	// CallbackTypeExit with exit_code=-1 by EmitCallback).
	capture.reset()
	tr.handleUpdate(t.Context(), podNodeLostWithStaleRunning())
	capture.assertHasType(t, job.CallbackTypeExit)
}

func TestJobTracker_PodDeletedMidJob(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)

	tr := newJobTracker(w, &watchConfig{
		jobID: "deleted-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	tr.handleUpdate(t.Context(), podWithWorkerRunning())
	capture.assertHasType(t, job.CallbackTypeStart)

	capture.reset()
	tr.handleDelete()
	capture.assertHasType(t, job.CallbackTypeExit)
}

func TestJobTracker_PodDeletedAfterWorkerExit_EmitsComplete(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)

	tr := newJobTracker(w, &watchConfig{
		jobID: "force-deleted-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	tr.handleUpdate(t.Context(), podWithWorkerRunning())
	tr.handleUpdate(t.Context(), podWithWorkerTerminated(0, corev1.PodRunning))
	capture.assertHasType(t, job.CallbackTypeExit)

	// Pod force-deleted before a terminal phase is observed: complete must
	// still fire so consumers waiting on it aren't left hanging.
	capture.reset()
	tr.handleDelete()
	capture.assertHasType(t, job.CallbackTypeComplete)
}

func TestJobTracker_AlreadyTerminatedSkipsEmission(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)
	w.termStart = time.Now()

	tr := newJobTracker(w, &watchConfig{
		jobID: "takeover-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	// Pod created before this leadership term and finished well before it:
	// the previous leader had long since delivered its callbacks, so a
	// takeover must not replay the retention window.
	finished := w.termStart.Add(-takeoverReplay - time.Minute)
	pod := jobPodFinished(w.termStart.Add(-time.Hour), finished, finished.Add(10*time.Second), corev1.PodSucceeded)
	tr.handleUpdate(t.Context(), pod)
	if len(capture.types()) != 0 {
		t.Errorf("expected no callbacks for a pod that finished long before the takeover, got %v", capture.types())
	}
}

// The previous leader can die between the worker exiting and its exit and
// complete leaving the in-memory dispatcher. A pod that finished during the
// handover gets both again — and no Started, which the consumer already has.
func TestJobTracker_TakeoverResendsTerminalCallbacksLostInHandover(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)
	w.termStart = time.Now()

	tr := newJobTracker(w, &watchConfig{
		jobID: "handover-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	workerEnd := w.termStart.Add(-20 * time.Second)
	pod := jobPodFinished(w.termStart.Add(-time.Minute), workerEnd, workerEnd.Add(9*time.Second), corev1.PodSucceeded)
	tr.handleUpdate(t.Context(), pod)

	if got := capture.types(); !slices.Equal(got, []string{job.CallbackTypeExit, job.CallbackTypeComplete}) {
		t.Errorf("callbacks = %v, want exit then complete", got)
	}
}

// The worker exited well before the handover, so its exit went out, but the
// output upload ran on and the pod turned terminal during the handover: only
// the complete is outstanding.
func TestJobTracker_TakeoverResendsOnlyTheLostComplete(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)
	w.termStart = time.Now()

	tr := newJobTracker(w, &watchConfig{
		jobID: "slow-upload-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	workerEnd := w.termStart.Add(-takeoverReplay - 5*time.Minute)
	pod := jobPodFinished(w.termStart.Add(-time.Hour), workerEnd, w.termStart.Add(-5*time.Second), corev1.PodSucceeded)
	tr.handleUpdate(t.Context(), pod)

	if got := capture.types(); !slices.Equal(got, []string{job.CallbackTypeComplete}) {
		t.Errorf("callbacks = %v, want complete alone", got)
	}
}

// A worker that exited during the handover on a pod still uploading: the exit
// goes out again now, and the complete when the pod turns terminal.
func TestJobTracker_TakeoverResendsExitThenCompletesNormally(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)
	w.termStart = time.Now()

	tr := newJobTracker(w, &watchConfig{
		jobID: "uploading-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	workerEnd := w.termStart.Add(-10 * time.Second)
	created := w.termStart.Add(-time.Minute)
	tr.handleUpdate(t.Context(), jobPodFinished(created, workerEnd, time.Time{}, corev1.PodRunning))
	if got := capture.types(); !slices.Equal(got, []string{job.CallbackTypeExit}) {
		t.Fatalf("callbacks = %v, want exit alone while the sidecar uploads", got)
	}

	tr.handleUpdate(t.Context(), jobPodFinished(created, workerEnd, time.Now(), corev1.PodSucceeded))
	if got := capture.types(); !slices.Equal(got, []string{job.CallbackTypeExit, job.CallbackTypeComplete}) {
		t.Errorf("callbacks = %v, want exit then complete", got)
	}
}

func TestJobTracker_FastJobFirstSeenTerminal_EmitsFullLifecycle(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)
	w.termStart = time.Now().Add(-time.Minute)

	tr := newJobTracker(w, &watchConfig{
		jobID: "fast-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	// Pod created during this leadership term but first observed with the
	// worker already terminated (fast job, informer coalesced the running
	// state away). No previous leader can have emitted anything — the full
	// lifecycle must be synthesized from the terminal container status.
	pod := podWithWorkerTerminated(0, corev1.PodSucceeded)
	pod.CreationTimestamp = metav1.Now()
	tr.handleUpdate(t.Context(), pod)

	capture.assertHasType(t, job.CallbackTypeStart)
	capture.assertHasType(t, job.CallbackTypeExit)
	capture.assertHasType(t, job.CallbackTypeComplete)
}

func TestJobTracker_HappyPath(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)

	tr := newJobTracker(w, &watchConfig{
		jobID: "happy-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	tr.handleUpdate(t.Context(), podWithWorkerRunning())
	capture.assertHasType(t, job.CallbackTypeStart)

	// Worker exits while the artifact sidecar is still processing post-job
	// artifacts: exit fires, complete does not.
	capture.reset()
	tr.handleUpdate(t.Context(), podWithWorkerTerminated(0, corev1.PodRunning))
	capture.assertHasType(t, job.CallbackTypeExit)
	if slices.Contains(capture.types(), job.CallbackTypeComplete) {
		t.Errorf("complete must not fire before the pod terminates, got %v", capture.types())
	}

	// Sidecar finishes and the pod reaches a terminal phase: complete fires.
	capture.reset()
	tr.handleUpdate(t.Context(), podWithWorkerTerminated(0, corev1.PodSucceeded))
	capture.assertHasType(t, job.CallbackTypeComplete)
}

func TestJobTracker_OOMKilledWorker_ExitCarriesReason(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)

	var reasons []string
	w.emitter.Register(func(e *job.CallbackEnvelope) {
		if e.Payload.Type == job.CallbackTypeExit {
			reason, _ := testutil.WireData(t, e.Payload)["reason"].(string)
			reasons = append(reasons, reason)
		}
	})

	tr := newJobTracker(w, &watchConfig{
		jobID: "oom-job",
		image: "alpine:latest",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	tr.handleUpdate(t.Context(), podWithWorkerRunning())
	pod := podWithWorkerTerminated(137, corev1.PodRunning)
	pod.Status.ContainerStatuses[0].State.Terminated.Reason = "OOMKilled"
	tr.handleUpdate(t.Context(), pod)

	capture.assertHasType(t, job.CallbackTypeExit)
	if len(reasons) != 1 || reasons[0] != job.ExitReasonOOM {
		t.Errorf("want exit reason %q, got %v", job.ExitReasonOOM, reasons)
	}
}

// The complete callback spans the pod's working window — input download to the
// end of the output upload — not just the worker, whose run alone is what the
// exit callback reports. Timings are those of a real fra1 build job.
func TestJobTracker_CompleteCarriesPodWorkingWindow(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)

	var complete map[string]any
	w.emitter.Register(func(e *job.CallbackEnvelope) {
		if e.Payload.Type == job.CallbackTypeComplete {
			complete = testutil.WireData(t, e.Payload)
		}
	})

	tr := newJobTracker(w, &watchConfig{
		jobID: "windowed-job",
		image: "openruntimes/node:v5-22",
		dest:  &job.CallbackDest{URL: "https://cb.example"},
	})

	preStart := time.Date(2026, 12, 15, 7, 43, 27, 0, time.UTC)
	workerStart := preStart.Add(2 * time.Second)
	workerEnd := workerStart.Add(4 * time.Second)
	uploadEnd := workerEnd.Add(9 * time.Second)

	tr.handleUpdate(t.Context(), podWithWorkerRunning())
	tr.handleUpdate(t.Context(), podWithWorkerTerminated(0, corev1.PodRunning))

	pod := podWithWorkerTerminated(0, corev1.PodSucceeded)
	pod.Status.ContainerStatuses[0].State.Terminated.StartedAt = metav1.NewTime(workerStart)
	pod.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.NewTime(workerEnd)
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
		terminatedStatus(ContainerArtifactPre, preStart, workerStart),
		terminatedStatus(ContainerSidecar, preStart.Add(time.Second), uploadEnd),
	}
	tr.handleUpdate(t.Context(), pod)

	if complete == nil {
		t.Fatalf("no complete callback, got %v", capture.types())
	}
	if complete["startedAt"] != "2026-12-15T07:43:27Z" || complete["finishedAt"] != "2026-12-15T07:43:42Z" {
		t.Errorf("window = %v → %v, want artifact-pre start → sidecar exit", complete["startedAt"], complete["finishedAt"])
	}
	if complete["durationSeconds"] != 15.0 {
		t.Errorf("durationSeconds = %v, want 15 (not the worker's 4)", complete["durationSeconds"])
	}
}

// A pod whose sidecar never recorded an exit still reports when its last
// container stopped, rather than no end at all.
func TestWorkingWindow_FallsBackToLatestContainerExit(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 15, 7, 43, 27, 0, time.UTC)
	pod := podWithWorkerTerminated(1, corev1.PodFailed)
	pod.Status.ContainerStatuses[0].State.Terminated.FinishedAt = metav1.NewTime(start.Add(8 * time.Second))
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
		terminatedStatus(ContainerArtifactPre, start, start.Add(2*time.Second)),
		{Name: ContainerSidecar},
	}

	startedAt, finishedAt := workingWindow(pod)
	if !startedAt.Equal(start) || !finishedAt.Equal(start.Add(8*time.Second)) {
		t.Errorf("window = %v → %v, want %v → %v", startedAt, finishedAt, start, start.Add(8*time.Second))
	}
}

// A tracker built from a pod names its terminal events after the pod, so a
// re-sent exit has the id of the original and a rerun of the job id does not.
func TestJobTracker_TerminalEventIDsNameThePod(t *testing.T) {
	t.Parallel()
	_, w := newTrackerFixture(t)
	w.termStart = time.Now()

	var ids []string
	w.emitter.Register(func(e *job.CallbackEnvelope) {
		if e.Payload.Type == job.CallbackTypeExit || e.Payload.Type == job.CallbackTypeComplete {
			ids = append(ids, e.Payload.ID)
		}
	})

	workerEnd := w.termStart.Add(-20 * time.Second)
	pod := jobPodFinished(w.termStart.Add(-time.Minute), workerEnd, workerEnd.Add(9*time.Second), corev1.PodSucceeded)
	pod.UID = "0b4f1c"
	pod.Labels = map[string]string{LabelJobID: "rebuilt-job"}
	pod.Annotations = map[string]string{AnnotationCallbackURL: "https://cb.example"}
	newJobTracker(w, watchConfigFromPod(pod)).handleUpdate(t.Context(), pod)

	if !slices.Equal(ids, []string{"rebuilt-job-0b4f1c-exit", "rebuilt-job-0b4f1c-complete"}) {
		t.Errorf("terminal ids = %v, want rebuilt-job-0b4f1c-exit, rebuilt-job-0b4f1c-complete", ids)
	}
}

// --- helpers ---

type eventCapture struct {
	mu     sync.Mutex
	events []string
}

func (c *eventCapture) register(emitter *job.CallbackEmitter) {
	emitter.Register(func(e *job.CallbackEnvelope) {
		if e.Payload == nil {
			return
		}
		c.mu.Lock()
		c.events = append(c.events, e.Payload.Type)
		c.mu.Unlock()
	})
}

func (c *eventCapture) types() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.events))
	copy(out, c.events)
	return out
}

func (c *eventCapture) reset() {
	c.mu.Lock()
	c.events = nil
	c.mu.Unlock()
}

// assertHasType asserts that at least one event of the given type has been
// observed. Tolerates additional log events that stream from the background
// goroutine.
func (c *eventCapture) assertHasType(t *testing.T, want string) {
	t.Helper()
	if slices.Contains(c.types(), want) {
		return
	}
	t.Errorf("expected event of type %q, got %v", want, c.types())
}

func newTrackerFixture(t *testing.T) (*eventCapture, *k8sLifecycleWatcher) {
	t.Helper()
	capture := &eventCapture{}
	emitter := &job.CallbackEmitter{}
	capture.register(emitter)
	w := newK8sLifecycleWatcher(fake.NewClientset(), "test", emitter, 0)
	return capture, w
}

func podWithWorkerRunning() *corev1.Pod {
	return &corev1.Pod{
		Name: "pod-1", Namespace: "test",
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: ContainerWorker,
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()},
					},
				},
			},
		},
	}
}

func podWithWorkerTerminated(exitCode int32, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		Name: "pod-1", Namespace: "test",
		Status: corev1.PodStatus{
			Phase: phase,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: ContainerWorker,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode:   exitCode,
							StartedAt:  metav1.Now(),
							FinishedAt: metav1.Now(),
						},
					},
				},
			},
		},
	}
}

func terminatedStatus(name string, started, finished time.Time) corev1.ContainerStatus {
	return corev1.ContainerStatus{
		Name: name,
		State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{
				StartedAt:  metav1.NewTime(started),
				FinishedAt: metav1.NewTime(finished),
			},
		},
	}
}

// jobPodFinished is a job pod created at created whose worker exited at
// workerEnd and whose sidecar finished at sidecarEnd (zero: still running).
func jobPodFinished(created, workerEnd, sidecarEnd time.Time, phase corev1.PodPhase) *corev1.Pod {
	pod := podWithWorkerTerminated(0, phase)
	pod.CreationTimestamp = metav1.NewTime(created)
	worker := pod.Status.ContainerStatuses[0].State.Terminated
	worker.StartedAt = metav1.NewTime(workerEnd.Add(-5 * time.Second))
	worker.FinishedAt = metav1.NewTime(workerEnd)
	sidecar := corev1.ContainerStatus{Name: ContainerSidecar, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	if !sidecarEnd.IsZero() {
		sidecar.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: metav1.NewTime(sidecarEnd)}}
	}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{sidecar}
	return pod
}

// podNodeLostWithStaleRunning mimics a pod whose node has just been lost:
// the pod phase has flipped to Failed with reason NodeLost, but the container
// status still shows Running because kubelet didn't get a chance to update it.
func podNodeLostWithStaleRunning() *corev1.Pod {
	return &corev1.Pod{
		Name: "pod-1", Namespace: "test",
		Status: corev1.PodStatus{
			Phase:  corev1.PodFailed,
			Reason: "NodeLost",
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: ContainerWorker,
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()},
					},
				},
			},
		},
	}
}

// Counts backs the jobs_active and orchestrator_trackers async gauges. A
// tracker stays in the map after its worker exits (until the pod is deleted),
// so it keeps counting as a tracker but stops counting as an active job.
func TestWatcher_Counts(t *testing.T) {
	t.Parallel()
	_, w := newTrackerFixture(t)

	pod := podWithWorkerRunning()
	pod.Labels = map[string]string{LabelJobID: "counted-job"}
	w.handle(t.Context(), pod, false)

	if trackers, active := w.Counts(); trackers != 1 || active != 1 {
		t.Fatalf("running: want 1 tracker / 1 active, got %d / %d", trackers, active)
	}

	exited := podWithWorkerTerminated(0, corev1.PodRunning)
	exited.Labels = map[string]string{LabelJobID: "counted-job"}
	w.handle(t.Context(), exited, false)

	if trackers, active := w.Counts(); trackers != 1 || active != 0 {
		t.Fatalf("exited: want 1 tracker / 0 active, got %d / %d", trackers, active)
	}

	w.handle(t.Context(), exited, true)

	if trackers, active := w.Counts(); trackers != 0 || active != 0 {
		t.Fatalf("deleted: want 0 tracker / 0 active, got %d / %d", trackers, active)
	}
}

// A pod that fails before its worker ever starts reaches terminal state without
// setting isExited, and its tracker stays mapped until the pod is deleted — a
// retention period away, or forever if TTL cleanup never runs. It must stop
// counting as active the moment it goes terminal.
func TestWatcher_Counts_PodFailedBeforeWorkerStarted(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)

	pod := &corev1.Pod{
		Name:      "pod-1",
		Namespace: "test",
		Labels:    map[string]string{LabelJobID: "never-started-job"},
		Status:    corev1.PodStatus{Phase: corev1.PodFailed, Reason: "ImagePullBackOff"},
	}
	w.handle(t.Context(), pod, false)
	capture.assertHasType(t, job.CallbackTypeExit)

	if trackers, active := w.Counts(); trackers != 1 || active != 0 {
		t.Fatalf("want 1 tracker / 0 active, got %d / %d", trackers, active)
	}
}

// podInitFailedWorkerWaiting models what kubelet actually reports when an init
// container fails: pod Failed, the failing init container terminated non-zero,
// and the worker PRESENT in containerStatuses but stuck waiting/PodInitializing
// — it exists, it just never ran. (TestWatcher_Counts_PodFailedBeforeWorkerStarted
// above models a pod with no container statuses at all; kubelet rarely reports
// that shape, which is how the untracked-job bug survived its coverage.)
func podInitFailedWorkerWaiting() *corev1.Pod {
	return &corev1.Pod{
		Name: "pod-1", Namespace: "test",
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			InitContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "artifact-pre",
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"},
					},
				},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: ContainerWorker,
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"},
					},
				},
			},
		},
	}
}

// TestJobTracker_InitFailureBeforeWorkerRan pins the fixed loss mode: a pod
// that fails during init must emit a Failed callback naming the culprit and
// reach terminal state on first observation — previously it matched no branch
// at all, and the job sat untracked (no callback, no log) until pod retention
// deleted it ~15 minutes later.
func TestJobTracker_InitFailureBeforeWorkerRan(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)

	var reasons []string
	w.emitter.Register(func(e *job.CallbackEnvelope) {
		if e.Payload.Type == job.CallbackTypeExit {
			reason, _ := testutil.WireData(t, e.Payload)["reason"].(string)
			reasons = append(reasons, reason)
		}
	})

	pod := podInitFailedWorkerWaiting()
	pod.Labels = map[string]string{LabelJobID: "init-failed-job"}
	w.handle(t.Context(), pod, false)

	capture.assertHasType(t, job.CallbackTypeExit)
	want := "init container artifact-pre failed with exit code 1"
	if len(reasons) != 1 || reasons[0] != want {
		t.Errorf("want reason %q, got %v", want, reasons)
	}
	if trackers, active := w.Counts(); trackers != 1 || active != 0 {
		t.Fatalf("want 1 tracker / 0 active, got %d / %d", trackers, active)
	}
}

// TestJobTracker_InitFailureShapeDoesNotOvermatch guards the state-check fix:
// a healthy pod whose worker is running takes the normal Started path even
// with init container statuses present.
func TestJobTracker_InitFailureShapeDoesNotOvermatch(t *testing.T) {
	t.Parallel()
	capture, w := newTrackerFixture(t)

	pod := podWithWorkerRunning()
	pod.Labels = map[string]string{LabelJobID: "healthy-job"}
	pod.Annotations = map[string]string{AnnotationCallbackURL: "https://cb.example"}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
		{Name: "artifact-pre", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
	}
	w.handle(t.Context(), pod, false)

	capture.assertHasType(t, job.CallbackTypeStart)
	if trackers, active := w.Counts(); trackers != 1 || active != 1 {
		t.Fatalf("want 1 tracker / 1 active, got %d / %d", trackers, active)
	}
}

// Use a real client-go log request: the API can take longer to open the
// stream than the worker takes to fail, even though its output is retained.
func TestJobTracker_FastFailureDrainsDelayedLogs(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		alreadyTerminated bool
		failFirst         bool
		delayedBody       bool
	}{
		{name: "delayed connection"},
		{name: "already terminated", alreadyTerminated: true},
		{name: "retry connection", failFirst: true},
		{name: "delayed final output", delayedBody: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 && scenario.failFirst {
					http.Error(w, "kubelet temporarily unavailable", http.StatusBadGateway)
					return
				}
				if scenario.delayedBody {
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
				}
				if r.URL.Path != "/api/v1/namespaces/test/pods/pod-1/log" {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				select {
				case <-time.After(800 * time.Millisecond):
					fmt.Fprintln(w, "npm error ENOENT /usr/local/build/package.json")
				case <-r.Context().Done():
				}
			}))
			defer server.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			emitter := &job.CallbackEmitter{}
			var mu sync.Mutex
			var events []string
			var lines []string
			emitter.Register(func(e *job.CallbackEnvelope) {
				mu.Lock()
				defer mu.Unlock()
				events = append(events, e.Payload.Type)
				if e.Payload.Type == job.CallbackTypeLog {
					for _, l := range testutil.WireData(t, e.Payload)["lines"].([]any) {
						lines = append(lines, l.(string))
					}
				}
			})
			watcher := newK8sLifecycleWatcher(client, "test", emitter, time.Second)
			tracker := newJobTracker(watcher, &watchConfig{jobID: "fast-failure", dest: &job.CallbackDest{URL: "https://cb.example"}})
			if !scenario.alreadyTerminated {
				tracker.handleUpdate(t.Context(), podWithWorkerRunning())
			}
			terminal := podWithWorkerTerminated(254, corev1.PodFailed)
			terminal.CreationTimestamp = metav1.Now()
			tracker.handleUpdate(t.Context(), terminal)
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(lines, []string{"npm error ENOENT /usr/local/build/package.json"}) {
				t.Errorf("missing or duplicated build output: %v", lines)
			}
			if !slices.Equal(events, []string{job.CallbackTypeStart, job.CallbackTypeLog, job.CallbackTypeExit, job.CallbackTypeComplete}) {
				t.Errorf("callbacks must deliver logs before exit: %v", events)
			}
		})
	}
}

func TestJobTracker_LogDrainStopsOnTimeoutOrCancellation(t *testing.T) {
	for _, cancelParent := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancelParent=%t", cancelParent), func(t *testing.T) {
			t.Parallel()
			connected := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				close(connected)
				<-r.Context().Done()
			}))
			defer server.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			capture, watcher := newTrackerFixture(t)
			watcher.client = client
			tracker := newJobTracker(watcher, &watchConfig{jobID: "stalled-logs", dest: &job.CallbackDest{URL: "https://cb.example"}})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tracker.handleUpdate(ctx, podWithWorkerRunning())
			select {
			case <-connected:
			case <-time.After(5 * time.Second):
				t.Fatal("log stream did not connect")
			}
			if cancelParent {
				cancel()
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				tracker.handleUpdate(ctx, podWithWorkerTerminated(254, corev1.PodFailed))
			}()
			limit := 12 * time.Second
			if cancelParent {
				limit = time.Second
			}
			select {
			case <-done:
			case <-time.After(limit):
				cancel()
				<-done
				t.Fatal("stalled log stream prevented job completion")
			}
			capture.assertHasType(t, job.CallbackTypeExit)
			capture.assertHasType(t, job.CallbackTypeComplete)
		})
	}
}
