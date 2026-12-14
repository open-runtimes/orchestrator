package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"orchestrator/internal/artifact"
	"orchestrator/internal/emitter"
	"orchestrator/internal/job"
	"orchestrator/internal/mount"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// defaultPostJobFileGrace bounds how long a post-job artifact waits for its
// source file to appear. The worker has already exited by then, so the file
// either exists or never will — a missing file must fail fast instead of
// parking the job (and its complete callback) on the full job timeout.
const defaultPostJobFileGrace = 10 * time.Second

// defaultTimeoutSeconds mirrors the TIMEOUT_SECONDS config default and bounds
// individual artifact phases when the job itself is unbounded.
const defaultTimeoutSeconds = 1800

// SignalFunc blocks until the worker has finished, then returns.
// ctx is passed so the implementation can respect cancellation/timeout.
// The default implementation waits for SIGUSR1 or SIGTERM from the worker process.
type SignalFunc func(ctx context.Context)

// Option configures a Runner. Applied after production defaults are set in NewRunner.
type Option func(*Runner)

// WithSignalFunc replaces the default OS signal handler with fn.
// Used in tests to inject a channel-based trigger instead of SIGUSR1/SIGTERM.
func WithSignalFunc(fn SignalFunc) Option {
	return func(r *Runner) { r.waitFn = fn }
}

// WithArtifactListener registers a listener that receives artifact reports.
// Multiple listeners can be registered; each receives every report.
func WithArtifactListener(fn func(job.ArtifactReport)) Option {
	return func(r *Runner) { r.emitter.Register(fn) }
}

// WithMounter replaces the default platform Mounter. Used in tests to inject a
// fake instead of performing real loop mounts.
func WithMounter(m Mounter) Option {
	return func(r *Runner) { r.mounter = m }
}

// WithPostJobFileGrace overrides how long post-job artifacts wait for their
// source file to appear. Used in tests to avoid real waits.
func WithPostJobFileGrace(d time.Duration) Option {
	return func(r *Runner) { r.postFileGrace = d }
}

// WithSigner sets how s3:// download/upload artifacts are pre-signed: by
// redeeming the grants the service put in this sidecar's environment.
func WithSigner(s artifact.Signer) Option {
	return func(r *Runner) { r.signer = s }
}

// WithArtifactDir resolves artifact paths in a directory of the workspace
// rather than at its root: every path an artifact reads or writes, and the
// image a mount mounts. A mount's target stays relative to the root, so a
// mount can be that directory itself.
func WithArtifactDir(dir string) Option {
	return func(r *Runner) { r.artifactDir = filepath.Clean(dir) }
}

// Runner orchestrates the sidecar flow.
// The sidecar handles artifact processing (downloads, uploads, archives, etc.)
// and reports results to the orchestrator, which dispatches the corresponding events.
//
// Log streaming, start, and exit events are handled by the supervisor.
type Runner struct {
	jobID            string
	sharedVolumePath string
	artifactDir      string // workspace-relative directory artifact paths resolve in; "" is the root
	timeoutSeconds   int
	waitFn           SignalFunc
	mounter          Mounter
	mounted          []string // mount targets to unmount on teardown
	emitter          emitter.Emitter[job.ArtifactReport]
	signer           artifact.Signer
	postFileGrace    time.Duration       // wait for a post-job artifact's source file
	holdGrace        time.Duration       // how long the hold outlasts the job deadline
	sync             syncState           // delta sync loops for synced mounts
	layers           map[string][]string // mount id → restored layers to stack, newest first
}

