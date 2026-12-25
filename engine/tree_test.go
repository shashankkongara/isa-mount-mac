package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeLister struct {
	calls atomic.Int64
	data  map[string][]*Node
}

func one(l Lister) map[string]*Backend { return map[string]*Backend{"": {Lister: l}} }

func (f *fakeLister) List(_ context.Context, id string) ([]*Node, error) {
	f.calls.Add(1)
	var out []*Node
	for _, n := range f.data[id] {
		c := *n
		out = append(out, &c)
	}
	return out, nil
}

func TestTreeVirtualRootWithSeveralMounts(t *testing.T) {
	t.Parallel()
	fl := &fakeLister{data: map[string][]*Node{
		"0Adrive": {{ID: "m1", Name: "Movie.mkv", Size: 100}},
		"1folder": {{ID: "s1", Name: "Season 1", IsDir: true}},
		"s1":      {{ID: "e1", Name: "E01.mkv", Size: 5}},
	}}
	tr := NewTree(one(fl), []Mount{
		{Name: "Movies", ID: "0Adrive", Kind: "shared_drive"},
		{Name: "Shows/TV", ID: "1folder", Kind: "folder"}, // slash must be made safe
		{Name: "Movies", ID: "other", Kind: "folder"},     // duplicate name
	}, time.Minute)

	kids, err := tr.Children("/")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, k := range kids {
		names = append(names, k.Name)
	}
	want := []string{"Movies", "Shows／TV", "Movies (2)", ".metadata_never_index"}
	if len(names) != len(want) {
		t.Fatalf("root = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("root = %v, want %v", names, want)
		}
	}
	if fl.calls.Load() != 0 {
		t.Fatalf("listing the virtual root must not call the API")
	}
	n, err := tr.Lookup("/Shows／TV/Season 1/E01.mkv")
	if err != nil || n.ID != "e1" || n.Size != 5 {
		t.Fatalf("lookup nested file: %+v %v", n, err)
	}
	if _, err := tr.Lookup("/Movies/nope.mkv"); err != errNotFound {
		t.Fatalf("missing file: %v", err)
	}
}

func TestLoadConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tok := filepath.Join(dir, "token.json")
	os.WriteFile(tok, []byte(`{"refresh_token":"r1"}`), 0o600)
	cfgPath := filepath.Join(dir, "config.json")
	os.WriteFile(cfgPath, []byte(`{"client_id":"c","client_secret":"s","token_file":"`+tok+`",
		"mounts":[{"name":"Movies","id":"0A","kind":"shared_drive"}]}`), 0o600)
	c, err := loadConfig(cfgPath)
	if err != nil || len(c.Accounts) != 1 || c.Accounts[0].refresh != "r1" || c.Accounts[0].CanWrite ||
		c.AheadMB != 1024 || c.Workers != 8 || len(c.Mounts) != 1 {
		t.Fatalf("got %+v %v", c, err)
	}
	os.WriteFile(tok, []byte(`{}`), 0o600)
	if _, err := loadConfig(cfgPath); err == nil {
		t.Fatal("expected error for missing refresh token")
	}
}

func TestTreeSingleMountIsRoot(t *testing.T) {
	t.Parallel()
	fl := &fakeLister{data: map[string][]*Node{
		"0Adrive": {{ID: "m1", Name: "Movie.mkv", Size: 100}, {ID: "f1", Name: "Shows", IsDir: true}},
		"f1":      {{ID: "e1", Name: "E01.mkv", Size: 5}},
	}}
	tr := NewTree(one(fl), []Mount{{Name: "sai_drive", ID: "0Adrive", Kind: "shared_drive"}}, time.Minute)
	if tr.Label() != "sai_drive" {
		t.Fatalf("label = %q", tr.Label())
	}
	kids, err := tr.Children("/")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, k := range kids {
		names = append(names, k.Name)
	}
	if len(names) != 3 || names[0] != "Movie.mkv" || names[1] != "Shows" || names[2] != ".metadata_never_index" {
		t.Fatalf("root = %v", names)
	}
	if n, err := tr.Lookup("/Shows/E01.mkv"); err != nil || n.ID != "e1" {
		t.Fatalf("nested lookup: %+v %v", n, err)
	}
	several := NewTree(one(fl), []Mount{{Name: "a", ID: "0Adrive"}, {Name: "b", ID: "f1"}}, time.Minute)
	if several.Label() != "ISA Mount" {
		t.Fatalf("grouped label = %q", several.Label())
	}
}

