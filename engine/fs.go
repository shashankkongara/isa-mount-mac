//go:build !nofuse

package main

import (
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/winfsp/cgofuse/fuse"
)

// gfs exposes the Drive tree as a filesystem. The contents of files on Drive are
// read-only; in accounts with full access, new files can be copied in, folders
// created, and files and folders renamed, moved and trashed.
type gfs struct {
	fuse.FileSystemBase
	e        *Engine
	tree     *Tree
	up       *Uploads
	writable bool // at least one account may change files

	mu      sync.Mutex
	handles map[uint64]*File
	local   map[uint64]*localHandle // files on their way to Drive
	nextFh  uint64
	uid     uint32
	gid     uint32

	// macOS keeps Finder metadata in ._ and .DS_Store files. They live in
	// memory only and are never uploaded.
	junkFiles map[string]*junkFile
	junkFh    map[uint64]string
	junkBytes int
}

type junkFile struct {
	data  []byte
	mtime time.Time
}

type localHandle struct {
	u     *Upload
	write bool
}

const maxJunkBytes = 32 << 20

func newGFS(e *Engine, t *Tree, up *Uploads, writable bool) *gfs {
	return &gfs{e: e, tree: t, up: up, writable: writable, handles: map[uint64]*File{}, local: map[uint64]*localHandle{},
		uid: uint32(os.Getuid()), gid: uint32(os.Getgid()),
		junkFiles: map[string]*junkFile{}, junkFh: map[uint64]string{}}
}

func errno(err error) int {
	var he *httpError
	switch {
	case errors.Is(err, errNotFound):
		return -fuse.ENOENT
	case errors.Is(err, errExists):
		return -fuse.EEXIST
	case errors.Is(err, errNotEmpty):
		return -fuse.ENOTEMPTY
	case errors.Is(err, errNotDir):
		return -fuse.ENOTDIR
	case errors.Is(err, errIsDir):
		return -fuse.EISDIR
	case errors.Is(err, errCrossAcct):
		return -fuse.EXDEV
	case errors.Is(err, errNoRoom), errors.Is(err, syscall.ENOSPC):
		return -fuse.ENOSPC
	case errors.Is(err, errReadOnly), errors.Is(err, errPerm):
		return -fuse.EACCES
	case errors.As(err, &he) && (he.code == 403 || he.code == 401):
		log.Printf("fs: Google refused: %v", err)
		return -fuse.EACCES
	case errors.As(err, &he) && he.code == 404:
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
		if g.tree.Writable(n) {
			st.Mode = fuse.S_IFDIR | 0o755
		}
		st.Nlink = 2
	} else {
		st.Mode = fuse.S_IFREG | 0o444
		st.Nlink = 1
		st.Size = n.Size
	}
	mtime := n.MTime
	if n.local != nil {
		st.Mode = fuse.S_IFREG | 0o644
		st.Size, mtime = n.local.Stat()
	}
	st.Blocks = (st.Size + 511) / 512
	t := fuse.NewTimespec(mtime)
	st.Mtim, st.Ctim, st.Atim, st.Birthtim = t, t, t, t
	if !n.Created.IsZero() && n.Created.Before(mtime) {
		st.Birthtim = fuse.NewTimespec(n.Created)
	}
	if n.IsDir {
		c := fuse.NewTimespec(g.tree.DirTime(n))
		st.Mtim, st.Ctim = c, c
	}
	st.Uid, st.Gid = g.uid, g.gid
	st.Blksize = 1 << 20
}