// NewRunner creates a new sidecar runner. Production callers pass WithArtifactListener.
// Tests pass WithSignalFunc and/or WithArtifactListener to replace OS-level seams.
func NewRunner(jobID, sharedVolumePath string, timeoutSeconds int, opts ...Option) *Runner {
	r := &Runner{
		jobID:            jobID,
		sharedVolumePath: sharedVolumePath,
		timeoutSeconds:   timeoutSeconds,
		waitFn:           waitForSignal,
		mounter:          mount.Beneath{Dir: sharedVolumePath},
		postFileGrace:    defaultPostJobFileGrace,
		holdGrace:        defaultHoldGrace,
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// NewHTTPSink returns an emitter listener that POSTs artifact results to the orchestrator.
// The orchestrator delivers them to the job's own callback; the sidecar holds
// none of that configuration. The HTTP client timeout governs per-request
// cancellation.
func NewHTTPSink(jobID, endpoint, token string, timeout time.Duration) func(job.ArtifactReport) {
	client := &http.Client{Timeout: timeout}
	return func(report job.ArtifactReport) {
		if endpoint == "" {
			return
		}
		report.JobID = jobID
		data, err := json.Marshal(report)
		if err != nil {
			slog.With("artifactId", report.ID, "error", err).Warn("Failed to marshal artifact report")
			return
		}
		url := fmt.Sprintf("%s/internal/jobs/%s/artifact", endpoint, jobID)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(data))
		if err != nil {
			slog.With("artifactId", report.ID, "error", err).Warn("Failed to build artifact report request")
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			slog.With("artifactId", report.ID, "error", err).Warn("Failed to send artifact report")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			slog.With("artifactId", report.ID, "status", resp.StatusCode).Warn("Artifact report rejected")
		}
	}
}

// waitForSignal blocks until SIGUSR1 or SIGTERM is received, or ctx is done.
func waitForSignal(ctx context.Context) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGUSR1, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	select {
	case <-ctx.Done():
	case <-sigCh:
	}
}

// Run executes the combined sidecar flow:
// 1. Process pre-job artifacts (downloads, file writes, etc.)
// 2. Establish mounts, then write the ready marker that gates the worker
// 3. Wait for completion signal (SIGUSR1 from Docker, SIGTERM from Kubernetes)
// 4. Process post-job artifacts (uploads, events, etc.)
//
// If any pre-job artifact fails, the sidecar exits with an error.
//
// A container restart recovers in place, which is what makes this flow safe as
// a Kubernetes native sidecar: a completed pre-job phase is not re-run (the
// artifacts-complete marker), surviving mounts are adopted from the kernel
// mount table, and the ready marker is cleared up front so the worker is only
// ever admitted behind established mounts. On a fresh workspace every
// recovery step is a no-op.
func (r *Runner) Run(ctx context.Context, artifacts []artifact.Artifact) error {
	mounts, rest := splitMounts(artifacts)
	preJob, postJob := artifact.Partition(rest)

	logger := slog.With("jobId", r.jobID, "preJob", len(preJob), "mounts", len(mounts), "postJob", len(postJob), "timeoutSeconds", r.timeoutSeconds)
	logger.Info("Sidecar starting")

	if err := markerReady.clear(r.sharedVolumePath); err != nil {
		return err
	}

	if markerArtifactsComplete.exists(r.sharedVolumePath) {
		// A restarted sidecar: the phase finished before the crash and its
		// outputs are in the workspace. Re-running it could re-fetch — or
		// replace — files a running workload is mounted on.
		logger.Info("Pre-job artifacts already complete, skipping")
	} else {
		setupCtx, cancel := context.WithTimeout(ctx, r.phaseTimeout())
		err := r.processArtifacts(setupCtx, preJob, false)
		cancel()
		if err != nil {
			logger.Error("Pre-job artifact processing failed, aborting job", "error", err)
			return fmt.Errorf("pre-job artifact processing failed: %w", err)
		}
		if err := markerArtifactsComplete.write(r.sharedVolumePath); err != nil {
			return err
		}
	}

	adopted, err := r.adoptExistingMounts(mounts)
	if err != nil {
		return fmt.Errorf("mount adoption failed: %w", err)
	}
	if adopted {
		// The overlay (and any restored upper) survived the restart; only the
		// sync loops died with the process.
		logger.Info("Adopted mounts from a previous incarnation")
		for _, m := range mounts {
			if m.Sync != "" {
				r.startSync(m)
			}
		}
	} else if err := r.Mount(ctx, artifacts); err != nil {
		logger.Error("Mount setup failed, aborting job", "error", err)
		return fmt.Errorf("mount setup failed: %w", err)
	}

	if err := markerReady.write(r.sharedVolumePath); err != nil {
		// The worker will never be admitted, so the mounts (and any sync
		// loops) established above have no consumer — tear them down rather
		// than leak them past this incarnation.
		cleanupErr := r.Release()
		logger.Error("Failed to write ready marker", "error", err)
		return errors.Join(err, cleanupErr)
	}

	// A bounded job's wait carries the job deadline — if the completion signal
	// never arrives, this is what unsticks the sidecar. An unbounded workload
	// (timeout 0) waits on the caller's context alone: the pod, not a job
	// deadline, decides when it dies, and kubelet's SIGTERM ends the hold —
	// a deadline there would tear the mounts out from under a serving workload.
	//
	// The backend enforces the deadline on the worker and signals completion
	// once the worker is gone, so the hold outlasts the deadline by holdGrace
	// and only expires when that signal is lost — the Docker jobs service was
	// down, say, and its deadline with it. Nothing then says the worker has
	// stopped writing, so the post phase is skipped rather than run against it:
	// the sidecar fails, and the backend fails the job.
	holdCtx := ctx
	if r.timeoutSeconds > 0 {
		var cancelHold context.CancelFunc
		holdCtx, cancelHold = context.WithTimeout(ctx, r.phaseTimeout()+r.holdGrace)
		defer cancelHold()
	}
	logger.Info("Waiting for worker completion signal")
	r.waitFn(holdCtx)
	if errors.Is(holdCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		logger.Error("No worker completion signal by the job deadline, skipping post-job artifacts")
		return errors.Join(errors.New("no worker completion signal by the job deadline"), r.Release())
	}
	logger.Info("Received worker completion signal")

	// Detached and bounded, like RunPost: the completion signal may be the
	// SIGTERM that also cancelled the caller's context, and post-job work
	// must still fit inside the termination grace period.
	postCtx, cancelPost := context.WithTimeout(context.Background(), r.phaseTimeout())
	defer cancelPost()
	if err := r.processArtifacts(postCtx, postJob, true); err != nil {
		logger.Warn("Post-job artifact processing failed", "error", err)
	}

	if err := r.Release(); err != nil {
		return err
	}
	logger.Info("Sidecar completed")
	return nil
}

