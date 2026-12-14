package main

import (
	"orchestrator/internal/workload"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// A shim running as root hands its FIFO to the sidecar's uid, or the sidecar
// can never open the 0600 write end.
func TestHandOver_GivesTheFIFOToTheSidecar(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown needs root")
	}
	fifo := filepath.Join(t.TempDir(), workload.ShimFIFOName)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(workload.EnvShimFIFOOwner, "65532")
	if err := handOver(fifo); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(fifo)
	if err != nil {
		t.Fatal(err)
	}
	if uid := info.Sys().(*syscall.Stat_t).Uid; uid != 65532 {
		t.Errorf("FIFO owner: want 65532, got %d", uid)
	}
}

// A shim running as some other non-root image user cannot chown, so it lets
// others write the FIFO.
func TestHandOver_NonRootLetsOthersWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("covers a non-root shim")
	}
	fifo := filepath.Join(t.TempDir(), workload.ShimFIFOName)
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(workload.EnvShimFIFOOwner, strconv.Itoa(os.Geteuid()+1))
	if err := handOver(fifo); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(fifo)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o002 == 0 {
		t.Errorf("FIFO mode %v: others cannot write", info.Mode().Perm())
	}
}

// With no owner named the shim and sidecar share a uid and nothing changes.
func TestHandOver_NoOwnerIsANoop(t *testing.T) {
	t.Setenv(workload.EnvShimFIFOOwner, "")
	if err := handOver(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Errorf("want no-op, got %v", err)
	}
}

// TestShimHelper is not a test: TestRun_PrewarmTakesOverTheFIFO runs the test
// binary as a shim through it, since a prewarm exec replaces the process.
func TestShimHelper(t *testing.T) {
	workspace := os.Getenv("SHIM_HELPER_WORKSPACE")
	if workspace == "" {
		t.Skip("run as a shim by TestRun_PrewarmTakesOverTheFIFO")
	}
	if err := run(workspace); err != nil {
		t.Fatal(err)
	}
}

// With a prewarm program named, the shim makes the FIFO and execs the program
// at once, naming the FIFO to it and keeping its own settings out of its
// environment.
func TestRun_PrewarmTakesOverTheFIFO(t *testing.T) {
	workspace := t.TempDir()
	out := filepath.Join(workspace, "prewarmed")
	prewarm := filepath.Join(workspace, "prewarm.sh")
	script := "#!/bin/sh\n" +
		"printf '%s|%s|%s' \"$" + workload.EnvShimFIFO + "\" \"${" + workload.EnvShimPrewarm + "-unset}\" \"${" + workload.EnvShimFIFOOwner + "-unset}\" > " + out + "\n"
	if err := os.WriteFile(prewarm, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestShimHelper$")
	cmd.Env = append(os.Environ(),
		"SHIM_HELPER_WORKSPACE="+workspace,
		workload.EnvShimPrewarm+"="+prewarm,
		workload.EnvShimFIFOOwner+"=",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shim: %v\n%s", err, output)
	}

	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the prewarm program never ran: %v", err)
	}
	want := filepath.Join(workspace, workload.ShimFIFOName) + "|unset|unset"
	if string(got) != want {
		t.Errorf("prewarm saw %q, want %q", got, want)
	}
	if info, err := os.Stat(filepath.Join(workspace, workload.ShimFIFOName)); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Errorf("the FIFO was not made before the prewarm: %v", err)
	}
}

// A prewarm program that cannot start leaves the shim to wait as usual.
func TestExecPrewarm_ReportsAMissingProgram(t *testing.T) {
	if err := execPrewarm(filepath.Join(t.TempDir(), "missing"), "fifo"); err == nil {
		t.Error("want an error for a program that does not exist")
	}
}

// The workload never sees the API server's address the kubelet writes into
// every container, nor the shim's own settings, but keeps everything else.
func TestWorkloadEnv_HidesTheCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")
	t.Setenv("KUBERNETES_SERVICE_PORT_HTTPS", "443")
	t.Setenv("KUBERNETES_PORT", "tcp://10.0.0.1:443")
	t.Setenv("KUBERNETES_PORT_443_TCP_ADDR", "10.0.0.1")
	t.Setenv("KUBERNETES_VERSION", "kept")
	t.Setenv("SANDBOX_PORT", "3000")
	t.Setenv(workload.EnvShimFIFOOwner, "65532")

	env := workloadEnv(workload.EnvShimFIFOOwner)

	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "KUBERNETES_SERVICE_") || strings.HasPrefix(name, "KUBERNETES_PORT") || name == workload.EnvShimFIFOOwner {
			t.Errorf("workload sees %s", kv)
		}
	}
	for _, want := range []string{"SANDBOX_PORT=3000", "KUBERNETES_VERSION=kept"} {
		if !slices.Contains(env, want) {
			t.Errorf("workload lost %s", want)
		}
	}
}