func (g *gfs) Getattr(path string, st *fuse.Stat_t, fh uint64) int {
	if junk(path) {
		g.mu.Lock()
		defer g.mu.Unlock()
		j := g.junkFiles[path]
		if j == nil {
			return -fuse.ENOENT
		}
		st.Mode = fuse.S_IFREG | 0o644
		st.Nlink = 1
		st.Size = int64(len(j.data))
		t := fuse.NewTimespec(j.mtime)
		st.Mtim, st.Ctim, st.Atim, st.Birthtim = t, t, t, t
		st.Uid, st.Gid = g.uid, g.gid
		return 0
	}
	n, err := g.tree.Lookup(path)
	if err != nil {
		return errno(err)
	}
	if n.IsDir {
		g.tree.Poke(n)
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
	if junk(path) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.junkFiles[path] == nil {
			return -fuse.ENOENT, ^uint64(0)
		}
		return 0, g.junkHandle(path)
	}
	write := flags&fuse.O_ACCMODE != fuse.O_RDONLY
	n, err := g.tree.Lookup(path)
	if err != nil {
		return errno(err), ^uint64(0)
	}
	if n.local != nil {
		if write {
			if err := n.local.Open(flags&fuse.O_TRUNC != 0); err != nil {
				return errno(err), ^uint64(0)
			}
		}
		return 0, g.localHandle(n.local, write)
	}
	if write {
		return -fuse.EACCES, ^uint64(0) // what is on Drive can't be changed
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
	if jp, ok := g.junkFh[fh]; ok || junk(path) {
		defer g.mu.Unlock()
		if !ok {
			jp = path
		}
		j := g.junkFiles[jp]
		if j == nil || ofst >= int64(len(j.data)) {
			return 0
		}
		return copy(buff, j.data[ofst:])
	}
	f, l := g.handles[fh], g.local[fh]
	g.mu.Unlock()
	if l != nil {
		n, err := l.u.fd.ReadAt(buff, ofst)
		if n == 0 && err != io.EOF {
			return errno(err)
		}
		return n
	}
	if f == nil {
		// Some FUSE layers read without a handle; open on demand.
		rc, nfh := g.Open(path, fuse.O_RDONLY)
		if rc != 0 {
			return rc
		}
		defer g.Release(path, nfh)
		return g.Read(path, buff, ofst, nfh)
	}
	n, err := f.ReadAt(buff, ofst)
	if err != nil && n == 0 {
		return -fuse.EIO
	}
	return n
}

func (g *gfs) Release(path string, fh uint64) int {
	g.mu.Lock()
	delete(g.junkFh, fh)
	f, l := g.handles[fh], g.local[fh]
	delete(g.handles, fh)
	delete(g.local, fh)
	g.mu.Unlock()
	if l != nil && l.write {
		l.u.Done()
	}
	if f != nil {
		f.Close()
	}
	return 0
}

func (g *gfs) Access(path string, mask uint32) int {
	if mask&2 == 0 || junk(path) { // not W_OK
		return 0
	}
	n, err := g.tree.Lookup(path)
	if err != nil {
		return errno(err)
	}
	if (n.IsDir || n.local != nil) && g.tree.Writable(n) {
		return 0
	}
	return -fuse.EACCES
}

func (g *gfs) Statfs(path string, st *fuse.Statfs_t) int {
	st.Bsize, st.Frsize = 1<<20, 1<<20
	st.Blocks, st.Bfree, st.Bavail = 1<<24, 0, 0
	if g.writable {
		// What is copied in has to fit on this Mac first; Finder looks here before it
		// starts. It must not read as zero, or Finder refuses to make folders.
		free := uint64(min(1<<23, max(1, g.up.Free()>>20)))
		st.Bfree, st.Bavail = free, free
	}
	st.Files, st.Ffree, st.Favail = 1<<20, 0, 0
	st.Namemax = 255
	return 0
}

func (g *gfs) Getxattr(path string, name string) (int, []byte)        { return -fuse.ENOATTR, nil }
func (g *gfs) Listxattr(path string, fill func(name string) bool) int { return 0 }

// ---- changes ----------------------------------------------------------------

func (g *gfs) Mkdir(path string, mode uint32) int {
	if junk(path) {
		return -fuse.EACCES // .Trashes etc.: Finder then offers "Delete Immediately"
	}
	if err := g.tree.Mkdir(path); err != nil {
		return errno(err)
	}
	return 0
}

func (g *gfs) Rename(from, to string) int {
	if junk(from) || junk(to) {
		if !junk(from) || !junk(to) {
			return -fuse.EACCES
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		j := g.junkFiles[from]
		if j == nil {
			return -fuse.ENOENT
		}
		if old := g.junkFiles[to]; old != nil {
			g.junkBytes -= len(old.data)
		}
		delete(g.junkFiles, from)
		g.junkFiles[to] = j
		return 0
	}
	if err := g.tree.Rename(from, to); err != nil {
		return errno(err)
	}
	return 0
}

// Unlink and Rmdir move items to Drive's trash, where they can be restored for 30 days.
func (g *gfs) Unlink(path string) int {
	if junk(path) {
		g.mu.Lock()
		defer g.mu.Unlock()
		j := g.junkFiles[path]
		if j == nil {
			return -fuse.ENOENT
		}
		g.junkBytes -= len(j.data)
		delete(g.junkFiles, path)
		return 0
	}
	if err := g.tree.Remove(path, false); err != nil {
		return errno(err)
	}
	return 0
}

func (g *gfs) Rmdir(path string) int {
	if junk(path) {
		return -fuse.ENOENT
	}
	if err := g.tree.Remove(path, true); err != nil {
		return errno(err)
	}
	return 0
}

// Create makes a file that goes up to Drive once it is closed, or one of Finder's
// metadata files, which stays here.
func (g *gfs) Create(path string, flags int, mode uint32) (int, uint64) {
	if !g.writable {
		return -fuse.EACCES, ^uint64(0)
	}
	if !junk(path) {
		u, err := g.up.Create(path)
		if err != nil {
			return errno(err), ^uint64(0)
		}
		return 0, g.localHandle(u, true)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if j := g.junkFiles[path]; j != nil {
		g.junkBytes -= len(j.data)
	}
	g.junkFiles[path] = &junkFile{mtime: time.Now()}
	return 0, g.junkHandle(path)
}

func (g *gfs) localHandle(u *Upload, write bool) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nextFh++
	g.local[g.nextFh] = &localHandle{u, write}
	return g.nextFh
}

// localWrite writes to a file on its way to Drive.
func (g *gfs) localWrite(path string, buff []byte, ofst int64, l *localHandle) int {
	if l == nil || !l.write {
		// Some FUSE layers write without a handle; open on demand.
		n, err := g.tree.Lookup(path)
		if err != nil {
			return errno(err)
		}
		if n.local == nil {
			return -fuse.EACCES
		}
		if err := n.local.Open(false); err != nil {
			return errno(err)
		}
		defer n.local.Done()
		l = &localHandle{u: n.local}
	}
	n, err := l.u.WriteAt(buff, ofst)
	if err != nil {
		return errno(err)
	}
	return n
}

// Fsync and Flush have nothing to do: a file on its way to Drive is written to the
// disk before it goes up.
func (g *gfs) Fsync(path string, datasync bool, fh uint64) int { return 0 }
func (g *gfs) Flush(path string, fh uint64) int                { return 0 }

// makeRoom forgets the oldest metadata files when there are too many. It returns
// false when need bytes for the file at keep can't be found. g.mu held.
func (g *gfs) makeRoom(need int, keep string) bool {
	for g.junkBytes+need > maxJunkBytes {
		oldest := ""
		for p, j := range g.junkFiles {
			if p != keep && len(j.data) > 0 && (oldest == "" || j.mtime.Before(g.junkFiles[oldest].mtime)) {
				oldest = p
			}
		}
		if oldest == "" {
			return false
		}
		g.junkBytes -= len(g.junkFiles[oldest].data)
		delete(g.junkFiles, oldest)
	}
	return true
}

func (g *gfs) junkHandle(path string) uint64 { // g.mu held
	g.nextFh++
	g.junkFh[g.nextFh] = path
	return g.nextFh
}

func (g *gfs) Write(path string, buff []byte, ofst int64, fh uint64) int {
	g.mu.Lock()
	jp, ok := g.junkFh[fh]
	if !ok && !junk(path) {
		l := g.local[fh]
		g.mu.Unlock()
		return g.localWrite(path, buff, ofst, l)
	}
	defer g.mu.Unlock()
	if !ok {
		jp = path
	}
	j := g.junkFiles[jp]
	if j == nil {
		return -fuse.ENOENT
	}
	end := int(ofst) + len(buff)
	if end > len(j.data) {
		if !g.makeRoom(end-len(j.data), jp) {
			return -fuse.ENOSPC
		}
		g.junkBytes += end - len(j.data)
		j.data = append(j.data, make([]byte, end-len(j.data))...)
	}
	copy(j.data[ofst:], buff)
	j.mtime = time.Now()
	return len(buff)
}

func (g *gfs) Truncate(path string, size int64, fh uint64) int {
	if !junk(path) {
		n, err := g.tree.Lookup(path)
		if err != nil {
			return errno(err)
		}
		if n.local == nil {
			return -fuse.EACCES
		}
		if err := n.local.Truncate(size); err != nil {
			return errno(err)
		}
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	j := g.junkFiles[path]
	if j == nil {
		return -fuse.ENOENT
	}
	if int(size) < len(j.data) {
		g.junkBytes -= len(j.data) - int(size)
		j.data = j.data[:size]
	} else if int(size) > len(j.data) {
		if !g.makeRoom(int(size)-len(j.data), path) {
			return -fuse.ENOSPC
		}
		g.junkBytes += int(size) - len(j.data)
		j.data = append(j.data, make([]byte, int(size)-len(j.data))...)
	}
	return 0
}

// Attribute changes are accepted and ignored where items can be changed
// (Finder sets times and Finder info right after making a folder).
func (g *gfs) okIfWritable(path string) int {
	if junk(path) {
		return 0
	}
	n, err := g.tree.Lookup(path)
	if err != nil {
		return errno(err)
	}
	if g.tree.Writable(n) {
		return 0
	}
	return -fuse.EACCES
}

func (g *gfs) Setxattr(path string, name string, value []byte, flags int) int {
	return g.okIfWritable(path)
}
func (g *gfs) Removexattr(path string, name string) int { return g.okIfWritable(path) }
func (g *gfs) Chmod(path string, mode uint32) int       { return g.okIfWritable(path) }
func (g *gfs) Chown(path string, uid, gid uint32) int   { return g.okIfWritable(path) }
func (g *gfs) Utimens(path string, t []fuse.Timespec) int {
	if !junk(path) && len(t) == 2 && t[1].Sec > 0 && t[1].Nsec >= 0 && t[1].Nsec < 1e9 {
		if n, err := g.tree.Lookup(path); err == nil && n.local != nil {
			n.local.SetTime(t[1].Time())
			return 0
		}
	}
	return g.okIfWritable(path)
}

func mount(e *Engine, t *Tree, up *Uploads, writable bool, mountpoint string, opts []string) bool {
	label := t.Label()
	host := fuse.NewFileSystemHost(newGFS(e, t, up, writable))
	host.SetCapReaddirPlus(true)
	onSignal(func() {
		// Asked to stop while the mount is still being made, FUSE-T never comes back.
		time.AfterFunc(5*time.Second, func() {
			log.Printf("unmounting takes too long: forcing it")
			forceUnmount(mountpoint)
			os.Exit(0)
		})
		host.Unmount()
	})
	args := []string{"-o", "fsname=isamount"}
	if !writable {
		args = append(args, "-o", "ro")
	}
	if runtime.GOOS == "darwin" { // Linux, where the tests run, doesn't know these
		// nobrowse keeps Finder from listing the mount under Locations as a network
		// server ("fuse-t"/"localhost"). Dragged into the sidebar Favorites it
		// shows under the volume name (e.g. "sai_drive").
		args = append(args, "-o", "volname="+label, "-o", "nobrowse")
		// Use the app icon for the volume when running from inside ISA Mount.app.
		if exe, err := os.Executable(); err == nil {
			icon := filepath.Join(filepath.Dir(exe), "..", "Resources", "AppIcon.icns")
			if _, err := os.Stat(icon); err == nil {
				args = append(args, "-o", "iconpath="+filepath.Clean(icon))
			}
		}
	}
	for _, o := range opts {
		args = append(args, "-o", o)
	}
	return host.Mount(mountpoint, args)
}