// RunPre processes pre-job artifacts and exits. Used by the Kubernetes backend as
// a regular init container — the worker will not start until this returns successfully.
//
// Mounts are skipped here, not dropped: on a job the post sidecar in the same
// pod establishes them before the worker starts, so this phase must leave them
// alone. A consumer with no post sidecar cannot honour a mount at all, and says
// so before it ever gets here — the claim endpoint refuses it (internal/proxy/pool.go).
func (r *Runner) RunPre(ctx context.Context, artifacts []artifact.Artifact) error {
	_, rest := splitMounts(artifacts)
	preJob, _ := artifact.Partition(rest)
	logger := slog.With("jobId", r.jobID, "mode", "pre", "preJob", len(preJob))
	logger.Info("Sidecar pre-mode starting")

	ctx, cancel := context.WithTimeout(ctx, r.phaseTimeout())
	defer cancel()

	if err := r.processArtifacts(ctx, preJob, false); err != nil {
		logger.Error("Pre-job artifact processing failed, aborting job", "error", err)
		return fmt.Errorf("pre-job artifact processing failed: %w", err)
	}
	logger.Info("Sidecar pre-mode completed")
	return nil
}

// Mount establishes the mounts among artifacts, for a consumer that runs
// no post phase but holds its workload for as long as the pod lives: a claimed
// warm pod. Call it after the pre phase has materialized the images and BEFORE
// the workload is signalled, so the mount is already there when it execs.
//
// Release must run on shutdown. The workspace carries bidirectional
// propagation, so a mount left behind outlives the pod on its node.
func (r *Runner) Mount(ctx context.Context, artifacts []artifact.Artifact) error {
	mounts, _ := splitMounts(artifacts)
	if len(mounts) == 0 {
		return nil
	}
	logger := slog.With("jobId", r.jobID, "mounts", len(mounts))
	logger.Info("Establishing artifact mounts")

	// Bounded, like every other phase: the image was materialized by the pre
	// phase that just ran, so a missing one is never going to arrive. Without a
	// deadline the wait would hang the claim request — and hold the pod claimed
	// — rather than failing it.
	ctx, cancel := context.WithTimeout(ctx, r.phaseTimeout())
	defer cancel()

	// A synced mount is restored before its overlay is stacked: the delta has to
	// be in the upper layer when the workload first looks, not merged in after.
	// A layered one is restored as images the overlay stacks instead.
	for _, m := range mounts {
		var err error
		switch {
		case m.Sync == "":
			continue
		case layered(m):
			var layers []string
			if layers, err = r.restoreLayers(ctx, m); err == nil {
				if r.layers == nil {
					r.layers = map[string][]string{}
				}
				r.layers[m.ID] = layers
			}
		default:
			err = r.restoreDelta(ctx, m)
		}
		if err != nil {
			return errors.Join(fmt.Errorf("mount %s: %w", m.ID, err), r.unmountAll())
		}
	}

	if err := r.establishMounts(ctx, mounts); err != nil {
		return errors.Join(err, r.unmountAll()) // roll back partially established mounts
	}

	// Now that the overlay is up, keep pushing what the workload changes. Stops
	// (and flushes) in Release.
	for _, m := range mounts {
		if m.Sync != "" {
			r.startSync(m)
		}
	}
	logger.Info("Artifact mounts established")
	return nil
}

