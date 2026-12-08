package main

import (
	"orchestrator/internal/workload"
	"os"
	"path/filepath"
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

// With no owner named the shim and sidecar share a uid and nothing changes.
func TestHandOver_NoOwnerIsANoop(t *testing.T) {
	t.Setenv(workload.EnvShimFIFOOwner, "")
	if err := handOver(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Errorf("want no-op, got %v", err)
	}
}
