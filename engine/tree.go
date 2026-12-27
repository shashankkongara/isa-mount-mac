package main

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/text/unicode/norm"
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
	Contents(ctx context.Context, folderID string) ([]string, error)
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

// settle is how long Drive's folder listings may lag behind a change we made.
const settle = 20 * time.Second

// Tree caches folder listings and resolves paths to Nodes.
// The mount root is virtual: one folder per configured Mount (or, with one
// folder-like Mount, that Mount's contents directly).
// Stale listings are served immediately and refreshed in the background.
type Tree struct {
	backends map[string]*Backend
	root     *Node
	top      []*Node
	ttl      time.Duration

	mu     sync.Mutex
	dirs   map[string]*dirEntry // by key(): an ID alone isn't enough, every account has a "root"
	calls  map[string]*dirCall
	silly  map[string]*Node   // NFS "silly renames" (.nfsXXXX) of trashed open files
	epoch  time.Time          // last Refresh: folders report at least this modification time
	recent []change           // our own latest changes, which Drive's listings may not show yet
	local  map[string][]*Node // by folder key: files on their way to Drive

	background chan struct{} // limits background refreshes

	Listings atomic.Int64 // folder listings fetched from Drive (shown in /status)
}

type dirEntry struct {
	kids       []*Node // never mutated in place: replaced, so readers can keep a copy
	byName     map[string]*Node
	fetched    time.Time
	refreshing bool
	expired    bool      // Refresh was called: ask Drive before using it again
	changed    time.Time // when its contents were last seen to change
}

type dirCall struct {
	done chan struct{}
	de   *dirEntry
	err  error
}

// change is something we did to a folder's contents.
type change struct {
	at   time.Time
	dir  string // key of the folder
	node *Node
	gone bool // node left the folder; otherwise it is there, as given
}

const rootID = "virtual:root"

// A virtual empty file at the volume root asks Spotlight not to index it.
var neverIndex = &Node{ID: "virtual:never_index", Name: ".metadata_never_index", MTime: time.Unix(0, 0)}

func key(n *Node) string { return n.Acct + "/" + n.ID }

// NewTree builds the tree. Each Mount names its account; "" means the first
// (or only) account. Mounts of kind "file" must carry their metadata in m.node.
func NewTree(backends map[string]*Backend, mounts []Mount, ttl time.Duration) *Tree {
	now := time.Now()
	t := &Tree{
		backends:   backends,
		root:       &Node{ID: rootID, Name: "/", IsDir: true, MTime: now},
		ttl:        ttl,
		dirs:       map[string]*dirEntry{},
		calls:      map[string]*dirCall{},
		silly:      map[string]*Node{},
		local:      map[string][]*Node{},
		background: make(chan struct{}, 4),
	}
	for i, m := range mounts {
		name := safeFileName(m.Name)
		if name == "" || m.ID == "" {
			continue
		}
		n := &Node{ID: m.ID, IsDir: true, MTime: now}
		if m.Kind == "file" {
			if m.node == nil {
				continue
			}
			c := *m.node
			n = &c
		}
		n.Name, n.Acct = name, m.Account
		n.Created = time.Unix(int64(i), 0) // items with the same name are numbered in the order they were added
		t.top = append(t.top, n)
	}
	dedupe(t.top)
	if len(t.top) == 1 && t.top[0].IsDir {
		// One folder: show its contents directly at the mount root, so Finder
		// shows e.g. "Movies" and its files, with no extra folder level.
		t.root = &Node{ID: t.top[0].ID, Name: "/", IsDir: true, MTime: now, Acct: t.top[0].Acct}
		return t
	}
	t.dirs[key(t.root)] = newDirEntry(append(slices.Clone(t.top), neverIndex), now.Add(100*365*24*time.Hour))
	return t
}

func newDirEntry(kids []*Node, fetched time.Time) *dirEntry {
	de := &dirEntry{kids: kids, byName: make(map[string]*Node, len(kids)), fetched: fetched}
	for _, k := range kids {
		de.byName[k.Name] = k
	}
	return de
}

func (t *Tree) backend(acct string) *Backend { return t.backends[acct] }

// fetch asks Drive for a folder's contents.
func (t *Tree) fetch(n *Node) ([]*Node, error) {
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
	return kids, nil
}

// listing makes a directory entry from what Drive returned. t.mu held.
func (t *Tree) listing(n *Node, kids []*Node) *dirEntry {
	kids = t.withOurChanges(key(n), kids)
	for _, l := range t.local[key(n)] {
		c := *l // dedupe may rename it
		kids = append(kids, &c)
	}
	dedupe(kids)
	if key(n) == key(t.root) {
		kids = append(kids, neverIndex)
	}
	return newDirEntry(kids, time.Now())
}