// Release stops the sync loops, flushes each synced mount once more, and then
// unmounts everything Mount established, innermost first. The order matters: the
// delta is read through the upper layer, which unmounting takes away. Safe to
// call when nothing was mounted.
//
// The flush is bounded by the caller's shutdown budget. Missing it costs the
// last sync interval rather than the session, which is the whole reason the sync
// runs continuously.
func (r *Runner) Release() error {
	ctx, cancel := context.WithTimeout(context.Background(), r.phaseTimeout())
	defer cancel()
	r.StopSync(ctx)
	if err := r.unmountAll(); err != nil {
		return err
	}
	r.sync.mu.Lock()
	synced := r.sync.mounts
	r.sync.mu.Unlock()
	return r.removeLayers(synced)
}

// RunPost waits for the worker to finish, then processes post-job artifacts.
// Used by the Kubernetes backend as a native sidecar container — kubelet sends
// SIGTERM when the worker main container exits, which unblocks waitFn.
func (r *Runner) RunPost(ctx context.Context, artifacts []artifact.Artifact) error {
	mounts, rest := splitMounts(artifacts)
	_, postJob := artifact.Partition(rest)
	logger := slog.With("jobId", r.jobID, "mode", "post", "mounts", len(mounts), "postJob", len(postJob))

	// Establish mounts at startup, before signaling ready, so they exist when
	// the worker starts. The startup probe gates the worker on the marker.
	logger.Info("Establishing artifact mounts")
	if err := markerMountsReady.clear(r.sharedVolumePath); err != nil {
		return err
	}
	mountCtx, cancel := context.WithTimeout(context.Background(), r.phaseTimeout())
	adopted, err := r.adoptExistingMounts(mounts)
	if err == nil {
		if adopted {
			for _, m := range mounts {
				if m.Sync != "" {
					r.startSync(m)
				}
			}
		} else {
			err = r.Mount(mountCtx, artifacts)
		}
	}
	cancel()
	if err != nil {
		cleanupErr := r.unmountAll() // roll back partially established mounts
		logger.Error("Mount setup failed, aborting job", "error", err)
		return errors.Join(fmt.Errorf("mount setup failed: %w", err), cleanupErr)
	}
	if err := markerMountsReady.write(r.sharedVolumePath); err != nil {
		logger.Error("Failed to write mounts-ready marker", "error", err)
		return errors.Join(err, r.Release())
	}

	logger.Info("Waiting for worker to finish")
	r.waitFn(ctx)
	logger.Info("Worker finished, processing post-job artifacts")

	// Use a detached context with timeout so a parent cancellation (e.g. from
	// the SIGTERM we just received) does not short-circuit post-artifact work.
	postCtx, cancel := context.WithTimeout(context.Background(), r.phaseTimeout())
	defer cancel()

	if err := r.processArtifacts(postCtx, postJob, true); err != nil {
		logger.Warn("Post-job artifact processing failed", "error", err)
	}

	if err := r.Release(); err != nil {
		return err
	}
	logger.Info("Sidecar post-mode completed")
	return nil
}

// defaultHoldGrace is how long the combined-mode hold outlasts the job deadline
// the backend enforces on the worker.
const defaultHoldGrace = 30 * time.Second

