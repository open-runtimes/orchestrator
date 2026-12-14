// pool-shim is the warm-pod entrypoint: it blocks on a workspace FIFO until
// the workload-sidecar signals an activation, then execs the payload —
// replacing PID 1, so container exit == workload exit and the pod is
// discarded (never reused) when the workload ends. See docs/pools.md.
package main

import (
	"encoding/json"
	"flag"
	"io"
	"log/slog"
	"orchestrator/internal/config"
	"orchestrator/internal/workload"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

func main() {
	var installTo string
	flag.StringVar(&installTo, "install", "", "copy this binary to the given path and exit (the shim-install init container: the pool image is the user's runtime and has no shim)")
	flag.Parse()

	if installTo != "" {
		// The install phase runs in its own init container — its stream is
		// never activation output, so log normally.
		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "pool-shim"))
		if err := install(installTo); err != nil {
			slog.Error("Shim install failed", "path", installTo, "error", err)
			os.Exit(1)
		}
		slog.Info("Shim installed", "path", installTo)
		return
	}

	workspace := config.Workspace()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logSink(workspace), nil)).With("service", "pool-shim"))

	if err := run(workspace); err != nil {
		slog.Error("Shim failed", "error", err)
		os.Exit(1)
	}
}

// logSink opens the workspace log file, falling back to discard — a shim
// that cannot log must still activate, and must never write to the
// workload's output stream: the container's output stream is the workload's
// activation output, collected verbatim by the pool backends.
func logSink(workspace string) io.Writer {
	f, err := os.OpenFile(filepath.Join(workspace, workload.ShimLogName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return io.Discard
	}
	return f
}

// install copies the running binary to path (0755) so the workload container
// can use it as its entrypoint.
func install(path string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	src, err := os.Open(self)
	if err != nil {
		return err
	}
	defer src.Close()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}

func run(workspace string) error {
	fifoPath := filepath.Join(workspace, workload.ShimFIFOName)

	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil && !os.IsExist(err) {
		return err
	}
	if err := handOver(fifoPath); err != nil {
		return err
	}
	if prewarm := os.Getenv(workload.EnvShimPrewarm); prewarm != "" {
		err := execPrewarm(prewarm, fifoPath)
		// Still here: the program could not be started, so the shim waits in
		// its place and the claim runs as it always has.
		slog.Warn("Prewarm not started, waiting for activation instead", "path", prewarm, "error", err)
	}
	slog.Info("Warm and waiting for activation", "fifo", fifoPath)

	// Opening the FIFO read-only blocks until the sidecar opens the write
	// end — the wait itself costs nothing.
	fifo, err := os.Open(fifoPath)
	if err != nil {
		return err
	}
	var payload workload.ShimExec
	if err := json.NewDecoder(fifo).Decode(&payload); err != nil {
		_ = fifo.Close()
		return err
	}
	_ = fifo.Close()

	shell, err := exec.LookPath("sh")
	if err != nil {
		shell = "/bin/sh"
	}
	env := workloadEnv(workload.EnvShimFIFOOwner)
	for k, v := range payload.Environment {
		env = append(env, k+"="+v)
	}
	if payload.WorkDir != "" {
		// The directory may be one the workload makes for itself, such as a
		// sandbox workspace inside its volume that no mount has created yet.
		if err := os.MkdirAll(payload.WorkDir, 0o755); err != nil {
			return err
		}
		if err := os.Chdir(payload.WorkDir); err != nil {
			return err
		}
	}

	slog.Info("Activating", "command", payload.Command)
	// Exec replaces this process: the workload becomes PID 1 and its exit is
	// the container's exit.
	return syscall.Exec(shell, []string{"sh", "-c", payload.Command}, env)
}

// execPrewarm replaces the shim with the prewarm program, which takes over
// the FIFO. It returns only if the exec failed.
func execPrewarm(path, fifoPath string) error {
	env := append(workloadEnv(workload.EnvShimFIFOOwner, workload.EnvShimPrewarm), workload.EnvShimFIFO+"="+fifoPath)
	slog.Info("Prewarming", "path", path)
	return syscall.Exec(path, []string{path}, env)
}

// workloadEnv is the shim's environment as the workload gets it: without the
// shim's own settings, named in drop, and without the API server's address,
// which the kubelet writes into every container whatever the pod says
// (KUBERNETES_SERVICE_HOST, KUBERNETES_PORT_443_TCP and the rest). A workload
// has no use for the cluster it runs on, and a sandbox's user should not see
// it. The claim's own environment is added after, so it can still set them.
func workloadEnv(drop ...string) []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, name) ||
			strings.HasPrefix(name, "KUBERNETES_SERVICE_") ||
			name == "KUBERNETES_PORT" || strings.HasPrefix(name, "KUBERNETES_PORT_")
	})
}

// handOver lets the sidecar open the FIFO's write end when the workload keeps
// its image's user, which differs from the sidecar's: the FIFO is 0600, so
// otherwise every claim times out. As root the shim gives the FIFO to the
// sidecar's uid; as any other user it cannot, so it lets others write, which
// only processes in this pod can reach.
func handOver(fifoPath string) error {
	owner := os.Getenv(workload.EnvShimFIFOOwner)
	if owner == "" {
		return nil
	}
	uid, err := strconv.Atoi(owner)
	if err != nil {
		return err
	}
	switch os.Geteuid() {
	case uid:
		return nil
	case 0:
		return os.Chown(fifoPath, uid, uid)
	default:
		return os.Chmod(fifoPath, 0o622)
	}
}