// withOurChanges applies what we did in the last moments to a listing that may
// predate it, so a file just renamed or trashed doesn't jump back. t.mu held.
func (t *Tree) withOurChanges(dir string, kids []*Node) []*Node {
	for _, c := range t.recent {
		if c.dir != dir || time.Since(c.at) > settle {
			continue
		}
		i := slices.IndexFunc(kids, func(k *Node) bool { return k.ID == c.node.ID })
		switch {
		case c.gone && i >= 0:
			kids = slices.Delete(kids, i, i+1)
		case !c.gone && i >= 0:
			kids[i].Name = c.node.Name
		case !c.gone:
			n := *c.node
			kids = append(kids, &n)
		}
	}
	return kids
}

// note records a change and applies it to the folder's cached listing. t.mu held.
func (t *Tree) note(dir string, n *Node, gone bool) {
	now := time.Now()
	t.recent = slices.DeleteFunc(t.recent, func(c change) bool { return now.Sub(c.at) > settle })
	t.recent = append(t.recent, change{at: now, dir: dir, node: n, gone: gone})
	t.patch(dir, n, gone)
}

func (t *Tree) noteGone(dir string, n *Node) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.note(dir, n, true)
}

// patch puts n into a folder's cached listing, or takes it out. t.mu held.
func (t *Tree) patch(dir string, n *Node, gone bool) {
	de := t.dirs[dir]
	if de == nil {
		return
	}
	kids := make([]*Node, 0, len(de.kids)+1)
	for _, k := range de.kids {
		if k.ID != n.ID {
			kids = append(kids, k)
		}
	}
	if !gone {
		kids = append(kids, n)
	}
	upd := newDirEntry(kids, de.fetched)
	upd.refreshing = de.refreshing
	upd.expired, upd.changed = de.expired, time.Now()
	t.dirs[dir] = upd
}

func (t *Tree) dir(n *Node) (*dirEntry, error) {
	k := key(n)
	t.mu.Lock()
	old := t.dirs[k]
	if old != nil && !old.expired {
		t.refreshIfOld(n, old)
		t.mu.Unlock()
		return old, nil
	}
	if c := t.calls[k]; c != nil {
		t.mu.Unlock()
		<-c.done
		return c.de, c.err
	}
	c := &dirCall{done: make(chan struct{})}
	t.calls[k] = c
	epoch := t.epoch
	t.mu.Unlock()

	kids, err := t.fetch(n)
	c.err = err
	t.mu.Lock()
	delete(t.calls, k)
	switch {
	case c.err == nil:
		c.de = t.listing(n, kids)
		t.replace(k, c.de)
		c.de.expired = t.epoch != epoch // Refresh was called meanwhile: this may be too old
	case old != nil && !errors.Is(c.err, errNotFound) && !isFatal(c.err):
		// Can't reach Drive: what we had is better than an error.
		log.Printf("listing %s: %v (showing the last one)", n.ID, c.err)
		c.de, c.err = old, nil
	}
	t.mu.Unlock()
	close(c.done)
	return c.de, c.err
}

// refreshIfOld starts a background refresh of a listing past its time. t.mu held.
func (t *Tree) refreshIfOld(n *Node, de *dirEntry) {
	if time.Since(de.fetched) > t.ttl && !de.refreshing {
		de.refreshing = true
		go t.refresh(n)
	}
}

func (t *Tree) refresh(n *Node) {
	t.background <- struct{}{}
	kids, err := t.fetch(n)
	<-t.background
	t.mu.Lock()
	defer t.mu.Unlock()
	k := key(n)
	cur := t.dirs[k]
	if err != nil {
		log.Printf("refresh listing %s: %v", n.ID, err)
		if cur != nil {
			cur.refreshing = false
			cur.fetched = time.Now().Add(-t.ttl / 2) // try again in a while, not on every look
		}
		return
	}
	if cur == nil || cur.expired {
		return // Refresh was called meanwhile
	}
	t.replace(k, t.listing(n, kids))
}

// replace stores a new listing. When it differs from the last one, the folder's
// modification time moves, which is how macOS learns to read it again. t.mu held.
func (t *Tree) replace(k string, de *dirEntry) {
	if old := t.dirs[k]; old != nil {
		de.changed = old.changed
		if !sameKids(old, de) {
			de.changed = time.Now()
		}
	}
	t.dirs[k] = de
}

func sameKids(a, b *dirEntry) bool {
	if len(a.byName) != len(b.byName) {
		return false
	}
	for name, x := range a.byName {
		y := b.byName[name]
		if y == nil || x.ID != y.ID || x.Size != y.Size || !x.MTime.Equal(y.MTime) {
			return false
		}
	}
	return true
}

