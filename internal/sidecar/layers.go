package sidecar

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"orchestrator/internal/artifact"
	"orchestrator/internal/mount"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A synced mount whose destination ends in "/" keeps its sessions as layers
// instead of one archive. Each session's upper becomes an erofs image, and a
// resume mounts the images rather than unpacking them, so it costs a download
// and a loop mount per layer however many files the workspace holds:
//
//	<sync>manifest.json             {"layers": [sha256, ...]}, oldest first
//	<sync>layers/<sha256>.erofs     one session's upper, whiteouts included
//
// A session pushes one layer, its own, and rewrites the manifest to the layers
// it restored plus that one. A later push in the same session replaces its
// layer in the manifest, so the manifest always names what the restored layers
// and the current upper add up to. The layer is uploaded before the manifest:
// a push cut short between the two leaves the previous manifest whole. Layers
// a manifest no longer names are garbage the store's lifecycle can expire.

// layered reports whether a synced mount keeps its sessions as layers.
func layered(m *artifact.Mount) bool { return strings.HasSuffix(m.Sync, "/") }

// layerManifest is the manifest at <sync>manifest.json.
type layerManifest struct {
	Layers []string `json:"layers"` // sha256 of each layer, oldest first
}

// maxLayers is how many layers a manifest may name: mount.MaxMounts less the
// three entries the writable mount itself takes. A manifest past it could not
// be mounted, so a push that would publish one fails instead, and the workspace
// keeps the last manifest a resume can stack.
const maxLayers = 64 - 3

func (l layerManifest) validate() error {
	// Absent or null is not an empty list: reading it as one would restore
	// nothing, and the next push would drop every earlier session.
	if l.Layers == nil {
		return errors.New("manifest names no layers array")
	}
	if len(l.Layers) > maxLayers {
		return fmt.Errorf("manifest names %d layers, more than the %d a mount can stack", len(l.Layers), maxLayers)
	}
	for _, sha := range l.Layers {
		if len(sha) != sha256.Size*2 || strings.Trim(sha, "0123456789abcdef") != "" {
			return fmt.Errorf("manifest names an invalid layer %q", sha)
		}
	}
	return nil
}

// layersDir holds a layered mount's restored images and the manifest they came
// from, next to the mount like the delta archive: inside it, the overlay would
// hide them, and a snapshot of the upper would carry them.
func layersDir(m *artifact.Mount) string { return beside(m, ".images") }

// restoredManifest is what the session restored. It is kept in the workspace,
// not in memory, so a sidecar that restarts and adopts the mount still pushes
// on top of the right layers.
func restoredManifest(m *artifact.Mount) string {
	return path.Join(layersDir(m), "manifest.json")
}

func layerPath(m *artifact.Mount, sha string) string {
	return path.Join(layersDir(m), sha+".erofs")
}

// snapshotPath is where a push stages the session's layer.
func snapshotPath(m *artifact.Mount) string { return beside(m, ".snapshot.erofs") }

// restoreLayers downloads a layered mount's manifest and every layer it names,
// and returns the layers to stack, newest first, as workspace paths. The upper
// starts empty: it is only this session's changes. A manifest that does not
// exist yet is a first session; anything else that fails, fails the mount, for
// the same reason as restoreDelta.
func (r *Runner) restoreLayers(ctx context.Context, m *artifact.Mount) ([]string, error) {
	upper := mount.UpperDir(filepath.Join(r.sharedVolumePath, m.Out))
	err := r.inWorkspace(func(ws *os.Root) error {
		if err := ws.MkdirAll(relativeTo(r.sharedVolumePath, upper), 0o755); err != nil {
			return err
		}
		return ws.MkdirAll(layersDir(m), 0o755)
	})
	if err != nil {
		return nil, fmt.Errorf("create layer directories: %w", err)
	}

	var restored layerManifest
	download := &artifact.Download{ID: m.ID + ".manifest", In: m.Sync + "manifest.json", Out: restoredManifest(m)}
	switch err := r.apply(ctx, download); {
	case isNotFound(err):
		slog.Info("No layers to restore; starting from the image", "artifactId", m.ID, "sync", m.Sync)
		restored.Layers = []string{}
		if err := r.writeManifest(restoredManifest(m), restored); err != nil {
			return nil, fmt.Errorf("record restored layers: %w", err)
		}
	case err != nil:
		return nil, fmt.Errorf("restore manifest: %w", err)
	default:
		if restored, err = r.readManifest(restoredManifest(m)); err != nil {
			return nil, fmt.Errorf("restore manifest: %w", err)
		}
	}

	downloads := make([]artifact.Artifact, 0, len(restored.Layers))
	for _, sha := range restored.Layers {
		downloads = append(downloads, &artifact.Download{
			ID: m.ID + ".layer." + sha[:12], In: m.Sync + "layers/" + sha + ".erofs", Out: layerPath(m, sha),
		})
	}
	if err := r.apply(ctx, downloads...); err != nil {
		return nil, fmt.Errorf("restore layers: %w", err)
	}
	layers := make([]string, 0, len(restored.Layers))
	for _, sha := range slices.Backward(restored.Layers) {
		got, _, err := r.hashFile(layerPath(m, sha))
		if err != nil {
			return nil, fmt.Errorf("restore layer %s: %w", sha, err)
		}
		if got != sha {
			return nil, fmt.Errorf("restore layer %s: content hashes to %s", sha, got)
		}
		layers = append(layers, layerPath(m, sha))
	}

	// The empty upper is the baseline: a session that changes nothing pushes
	// nothing, and the manifest keeps naming exactly what it restored.
	if p, err := printDelta(upper); err == nil {
		r.recordPush(m.ID, p)
	}
	slog.Info("Restored layers", "artifactId", m.ID, "sync", m.Sync, "layers", len(layers))
	return layers, nil
}

