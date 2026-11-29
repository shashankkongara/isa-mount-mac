package main

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"
)

// Lister is the part of Drive the tree needs (an interface so tests can fake it).
type Lister interface {
	List(ctx context.Context, folderID string) ([]*Node, error)
}

// Tree caches folder listings and resolves paths to Nodes.
// The mount root is virtual: one folder per configured Mount.
// Stale listings are served immediately and refreshed in the background.
type Tree struct {
	d    Lister
	root *Node
	top  []*Node
	ttl  time.Duration

	mu    sync.Mutex
	dirs  map[string]*dirEntry
	calls map[string]*dirCall
}

type dirEntry struct {
	kids       []*Node
	byName     map[string]*Node
	fetched    time.Time
	refreshing bool
}

type dirCall struct {
	done chan struct{}
	de   *dirEntry
	err  error
}

const rootID = "virtual:root"

// A virtual empty file at the volume root asks Spotlight not to index it.
var neverIndex = &Node{ID: "virtual:never_index", Name: ".metadata_never_index", MTime: time.Unix(0, 0)}

func NewTree(d Lister, mounts []Mount, ttl time.Duration) *Tree {
	now := time.Now()
	t := &Tree{
		d:     d,
		root:  &Node{ID: rootID, Name: "/", IsDir: true, MTime: now},
		ttl:   ttl,
		dirs:  map[string]*dirEntry{},
		calls: map[string]*dirCall{},
	}
	for _, m := range mounts {
		name := safeFileName(m.Name)
		if name == "" || m.ID == "" {
			continue
		}
		t.top = append(t.top, &Node{ID: m.ID, Name: name, IsDir: true, MTime: now})
	}
	dedupe(t.top)
	if len(t.top) == 1 {
		// One item: show its contents directly at the mount root, so Finder
		// shows e.g. "sai_drive" and its files, with no extra folder level.
		t.root = &Node{ID: t.top[0].ID, Name: "/", IsDir: true, MTime: now}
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

func (t *Tree) fetch(id string) (*dirEntry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	kids, err := t.d.List(ctx, id)
	if err != nil {
		return nil, err
	}
	if id == t.root.ID {
		kids = append(kids, neverIndex)
	}
	de := &dirEntry{kids: kids, byName: make(map[string]*Node, len(kids)), fetched: time.Now()}
	for _, k := range kids {
		de.byName[k.Name] = k
	}
	return de, nil
}

func (t *Tree) dir(id string) (*dirEntry, error) {
	t.mu.Lock()
	if de := t.dirs[id]; de != nil {
		if time.Since(de.fetched) > t.ttl && !de.refreshing {
			de.refreshing = true
			go t.refresh(id)
		}
		t.mu.Unlock()
		return de, nil
	}
	if c := t.calls[id]; c != nil {
		t.mu.Unlock()
		<-c.done
		return c.de, c.err
	}
	c := &dirCall{done: make(chan struct{})}
	t.calls[id] = c
	t.mu.Unlock()

	c.de, c.err = t.fetch(id)
	t.mu.Lock()
	delete(t.calls, id)
	if c.err == nil {
		t.dirs[id] = c.de
	}
	t.mu.Unlock()
	close(c.done)
	return c.de, c.err
}

func (t *Tree) refresh(id string) {
	de, err := t.fetch(id)
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		log.Printf("refresh listing %s: %v", id, err)
		if old := t.dirs[id]; old != nil {
			old.refreshing = false
		}
		return
	}
	t.dirs[id] = de
}

// Label is the name Finder shows for the mount: the item's own name when
// there is one item, "StreamMount" when several are grouped.
func (t *Tree) Label() string {
	if len(t.top) == 1 {
		return t.top[0].Name
	}
	return "StreamMount"
}

// Lookup resolves a slash-separated path.
func (t *Tree) Lookup(path string) (*Node, error) {
	path = strings.Trim(path, "/")
	if path == "" {
		return t.root, nil
	}
	cur := t.root
	for _, part := range strings.Split(path, "/") {
		if !cur.IsDir {
			return nil, errNotFound
		}
		de, err := t.dir(cur.ID)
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
	de, err := t.dir(n.ID)
	if err != nil {
		return nil, err
	}
	return de.kids, nil
}
