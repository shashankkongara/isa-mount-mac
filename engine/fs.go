//go:build !nofuse

package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/winfsp/cgofuse/fuse"
)

// gfs exposes the Drive tree as a read-only filesystem.
type gfs struct {
	fuse.FileSystemBase
	e    *Engine
	tree *Tree

	mu      sync.Mutex
	handles map[uint64]*File
	nextFh  uint64
	uid     uint32
	gid     uint32
}

func newGFS(e *Engine, t *Tree) *gfs {
	return &gfs{e: e, tree: t, handles: map[uint64]*File{},
		uid: uint32(os.Getuid()), gid: uint32(os.Getgid())}
}

func errno(err error) int {
	if errors.Is(err, errNotFound) {
		return -fuse.ENOENT
	}
	log.Printf("fs error: %v", err)
	return -fuse.EIO
}

// macOS probes lots of metadata files that never exist on Drive.
func junk(path string) bool {
	base := path[strings.LastIndex(path, "/")+1:]
	return strings.HasPrefix(base, "._") || base == ".DS_Store" || base == ".hidden" ||
		base == ".localized" || base == ".Spotlight-V100" || base == ".Trashes" ||
		base == ".fseventsd" || base == "Icon\r" || base == ".VolumeIcon.icns"
}

func (g *gfs) fill(n *Node, st *fuse.Stat_t) {
	if n.IsDir {
		st.Mode = fuse.S_IFDIR | 0o555
		st.Nlink = 2
	} else {
		st.Mode = fuse.S_IFREG | 0o444
		st.Nlink = 1
		st.Size = n.Size
		st.Blocks = (n.Size + 511) / 512
	}
	t := fuse.NewTimespec(n.MTime)
	st.Mtim, st.Ctim, st.Atim, st.Birthtim = t, t, t, t
	st.Uid, st.Gid = g.uid, g.gid
	st.Blksize = 1 << 20
}

func (g *gfs) Getattr(path string, st *fuse.Stat_t, fh uint64) int {
	if junk(path) {
		return -fuse.ENOENT
	}
	n, err := g.tree.Lookup(path)
	if err != nil {
		return errno(err)
	}
	g.fill(n, st)
	return 0
}

func (g *gfs) Opendir(path string) (int, uint64) {
	n, err := g.tree.Lookup(path)
	if err != nil {
		return errno(err), ^uint64(0)
	}
	if !n.IsDir {
		return -fuse.ENOTDIR, ^uint64(0)
	}
	return 0, 0
}

func (g *gfs) Releasedir(path string, fh uint64) int { return 0 }

func (g *gfs) Readdir(path string, fill func(name string, stat *fuse.Stat_t, ofst int64) bool, ofst int64, fh uint64) int {
	kids, err := g.tree.Children(path)
	if err != nil {
		return errno(err)
	}
	fill(".", nil, 0)
	fill("..", nil, 0)
	for _, n := range kids {
		var st fuse.Stat_t
		g.fill(n, &st)
		if !fill(n.Name, &st, 0) {
			break
		}
	}
	return 0
}

func (g *gfs) Open(path string, flags int) (int, uint64) {
	if flags&fuse.O_ACCMODE != fuse.O_RDONLY {
		return -fuse.EROFS, ^uint64(0)
	}
	n, err := g.tree.Lookup(path)
	if err != nil {
		return errno(err), ^uint64(0)
	}
	if n.IsDir {
		return -fuse.EISDIR, ^uint64(0)
	}
	f := g.e.Open(n)
	g.mu.Lock()
	g.nextFh++
	fh := g.nextFh
	g.handles[fh] = f
	g.mu.Unlock()
	return 0, fh
}

func (g *gfs) Read(path string, buff []byte, ofst int64, fh uint64) int {
	g.mu.Lock()
	f := g.handles[fh]
	g.mu.Unlock()
	if f == nil {
		// Some FUSE layers read without a handle; open on demand.
		rc, nfh := g.Open(path, fuse.O_RDONLY)
		if rc != 0 {
			return rc
		}
		defer g.Release(path, nfh)
		g.mu.Lock()
		f = g.handles[nfh]
		g.mu.Unlock()
	}
	n, err := f.ReadAt(buff, ofst)
	if err != nil && n == 0 {
		return -fuse.EIO
	}
	return n
}

func (g *gfs) Release(path string, fh uint64) int {
	g.mu.Lock()
	f := g.handles[fh]
	delete(g.handles, fh)
	g.mu.Unlock()
	if f != nil {
		f.Close()
	}
	return 0
}

func (g *gfs) Access(path string, mask uint32) int {
	if mask&2 != 0 { // W_OK
		return -fuse.EROFS
	}
	return 0
}

func (g *gfs) Statfs(path string, st *fuse.Statfs_t) int {
	st.Bsize, st.Frsize = 1<<20, 1<<20
	st.Blocks, st.Bfree, st.Bavail = 1<<24, 0, 0
	st.Files, st.Ffree, st.Favail = 1<<20, 0, 0
	st.Namemax = 255
	return 0
}

func (g *gfs) Getxattr(path string, name string) (int, []byte)        { return -fuse.ENOATTR, nil }
func (g *gfs) Listxattr(path string, fill func(name string) bool) int { return 0 }

// Write operations: read-only filesystem.
func (g *gfs) Mkdir(string, uint32) int                 { return -fuse.EROFS }
func (g *gfs) Unlink(string) int                        { return -fuse.EROFS }
func (g *gfs) Rmdir(string) int                         { return -fuse.EROFS }
func (g *gfs) Rename(string, string) int                { return -fuse.EROFS }
func (g *gfs) Create(string, int, uint32) (int, uint64) { return -fuse.EROFS, ^uint64(0) }
func (g *gfs) Write(string, []byte, int64, uint64) int  { return -fuse.EROFS }
func (g *gfs) Truncate(string, int64, uint64) int       { return -fuse.EROFS }
func (g *gfs) Setxattr(string, string, []byte, int) int { return -fuse.EROFS }
func (g *gfs) Chmod(string, uint32) int                 { return -fuse.EROFS }
func (g *gfs) Chown(string, uint32, uint32) int         { return -fuse.EROFS }
func (g *gfs) Utimens(string, []fuse.Timespec) int      { return -fuse.EROFS }

func mount(e *Engine, t *Tree, mountpoint string, opts []string) bool {
	label := t.Label()
	host := fuse.NewFileSystemHost(newGFS(e, t))
	host.SetCapReaddirPlus(true)
	onSignal(func() { host.Unmount() })
	// nobrowse keeps Finder from listing the mount under Locations as a network
	// server ("fuse-t"/"localhost"). Dragged into the sidebar Favorites it
	// shows under the volume name (e.g. "sai_drive").
	args := []string{"-o", "ro", "-o", "volname=" + label, "-o", "fsname=streammount",
		"-o", "nobrowse"}
	// Use the app icon for the volume when running from inside StreamMount.app.
	if exe, err := os.Executable(); err == nil {
		icon := filepath.Join(filepath.Dir(exe), "..", "Resources", "AppIcon.icns")
		if _, err := os.Stat(icon); err == nil {
			args = append(args, "-o", "iconpath="+filepath.Clean(icon))
		}
	}
	for _, o := range opts {
		args = append(args, "-o", o)
	}
	return host.Mount(mountpoint, args)
}
