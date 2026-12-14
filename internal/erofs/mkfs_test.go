package erofs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

// openTrackingFS counts how many regular files are open at once.
type openTrackingFS struct {
	fs.FS
	open, peak, opens, closes int
}

type openTrackingFile struct {
	fs.File
	owner *openTrackingFS
}

func (f *openTrackingFS) Open(name string) (fs.File, error) {
	file, err := f.FS.Open(name)
	if err != nil {
		return nil, err
	}
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return file, err
	}
	f.opens++
	f.open++
	f.peak = max(f.peak, f.open)
	return &openTrackingFile{File: file, owner: f}, nil
}

func (f *openTrackingFile) Close() error {
	f.owner.closes++
	f.owner.open--
	return f.File.Close()
}

func manyFilesTree(n int) fstest.MapFS {
	tree := fstest.MapFS{}
	for i := range n {
		// Some files are small enough to be stored inline, some need data blocks.
		tree[fmt.Sprintf("d%d/f%d", i%10, i)] = &fstest.MapFile{Data: make([]byte, 100+(i%3)*5000)}
	}
	return tree
}

func TestUncompressedOpensSourcesOneAtATime(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts func(t *testing.T) []CreateOpt
	}{
		{"spool", func(*testing.T) []CreateOpt { return nil }},
		{"data file", func(t *testing.T) []CreateOpt {
			t.Helper()
			data, err := os.Create(filepath.Join(t.TempDir(), "data"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = data.Close() })
			return []CreateOpt{WithDataFile(data)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := manyFilesTree(300)
			src := &openTrackingFS{FS: tree}

			img := buildImage(t, src, tc.opts(t)...)

			if src.peak != 1 {
				t.Errorf("peak open source files = %d, want 1", src.peak)
			}
			if src.opens != len(tree) || src.closes != src.opens {
				t.Errorf("opens/closes = %d/%d, want %d/%d", src.opens, src.closes, len(tree), len(tree))
			}
			if tc.name == "spool" {
				assertImageMatches(t, img, tree)
			}
		})
	}
}

func TestUncompressedFromDirectory(t *testing.T) {
	dir := t.TempDir()
	tree := manyFilesTree(50)
	for name, file := range tree {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, file.Data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	assertImageMatches(t, buildImage(t, os.DirFS(dir)), tree)
}
