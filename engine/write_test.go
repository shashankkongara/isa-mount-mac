package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// memDrive is an in-memory Drive account: it lists, creates, moves and trashes.
type memDrive struct {
	mu     sync.Mutex
	parent map[string]string // id -> parent id
	nodes  map[string]*Node
	next   int
	calls  []string
}

func newMem(items ...[3]string) *memDrive { // {id, parent, name}; names ending in "/" are folders
	m := &memDrive{parent: map[string]string{}, nodes: map[string]*Node{}}
	for _, it := range items {
		dir := strings.HasSuffix(it[2], "/")
		m.nodes[it[0]] = &Node{ID: it[0], Name: strings.TrimSuffix(it[2], "/"), IsDir: dir, Size: 10}
		m.parent[it[0]] = it[1]
	}
	return m
}

func (m *memDrive) List(_ context.Context, id string) ([]*Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Node
	for k, p := range m.parent {
		if p == id {
			c := *m.nodes[k]
			out = append(out, &c)
		}
	}
	return out, nil
}

func (m *memDrive) Mkdir(_ context.Context, parent, name string) (*Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	id := "new" + string(rune('0'+m.next))
	m.nodes[id] = &Node{ID: id, Name: name, IsDir: true}
	m.parent[id] = parent
	m.calls = append(m.calls, "mkdir "+parent+" "+name)
	n := *m.nodes[id]
	return &n, nil
}

func (m *memDrive) Move(_ context.Context, id, oldP, newP, name string) (*Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if name != "" {
		m.nodes[id].Name = name
	}
	m.parent[id] = newP
	m.calls = append(m.calls, "move "+id+" "+oldP+">"+newP+" "+name)
	n := *m.nodes[id]
	return &n, nil
}

func (m *memDrive) Trash(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.parent, id)
	m.calls = append(m.calls, "trash "+id)
	return nil
}

func (m *memDrive) Contents(_ context.Context, id string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k, p := range m.parent {
		if p == id {
			out = append(out, k)
		}
	}
	return out, nil
}

func names(t *testing.T, tr *Tree, path string) string {
	t.Helper()
	kids, err := tr.Children(path)
	if err != nil {
		t.Fatalf("children %s: %v", path, err)
	}
	var s []string
	for _, k := range kids {
		s = append(s, k.Name)
	}
	return strings.Join(s, ",")
}

func TestTreeWrites(t *testing.T) {
	t.Parallel()
	work := newMem([3]string{"a", "D1", "Movies/"}, [3]string{"m", "a", "film.mkv"}, [3]string{"b", "D1", "Old/"})
	ro := newMem([3]string{"x", "F2", "clip.mp4"})
	tr := NewTree(map[string]*Backend{
		"work": {Lister: work, W: work, CanWrite: true},
		"home": {Lister: ro, W: ro, CanWrite: false},
	}, []Mount{
		{Name: "Team", ID: "D1", Kind: "shared_drive", Account: "work"},
		{Name: "Shared", ID: "F2", Kind: "folder", Account: "home"},
	}, time.Hour)

	if err := tr.Mkdir("/Team/New folder"); err != nil {
		t.Fatal(err)
	}
	if err := tr.Mkdir("/Team/New folder"); err != errExists {
		t.Fatalf("duplicate mkdir: %v", err)
	}
	if got := names(t, tr, "/Team/New folder"); got != "" {
		t.Fatalf("new folder should be empty, got %q", got)
	}
	// rename in place
	if err := tr.Rename("/Team/New folder", "/Team/Season 1"); err != nil {
		t.Fatal(err)
	}
	// move a file into another folder, renaming it on the way
	if err := tr.Rename("/Team/Movies/film.mkv", "/Team/Season 1/E01.mkv"); err != nil {
		t.Fatal(err)
	}
	if n, err := tr.Lookup("/Team/Season 1/E01.mkv"); err != nil || n.ID != "m" {
		t.Fatalf("moved file: %+v %v", n, err)
	}
	if _, err := tr.Lookup("/Team/Movies/film.mkv"); err != errNotFound {
		t.Fatalf("old path should be gone: %v", err)
	}
	// moving onto an existing name never replaces it
	if err := tr.Rename("/Team/Old", "/Team/Movies"); err != errExists {
		t.Fatalf("clash: %v", err)
	}
	// a folder can't go into itself
	if err := tr.Rename("/Team/Season 1", "/Team/Season 1/inner"); err != errPerm {
		t.Fatalf("into itself: %v", err)
	}
	// rmdir refuses non-empty folders, trashes empty ones
	if err := tr.Remove("/Team/Season 1", true); err != errNotEmpty {
		t.Fatalf("rmdir non-empty: %v", err)
	}
	if err := tr.Remove("/Team/Season 1/E01.mkv", false); err != nil {
		t.Fatal(err)
	}
	if err := tr.Remove("/Team/Season 1", true); err != nil {
		t.Fatal(err)
	}
	if got := names(t, tr, "/Team"); got != "Movies,Old" && got != "Old,Movies" {
		t.Fatalf("Team = %q", got)
	}
	want := []string{"mkdir D1 New folder", "move new1 D1>D1 Season 1", "move m a>new1 E01.mkv", "trash m", "trash new1"}
	if strings.Join(work.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls:\n%v\nwant\n%v", work.calls, want)
	}

	// read-only account, picked items, the grouped root, other accounts
	if err := tr.Rename("/Shared/clip.mp4", "/Shared/c.mp4"); err != errReadOnly {
		t.Fatalf("read-only rename: %v", err)
	}
	if err := tr.Mkdir("/Shared/x"); err != errReadOnly {
		t.Fatalf("read-only mkdir: %v", err)
	}
	if err := tr.Rename("/Team", "/Team2"); err != errPerm {
		t.Fatalf("rename picked item: %v", err)
	}
	if err := tr.Mkdir("/loose"); err != errPerm {
		t.Fatalf("mkdir at grouped root: %v", err)
	}
	if err := tr.Rename("/Team/Old", "/Shared/Old"); err != errCrossAcct {
		t.Fatalf("cross account: %v", err)
	}
	if len(ro.calls) != 0 {
		t.Fatalf("read-only account was changed: %v", ro.calls)
	}
}

