package sidecar

import (
	"orchestrator/internal/artifact"
	"orchestrator/internal/testutil"
	"os"
	"path/filepath"
	"testing"
)

// A writable mount with no source starts empty, and its first session's
// writes come back on the next one as a layer above the empty lower.
func TestEmptyLower_SessionsThroughTheKernel(t *testing.T) {
	testutil.RequireMountPrivilege(t)
	store := newObjectStore(t)
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}

	session := func(name string, change func(work string)) {
		t.Helper()
		ws := t.TempDir()
		r := NewRunner(name, ws, 30)
		if err := r.Mount(t.Context(), []artifact.Artifact{m}); err != nil {
			t.Fatalf("%s: mount: %v", name, err)
		}
		released := false
		t.Cleanup(func() {
			if !released {
				_ = r.Release()
			}
		})
		change(filepath.Join(ws, "work"))
		released = true
		if err := r.Release(); err != nil {
			t.Fatalf("%s: release: %v", name, err)
		}
	}

	session("one", func(work string) {
		entries, err := os.ReadDir(work)
		if err != nil {
			t.Fatalf("one: read mount: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("one: mount holds %d entries, want an empty tree", len(entries))
		}
		must(t, os.MkdirAll(filepath.Join(work, "src"), 0o755))
		write(t, filepath.Join(work, "src", "main.go"), "package main")
	})
	session("two", func(work string) {
		if got, err := os.ReadFile(filepath.Join(work, "src", "main.go")); err != nil || string(got) != "package main" {
			t.Fatalf("two: src/main.go = %q (%v)", got, err)
		}
	})

	if got := storedManifest(t, store, "/ws/manifest.json"); len(got.Layers) != 1 {
		t.Fatalf("manifest: got %v, want the one session that changed something", got.Layers)
	}
}

// What artifacts wrote into a sourceless mount's target is its base: seen
// through the overlay, under the layers earlier sessions saved, and never in
// a saved layer itself.
func TestEmptyLower_TargetContentIsTheBase(t *testing.T) {
	testutil.RequireMountPrivilege(t)
	store := newObjectStore(t)
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}

	session := func(name string, change func(work string)) {
		t.Helper()
		ws := t.TempDir()
		r := NewRunner(name, ws, 30, WithArtifactDir("work"))
		if err := r.RunPre(t.Context(), []artifact.Artifact{&artifact.Write{ID: "seed", In: "seed " + name, Out: "seed.txt"}}); err != nil {
			t.Fatalf("%s: pre: %v", name, err)
		}
		if err := r.Mount(t.Context(), []artifact.Artifact{m}); err != nil {
			t.Fatalf("%s: mount: %v", name, err)
		}
		released := false
		t.Cleanup(func() {
			if !released {
				_ = r.Release()
			}
		})
		change(filepath.Join(ws, "work"))
		released = true
		if err := r.Release(); err != nil {
			t.Fatalf("%s: release: %v", name, err)
		}
	}

	session("one", func(work string) {
		if got, err := os.ReadFile(filepath.Join(work, "seed.txt")); err != nil || string(got) != "seed one" {
			t.Fatalf("one: seed.txt = %q (%v)", got, err)
		}
		write(t, filepath.Join(work, "notes.txt"), "kept")
	})
	session("two", func(work string) {
		if got, err := os.ReadFile(filepath.Join(work, "seed.txt")); err != nil || string(got) != "seed two" {
			t.Fatalf("two: seed.txt = %q (%v), want this session's artifact", got, err)
		}
		if got, err := os.ReadFile(filepath.Join(work, "notes.txt")); err != nil || string(got) != "kept" {
			t.Fatalf("two: notes.txt = %q (%v)", got, err)
		}
	})
}
