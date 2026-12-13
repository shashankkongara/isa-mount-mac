package main

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Lister is the part of Drive the tree needs to read (an interface so tests can fake it).
type Lister interface {
	List(ctx context.Context, folderID string) ([]*Node, error)
}

// Writer is the part of Drive the tree needs to change things.
type Writer interface {
	Mkdir(ctx context.Context, parentID, name string) (*Node, error)
	Move(ctx context.Context, id, oldParent, newParent, name string) (*Node, error)
	Trash(ctx context.Context, id string) error
}

// Backend is one Google account.
type Backend struct {
	Lister
	W        Writer // nil: read-only account
	CanWrite bool
}

var (
	errReadOnly  = errors.New("read-only account")
	errExists    = errors.New("already exists")
	errCrossAcct = errors.New("can't move between Google accounts")
	errNotEmpty  = errors.New("folder not empty")
	errNotDir    = errors.New("not a folder")
	errIsDir     = errors.New("is a folder")
	errPerm      = errors.New("not allowed here")
)

// Tree caches folder listings and resolves paths to Nodes.
// The mount root is virtual: one folder per configured Mount (or, with one
// folder-like Mount, that Mount's contents directly).
// Stale listings are served immediately and refreshed in the background.
type Tree struct {
	backends map[string]*Backend
	root     *Node
	top      []*Node
	ttl      time.Duration

	mu    sync.Mutex
	dirs  map[string]*dirEntry
	calls map[string]*dirCall
	silly map[string]*Node // NFS "silly renames" (.nfsXXXX) of trashed open files
	epoch time.Time        // last Refresh: folders report at least this modification time

	Listings atomic.Int64 // folder listings fetched from Drive (shown in /status)
}

type dirEntry struct {
	kids       []*Node // never mutated in place: replaced, so readers can keep a copy
	byName     map[string]*Node
	fetched    time.Time
	refreshing bool
	gen        uint64 // bumped on every local change, so a stale refresh doesn't undo it
}

type dirCall struct {
	done chan struct{}
	de   *dirEntry
	err  error
}

const rootID = "virtual:root"

// A virtual empty file at the volume root asks Spotlight not to index it.
var neverIndex = &Node{ID: "virtual:never_index", Name: ".metadata_never_index", MTime: time.Unix(0, 0)}

// NewTree builds the tree. Each Mount names its account; "" means the first
// (or only) account. Mounts of kind "file" must carry their metadata in m.node.
func NewTree(backends map[string]*Backend, mounts []Mount, ttl time.Duration) *Tree {
	now := time.Now()
	t := &Tree{
		backends: backends,
		root:     &Node{ID: rootID, Name: "/", IsDir: true, MTime: now},
		ttl:      ttl,
		dirs:     map[string]*dirEntry{},
		calls:    map[string]*dirCall{},
		silly:    map[string]*Node{},
	}
	for _, m := range mounts {
		name := safeFileName(m.Name)
		if name == "" || m.ID == "" {
			continue
		}
		if m.Kind == "file" {
			if m.node == nil {
				continue
			}
			n := *m.node
			n.Name, n.Acct = name, m.Account
			t.top = append(t.top, &n)
			continue
		}
		t.top = append(t.top, &Node{ID: m.ID, Name: name, IsDir: true, MTime: now, Acct: m.Account})
	}
	dedupe(t.top)
	if len(t.top) == 1 && t.top[0].IsDir {
		// One folder: show its contents directly at the mount root, so Finder
		// shows e.g. "sai_drive" and its files, with no extra folder level.
		t.root = &Node{ID: t.top[0].ID, Name: "/", IsDir: true, MTime: now, Acct: t.top[0].Acct}
		return t
	}
	kids := append(append([]*Node{}, t.top...), neverIndex)
	de := &dirEntry{kids: kids, byName: map[string]*Node{}, fetched: now.Add(100 * 365 * 24 * time.Hour)}
	for _, k := range kids {
		de.byName[k.Name] = k
	}
	t.dirs[rootID] = de
	return t
}

func (t *Tree) backend(acct string) *Backend { return t.backends[acct] }