// Poke refreshes a folder's listing in the background when it is old. macOS
// asks for the date of an open folder now and then, but not for its contents
// until that date moves; without this, new files wouldn't show up by themselves.
func (t *Tree) Poke(n *Node) {
	if n.ID == rootID {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if de := t.dirs[key(n)]; de != nil && !de.expired {
		t.refreshIfOld(n, de)
	}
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
	path = clean(path)
	i := strings.LastIndex(path, "/")
	if i < 0 {
		return "", path
	}
	return path[:i], path[i+1:]
}

// clean drops the outer slashes and composes accented letters, as names in the tree are.
func clean(path string) string { return norm.NFC.String(strings.Trim(path, "/")) }

// Lookup resolves a slash-separated path.
func (t *Tree) Lookup(path string) (*Node, error) {
	path = clean(path)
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
		n := de.byName[part]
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
	return de.kids, nil
}

// Locate turns a chain of Drive IDs (a picked item, the folders below it, and
// the file) into the path the mount shows it under. Names alone can't do that:
// the mount changes names that clash or that a file system can't hold.
func (t *Tree) Locate(acct string, ids []string) (string, error) {
	if len(ids) == 0 {
		return "", errNotFound
	}
	var cur *Node
	path := ""
	for _, n := range t.top {
		if n.ID == ids[0] && n.Acct == acct {
			cur = n
			break
		}
	}
	if cur == nil {
		return "", errNotFound
	}
	if t.root.ID == rootID {
		path = "/" + cur.Name
	}
	for _, id := range ids[1:] {
		de, err := t.dir(cur)
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(de.kids, func(k *Node) bool { return k.ID == id })
		if i < 0 {
			return "", errNotFound
		}
		cur = de.kids[i]
		path += "/" + cur.Name
	}
	if path == "" {
		path = "/"
	}
	return path, nil
}

// LocateIn is Locate for everything in a folder: paths by Drive ID.
func (t *Tree) LocateIn(acct string, ids []string) (map[string]string, error) {
	dir, err := t.Locate(acct, ids)
	if err != nil {
		return nil, err
	}
	kids, err := t.Children(dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(kids))
	for _, k := range kids {
		out[k.ID] = strings.TrimSuffix(dir, "/") + "/" + k.Name
	}
	return out, nil
}

// ---- writes -------------------------------------------------------------------

// Writable says whether a node lives in an account that may change files.
func (t *Tree) Writable(n *Node) bool {
	if strings.HasPrefix(n.ID, "virtual:") {
		return false
	}
	b := t.backend(n.Acct)
	return b != nil && b.CanWrite && b.W != nil
}

func (t *Tree) isTop(n *Node) bool {
	return key(n) == key(t.root) || slices.Contains(t.top, n)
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

func opCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 60*time.Second)
}

// place finds the folder for something new.
func (t *Tree) place(path string) (*Node, string, error) {
	p, de, base, err := t.parentOf(path)
	switch {
	case err != nil:
		return nil, "", err
	case p.ID == rootID:
		return nil, "", errPerm // the grouped root is made of the items picked in the app
	case !t.Writable(p):
		return nil, "", errReadOnly
	case de.byName[base] != nil:
		return nil, "", errExists
	}
	return p, base, nil
}

// addLocal shows a file that is on its way to Drive in a folder.
func (t *Tree) addLocal(dir string, n *Node) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.local[dir] = append(t.local[dir], n)
	t.patch(dir, n, false)
}

// dropLocal takes it out again, in exchange for the one on Drive when it has arrived.
func (t *Tree) dropLocal(dir string, u *Upload, arrived *Node) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.local[dir] = slices.DeleteFunc(t.local[dir], func(n *Node) bool { return n.local == u }); len(t.local[dir]) == 0 {
		delete(t.local, dir)
	}
	t.patch(dir, &Node{ID: "local:" + u.ID}, true)
	if arrived != nil {
		t.note(dir, arrived, false)
	}
}