// phaseTimeout bounds an individual artifact phase (downloads, mounts, the
// post-job flush). It is the job timeout when the job is bounded; an unbounded
// workload (timeoutSeconds == 0) still must not hang a phase forever, so
// phases fall back to the default budget.
func (r *Runner) phaseTimeout() time.Duration {
	if r.timeoutSeconds > 0 {
		return time.Duration(r.timeoutSeconds) * time.Second
	}
	return defaultTimeoutSeconds * time.Second
}

// adoptExistingMounts recovers ownership after a Kubernetes native-sidecar
// restart. Mounts live in the pod's propagated mount namespace and can outlive
// the container process that established them. If every requested target is
// still mounted, track them so normal teardown unmounts them. A partial set is
// stale state: tear it down before establishing the complete declaration.
func (r *Runner) adoptExistingMounts(mounts []*artifact.Mount) (bool, error) {
	var active []string // targets found mounted, in declaration order
	for _, m := range mounts {
		target := filepath.Clean(m.Out)
		mounted, err := r.mounter.IsMounted(target)
		if err != nil {
			return false, fmt.Errorf("inspect mount %s: %w", m.ID, err)
		}
		if mounted {
			active = append(active, target)
		}
	}

	if len(active) == len(mounts) && len(mounts) > 0 {
		r.mounted = append(r.mounted, active...)
		return true, nil
	}
	for _, a := range slices.Backward(active) {
		if err := r.mounter.Unmount(a); err != nil {
			return false, fmt.Errorf("remove partial mount %s: %w", a, err)
		}
	}
	return false, nil
}

// establishMounts mounts each image read-only into the workspace. A failure
// aborts the job — the worker must not start without its inputs.
func (r *Runner) establishMounts(ctx context.Context, mounts []*artifact.Mount) error {
	for _, m := range mounts {
		target := filepath.Clean(m.Out)
		start := time.Now()

		// The Mounter speaks workspace-relative paths, whoever performs the
		// mount (this container, or the node agent).
		var err error
		format, compression := "", ""
		source := r.artifactPath(m.In)
		sourceDir := false
		if m.In == "" {
			// No source: the overlay rests on what the target already
			// holds, which artifacts may have written there.
			source = mount.LowerDir(target)
			err = r.targetMountLower(target, source)
			sourceDir = err == nil
		} else {
			image := filepath.Join(r.sharedVolumePath, source)
			err = r.waitForPath(ctx, image)
			if err == nil {
				err = r.inWorkspace(func(ws *os.Root) error { return ws.MkdirAll(target, 0o755) })
			}
			if err == nil {
				format, compression, err = artifact.ClassifyFile(image)
			}
			if err == nil && format == "tar" {
				source = mount.LowerDir(target)
				err = r.extractTarMountLower(ctx, m, source)
				sourceDir = err == nil
			}
		}
		if err == nil {
			err = r.mounter.Mount(source, target, mount.Opts{
				Writable: m.Writable, SizeMiB: m.Size,
				SourceDir: sourceDir,
				// A synced delta must outlive each write and be readable by the
				// artifact runner, which a tmpfs upper is not.
				UpperOnDisk: m.Sync != "",
				Layers:      r.layers[m.ID],
			})
			switch {
			case err != nil && m.In == "":
				// The lower holds the target's own files: give them back.
				_ = r.inWorkspace(func(ws *os.Root) error { return returnLower(ws, target, source) })
			case err != nil && sourceDir:
				_ = r.inWorkspace(func(ws *os.Root) error { return ws.RemoveAll(source) })
			}
		}
		if err != nil {
			r.emitArtifact(m, artifact.Result{Status: "failed", Error: err}, start)
			slog.With("artifactId", m.ID, "error", err).Error("Mount failed")
			return fmt.Errorf("mount %s: %w", m.ID, err)
		}

		r.mounted = append(r.mounted, target)
		r.emitArtifact(m, artifact.Result{Status: "success", Format: format, Compression: compression}, start)
		slog.With("artifactId", m.ID, "image", m.In, "target", m.Out, "format", format, "compression", compression).Info("Mounted image")
	}
	return nil
}

