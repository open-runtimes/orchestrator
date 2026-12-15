package docker

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"orchestrator/internal/job"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

// LifecycleWatcher watches a sidecar+worker container pair and emits backend-agnostic
// signals. Backends implement this interface to adapt their native signals
// (Docker events, Kubernetes pod phases, etc.) into job.Signals.
type LifecycleWatcher interface {
	// Watch blocks until the job completes or ctx is cancelled, calling emit for
	// each signal in order: optionally Started, then Exited or Failed, then
	// Completed once the sidecar has finished post-job artifacts.
	// LogLine signals may be interleaved after Started.
	//
	// A worker still running timeout after it started is killed and exits with
	// ExitReasonTimeout; 0 sets no deadline. A worker still running when its
	// sidecar exits is killed too, and the job fails.
	Watch(ctx context.Context, sidecarID, workerID string, timeout time.Duration, emit func(job.Signal))
}

// dockerLifecycleWatcher implements LifecycleWatcher using the Docker API.
type dockerLifecycleWatcher struct {
	client *client.Client
}

func newDockerLifecycleWatcher(cli *client.Client) *dockerLifecycleWatcher {
	return &dockerLifecycleWatcher{client: cli}
}

// watcherState tracks mutable state across reconnect iterations.
type watcherState struct {
	isWorkerStarted bool
	isWorkerExited  bool
	isWorkerOOM     bool
	startTime       time.Time
	logCancel       context.CancelFunc
	logDone         chan struct{}

	timeout  time.Duration
	deadline *time.Timer
	timedOut atomic.Bool // set by the deadline before it kills the worker
}

