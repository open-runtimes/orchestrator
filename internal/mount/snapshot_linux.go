//go:build linux

package mount

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"orchestrator/internal/erofs"
	"orchestrator/internal/erofs/builder"

	"golang.org/x/sys/unix"
)

// opaqueXattr marks an upper directory that hides everything beneath it in
// the lower layers. overlayfs sets it in trusted.*, which only the host can
// read, and honours it again when the directory sits in a lower layer.
const opaqueXattr = "trusted.overlay.opaque"

// Snapshot writes the upper layer of the writable mount at target to out as
// an lz4 erofs image, so it can be mounted again later as one of a mount's
// Layers. Whiteouts (0/0 character devices) and opaque directories are kept,
// which is what makes the image hide, as a lower layer, what the session
// deleted. Ownership, modes and mtimes are kept too; build tools compare
// mtimes. The upper is read through a root, so a link the workload left in it
// cannot pull a file from outside it into the image.
//
// The caller quiesces writes first: the upper is read as it stands.
func (b Beneath) Snapshot(target, out string) (err error) {
	if b.IDMap != nil {
		return errors.New("a snapshot is not supported in a user-namespaced pod")
	}
	root, err := OpenRoot(b.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if target, err = Local(target); err != nil {
		return err
	}
	if out, err = Local(out); err != nil {
		return err
	}

	upperDir, err := root.OpenDir(UpperDir(target))
	if err != nil {
		return fmt.Errorf("open upper: %w", err)
	}
	defer upperDir.Close()
	upper, err := os.OpenRoot(ProcPath(upperDir))
	if err != nil {
		return fmt.Errorf("open upper: %w", err)
	}
	defer upper.Close()

	// Not root.MkdirAll: out may sit at the top of the workspace, whose
	// parent is the root itself.
	parent, err := MkdirAllAt(root.dir, filepath.Dir(out), 0o755)
	if err != nil {
		return err
	}
	defer parent.Close()
	name := filepath.Base(out)
	if err := unix.Unlinkat(int(parent.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("replace %s: %w", out, err)
	}
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err != nil {
		return fmt.Errorf("create %s: %w", out, err)
	}
	img := os.NewFile(uintptr(fd), out)
	defer func() {
		if cerr := img.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = unix.Unlinkat(int(parent.Fd()), name, 0)
		}
	}()

	w := erofs.Create(img,
		erofs.WithCompression(erofs.CompressionOptions{
			Algorithm:           "lz4",
			PClusterSize:        128 << 10,
			MaxExtentSize:       4 << 20,
			Fragments:           true,
			PackedPClusterSize:  64 << 10,
			PackedMaxExtentSize: 1 << 20,
			Dedupe:              true,
		}),
		// Spool beside the image, on the workspace, not on the node's disk.
		erofs.WithTempDir(ProcPath(parent)),
	)
	if err := w.CopyFrom(upperFS{FS: upper.FS(), root: upper}); err != nil {
		return fmt.Errorf("snapshot %s: %w", target, err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("snapshot %s: %w", target, err)
	}
	return nil
}

// upperFS is an overlay upper read through a root, with each directory's
// opaque marker carried as an xattr on its entry. The rest of the metadata
// comes from lstat, as the erofs writer reads it from any directory.
type upperFS struct {
	fs.FS
	root *os.Root
}

func (u upperFS) ReadLink(name string) (string, error) { return u.root.Readlink(name) }

func (u upperFS) Stat(name string) (fs.FileInfo, error) {
	info, err := u.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	return u.withXattrs(name, info)
}

func (u upperFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(u.FS, name)
	if err != nil {
		return nil, err
	}
	for i, e := range entries {
		if e.IsDir() {
			entries[i] = upperDirEntry{DirEntry: e, fsys: u, path: filepath.Join(name, e.Name())}
		}
	}
	return entries, nil
}

type upperDirEntry struct {
	fs.DirEntry
	fsys upperFS
	path string
}

func (e upperDirEntry) Info() (fs.FileInfo, error) {
	info, err := e.DirEntry.Info()
	if err != nil {
		return nil, err
	}
	return e.fsys.withXattrs(e.path, info)
}

// withXattrs returns a directory's info with its opaque marker attached.
// Anything else passes through.
func (u upperFS) withXattrs(name string, info fs.FileInfo) (fs.FileInfo, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok {
		return info, nil
	}
	dir, err := u.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entry := &builder.Entry{
		UID: st.Uid, GID: st.Gid,
		Mtime: uint64(st.Mtim.Sec), MtimeNs: uint32(st.Mtim.Nsec),
		Nlink: max(uint32(st.Nlink), 2),
	}
	buf := make([]byte, 8)
	n, err := unix.Fgetxattr(int(dir.Fd()), opaqueXattr, buf)
	switch {
	case err == nil:
		entry.Xattrs = map[string]string{opaqueXattr: string(buf[:n])}
	case !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.ENOTSUP):
		return nil, fmt.Errorf("read %s of %s: %w", opaqueXattr, name, err)
	}
	return entryInfo{FileInfo: info, entry: entry}, nil
}

type entryInfo struct {
	fs.FileInfo
	entry *builder.Entry
}

func (i entryInfo) Sys() any { return i.entry }
