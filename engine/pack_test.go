package main

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func packer(t *testing.T, c *cloud) *Unzipper {
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	u := NewUnzipper(func(a string) zipDrive {
		if a != "anna" && a != "ben" {
			return nil
		}
		return testDrive(srv, a)
	}, nil)
	u.awake = func() func() { return func() {} }
	return u
}

func (u *Unzipper) ended(t *testing.T) UnzipJob {
	t.Helper()
	for range 600 {
		if l := u.List(); l[len(l)-1].Finished != 0 {
			return l[len(l)-1]
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("still going: %+v", u.List())
	return UnzipJob{}
}

func season(c *cloud) {
	c.add("anna", "season", "root", "Season 1", folderMime, 0)
	c.add("anna", "e1", "season", "E01.mkv", video, 40<<20+7)
	c.add("anna", "subs", "season", "Subs", folderMime, 0)
	c.add("anna", "s1", "subs", "Ame\u0301lie.srt", video, 100)
	c.add("anna", "s0", "subs", "empty.srt", video, 0)
	c.add("anna", "doc", "season", "Notes", "application/vnd.google-apps.document", 0)
	c.add("ben", "inbox", "root", "Inbox", folderMime, 0)
}

// tree lists what is below a folder: path and size.
func (c *cloud) tree(acct, folder, at string) map[string]*item {
	out := map[string]*item{}
	for id, f := range c.accounts[acct] {
		if f.in(folder) && !f.Trashed {
			out[at+f.Name] = f
			if f.Mime == folderMime {
				for k, v := range c.tree(acct, id, at+f.Name+"/") {
					out[k] = v
				}
			}
		}
	}
	return out
}

func TestCopyBetweenAccounts(t *testing.T) {
	t.Parallel()
	c := newCloud()
	season(c)
	c.accounts["anna"]["e1"].MD5 = checksum(pattern(40<<20 + 7))
	c.trouble = []trouble{{"session", 503, 1}}
	u := packer(t, c)
	if _, err := u.Copy("anna", []string{"season"}, "ben", "inbox"); err != nil {
		t.Fatal(err)
	}
	j := u.ended(t)
	if j.State != "done" || j.FilesDone != 3 || j.Done != j.Total || len(j.Skipped) != 1 || j.Zip != "Season 1" {
		t.Errorf("%+v", j)
	}
	got := c.tree("ben", "inbox", "")
	if len(got) != 5 {
		t.Errorf("Ben has %v", got)
	}
	if f := got["Season 1/E01.mkv"]; f == nil || !bytes.Equal(f.data, pattern(40<<20+7)) {
		t.Error("the episode is missing or different")
	}

	// Within an account Google does it; a folder doesn't fit into itself.
	u.Copy("anna", []string{"season"}, "anna", "root")
	if j := u.ended(t); j.State != "done" || j.FilesDone != 3 || j.Done != j.Total {
		t.Errorf("%+v", j)
	}
	u.Copy("anna", []string{"season"}, "anna", "subs")
	if j := u.ended(t); j.State != "failed" || !strings.Contains(j.Error, "itself") {
		t.Errorf("%+v", j)
	}
	if _, err := u.Copy("anna", []string{"season"}, "carl", "x"); err == nil {
		t.Error("copied to an unknown account")
	}
}

func TestZipOnDrive(t *testing.T) {
	t.Parallel()
	c := newCloud()
	season(c)
	u := packer(t, c)
	if _, err := u.Zip("anna", []string{"season"}, "root", "Season 1.zip"); err != nil {
		t.Fatal(err)
	}
	if j := u.ended(t); j.State != "done" || j.FilesDone != 3 || j.Done != j.Total || len(j.Skipped) != 1 {
		t.Fatalf("%+v", j)
	}
	var z *item
	for _, f := range c.accounts["anna"] {
		if f.Name == "Season 1.zip" {
			z = f
		}
	}
	if z == nil {
		t.Fatal("no zip")
	}
	r, err := zip.NewReader(bytes.NewReader(z.data), z.Size)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"Season 1/": 0, "Season 1/E01.mkv": 40<<20 + 7, "Season 1/Subs/": 0,
		"Season 1/Subs/Am\u00e9lie.srt": 100, "Season 1/Subs/empty.srt": 0}
	for _, f := range r.File {
		size, ok := want[f.Name]
		if !ok {
			t.Errorf("%q is in it", f.Name)
			continue
		}
		delete(want, f.Name)
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc) // checks the checksum
		if err != nil || !bytes.Equal(b, pattern(size)) {
			t.Errorf("%s: %d bytes, %v", f.Name, len(b), err)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing: %v", want)
	}
}

// The size is worked out before the zip is made, also past 4 GB, where the format changes.
func TestZipSizeOver4GB(t *testing.T) {
	t.Parallel()
	all := []packed{
		{&Node{Name: "a", Size: 5 << 30}, []string{"a"}}, {&Node{Name: "b", Size: 10}, []string{"b"}},
	}
	block := make([]byte, 1<<20)
	size := func(crc uint32) int64 {
		var n counter
		if err := writeZip(&n, all, func(f *Node, w io.Writer) (uint32, error) {
			for left := f.Size; left > 0; left -= int64(min(left, 1<<20)) {
				w.Write(block[:min(left, 1<<20)])
			}
			return crc, nil
		}); err != nil {
			t.Fatal(err)
		}
		return int64(n)
	}
	if a, b := size(0), size(0xffffffff); a != b || a <= 5<<30 {
		t.Errorf("%d and %d", a, b)
	}
}
