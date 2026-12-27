package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func keepsOn(t *testing.T, c *cloud, dir string) *Keeps {
	t.Helper()
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	d := testDrive(srv, "anna")
	ks := NewKeeps(dir, func(a string) keepDrive {
		if a != "anna" {
			return nil
		}
		return d
	}, &Limit{})
	ks.awake = func() func() { return func() {} }
	ks.Load()
	return ks
}

func (ks *Keeps) until(t *testing.T, state string) keepNote {
	t.Helper()
	var s []keepNote
	for range 400 {
		if s = ks.Status(); len(s) > 0 && s[0].State == state {
			return s[0]
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("want %s: %+v", state, s)
	return keepNote{}
}

func pattern(size int64) []byte {
	b := make([]byte, size)
	fill(b, 0)
	return b
}

func TestKeepFolder(t *testing.T) {
	t.Parallel()
	c := newCloud()
	const size = 20<<20 + 5
	c.add("anna", "season", "root", "Season 1", folderMime, 0)
	c.add("anna", "e1", "season", "E01.mkv", video, size)
	c.add("anna", "e2", "season", "E01.mkv", video, 1000) // the same name twice
	c.add("anna", "subs", "season", "Subs", folderMime, 0)
	c.add("anna", "s1", "subs", "a/b.srt", video, 10)
	c.add("anna", "s2", "subs", "empty.srt", video, 0)
	c.add("anna", "doc", "season", "Notes", "application/vnd.google-apps.document", 0)
	c.accounts["anna"]["e1"].MD5 = checksum(pattern(size))
	c.trouble = []trouble{{"/files/e1", 503, 3}}
	dir := t.TempDir()
	ks := keepsOn(t, c, dir)
	if err := ks.Add(context.Background(), "anna", "season"); err != nil {
		t.Fatal(err)
	}
	k := ks.until(t, "done")
	if k.Count != 4 || k.Done != k.Total || k.Total != size+1010 {
		t.Errorf("%+v", k)
	}
	at := filepath.Join(dir, k.ID, "Season 1")
	for name, n := range map[string]int64{"E01.mkv": size, "E01 (2).mkv": 1000, "Subs/a／b.srt": 10, "Subs/empty.srt": 0} {
		if b, err := os.ReadFile(filepath.Join(at, name)); err != nil || !bytes.Equal(b, pattern(n)) {
			t.Errorf("%s: %d bytes, %v", name, len(b), err)
		}
	}
	// Another engine knows it, and removing it leaves nothing.
	ks.Add(context.Background(), "anna", "season")
	ks.Close()
	ks = keepsOn(t, c, dir)
	if s := ks.Status(); len(s) != 1 || s[0].State != "done" {
		t.Fatalf("%+v", s)
	}
	if !ks.Remove(k.ID) || ks.Remove(k.ID) {
		t.Error("remove")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func TestKeepPauseAndRestart(t *testing.T) {
	t.Parallel()
	c := newCloud()
	const size = 60 << 20
	c.add("anna", "film", "root", "film.mkv", video, size)
	c.accounts["anna"]["film"].MD5 = checksum(pattern(size))
	dir := t.TempDir()
	ks := keepsOn(t, c, dir)
	ks.limit.Set(15 << 20)
	start := time.Now()
	if err := ks.Add(context.Background(), "anna", "film"); err != nil {
		t.Fatal(err)
	}
	for ks.Status()[0].Done < 20<<20 {
		time.Sleep(10 * time.Millisecond)
	}
	if v := 20 / time.Since(start).Seconds(); v > 25 {
		t.Errorf("%.0f MB/s with a limit of 15", v)
	}
	id := ks.Status()[0].ID
	ks.Pause(id)
	time.Sleep(300 * time.Millisecond)
	was := ks.Status()[0]
	time.Sleep(300 * time.Millisecond)
	if k := ks.Status()[0]; k.State != "paused" || k.Done != was.Done || k.Done == 0 {
		t.Errorf("paused: %+v, then %+v", was, k)
	}
	ks.Close()
	ks = keepsOn(t, c, dir) // still paused, and it knows what it has
	if k := ks.Status()[0]; k.State != "paused" || k.Done == 0 {
		t.Errorf("after a restart: %+v", k)
	}
	ks.Resume("")
	ks.until(t, "done")
	if b, _ := os.ReadFile(filepath.Join(dir, id, "film.mkv")); !bytes.Equal(b, pattern(size)) {
		t.Error("wrong content")
	}
}

func TestKeepFailures(t *testing.T) {
	t.Parallel()
	c := newCloud()
	c.add("anna", "bad", "root", "bad.mkv", video, 1000)
	c.accounts["anna"]["bad"].MD5 = "0123"
	ks := keepsOn(t, c, t.TempDir())
	if err := ks.Add(context.Background(), "ben", "bad"); err == nil {
		t.Error("an unknown account is fine")
	}
	if err := ks.Add(context.Background(), "anna", "nope"); err == nil || !strings.Contains(err.Error(), "no longer") {
		t.Errorf("a missing file: %v", err)
	}
	ks.Add(context.Background(), "anna", "bad")
	if k := ks.until(t, "failed"); !strings.Contains(k.Error, "intact") {
		t.Errorf("%+v", k)
	}
	c.mu.Lock()
	c.accounts["anna"]["bad"].MD5 = checksum(pattern(1000))
	c.mu.Unlock()
	ks.Remove(ks.Status()[0].ID)
	ks.Add(context.Background(), "anna", "bad")
	ks.until(t, "done")
}