// extractTarMountLower materializes a tar into the implementation directory
// used as a bind or overlay lower. Writable overlays must also be able to copy
// up existing entries: overlayfs checks each lower inode's permissions first,
// and extraction made those inodes root-owned because the sidecar runs as root.
func (r *Runner) extractTarMountLower(ctx context.Context, m *artifact.Mount, lowerRel string) error {
	return r.inWorkspace(func(ws *os.Root) error {
		if err := ws.RemoveAll(lowerRel); err != nil {
			return fmt.Errorf("remove stale tar lower directory: %w", err)
		}
		if err := ws.Mkdir(lowerRel, 0o755); err != nil {
			return fmt.Errorf("create tar lower directory: %w", err)
		}

		result := (&artifact.Unarchive{In: r.artifactPath(m.In), Out: lowerRel}).Apply(ctx, ws)
		if result.Error != nil {
			_ = ws.RemoveAll(lowerRel)
			return result.Error
		}
		if m.Writable {
			// Open the extracted tree to the unknown workload uid just like a
			// restored sync delta and the overlay upper directory.
			if err := artifact.MakeWritable(ws, lowerRel); err != nil {
				_ = ws.RemoveAll(lowerRel)
				return fmt.Errorf("make tar lower writable: %w", err)
			}
		}
		return nil
	})
}

// targetMountLower makes a sourceless writable mount's lower out of what
// its target already holds, so an artifact written into the target before the
// mount is under the overlay rather than hidden by it. Each entry moves into
// the lower directory, which lives inside the target like a tar lower, and
// the tree is opened to the workload uid like one.
func (r *Runner) targetMountLower(targetRel, lowerRel string) error {
	return r.inWorkspace(func(ws *os.Root) error {
		if err := ws.RemoveAll(lowerRel); err != nil {
			return fmt.Errorf("remove stale lower directory: %w", err)
		}
		if err := ws.MkdirAll(targetRel, 0o755); err != nil {
			return fmt.Errorf("create mount target: %w", err)
		}
		entries, err := fs.ReadDir(ws.FS(), filepath.ToSlash(targetRel))
		if err != nil {
			return fmt.Errorf("read mount target: %w", err)
		}
		if err := ws.Mkdir(lowerRel, 0o755); err != nil {
			return fmt.Errorf("create lower directory: %w", err)
		}
		lowerName := filepath.Base(lowerRel)
		layersName := filepath.Base(mount.LayersDir(targetRel))
		for _, e := range entries {
			if e.Name() == lowerName || e.Name() == layersName {
				continue
			}
			if err := ws.Rename(filepath.Join(targetRel, e.Name()), filepath.Join(lowerRel, e.Name())); err != nil {
				return errors.Join(fmt.Errorf("move %s into lower directory: %w", e.Name(), err), returnLower(ws, targetRel, lowerRel))
			}
		}
		if err := artifact.MakeWritable(ws, lowerRel); err != nil {
			return errors.Join(fmt.Errorf("make lower writable: %w", err), returnLower(ws, targetRel, lowerRel))
		}
		return nil
	})
}

// returnLower undoes targetMountLower: what it moved into the lower goes back
// to the target, so a failed mount leaves the target's files where they were.
func returnLower(ws *os.Root, targetRel, lowerRel string) error {
	entries, err := fs.ReadDir(ws.FS(), filepath.ToSlash(lowerRel))
	if err != nil {
		return fmt.Errorf("read lower directory: %w", err)
	}
	for _, e := range entries {
		if err := ws.Rename(filepath.Join(lowerRel, e.Name()), filepath.Join(targetRel, e.Name())); err != nil {
			return fmt.Errorf("return %s to the mount target: %w", e.Name(), err)
		}
	}
	return ws.Remove(lowerRel)
}

// inWorkspace runs fn against the workspace opened as a root, so the sidecar's
// own files there resolve the way artifact paths do: a link the workload left
// in the shared tree cannot carry a write, removal or chmod out of it.
func (r *Runner) inWorkspace(fn func(ws *os.Root) error) error {
	ws, err := artifact.OpenWorkspace(r.sharedVolumePath)
	if err != nil {
		return err
	}
	defer ws.Close()
	return fn(ws)
}

// artifactPath is an artifact's workspace-relative path as the workspace root
// sees it.
func (r *Runner) artifactPath(p string) string {
	if r.artifactDir == "" {
		return filepath.Clean(p)
	}
	return filepath.Join(r.artifactDir, p)
}