func (w *dockerLifecycleWatcher) Watch(ctx context.Context, sidecarID, workerID string, timeout time.Duration, out func(job.Signal)) {
	logger := slog.With("sidecarID", sidecarID)
	state := &watcherState{timeout: timeout}

	defer func() {
		w.stopLogStreaming(state)
		if state.deadline != nil {
			state.deadline.Stop()
		}
	}()

	for {
		if ctx.Err() != nil {
			return
		}

		// Subscribe to events BEFORE inspecting state to prevent a race where a
		// health_status event fires between the state check and the subscription.
		eventFilter := make(client.Filters).Add("type", string(events.ContainerEventType)).Add("container", sidecarID).Add("container", workerID)
		subscription := w.client.Events(ctx, client.EventsListOptions{Filters: eventFilter})
		eventCh, errCh := subscription.Messages, subscription.Err

		if done := w.reconcile(ctx, logger, sidecarID, workerID, state, out); done {
			return
		}

		if done := w.process(ctx, logger, sidecarID, workerID, state, out, eventCh, errCh); done {
			return
		}

		logger.Warn("Event stream disconnected, reconnecting...")
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// reconcile inspects current container state and syncs watcherState accordingly.
// Returns true if the job is complete and watching should stop.
func (w *dockerLifecycleWatcher) reconcile(ctx context.Context, logger *slog.Logger, sidecarID, workerID string, state *watcherState, out func(job.Signal)) bool {
	inspectCtx, inspectCancel := context.WithTimeout(ctx, 10*time.Second)
	defer inspectCancel()

	sidecarResult, err := w.client.ContainerInspect(inspectCtx, sidecarID, client.ContainerInspectOptions{})

	sidecar := sidecarResult.Container
	if err != nil {
		logger.Error("Failed to inspect sidecar during reconcile", "error", err)
		return true
	}

	if !sidecar.State.Running {
		switch {
		case !state.isWorkerStarted:
			reason := w.sidecarFailureReason(ctx, sidecarID)
			logger.Error("Sidecar exited before inputs completed", "reason", reason)
			out(job.Failed{Reason: reason})
		case state.isWorkerExited:
			// Sidecar exit missed during a stream disconnect; the worker exit
			// was already emitted, so only the completion is outstanding.
			startedAt, finishedAt := sidecarWindow(sidecar.State.StartedAt, sidecar.State.FinishedAt)
			out(job.Completed{StartedAt: startedAt, FinishedAt: finishedAt})
		default:
			w.stopOrphanedWorker(ctx, logger, workerID, state, out)
		}
		return true
	}

	// Inspect the worker once for both resume detection and exit checking.
	type workerSnap struct {
		status    string
		running   bool
		exitCode  int
		oomKilled bool
		startedAt time.Time
		ok        bool
	}
	var ws workerSnap
	if res, err := w.client.ContainerInspect(inspectCtx, workerID, client.ContainerInspectOptions{}); err == nil {
		info := res.Container
		ws.ok = true
		ws.status = string(info.State.Status)
		ws.running = info.State.Running
		ws.exitCode = info.State.ExitCode
		ws.oomKilled = info.State.OOMKilled
		if t, parseErr := time.Parse(time.RFC3339Nano, info.State.StartedAt); parseErr == nil {
			ws.startedAt = t
		}
	}

	// Detect resume: worker was started in a previous session.
	if !state.isWorkerStarted && ws.ok {
		switch ws.status {
		case "running", "exited", "dead":
			state.isWorkerStarted = true
			state.startTime = ws.startedAt
			if ws.running {
				w.armDeadline(logger, workerID, state)
			}
		}
	}

	// Start worker if sidecar is healthy and worker not yet started.
	if !state.isWorkerStarted && sidecar.State.Health != nil && sidecar.State.Health.Status == "healthy" {
		logger.Info("Sidecar healthy (reconciled), starting worker")
		state.startTime = time.Now()
		if _, err := w.client.ContainerStart(ctx, workerID, client.ContainerStartOptions{}); err != nil {
			logger.Error("Failed to start worker", "error", err)
			out(job.Failed{Reason: "failed to start worker"})
			return true
		}
		state.isWorkerStarted = true
		ws.running = true
		w.armDeadline(logger, workerID, state)
		out(job.Started{})
	}

	// Start or resume log streaming.
	if state.isWorkerStarted && state.logCancel == nil && !state.isWorkerExited {
		state.logCancel, state.logDone = w.startLogStreaming(ctx, logger, workerID, out)
	}

	// Handle worker exit detected via inspection (missed event on reconnect).
	if ws.ok && state.isWorkerStarted && !state.isWorkerExited && !ws.running {
		state.isWorkerExited = true
		duration := time.Duration(0)
		if !state.startTime.IsZero() {
			duration = time.Since(state.startTime)
		}
		reason := w.workerExitReason(ws.exitCode, state.isWorkerOOM || ws.oomKilled, state)
		logger.Info("Worker exited (reconciled)", "exitCode", ws.exitCode, "reason", reason)
		w.stopLogStreaming(state)
		if _, err := w.client.ContainerKill(ctx, sidecarID, client.ContainerKillOptions{Signal: "SIGUSR1"}); err != nil {
			logger.Warn("Failed to signal sidecar", "error", err)
		}
		out(job.Exited{ExitCode: ws.exitCode, Reason: reason, Duration: duration})
	}

	return false
}

// process drains the event stream until job completion or a stream error.
// Returns true if the job is complete, false if reconnection is needed.
func (w *dockerLifecycleWatcher) process(ctx context.Context, logger *slog.Logger, sidecarID, workerID string, state *watcherState, out func(job.Signal), eventCh <-chan events.Message, errCh <-chan error) bool {
	for {
		select {
		case <-ctx.Done():
			return true

		case err := <-errCh:
			if err != nil {
				logger.Warn("Event stream error", "error", err)
			}
			return false // reconnect

		case event, ok := <-eventCh:
			if !ok {
				return false // channel closed; reconnect
			}

			switch {
			case event.Actor.ID == sidecarID && event.Action == "health_status: healthy" && !state.isWorkerStarted:
				logger.Info("Sidecar healthy, starting worker")
				state.startTime = time.Now()
				if _, err := w.client.ContainerStart(ctx, workerID, client.ContainerStartOptions{}); err != nil {
					logger.Error("Failed to start worker", "error", err)
					out(job.Failed{Reason: "failed to start worker"})
					return true
				}
				state.isWorkerStarted = true
				w.armDeadline(logger, workerID, state)
				out(job.Started{})
				state.logCancel, state.logDone = w.startLogStreaming(ctx, logger, workerID, out)

			// The oom event fires even when the OOM killer takes a child
			// process rather than pid 1 — a case where the daemon may leave
			// State.OOMKilled unset (cgroup v1) — so it is tracked live and
			// combined with the inspect flag at exit.
			case event.Actor.ID == workerID && event.Action == "oom":
				state.isWorkerOOM = true

			case event.Actor.ID == workerID && event.Action == "die" && !state.isWorkerExited:
				state.isWorkerExited = true
				exitCode := w.parseExitCode(event)
				reason := w.workerExitReason(exitCode, state.isWorkerOOM || w.inspectOOMKilled(ctx, workerID), state)
				duration := time.Duration(0)
				if !state.startTime.IsZero() {
					duration = time.Since(state.startTime)
				}
				logger.Info("Worker exited", "exitCode", exitCode, "reason", reason)
				// Give logs a moment to flush before stopping the stream.
				time.Sleep(500 * time.Millisecond)
				w.stopLogStreaming(state)
				if _, err := w.client.ContainerKill(ctx, sidecarID, client.ContainerKillOptions{Signal: "SIGUSR1"}); err != nil {
					logger.Warn("Failed to signal sidecar", "error", err)
				}
				out(job.Exited{ExitCode: exitCode, Reason: reason, Duration: duration})

			case event.Actor.ID == sidecarID && event.Action == "die":
				switch {
				case !state.isWorkerStarted:
					reason := w.sidecarFailureReason(ctx, sidecarID)
					logger.Error("Sidecar exited before inputs completed", "reason", reason)
					out(job.Failed{Reason: reason})
				case !state.isWorkerExited:
					w.stopOrphanedWorker(ctx, logger, workerID, state, out)
				default:
					logger.Info("Sidecar exited, job complete")
					out(w.completed(ctx, sidecarID))
				}
				return true
			}
		}
	}
}

// completed builds the Completed signal for a job whose sidecar has exited,
// with the working window read back from the sidecar. A failed inspect still
// completes the job, without a window.
func (w *dockerLifecycleWatcher) completed(ctx context.Context, sidecarID string) job.Completed {
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := w.client.ContainerInspect(inspectCtx, sidecarID, client.ContainerInspectOptions{})
	if err != nil || res.Container.State == nil {
		return job.Completed{}
	}
	startedAt, finishedAt := sidecarWindow(res.Container.State.StartedAt, res.Container.State.FinishedAt)
	return job.Completed{StartedAt: startedAt, FinishedAt: finishedAt}
}

// sidecarWindow is the job's working window: the sidecar starts before the
// input artifacts and exits after the post-job artifacts, so its own run spans
// both. The daemon reports an unset time as the zero year, which stays zero.
func sidecarWindow(startedAt, finishedAt string) (time.Time, time.Time) {
	parse := func(s string) time.Time {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil || t.Year() <= 1 {
			return time.Time{}
		}
		return t
	}
	return parse(startedAt), parse(finishedAt)
}

// armDeadline kills the worker once it has run for the job's timeout,
// counted from when it started. The kill surfaces as the worker's die event,
// which reports ExitReasonTimeout and releases the sidecar's post phase; the
// sidecar's own wait outlasts this deadline, so the post phase never starts
// while the worker still runs.
func (w *dockerLifecycleWatcher) armDeadline(logger *slog.Logger, workerID string, state *watcherState) {
	if state.timeout <= 0 || state.deadline != nil {
		return
	}
	remaining := state.timeout
	if !state.startTime.IsZero() {
		remaining -= time.Since(state.startTime)
	}
	state.deadline = time.AfterFunc(max(remaining, 0), func() {
		state.timedOut.Store(true)
		logger.Warn("Worker exceeded its timeout, stopping it", "timeout", state.timeout)
		if _, err := w.client.ContainerKill(context.Background(), workerID, client.ContainerKillOptions{Signal: "SIGKILL"}); err != nil {
			logger.Warn("Failed to stop worker at its timeout", "error", err)
		}
	})
}

// workerExitReason classifies a worker exit, preferring the deadline: a
// worker this watcher killed at its timeout exited because of it.
func (w *dockerLifecycleWatcher) workerExitReason(exitCode int, oomKilled bool, state *watcherState) string {
	if state.timedOut.Load() {
		return job.ExitReasonTimeout
	}
	return exitReason(exitCode, oomKilled)
}

// stopOrphanedWorker handles a sidecar that exited while its worker still
// runs: nothing is left to collect the worker's outputs or bound its run, so
// the worker is killed and the job fails.
func (w *dockerLifecycleWatcher) stopOrphanedWorker(ctx context.Context, logger *slog.Logger, workerID string, state *watcherState, out func(job.Signal)) {
	logger.Warn("Sidecar exited while worker still running, stopping worker")
	w.stopLogStreaming(state)
	if _, err := w.client.ContainerKill(context.WithoutCancel(ctx), workerID, client.ContainerKillOptions{Signal: "SIGKILL"}); err != nil {
		logger.Warn("Failed to stop worker", "error", err)
	}
	state.isWorkerExited = true
	out(job.Failed{Reason: "sidecar exited while the worker was running"})
}

func (w *dockerLifecycleWatcher) startLogStreaming(ctx context.Context, logger *slog.Logger, workerID string, out func(job.Signal)) (cancel context.CancelFunc, done chan struct{}) {
	logCtx, logCancel := context.WithCancel(ctx)
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		w.streamLogs(logCtx, logger, workerID, out)
	}()
	return logCancel, logDone
}

func (w *dockerLifecycleWatcher) stopLogStreaming(state *watcherState) {
	if state.logCancel != nil {
		state.logCancel()
		<-state.logDone
		state.logCancel = nil
		state.logDone = nil
	}
}

func (w *dockerLifecycleWatcher) streamLogs(ctx context.Context, logger *slog.Logger, containerID string, out func(job.Signal)) {
	logs, err := w.client.ContainerLogs(ctx, containerID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     true,
	})
	if err != nil {
		logger.Error("Failed to get container logs", "error", err)
		return
	}
	defer logs.Close()

	header := make([]byte, 8)
	for ctx.Err() == nil {
		if _, err := io.ReadFull(logs, header); err != nil {
			if err != io.EOF && ctx.Err() == nil {
				logger.Debug("Log stream ended", "error", err)
			}
			return
		}

		size := int(header[4])<<24 | int(header[5])<<16 | int(header[6])<<8 | int(header[7])
		if size == 0 {
			continue
		}

		payload := make([]byte, size)
		if _, err := io.ReadFull(logs, payload); err != nil {
			logger.Debug("Failed to read log payload", "error", err)
			return
		}

		stream := "stdout"
		if header[0] == 2 {
			stream = "stderr"
		}

		if lines := splitLines(string(payload)); len(lines) > 0 {
			out(job.LogLine{Stream: stream, Lines: lines})
		}
	}
}