// Mkdir creates a folder on Drive.
func (t *Tree) Mkdir(path string) error {
	p, base, err := t.place(path)
	if err != nil {
		return err
	}
	ctx, cancel := opCtx()
	defer cancel()
	n, err := t.backend(p.Acct).W.Mkdir(ctx, p.ID, base)
	if err != nil {
		return err
	}
	n.Name, n.Acct = base, p.Acct
	t.mu.Lock()
	t.note(key(p), n, false)
	// A brand-new folder is empty: no need to ask Drive.
	t.dirs[key(n)] = newDirEntry(nil, time.Now())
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
	op, _, oldBase, err := t.parentOf(from)
	if err != nil {
		return err
	}
	_, newBase := splitPath(to)
	if n.local != nil && strings.HasPrefix(newBase, ".nfs") {
		// Deleted while something has it open: the one who does still can read it.
		n.local.Discard()
		t.mu.Lock()
		t.silly[clean(to)] = n
		t.mu.Unlock()
		return nil
	}
	if t.isTop(n) || n.Shortcut {
		return errPerm // picked items are renamed in the app; shortcuts point elsewhere
	}
	if !t.Writable(n) {
		return errReadOnly
	}
	if strings.HasPrefix(newBase, ".nfs") {
		// macOS's NFS client "deletes" an open file by renaming it to .nfsXXXX
		// and removing it once closed. Trash it now and keep serving it.
		if err := t.trash(n, op); err != nil {
			return err
		}
		t.mu.Lock()
		t.silly[clean(to)] = n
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
	if clash := nde.byName[newBase]; clash != nil && clash.ID != n.ID {
		if clash.local != nil && n.local != nil {
			clash.local.Discard() // neither is on Drive yet: a program saving a file does this
		} else {
			return errExists // Drive allows duplicates; never silently replace a file
		}
	}
	// A folder can't go inside itself.
	if n.IsDir && strings.HasPrefix(clean(to)+"/", clean(from)+"/") {
		return errPerm
	}
	if n.local != nil {
		n.local.moveTo(np.ID, newBase)
		moved := *n
		moved.Name = newBase
		t.dropLocal(key(op), n.local, nil)
		t.addLocal(key(np), &moved)
		return nil
	}
	name := newBase
	if newBase == oldBase {
		name = "" // only moved: Drive's own name may differ from the one shown here
	}
	ctx, cancel := opCtx()
	defer cancel()
	got, err := t.backend(n.Acct).W.Move(ctx, n.ID, op.ID, np.ID, name)
	if err != nil {
		return err
	}
	moved := *n
	moved.Name, moved.MTime = newBase, got.MTime
	t.mu.Lock()
	if op.ID != np.ID {
		t.note(key(op), n, true)
	}
	t.note(key(np), &moved, false)
	t.mu.Unlock()
	log.Printf("moved %q to %q", from, to)
	return nil
}

// Remove sends a file (or a folder, with dir=true) to Drive's trash.
func (t *Tree) Remove(path string, dir bool) error {
	t.mu.Lock()
	if k := clean(path); t.silly[k] != nil {
		delete(t.silly, k) // already in Drive's trash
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
		empty, err := t.empty(n)
		if err != nil {
			return err
		}
		if !empty {
			return errNotEmpty
		}
	}
	if n.local != nil {
		n.local.Discard()
		return nil
	}
	p, _, _, err := t.parentOf(path)
	if err != nil {
		return err
	}
	return t.trash(n, p)
}

// empty asks Drive whether a folder really has nothing in it. rmdir must not
// throw away a folder that still has things in it (Finder and rm -r empty it
// first, one item at a time), and the cached listing isn't proof: it may be old,
// and it leaves out Google Docs.
func (t *Tree) empty(n *Node) (bool, error) {
	de, err := t.dir(n)
	if err != nil {
		return false, err
	}
	if len(de.kids) > 0 {
		return false, nil
	}
	ctx, cancel := opCtx()
	defer cancel()
	ids, err := t.backend(n.Acct).W.Contents(ctx, n.ID)
	if err != nil {
		return false, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range ids {
		// What we just took out may still be listed for a few seconds.
		if !slices.ContainsFunc(t.recent, func(c change) bool {
			return c.gone && c.dir == key(n) && c.node.ID == id && time.Since(c.at) < settle
		}) {
			return false, nil
		}
	}
	return true, nil
}

func (t *Tree) trash(n, parent *Node) error {
	ctx, cancel := opCtx()
	defer cancel()
	if err := t.backend(n.Acct).W.Trash(ctx, n.ID); err != nil {
		return err
	}
	t.mu.Lock()
	t.note(key(parent), n, true)
	delete(t.dirs, key(n))
	t.mu.Unlock()
	log.Printf("moved %q to Drive's trash", n.Name)
	return nil
}

// Refresh makes the next look at any folder ask Drive again. It also moves every
// folder's modification time forward: that is how macOS (which caches folder
// contents itself) learns it must re-read them.
func (t *Tree) Refresh() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, de := range t.dirs {
		if k != "/"+rootID {
			// A copy: readers may be looking at the old one.
			c := *de
			c.expired, c.refreshing = true, false
			t.dirs[k] = &c
		}
	}
	t.epoch = time.Now()
}

// DirTime is the modification time to report for a folder.
func (t *Tree) DirTime(n *Node) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := n.MTime
	if t.epoch.After(m) {
		m = t.epoch
	}
	if de := t.dirs[key(n)]; de != nil && de.changed.After(m) {
		m = de.changed
	}
	return m
}
