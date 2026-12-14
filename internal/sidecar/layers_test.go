package sidecar

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"orchestrator/internal/artifact"
	"orchestrator/internal/mount"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// listingSnapshot stands in for the mount agent: the "image" it writes is a
// listing of the upper's files and their contents, so a different upper hashes
// to a different layer.
func listingSnapshot(ws string) func(target, out string) error {
	return func(target, out string) error {
		upper := mount.UpperDir(filepath.Join(ws, target))
		var lines []string
		err := filepath.WalkDir(upper, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(upper, p)
			lines = append(lines, rel+"="+string(body))
			return nil
		})
		if err != nil {
			return err
		}
		slices.Sort(lines)
		return os.WriteFile(filepath.Join(ws, out), []byte(strings.Join(lines, "\n")), 0o644)
	}
}

func layeredRunner(t *testing.T, ws string) (*Runner, *fakeMounter) {
	t.Helper()
	fake := &fakeMounter{snapshot: listingSnapshot(ws)}
	return NewRunner("t", ws, 30, WithMounter(fake)), fake
}

func storedManifest(t *testing.T, s *objectStore, key string) layerManifest {
	t.Helper()
	s.mu.Lock()
	body := s.objects[key]
	s.mu.Unlock()
	var l layerManifest
	if err := json.Unmarshal(body, &l); err != nil {
		t.Fatalf("manifest %s: %v (%q)", key, err, body)
	}
	return l
}

func hexSHA(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// A destination ending in "/" is a prefix holding layers; anything else is
// the one archive object it always was.
func TestLayered(t *testing.T) {
	t.Parallel()
	if !layered(&artifact.Mount{Sync: "s3://bucket/ws/42/"}) {
		t.Fatal("a destination ending in / is layered")
	}
	if layered(&artifact.Mount{Sync: "s3://bucket/ws/42.tgz"}) {
		t.Fatal("an object destination is not layered")
	}
}

// A first session has no manifest: it starts from the image, with nothing to
// stack, and records an empty restore so its push names only its own layer.
func TestRestoreLayers_FirstSession(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	store := newObjectStore(t)
	r, _ := layeredRunner(t, ws)
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}

	layers, err := r.restoreLayers(t.Context(), m)
	if err != nil {
		t.Fatalf("a first session must not fail: %v", err)
	}
	if len(layers) != 0 {
		t.Fatalf("layers: got %v, want none", layers)
	}
	if _, err := os.Stat(mount.UpperDir(filepath.Join(ws, "work"))); err != nil {
		t.Errorf("upper layer should exist: %v", err)
	}
	if got, err := r.readManifest(restoredManifest(m)); err != nil || len(got.Layers) != 0 {
		t.Errorf("restored record: %v (%v), want an empty one", got, err)
	}
}

// Sessions stack: each pushes one layer and a manifest naming every earlier
// layer before it, and a restore hands them to the overlay newest first.
func TestLayers_SessionsStack(t *testing.T) {
	t.Parallel()
	store := newObjectStore(t)
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}

	var shas []string
	for i, content := range []string{"one", "two"} {
		ws := t.TempDir()
		r, _ := layeredRunner(t, ws)
		layers, err := r.restoreLayers(t.Context(), m)
		if err != nil {
			t.Fatalf("session %d restore: %v", i, err)
		}
		want := make([]string, 0, len(shas))
		for _, sha := range slices.Backward(shas) {
			want = append(want, layerPath(m, sha))
		}
		if !slices.Equal(layers, want) {
			t.Fatalf("session %d layers: got %v, want %v", i, layers, want)
		}
		for _, layer := range layers {
			if _, err := os.Stat(filepath.Join(ws, layer)); err != nil {
				t.Fatalf("session %d: layer not downloaded: %v", i, err)
			}
		}

		write(t, filepath.Join(mount.UpperDir(filepath.Join(ws, "work")), "notes.txt"), content)
		if err := r.pushDelta(t.Context(), m); err != nil {
			t.Fatalf("session %d push: %v", i, err)
		}
		got := storedManifest(t, store, "/ws/manifest.json")
		if len(got.Layers) != i+1 || !slices.Equal(got.Layers[:i], shas) {
			t.Fatalf("session %d manifest: got %v, want %v plus one", i, got.Layers, shas)
		}
		shas = got.Layers
		if !store.has("/ws/layers/" + shas[i] + ".erofs") {
			t.Fatalf("session %d: manifest names a layer that was not uploaded", i)
		}
		if _, err := os.Stat(filepath.Join(ws, snapshotPath(m))); !os.IsNotExist(err) {
			t.Errorf("session %d: the staged snapshot should be cleaned up", i)
		}
	}
}