func TestTreeSillyRename(t *testing.T) {
	t.Parallel()
	m := newMem([3]string{"v", "root", "movie.mkv"})
	tr := NewTree(map[string]*Backend{"": {Lister: m, W: m, CanWrite: true}},
		[]Mount{{Name: "My Drive", ID: "root", Kind: "my_drive"}}, time.Hour)
	if err := tr.Rename("/movie.mkv", "/.nfs.12345"); err != nil {
		t.Fatal(err)
	}
	if n, err := tr.Lookup("/.nfs.12345"); err != nil || n.ID != "v" {
		t.Fatalf("silly file should still resolve: %+v %v", n, err)
	}
	if err := tr.Remove("/.nfs.12345", false); err != nil {
		t.Fatal(err)
	}
	if strings.Join(m.calls, "|") != "trash v" {
		t.Fatalf("calls %v", m.calls)
	}
}

func TestTreeFileItemAndAccounts(t *testing.T) {
	t.Parallel()
	a := newMem([3]string{"s1", "F1", "a.mkv"})
	b := newMem([3]string{"s2", "F2", "b.mkv"})
	tr := NewTree(map[string]*Backend{"A": {Lister: a}, "B": {Lister: b}}, []Mount{
		{Name: "From A", ID: "F1", Account: "A"},
		{Name: "From B", ID: "F2", Account: "B"},
		{Name: "Single.mkv", ID: "z", Kind: "file", Account: "B", node: &Node{ID: "z", Size: 42}},
	}, time.Hour)
	if got := names(t, tr, "/"); got != "From A,From B,Single.mkv,.metadata_never_index" {
		t.Fatalf("root = %q", got)
	}
	if n, err := tr.Lookup("/From B/b.mkv"); err != nil || n.Acct != "B" {
		t.Fatalf("account of nested node: %+v %v", n, err)
	}
	if n, err := tr.Lookup("/Single.mkv"); err != nil || n.Size != 42 || n.Acct != "B" || n.IsDir {
		t.Fatalf("file item: %+v %v", n, err)
	}
	// A single file item can't be the root folder.
	solo := NewTree(map[string]*Backend{"B": {Lister: b}}, []Mount{
		{Name: "Single.mkv", ID: "z", Kind: "file", Account: "B", node: &Node{ID: "z", Size: 42}}}, time.Hour)
	if solo.Label() != "ISA Mount" || names(t, solo, "/") != "Single.mkv,.metadata_never_index" {
		t.Fatalf("solo file root = %q", names(t, solo, "/"))
	}
}

