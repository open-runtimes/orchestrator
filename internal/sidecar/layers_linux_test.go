package sidecar

import (
	"orchestrator/internal/artifact"
	"orchestrator/internal/testutil"
	"os"
	"path/filepath"
	"testing"
)

// Three sessions through the real kernel: each mounts the image with every
// earlier session stacked as an erofs layer, changes the tree, and pushes its
// upper as one more. Deletions and a replaced directory must survive the trip,
// which only works if whiteouts and the opaque marker make it into the layer.
func TestLayers_SessionsThroughTheKernel(t *testing.T) {
	testutil.RequireMountPrivilege(t)
	store := newObjectStore(t)
	m := &artifact.Mount{ID: "tree", In: "base.sqfs", Out: "work", Writable: true, Sync: store.url + "/ws/"}

	session := func(name string, change func(work string)) {
		t.Helper()
		ws := t.TempDir()
		testutil.WriteSquashfs(t, filepath.Join(ws, "base.sqfs"))
		r := NewRunner(name, ws, 30)
		if err := r.Mount(t.Context(), []artifact.Artifact{m}); err != nil {
			t.Fatalf("%s: mount: %v", name, err)
		}
		released := false
		t.Cleanup(func() {
			if !released {
				_ = r.Release() // a failed check must not leave mounts behind
			}
		})
		change(filepath.Join(ws, "work"))
		released = true
		if err := r.Release(); err != nil {
			t.Fatalf("%s: release: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(ws, layersDir(m))); !os.IsNotExist(err) {
			t.Errorf("%s: restored layers should be removed on release (%v)", name, err)
		}
	}
	exists := func(work, rel string) bool {
		_, err := os.Lstat(filepath.Join(work, rel))
		return err == nil
	}

	session("one", func(work string) {
		write(t, filepath.Join(work, "a.txt"), "from one")
		must(t, os.MkdirAll(filepath.Join(work, "d"), 0o755))
		write(t, filepath.Join(work, "d", "x"), "x")
		must(t, os.Symlink("a.txt", filepath.Join(work, "link")))
	})
	session("two", func(work string) {
		for _, rel := range []string{"hello.txt", "a.txt", "d/x", "link"} {
			if !exists(work, rel) {
				t.Fatalf("two: %s missing", rel)
			}
		}
		must(t, os.Remove(filepath.Join(work, "hello.txt"))) // from the image
		must(t, os.Remove(filepath.Join(work, "a.txt")))     // from layer one
		must(t, os.RemoveAll(filepath.Join(work, "d")))
		must(t, os.Mkdir(filepath.Join(work, "d"), 0o755)) // replaced: opaque
		write(t, filepath.Join(work, "d", "y"), "y")
	})
	session("three", func(work string) {
		for _, rel := range []string{"hello.txt", "a.txt", "d/x"} {
			if exists(work, rel) {
				t.Errorf("three: %s should stay deleted", rel)
			}
		}
		if got, err := os.ReadFile(filepath.Join(work, "d", "y")); err != nil || string(got) != "y" {
			t.Errorf("three: d/y = %q (%v)", got, err)
		}
		if target, err := os.Readlink(filepath.Join(work, "link")); err != nil || target != "a.txt" {
			t.Errorf("three: link = %q (%v)", target, err)
		}
	})

	if got := storedManifest(t, store, "/ws/manifest.json"); len(got.Layers) != 2 {
		t.Fatalf("manifest: got %v, want the two sessions that changed something", got.Layers)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