func (t *Tree) fetch(n *Node) (*dirEntry, error) {
	b := t.backend(n.Acct)
	if b == nil {
		return nil, errNotFound
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	kids, err := b.List(ctx, n.ID)
	if err != nil {
		return nil, err
	}
	t.Listings.Add(1)
	for _, k := range kids {
		k.Acct = n.Acct
	}
	if n.ID == t.root.ID {
		kids = append(kids, neverIndex)
	}
	de := &dirEntry{kids: kids, byName: make(map[string]*Node, len(kids)), fetched: time.Now()}
	for _, k := range kids {
		de.byName[k.Name] = k
	}
	return de, nil
}

func (t *Tree) dir(n *Node) (*dirEntry, error) {
	t.mu.Lock()
	if de := t.dirs[n.ID]; de != nil {
		if time.Since(de.fetched) > t.ttl && !de.refreshing {
			de.refreshing = true
			go t.refresh(n, de.gen)
		}
		t.mu.Unlock()
		return de, nil
	}
	if c := t.calls[n.ID]; c != nil {
		t.mu.Unlock()
		<-c.done
		return c.de, c.err
	}
	c := &dirCall{done: make(chan struct{})}
	t.calls[n.ID] = c
	t.mu.Unlock()

	c.de, c.err = t.fetch(n)
	t.mu.Lock()
	delete(t.calls, n.ID)
	if c.err == nil {
		t.dirs[n.ID] = c.de
	}
	t.mu.Unlock()
	close(c.done)
	return c.de, c.err
}

func (t *Tree) refresh(n *Node, gen uint64) {
	de, err := t.fetch(n)
	t.mu.Lock()
	defer t.mu.Unlock()
	old := t.dirs[n.ID]
	if err != nil {
		log.Printf("refresh listing %s: %v", n.ID, err)
		if old != nil {
			old.refreshing = false
		}
		return
	}
	if old != nil && old.gen != gen {
		// Changed locally while listing: Drive's search index can lag a few
		// seconds behind writes, so keep ours and list again next time.
		old.refreshing = false
		old.fetched = time.Time{}
		return
	}
	t.dirs[n.ID] = de
}

// Label is the name Finder shows for the mount: the item's own name when
// there is one folder, "ISA Mount" when several are grouped.
func (t *Tree) Label() string {
	if len(t.top) == 1 && t.top[0].IsDir {
		return t.top[0].Name
	}
	return "ISA Mount"
}

func splitPath(path string) (dir, base string) {
	path = strings.Trim(path, "/")
	i := strings.LastIndex(path, "/")
	if i < 0 {
		return "", path
	}
	return path[:i], path[i+1:]
}

// Lookup resolves a slash-separated path.
func (t *Tree) Lookup(path string) (*Node, error) {
	path = strings.Trim(path, "/")
	if path == "" {
		return t.root, nil
	}
	t.mu.Lock()
	s := t.silly[path]
	t.mu.Unlock()
	if s != nil {
		return s, nil
	}
	cur := t.root
	for _, part := range strings.Split(path, "/") {
		if !cur.IsDir {
			return nil, errNotFound
		}
		de, err := t.dir(cur)
		if err != nil {
			return nil, err
		}
		t.mu.Lock()
		n := de.byName[part]
		t.mu.Unlock()
		if n == nil {
			return nil, errNotFound
		}
		cur = n
	}
	return cur, nil
}

// Children lists a folder by path.
func (t *Tree) Children(path string) ([]*Node, error) {
	n, err := t.Lookup(path)
	if err != nil {
		return nil, err
	}
	if !n.IsDir {
		return nil, errNotFound
	}
	de, err := t.dir(n)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return de.kids, nil
}

// ---- writes -------------------------------------------------------------------

// Writable says whether a node lives in an account that may change files.
func (t *Tree) Writable(n *Node) bool {
	if n.ID == rootID || strings.HasPrefix(n.ID, "virtual:") {
		return false
	}
	b := t.backend(n.Acct)
	return b != nil && b.CanWrite && b.W != nil
}

func (t *Tree) isTop(n *Node) bool {
	if n.ID == t.root.ID {
		return true
	}
	for _, k := range t.top {
		if k == n {
			return true
		}
	}
	return false
}

// parentOf resolves the folder a path lives in; it must be a real Drive folder.
func (t *Tree) parentOf(path string) (*Node, *dirEntry, string, error) {
	dir, base := splitPath(path)
	p, err := t.Lookup(dir)
	if err != nil {
		return nil, nil, "", err
	}
	if !p.IsDir {
		return nil, nil, "", errNotDir
	}
	de, err := t.dir(p)
	if err != nil {
		return nil, nil, "", err
	}
	return p, de, base, nil
}

// edit replaces a listing's children under the lock.
func (t *Tree) edit(de *dirEntry, fn func(kids []*Node) []*Node) {
	kids := fn(append([]*Node{}, de.kids...))
	de.kids = kids
	de.byName = make(map[string]*Node, len(kids))
	for _, k := range kids {
		de.byName[k.Name] = k
	}
	de.gen++
}

func without(kids []*Node, n *Node) []*Node {
	out := kids[:0]
	for _, k := range kids {
		if k != n {
			out = append(out, k)
		}
	}
	return out
}

func opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 60*time.Second)
}

// Mkdir creates a folder on Drive.
func (t *Tree) Mkdir(path string) error {
	p, de, base, err := t.parentOf(path)
	if err != nil {
		return err
	}
	if p.ID == rootID {
		return errPerm // the grouped root is made of the items picked in the app
	}
	if !t.Writable(p) {
		return errReadOnly
	}
	t.mu.Lock()
	exists := de.byName[base] != nil
	t.mu.Unlock()
	if exists {
		return errExists
	}
	ctx, cancel := opCtx()
	defer cancel()
	n, err := t.backend(p.Acct).W.Mkdir(ctx, p.ID, base)
	if err != nil {
		return err
	}
	n.Name, n.Acct = base, p.Acct
	t.mu.Lock()
	t.edit(de, func(k []*Node) []*Node { return append(k, n) })
	// A brand-new folder is empty: no need to ask Drive.
	t.dirs[n.ID] = &dirEntry{byName: map[string]*Node{}, fetched: time.Now()}
	t.mu.Unlock()
	log.Printf("created folder %q", path)
	return nil
}