func TestTwoAccountsWithMyDrive(t *testing.T) {
	t.Parallel()
	a := newMem([3]string{"a1", "root", "from-A.mkv"})
	b := newMem([3]string{"b1", "root", "from-B.mkv"})
	tr := NewTree(map[string]*Backend{"A": {Lister: a}, "B": {Lister: b}}, []Mount{
		{Name: "A", ID: "root", Account: "A"}, {Name: "B", ID: "root", Account: "B"}}, time.Hour)
	names(t, tr, "/A")
	if got := names(t, tr, "/B"); got != "from-B.mkv" {
		t.Errorf("account B's My Drive shows %q", got)
	}
}

func TestAccentedNamesInEitherForm(t *testing.T) {
	t.Parallel()
	// "é" as one letter, and as "e" plus an accent, which is how macOS uploads it.
	fl := &fakeLister{data: map[string][]*Node{"r": {toNode(apiFile{ID: "x", Name: "Ame\u0301lie.mkv"})}}}
	tr := NewTree(one(fl), []Mount{{Name: "r", ID: "r"}}, time.Hour)
	for _, p := range []string{"/Am\u00e9lie.mkv", "/Ame\u0301lie.mkv"} {
		if n, err := tr.Lookup(p); err != nil || n.ID != "x" {
			t.Errorf("lookup %q: %v", p, err)
		}
	}
}

// Finder only re-reads a folder whose date moved.
func TestNewFileMovesFolderDate(t *testing.T) {
	t.Parallel()
	m := newMem([3]string{"a", "D", "a.mkv"})
	tr := NewTree(one(m), []Mount{{Name: "D", ID: "D"}}, 10*time.Millisecond)
	names(t, tr, "/")
	before := tr.DirTime(tr.root)
	time.Sleep(20 * time.Millisecond)
	tr.Poke(tr.root) // same contents
	time.Sleep(50 * time.Millisecond)
	if !tr.DirTime(tr.root).Equal(before) {
		t.Error("the date moved though nothing changed")
	}
	m.mu.Lock()
	m.nodes["b"], m.parent["b"] = &Node{ID: "b", Name: "b.mkv"}, "D"
	m.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	tr.Poke(tr.root) // what Finder's look at an open folder does
	time.Sleep(50 * time.Millisecond)
	if !tr.DirTime(tr.root).After(before) {
		t.Error("the folder's date did not move")
	}
	if got := names(t, tr, "/"); got != "a.mkv,b.mkv,.metadata_never_index" && got != "b.mkv,a.mkv,.metadata_never_index" {
		t.Errorf("listing %q", got)
	}
}

// laggy is a Drive whose folder listings don't show the latest changes yet.
type laggy struct {
	*memDrive
	old []*Node
}

func (l *laggy) List(ctx context.Context, id string) ([]*Node, error) {
	if l.old == nil {
		return l.memDrive.List(ctx, id)
	}
	var out []*Node
	for _, n := range l.old {
		c := *n
		out = append(out, &c)
	}
	return out, nil
}

func TestOwnChangesSurviveALaggingListing(t *testing.T) {
	t.Parallel()
	m := newMem([3]string{"a", "D", "a.mkv"}, [3]string{"b", "D", "b.mkv"})
	l := &laggy{memDrive: m}
	l.old, _ = m.List(context.Background(), "D")
	tr := NewTree(map[string]*Backend{"": {Lister: l, W: m, CanWrite: true}}, []Mount{{Name: "D", ID: "D"}}, time.Hour)
	if err := tr.Rename("/a.mkv", "/new.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := tr.Remove("/b.mkv", false); err != nil {
		t.Fatal(err)
	}
	if err := tr.Mkdir("/Folder"); err != nil {
		t.Fatal(err)
	}
	tr.Refresh() // Drive now answers with its old listing
	got := strings.Split(names(t, tr, "/"), ",")
	slices.Sort(got)
	if strings.Join(got, ",") != ".metadata_never_index,Folder,new.mkv" {
		t.Errorf("listing after our changes: %v", got)
	}
}

// broken is a Drive that can't be reached.
type broken struct {
	*memDrive
	down atomic.Bool
}

func (b *broken) List(ctx context.Context, id string) ([]*Node, error) {
	if b.down.Load() {
		return nil, errors.New("no network")
	}
	return b.memDrive.List(ctx, id)
}

func TestListingStaysWhenOffline(t *testing.T) {
	t.Parallel()
	b := &broken{memDrive: newMem([3]string{"a", "D", "a.mkv"})}
	tr := NewTree(map[string]*Backend{"": {Lister: b}}, []Mount{{Name: "D", ID: "D"}}, time.Hour)
	want := names(t, tr, "/")
	b.down.Store(true)
	tr.Refresh()
	if got := names(t, tr, "/"); got != want {
		t.Errorf("offline: %q, want %q", got, want)
	}
}