// maxFailureDetail bounds the log line carried in a Failed reason — the
// reason lands in the job status and the exit callback, not in a log store.
const maxFailureDetail = 512

// sidecarFailureReason builds the Failed reason for a sidecar that died
// before the worker started, carrying the sidecar's last log line — the
// fatal error would otherwise die with the container.
func (w *dockerLifecycleWatcher) sidecarFailureReason(ctx context.Context, sidecarID string) string {
	reason := "sidecar exited before inputs completed"
	detail := w.lastLogLine(ctx, sidecarID)
	if detail == "" {
		return reason
	}
	return reason + ": " + truncateDetail(detail, maxFailureDetail)
}

// truncateDetail caps s at limit bytes without splitting a UTF-8 rune — a
// mid-rune cut would be replaced with U+FFFD downstream, corrupting the
// diagnostic the cap is protecting.
func truncateDetail(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// lastLogLine returns the last non-empty line the container wrote, or "" if
// its logs are unavailable.
func (w *dockerLifecycleWatcher) lastLogLine(ctx context.Context, containerID string) string {
	logCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	logs, err := w.client.ContainerLogs(logCtx, containerID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       "10",
	})
	if err != nil {
		return ""
	}
	defer logs.Close()

	// Same 8-byte multiplexing header as streamLogs; here the frames are
	// drained to completion and only the final non-empty line is kept.
	var last string
	header := make([]byte, 8)
	for {
		if _, err := io.ReadFull(logs, header); err != nil {
			return last
		}
		size := int(header[4])<<24 | int(header[5])<<16 | int(header[6])<<8 | int(header[7])
		if size == 0 {
			continue
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(logs, payload); err != nil {
			return last
		}
		for _, line := range splitLines(string(payload)) {
			if line != "" {
				last = line
			}
		}
	}
}

// inspectOOMKilled reads State.OOMKilled off the exited worker, catching OOM
// kills whose oom event was missed during a stream reconnect.
func (w *dockerLifecycleWatcher) inspectOOMKilled(ctx context.Context, workerID string) bool {
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	infoResult, err := w.client.ContainerInspect(inspectCtx, workerID, client.ContainerInspectOptions{})

	info := infoResult.Container
	return err == nil && info.State.OOMKilled
}

// exitReason maps what the backend observed to an Exited.Reason. An OOM kill
// only counts when the worker actually died non-zero — the OOM killer may
// take a child process the worker's entrypoint survives.
func exitReason(exitCode int, oomKilled bool) string {
	if exitCode != 0 && oomKilled {
		return job.ExitReasonOOM
	}
	return ""
}

func (w *dockerLifecycleWatcher) parseExitCode(event events.Message) int {
	if code, ok := event.Actor.Attributes["exitCode"]; ok {
		var exitCode int
		if _, err := fmt.Sscanf(code, "%d", &exitCode); err == nil {
			return exitCode
		}
	}
	return -1
}

func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	parts := strings.Split(s, "\n")
	if strings.HasSuffix(s, "\n") {
		parts = parts[:len(parts)-1]
	}

	// Preserve blank lines from worker output so callback consumers receive
	// the same log spacing as the container produced.
	for i := range parts {
		parts[i] = strings.TrimSuffix(parts[i], "\r")
	}
	return parts
}
