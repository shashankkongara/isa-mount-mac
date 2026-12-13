package main

import (
	"context"
	"os"
	"path/filepath"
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