func TestLoadConfigAccounts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	t1, t2 := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
	os.WriteFile(t1, []byte(`{"refresh_token":"r1"}`), 0o600)
	cfgPath := filepath.Join(dir, "config.json")
	os.WriteFile(cfgPath, []byte(`{"client_id":"c","accounts":[
		{"id":"a","email":"a@x","token_file":"`+t1+`","can_write":true},
		{"id":"b","email":"b@x","token_file":"`+t2+`"}],
		"mounts":[{"name":"M","id":"0A"},{"name":"N","id":"1B","account":"b"}]}`), 0o600)
	c, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// b has no token file: skipped, not fatal. Mounts keep their account.
	if len(c.Accounts) != 1 || c.Accounts[0].ID != "a" || !c.Accounts[0].CanWrite {
		t.Fatalf("accounts %+v", c.Accounts)
	}
	if c.Mounts[0].Account != "a" || c.Mounts[1].Account != "b" {
		t.Fatalf("mounts %+v", c.Mounts)
	}
}

// The Drive client sends the right REST calls for writes.
func TestDriveWriteRequests(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery+" "+string(b))
		mu.Unlock()
		if r.URL.Path == "/drive/v3/files/root" {
			w.Write([]byte(`{"id":"ROOTID"}`))
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "n1", "name": "X", "mimeType": folderMime})
	}))
	defer srv.Close()
	d := &Drive{client: srv.Client(), apiBase: srv.URL}
	ctx := context.Background()
	if _, err := d.Mkdir(ctx, "0Ashared", "New／Folder"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Move(ctx, "f1", "root", "0Ashared", "a.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := d.Trash(ctx, "f1"); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{
		`POST /drive/v3/files?supportsAllDrives=true`, `"name":"New/Folder"`, `"parents":["0Ashared"]`,
		`GET /drive/v3/files/root?fields=id`,
		`PATCH /drive/v3/files/f1?addParents=0Ashared`, `removeParents=ROOTID`, `supportsAllDrives=true`,
		`{"trashed":true}`,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %s in\n%s", want, all)
		}
	}
}

// rmdir of a folder that only holds a Google Doc, which the drive doesn't show.
func TestRmdirKeepsFolderWithHiddenDoc(t *testing.T) {
	t.Parallel()
	trashed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PATCH":
			trashed = true
			w.Write([]byte(`{"id":"f"}`))
		case strings.Contains(r.URL.Query().Get("q"), "'top'"):
			json.NewEncoder(w).Encode(map[string]any{"files": []any{map[string]string{"id": "f", "name": "Notes", "mimeType": folderMime}}})
		default:
			json.NewEncoder(w).Encode(map[string]any{"files": []any{map[string]string{"id": "d", "name": "Plan", "mimeType": "application/vnd.google-apps.document"}}})
		}
	}))
	defer srv.Close()
	d := &Drive{client: srv.Client(), apiBase: srv.URL}
	tr := NewTree(map[string]*Backend{"": {Lister: d, W: d, CanWrite: true}}, []Mount{{Name: "top", ID: "top"}}, time.Hour)
	if err := tr.Remove("/Notes", true); trashed || !errors.Is(err, errNotEmpty) {
		t.Errorf("trashed %v, err %v", trashed, err)
	}
}

// Moving a file keeps its name on Drive, which may differ from the one shown.
func TestMoveKeepsDriveName(t *testing.T) {
	t.Parallel()
	m := newMem([3]string{"a", "D", "Film.mkv"}, [3]string{"b", "D", "Film.mkv"}, [3]string{"x", "D", "Sub/"})
	tr := NewTree(map[string]*Backend{"": {Lister: m, W: m, CanWrite: true}}, []Mount{{Name: "D", ID: "D"}}, time.Hour)
	if err := tr.Rename("/Film (2).mkv", "/Sub/Film (2).mkv"); err != nil {
		t.Fatal(err)
	}
	if m.nodes["b"].Name != "Film.mkv" || m.parent["b"] != "x" {
		t.Errorf("b is now %q in %q", m.nodes["b"].Name, m.parent["b"])
	}
}