// A second push in a session replaces that session's layer rather than
// stacking another: the manifest is always restored + one.
func TestPushLayer_ReplacesTheSessionsLayer(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	store := newObjectStore(t)
	r, _ := layeredRunner(t, ws)
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
	if _, err := r.restoreLayers(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	upper := mount.UpperDir(filepath.Join(ws, "work"))

	write(t, filepath.Join(upper, "a.txt"), "first")
	if err := r.pushDelta(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(upper, "b.txt"), "second")
	if err := r.pushDelta(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	got := storedManifest(t, store, "/ws/manifest.json")
	if len(got.Layers) != 1 {
		t.Fatalf("manifest: got %v, want one layer", got.Layers)
	}
	store.mu.Lock()
	body := store.objects["/ws/layers/"+got.Layers[0]+".erofs"]
	store.mu.Unlock()
	if !strings.Contains(string(body), "b.txt=second") {
		t.Errorf("the manifest should name the latest snapshot, got %q", body)
	}
}

// An idle session pushes nothing, so the manifest keeps naming exactly what
// was restored.
func TestPushLayer_SkipsWhenNothingChanged(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	store := newObjectStore(t)
	r, fake := layeredRunner(t, ws)
	snapshots := 0
	snapshot := fake.snapshot
	fake.snapshot = func(target, out string) error { snapshots++; return snapshot(target, out) }
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
	if _, err := r.restoreLayers(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if err := r.pushDelta(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if snapshots != 0 || store.writes("/ws/manifest.json") != 0 {
		t.Fatalf("an unchanged upper must not snapshot or push: %d snapshots, %d manifests",
			snapshots, store.writes("/ws/manifest.json"))
	}
}

// The manifest is written only after its layer: a failed layer upload leaves
// the previous manifest in place, and the push is retried.
func TestPushLayer_FailedUploadKeepsTheManifest(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	store := newObjectStore(t)
	r, _ := layeredRunner(t, ws)
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
	if _, err := r.restoreLayers(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(mount.UpperDir(filepath.Join(ws, "work")), "a.txt"), "x")

	store.mu.Lock()
	store.fail = true
	store.mu.Unlock()
	if err := r.pushDelta(t.Context(), m); err == nil {
		t.Fatal("a failed upload must fail the push")
	}
	if store.writes("/ws/manifest.json") != 0 {
		t.Fatal("no manifest may be written when its layer was not")
	}

	store.mu.Lock()
	store.fail = false
	store.mu.Unlock()
	if err := r.pushDelta(t.Context(), m); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if store.writes("/ws/manifest.json") != 1 {
		t.Fatal("the retry should push the manifest")
	}
}

// Without the record of what was restored, a push would write a manifest
// naming this session alone and drop every earlier one. It must fail instead.
func TestPushLayer_WithoutRestoredRecordFails(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	store := newObjectStore(t)
	r, _ := layeredRunner(t, ws)
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
	upper := mount.UpperDir(filepath.Join(ws, "work"))
	if err := os.MkdirAll(upper, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(upper, "a.txt"), "x")

	if err := r.pushDelta(t.Context(), m); err == nil {
		t.Fatal("a push that does not know what was restored must fail")
	}
	if store.writes("/ws/manifest.json") != 0 {
		t.Fatal("no manifest may be written")
	}
}

// A layer whose content does not match its name fails the mount rather than
// stacking something else under the workspace.
func TestRestoreLayers_RejectsACorruptLayer(t *testing.T) {
	t.Parallel()
	store := newObjectStore(t)
	sha := hexSHA([]byte("the real layer"))
	manifest, _ := json.Marshal(layerManifest{Layers: []string{sha}})
	store.put("/ws/manifest.json", manifest)
	store.put("/ws/layers/"+sha+".erofs", []byte("something else"))

	r, _ := layeredRunner(t, t.TempDir())
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
	if _, err := r.restoreLayers(t.Context(), m); err == nil || !strings.Contains(err.Error(), "hashes to") {
		t.Fatalf("a corrupt layer must fail the restore, got %v", err)
	}
}

// A manifest naming something that is not a layer name — a path, say — is
// refused before anything is downloaded.
func TestRestoreLayers_RejectsAnInvalidManifest(t *testing.T) {
	t.Parallel()
	store := newObjectStore(t)
	store.put("/ws/manifest.json", []byte(`{"layers":["../../escape"]}`))

	r, _ := layeredRunner(t, t.TempDir())
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
	if _, err := r.restoreLayers(t.Context(), m); err == nil || !strings.Contains(err.Error(), "invalid layer") {
		t.Fatalf("an invalid manifest must fail the restore, got %v", err)
	}
}

// A manifest without a layers array is not an empty one: restoring it as
// empty would let the next push drop every earlier session.
func TestRestoreLayers_RejectsAManifestWithoutLayers(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`null`, `{}`, `{"layers":null}`} {
		store := newObjectStore(t)
		store.put("/ws/manifest.json", []byte(body))
		r, _ := layeredRunner(t, t.TempDir())
		m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
		if _, err := r.restoreLayers(t.Context(), m); err == nil {
			t.Errorf("%s: restored as an empty workspace", body)
		}
	}
}

// A push that would name more layers than a mount can stack fails, so the
// published manifest stays one the next session can resume.
func TestPushLayer_RefusesPastTheLayerLimit(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	store := newObjectStore(t)
	r, _ := layeredRunner(t, ws)
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
	full := layerManifest{Layers: make([]string, maxLayers)}
	for i := range full.Layers {
		full.Layers[i] = hexSHA([]byte{byte(i)})
	}
	upper := mount.UpperDir(filepath.Join(ws, "work"))
	if err := os.MkdirAll(upper, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, layersDir(m)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.writeManifest(restoredManifest(m), full); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(upper, "a.txt"), "x")

	if err := r.pushDelta(t.Context(), m); err == nil || !strings.Contains(err.Error(), "can stack") {
		t.Fatalf("push past the limit: %v", err)
	}
	if store.writes("/ws/manifest.json") != 0 {
		t.Fatal("no manifest may be published past the limit")
	}
}

// A mount path written with a trailing slash names the same directory, so
// the files kept beside it must still land beside it, not inside the mount.
func TestBeside_IgnoresATrailingSlash(t *testing.T) {
	t.Parallel()
	m := &artifact.Mount{Out: "work/"}
	for _, got := range []string{layersDir(m), snapshotPath(m), deltaArchivePath(m)} {
		if strings.HasPrefix(got, "work/") {
			t.Errorf("%q is inside the mount", got)
		}
	}
}

// Sibling mounts share the workspace's mount limit, so the cap shrinks with
// them: a manifest the next resume could not mount beside them is refused.
func TestPushLayer_LeavesRoomForSiblingMounts(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	store := newObjectStore(t)
	r, _ := layeredRunner(t, ws)
	r.mounted = []string{"work", "other"}
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
	full := layerManifest{Layers: make([]string, maxLayers-3)} // fits alone, one too many beside "other"
	for i := range full.Layers {
		full.Layers[i] = hexSHA([]byte{byte(i)})
	}
	upper := mount.UpperDir(filepath.Join(ws, "work"))
	if err := os.MkdirAll(upper, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, layersDir(m)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.writeManifest(restoredManifest(m), full); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(upper, "a.txt"), "x")

	if err := r.pushDelta(t.Context(), m); err == nil || !strings.Contains(err.Error(), "leave room") {
		t.Fatalf("push past the shared limit: %v", err)
	}
	if store.writes("/ws/manifest.json") != 0 {
		t.Fatal("no manifest may be published past the shared limit")
	}
}

// A layered sibling's own stack counts too: its restored layers, and the one
// its session may add.
func TestPushLayer_CountsASiblingsLayers(t *testing.T) {
	t.Parallel()
	ws := t.TempDir()
	store := newObjectStore(t)
	r, _ := layeredRunner(t, ws)
	m := &artifact.Mount{ID: "tree", Out: "work", Writable: true, Sync: store.url + "/ws/"}
	sibling := &artifact.Mount{ID: "other", Out: "other", Writable: true, Sync: store.url + "/other/"}
	r.mounted = []string{"work", "other"}
	r.sync.mounts = []*artifact.Mount{m, sibling}

	shas := func(n, seed int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = hexSHA([]byte{byte(seed), byte(i)})
		}
		return out
	}
	// 64 = 3 + 30 (this mount, after the push) + 3 + 27 + 1 (the sibling).
	// One more layer on either side would not fit.
	for _, tc := range []struct {
		mount  *artifact.Mount
		layers []string
	}{{m, shas(30, 1)}, {sibling, shas(27, 2)}} {
		if err := os.MkdirAll(filepath.Join(ws, layersDir(tc.mount)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := r.writeManifest(restoredManifest(tc.mount), layerManifest{Layers: tc.layers}); err != nil {
			t.Fatal(err)
		}
	}
	upper := mount.UpperDir(filepath.Join(ws, "work"))
	if err := os.MkdirAll(upper, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(upper, "a.txt"), "x")

	if err := r.pushDelta(t.Context(), m); err == nil || !strings.Contains(err.Error(), "leave room") {
		t.Fatalf("push past the shared limit: %v", err)
	}
	if store.writes("/ws/manifest.json") != 0 {
		t.Fatal("no manifest may be published past the shared limit")
	}
}

// Footprint is what the control plane keeps out of a sandbox's own capture,
// so every file the sidecar keeps beside a mount must be in it.
func TestFootprint_HoldsEverySidecarFile(t *testing.T) {
	t.Parallel()
	m := &artifact.Mount{Out: "work/", Writable: true, Sync: "s3://b/ws/"}
	footprint := m.Footprint()
	for _, p := range []string{
		filepath.Clean(m.Out), mount.ScratchDir("work"), layersDir(m), snapshotPath(m),
		beside(m, ".manifest.json"),
	} {
		if !slices.Contains(footprint, p) {
			t.Errorf("%s is not in the mount's footprint %v", p, footprint)
		}
	}
	if slices.Contains(footprint, deltaArchivePath(m)) {
		t.Errorf("a layered mount keeps no delta archive, footprint %v", footprint)
	}

	// Only what a mount makes: a workload file named like another kind of
	// mount's sidecar file stays the workload's.
	archived := &artifact.Mount{Out: "work", Writable: true, Sync: "s3://b/ws.tgz"}
	if got, want := archived.Footprint(), []string{"work", mount.ScratchDir("work"), deltaArchivePath(archived)}; !slices.Equal(got, want) {
		t.Errorf("archive-synced footprint = %v, want %v", got, want)
	}
	if got := (&artifact.Mount{Out: "work"}).Footprint(); !slices.Equal(got, []string{"work"}) {
		t.Errorf("read-only footprint = %v, want only the target", got)
	}
}