// pushLayer snapshots the upper as this session's layer, uploads it, and then
// points the manifest at the restored layers plus it.
func (r *Runner) pushLayer(ctx context.Context, m *artifact.Mount) error {
	upper := mount.UpperDir(filepath.Join(r.sharedVolumePath, m.Out))
	if _, err := os.Stat(upper); err != nil {
		return nil // nothing mounted, nothing to push
	}
	current, printErr := printDelta(upper)
	if printErr == nil && r.unchanged(m.ID, current) {
		return nil
	}

	// What the session restored, read back from the workspace. Without it the
	// manifest would name this session alone and drop every earlier one, so
	// a missing record fails the push rather than guessing.
	restored, err := r.readManifest(restoredManifest(m))
	if err != nil {
		return fmt.Errorf("push layer: read restored layers: %w", err)
	}

	began := time.Now()
	snapshot := snapshotPath(m)
	defer func() { _ = r.inWorkspace(func(ws *os.Root) error { return ws.Remove(snapshot) }) }()
	if err := r.mounter.Snapshot(filepath.Clean(m.Out), snapshot); err != nil {
		return fmt.Errorf("push layer: snapshot: %w", err)
	}
	snapshotted := time.Now()
	sha, size, err := r.hashFile(snapshot)
	if err != nil {
		return fmt.Errorf("push layer: %w", err)
	}
	hashed := time.Now()

	next := layerManifest{Layers: append(slices.Clone(restored.Layers), sha)}
	if err := next.validate(); err != nil {
		return fmt.Errorf("push layer: %w", err)
	}
	// The workspace's other mounts share its mount limit, so a manifest that
	// fits alone may not fit beside them.
	if room := maxLayers - r.siblingEntries(m); len(next.Layers) > room {
		return fmt.Errorf("push layer: manifest would name %d layers, more than the %d this workspace's mounts leave room for",
			len(next.Layers), room)
	}
	staged := beside(m, ".manifest.json")
	defer func() { _ = r.inWorkspace(func(ws *os.Root) error { return ws.Remove(staged) }) }()
	if err := r.writeManifest(staged, next); err != nil {
		return fmt.Errorf("push layer: %w", err)
	}

	// One apply each, in this order: the manifest must never name a layer
	// that is not there yet.
	layer := &artifact.Upload{ID: m.ID + ".push", In: snapshot, Out: m.Sync + "layers/" + sha + ".erofs"}
	prepared := time.Now()
	if err := r.apply(ctx, layer); err != nil {
		return fmt.Errorf("push layer: %w", err)
	}
	uploaded := time.Now()
	manifest := &artifact.Upload{ID: m.ID + ".manifest", In: staged, Out: m.Sync + "manifest.json"}
	if err := r.apply(ctx, manifest); err != nil {
		return fmt.Errorf("push manifest: %w", err)
	}
	if printErr == nil {
		r.recordPush(m.ID, current)
	}
	slog.Info("Pushed layer", "artifactId", m.ID, "size", size, "layers", len(next.Layers),
		"snapshotMillis", snapshotted.Sub(began).Milliseconds(),
		"hashMillis", hashed.Sub(snapshotted).Milliseconds(),
		"prepareMillis", prepared.Sub(hashed).Milliseconds(),
		"uploadMillis", uploaded.Sub(prepared).Milliseconds(),
		"manifestMillis", time.Since(uploaded).Milliseconds())
	return nil
}

// siblingEntries is how many mount-table entries the workspace's other mounts
// will take on the next resume: a writable mount's three, the most one takes,
// and for a layered one the layers it restored plus the one its session may
// add. A sibling whose record cannot be read counts as full, so the push errs
// toward refusing rather than publishing what cannot be mounted.
func (r *Runner) siblingEntries(m *artifact.Mount) int {
	entries := 3 * max(len(r.mounted)-1, 0)
	r.sync.mu.Lock()
	synced := slices.Clone(r.sync.mounts)
	r.sync.mu.Unlock()
	for _, other := range synced {
		if other.ID == m.ID || !layered(other) {
			continue
		}
		restored, err := r.readManifest(restoredManifest(other))
		if err != nil {
			return maxLayers
		}
		entries += len(restored.Layers) + 1
	}
	return entries
}

// removeLayers deletes a layered mount's restored images once nothing has
// them mounted.
func (r *Runner) removeLayers(mounts []*artifact.Mount) error {
	var errs []error
	for _, m := range mounts {
		if !layered(m) {
			continue
		}
		errs = append(errs, r.inWorkspace(func(ws *os.Root) error { return ws.RemoveAll(layersDir(m)) }))
	}
	return errors.Join(errs...)
}

func (r *Runner) readManifest(name string) (layerManifest, error) {
	var l layerManifest
	err := r.inWorkspace(func(ws *os.Root) error {
		body, err := ws.ReadFile(name)
		if err != nil {
			return err
		}
		return json.Unmarshal(body, &l)
	})
	if err != nil {
		return l, err
	}
	return l, l.validate()
}

func (r *Runner) writeManifest(name string, l layerManifest) error {
	body, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return r.inWorkspace(func(ws *os.Root) error { return ws.WriteFile(name, body, 0o644) })
}

// hashFile is the sha256 of a workspace file, hex-encoded: a layer's name.
func (r *Runner) hashFile(name string) (string, int64, error) {
	var sum string
	var size int64
	err := r.inWorkspace(func(ws *os.Root) error {
		f, err := ws.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		if size, err = io.Copy(h, f); err != nil {
			return err
		}
		sum = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	return sum, size, err
}