// unmountAll tears down mounts in reverse order. Retain failed cleanup so a
// caller can retry, and never report a successful shutdown when mounts remain.
func (r *Runner) unmountAll() error {
	var errs []error
	for i, v := range slices.Backward(r.mounted) {
		if err := r.mounter.Unmount(v); err != nil {
			slog.With("target", v, "error", err).Warn("Failed to unmount")
			errs = append(errs, err)
			continue
		}
		r.mounted = append(r.mounted[:i], r.mounted[i+1:]...)
	}
	return errors.Join(errs...)
}

// signable is implemented by artifacts that may transfer over s3:// and need a
// signer. Download and Upload satisfy it; artifacts that never touch S3 do not.
type signable interface {
	SetSigner(artifact.Signer)
}

// processArtifacts processes artifacts in dependency order. For post-job
// artifacts, it waits for files to appear before processing.

func (r *Runner) processArtifacts(ctx context.Context, artifacts []artifact.Artifact, waitForFiles bool) error {
	return r.processArtifactsIn(ctx, r.artifactDir, artifacts, waitForFiles)
}

// processArtifactsIn processes artifacts with their paths resolved in dir, a
// workspace-relative directory: the caller's artifact directory, or "" for
// the files the sidecar keeps for itself at the workspace root.
func (r *Runner) processArtifactsIn(ctx context.Context, dir string, artifacts []artifact.Artifact, waitForFiles bool) error {
	root := r.sharedVolumePath
	if dir != "" {
		if err := r.inWorkspace(func(ws *os.Root) error { return ws.MkdirAll(dir, 0o755) }); err != nil {
			return fmt.Errorf("create artifact directory: %w", err)
		}
		root = filepath.Join(root, dir)
	}
	ws, err := artifact.OpenWorkspace(root)
	if err != nil {
		return err
	}
	defer ws.Close()

	return artifact.RunInOrder(ctx, artifacts, func(ctx context.Context, a artifact.Artifact) error {
		start := time.Now()
		if c, ok := a.(signable); ok {
			c.SetSigner(r.signer)
		}
		if waitForFiles {
			if srcPath := artifact.SourceFile(a); srcPath != "" {
				fullPath := filepath.Join(root, srcPath)
				// In Run() the parent ctx carries the job timeout, so the
				// actual window is min(remaining job time, grace) — report the
				// measured wait, not the configured grace.
				waitCtx, cancel := context.WithTimeout(ctx, r.postFileGrace)
				err := r.waitForPath(waitCtx, fullPath)
				cancel()
				if err != nil {
					err = fmt.Errorf("%s did not appear within %s of worker exit: %w", srcPath, time.Since(start).Round(time.Millisecond), err)
					r.emitArtifact(a, artifact.Result{Status: "failed", Error: err}, start)
					slog.With("artifactId", a.ArtifactID(), "error", err).Warn("Artifact failed (file not found)")
					return err
				}
			}
		}

		result := a.Apply(ctx, ws)
		r.emitArtifact(a, *result, start)

		logger := slog.With("artifactId", a.ArtifactID(), "type", a.ArtifactType(), "status", result.Status)
		if result.Error != nil {
			logger = logger.With("error", result.Error)
		}
		logger.Info("Artifact processed")

		return result.Error
	})
}

func (r *Runner) emitArtifact(a artifact.Artifact, res artifact.Result, start time.Time) {
	report := job.ArtifactReport{
		ID:              a.ArtifactID(),
		Type:            a.ArtifactType(),
		Status:          res.Status,
		Content:         res.Content,
		Format:          res.Format,
		Compression:     res.Compression,
		DurationSeconds: time.Since(start).Seconds(),
	}
	if res.Error != nil {
		report.FailureReason = string(artifact.FailureCode(a.ArtifactType(), res.Error))
		report.FailureMessage = artifact.FailureMessage(res.Error)
	}
	r.emitter.Emit(report)
}

func (r *Runner) waitForPath(ctx context.Context, path string) error {
	// The path is usually already there (the dependency artifact completed
	// before this one started), so check before the first tick — waiting a
	// full period first taxed every mount-mode cold start 100ms for nothing.
	if _, err := os.Stat(path); err == nil {
		return nil
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if _, err := os.Stat(path); err == nil {
				return nil
			}
		}
	}
}
