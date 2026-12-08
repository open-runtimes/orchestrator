package main

import (
	"orchestrator/internal/workload"
	"os"
	"path/filepath"
	"strconv"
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