// Rename renames and/or moves a file or folder.
func (t *Tree) Rename(from, to string) error {
	n, err := t.Lookup(from)
	if err != nil {
		return err
	}
	op, ode, oldBase, err := t.parentOf(from)
	if err != nil {
		return err
	}
	if t.isTop(n) || n.Shortcut {
		return errPerm // picked items are renamed in the app; shortcuts point elsewhere
	}
	if !t.Writable(n) {
		return errReadOnly
	}
	_, newBase := splitPath(to)
	if strings.HasPrefix(newBase, ".nfs") {
		// macOS's NFS client "deletes" an open file by renaming it to .nfsXXXX
		// and removing it once closed. Trash it now and keep serving it.
		if err := t.trash(n, ode); err != nil {
			return err
		}
		t.mu.Lock()
		t.silly[strings.Trim(to, "/")] = n
		t.mu.Unlock()
		return nil
	}
	np, nde, _, err := t.parentOf(to)
	if err != nil {
		return err
	}
	if np.ID == rootID {
		return errPerm
	}
	if np.Acct != n.Acct {
		return errCrossAcct
	}
	if !t.Writable(np) {
		return errReadOnly
	}
	if np.ID == op.ID && newBase == oldBase {
		return nil
	}
	t.mu.Lock()
	clash := nde.byName[newBase]
	t.mu.Unlock()
	if clash != nil && clash != n {
		return errExists // Drive allows duplicates; never silently replace a file
	}
	// A folder can't go inside itself.
	if n.IsDir && strings.HasPrefix(strings.Trim(to, "/")+"/", strings.Trim(from, "/")+"/") {
		return errPerm
	}
	ctx, cancel := opCtx()
	defer cancel()
	got, err := t.backend(n.Acct).W.Move(ctx, n.ID, op.ID, np.ID, newBase)
	if err != nil {
		return err
	}
	moved := *n
	moved.Name, moved.MTime = newBase, got.MTime
	t.mu.Lock()
	t.edit(ode, func(k []*Node) []*Node { return without(k, n) })
	t.edit(nde, func(k []*Node) []*Node { return append(k, &moved) })
	t.mu.Unlock()
	log.Printf("moved %q to %q", from, to)
	return nil
}

// Remove sends a file (or a folder, with dir=true) to Drive's trash.
func (t *Tree) Remove(path string, dir bool) error {
	key := strings.Trim(path, "/")
	t.mu.Lock()
	if t.silly[key] != nil {
		delete(t.silly, key) // already in Drive's trash
		t.mu.Unlock()
		return nil
	}
	t.mu.Unlock()
	n, err := t.Lookup(path)
	if err != nil {
		return err
	}
	if dir && !n.IsDir {
		return errNotDir
	}
	if !dir && n.IsDir {
		return errIsDir
	}
	if t.isTop(n) || n.Shortcut {
		return errPerm
	}
	if !t.Writable(n) {
		return errReadOnly
	}
	if dir {
		// rmdir must not throw away a folder that still has things in it
		// (Finder and rm -r empty it first, one item at a time).
		kids, err := t.dir(n)
		if err != nil {
			return err
		}
		t.mu.Lock()
		left := len(kids.kids)
		t.mu.Unlock()
		if left > 0 {
			return errNotEmpty
		}
	}
	_, de, _, err := t.parentOf(path)
	if err != nil {
		return err
	}
	return t.trash(n, de)
}

func (t *Tree) trash(n *Node, parent *dirEntry) error {
	ctx, cancel := opCtx()
	defer cancel()
	if err := t.backend(n.Acct).W.Trash(ctx, n.ID); err != nil {
		return err
	}
	t.mu.Lock()
	t.edit(parent, func(k []*Node) []*Node { return without(k, n) })
	delete(t.dirs, n.ID)
	t.mu.Unlock()
	log.Printf("moved %q to Drive's trash", n.Name)
	return nil
}

// Refresh forgets every cached listing, so the next look at any folder asks
// Drive again. It also moves every folder's modification time forward: that is
// how macOS (which caches folder contents itself) learns it must re-read them.
func (t *Tree) Refresh() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id := range t.dirs {
		if id != rootID {
			delete(t.dirs, id)
		}
	}
	t.epoch = time.Now()
}

// DirTime is the modification time to report for a folder.
func (t *Tree) DirTime(n *Node) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.epoch.After(n.MTime) {
		return t.epoch
	}
	return n.MTime
}
