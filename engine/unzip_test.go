package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGoogle is just enough of the Drive API for unzip: file metadata, range
// downloads, folder creation and resumable uploads (with a flaky connection).
type fakeGoogle struct {
	t   *testing.T
	zip []byte

	mu       sync.Mutex
	next     int
	folders  map[string]string // id -> "parentID/name"
	files    map[string][]byte // "parentID/name" -> content
	mtimes   map[string]string
	sessions map[string]*fakeSession
	flaky    bool // first big chunk: accept half; then fail one request
	failed   bool
}

type fakeSession struct {
	key   string
	total int64
	data  []byte
}

func (g *fakeGoogle) id() string { g.next++; return fmt.Sprintf("id%d", g.next) }

func (g *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case r.Method == "GET" && r.URL.Path == "/drive/v3/files/zipid":
		if r.URL.Query().Get("alt") == "media" {
			var a, b int64
			fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b)
			b = min(b, int64(len(g.zip))-1)
			w.WriteHeader(206)
			w.Write(g.zip[a : b+1])
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"id": "zipid", "name": "Movies 2026.zip",
			"mimeType": "application/zip", "size": strconv.Itoa(len(g.zip))})
	case r.Method == "POST" && r.URL.Path == "/drive/v3/files":
		var in struct {
			Name    string
			Parents []string
		}
		json.NewDecoder(r.Body).Decode(&in)
		id := g.id()
		g.folders[id] = in.Parents[0] + "/" + in.Name
		json.NewEncoder(w).Encode(map[string]string{"id": id, "name": in.Name, "mimeType": folderMime})
	case r.Method == "POST" && r.URL.Path == "/upload/drive/v3/files":
		var in struct {
			Name         string
			Parents      []string
			ModifiedTime string
		}
		json.NewDecoder(r.Body).Decode(&in)
		total, _ := strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64)
		sid := g.id()
		key := in.Parents[0] + "/" + in.Name
		g.sessions[sid] = &fakeSession{key: key, total: total}
		g.mtimes[key] = in.ModifiedTime
		w.Header().Set("Location", "http://"+r.Host+"/session/"+sid)
	case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/session/"):
		s := g.sessions[strings.TrimPrefix(r.URL.Path, "/session/")]
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return // the upload was called off halfway
		}
		cr := r.Header.Get("Content-Range")
		if !strings.HasPrefix(cr, "bytes */") {
			var a, b, tot int64
			fmt.Sscanf(cr, "bytes %d-%d/%d", &a, &b, &tot)
			if a != int64(len(s.data)) || b-a+1 != int64(len(body)) || tot != s.total {
				g.t.Errorf("bad chunk %q for %s (have %d, body %d)", cr, s.key, len(s.data), len(body))
				w.WriteHeader(400)
				return
			}
			if g.flaky && len(body) > 1<<20 && !g.failed {
				// Google kept only the first 256 KiB-aligned half, and the reply got lost.
				half := (len(body) / 2) &^ (256<<10 - 1)
				s.data = append(s.data, body[:half]...)
				g.failed = true
				w.WriteHeader(503)
				return
			}
			s.data = append(s.data, body...)
		}
		if int64(len(s.data)) < s.total {
			if len(s.data) > 0 {
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(s.data)-1))
			}
			w.WriteHeader(308)
			return
		}
		g.files[s.key] = s.data
		json.NewEncoder(w).Encode(map[string]string{"id": g.id(), "name": s.key[strings.Index(s.key, "/")+1:],
			"mimeType": "application/octet-stream", "size": strconv.Itoa(len(s.data))})
	default:
		g.t.Errorf("unexpected %s %s", r.Method, r.URL)
		w.WriteHeader(404)
	}
}

// path returns the folder path of id below the job's folder, like "Movies 2026/Season 1".
func (g *fakeGoogle) path(id string) string {
	if pn, ok := g.folders[id]; ok {
		i := strings.Index(pn, "/")
		return strings.TrimPrefix(g.path(pn[:i])+"/"+pn[i+1:], "/")
	}
	return ""
}

func TestUnzipIntoDrive(t *testing.T) {
	t.Parallel()
	big := make([]byte, 40<<20+12345) // stored: 3 upload chunks, many zip chunks
	rand.New(rand.NewSource(1)).Read(big)
	text := bytes.Repeat([]byte("hello deflate "), 100000)
	when := time.Date(2025, 5, 6, 7, 8, 9, 0, time.UTC)

	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	add := func(name string, data []byte, method uint16) {
		h := &zip.FileHeader{Name: name, Method: method, Modified: when}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(data)
	}
	add("Season 1/", nil, zip.Store)
	add("Season 1/ep1.mkv", big, zip.Store)
	add("notes/readme.txt", text, zip.Deflate)
	add("empty.txt", nil, zip.Deflate)
	add("../../escape.txt", []byte("x"), zip.Deflate)
	add("Empty Folder/", nil, zip.Store)
	add("__MACOSX/Season 1/._ep1.mkv", []byte("junk"), zip.Deflate)
	add("Season 1/.DS_Store", []byte("junk"), zip.Deflate)
	zw.Close()

	g := &fakeGoogle{t: t, zip: zb.Bytes(), folders: map[string]string{}, files: map[string][]byte{},
		mtimes: map[string]string{}, sessions: map[string]*fakeSession{}, flaky: true}
	srv := httptest.NewServer(g)
	defer srv.Close()
	d := &Drive{client: srv.Client(), apiBase: srv.URL}

	refreshed := 0
	u := NewUnzipper(func(string) zipDrive { return d }, func() { refreshed++ })
	j, err := u.Start("a", "zipid", "parentid", "")
	if err != nil {
		t.Fatal(err)
	}
	var got UnzipJob
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got = u.List()[0]
		if got.Finished != 0 {
			break
		}
	}
	if got.State != "done" {
		t.Fatalf("job ended %q: %s", got.State, got.Error)
	}
	if got.Folder != "Movies 2026" || got.Files != 4 || got.FilesDone != 4 || got.Done != got.Total || len(got.Skipped) != 0 {
		t.Fatalf("job = %+v", got)
	}
	if refreshed != 1 {
		t.Errorf("mount refreshed %d times", refreshed)
	}

	byPath := map[string][]byte{}
	for key, data := range g.files {
		i := strings.Index(key, "/")
		byPath[strings.TrimPrefix(g.path(key[:i])+"/"+key[i+1:], "/")] = data
	}
	want := map[string][]byte{
		"Movies 2026/Season 1/ep1.mkv": big,
		"Movies 2026/notes/readme.txt": text,
		"Movies 2026/empty.txt":        {},
		"Movies 2026/escape.txt":       []byte("x"),
	}
	for p, w := range want {
		if !bytes.Equal(byPath[p], w) {
			t.Errorf("%s: got %d bytes, want %d", p, len(byPath[p]), len(w))
		}
	}
	if len(byPath) != len(want) {
		t.Errorf("uploaded %v", keys(byPath))
	}
	folders := map[string]bool{}
	for id := range g.folders {
		folders[g.path(id)] = true
	}
	for _, f := range []string{"Movies 2026", "Movies 2026/Season 1", "Movies 2026/notes", "Movies 2026/Empty Folder"} {
		if !folders[f] {
			t.Errorf("missing folder %s (have %v)", f, folders)
		}
	}
	if len(folders) != 4 {
		t.Errorf("folders %v", folders)
	}
	for k, m := range g.mtimes {
		if m != "2025-05-06T07:08:09Z" {
			t.Errorf("%s modified time %q", k, m)
		}
	}
	if !g.failed {
		t.Error("the flaky upload path was never exercised")
	}
	_ = j
}

func TestUnzipCancelAndBadZip(t *testing.T) {
	t.Parallel()
	g := &fakeGoogle{t: t, zip: []byte("not a zip at all, sorry"), folders: map[string]string{},
		files: map[string][]byte{}, mtimes: map[string]string{}, sessions: map[string]*fakeSession{}}
	srv := httptest.NewServer(g)
	defer srv.Close()
	d := &Drive{client: srv.Client(), apiBase: srv.URL}
	u := NewUnzipper(func(a string) zipDrive {
		if a == "a" {
			return d
		}
		return nil
	}, nil)
	u.Start("a", "zipid", "parentid", "")
	var got UnzipJob
	for i := 0; i < 500 && got.Finished == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		got = u.List()[0]
	}
	if got.State != "failed" || !strings.Contains(got.Error, "zip") || len(g.folders) != 0 {
		t.Fatalf("bad zip: %+v, folders %v", got, g.folders)
	}
	if _, err := u.Start("nobody", "zipid", "p", ""); err == nil {
		t.Error("unknown account accepted")
	}
	if u.Cancel("nope") {
		t.Error("cancelled a job that doesn't exist")
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func runUnzip(t *testing.T, h http.Handler) UnzipJob {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	d := &Drive{client: srv.Client(), apiBase: srv.URL}
	u := NewUnzipper(func(string) zipDrive { return d }, nil)
	u.Start("a", "zipid", "p", "")
	for i := 0; i < 2000; i++ {
		if j := u.List()[0]; j.Finished != 0 {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the job never ended")
	return UnzipJob{}
}

func newFakeGoogle(t *testing.T, zip []byte) *fakeGoogle {
	return &fakeGoogle{t: t, zip: zip, folders: map[string]string{}, files: map[string][]byte{},
		mtimes: map[string]string{}, sessions: map[string]*fakeSession{}}
}

// A damaged file inside a zip must not appear on Drive as if it were fine.
func TestUnzipSkipsDamagedFile(t *testing.T) {
	t.Parallel()
	for _, method := range []uint16{zip.Store, zip.Deflate} {
		var zb bytes.Buffer
		zw := zip.NewWriter(&zb)
		noise := make([]byte, 300<<10)
		rand.New(rand.NewSource(1)).Read(noise)
		for _, n := range []string{"bad.bin", "good.bin"} {
			w, _ := zw.CreateHeader(&zip.FileHeader{Name: n, Method: method})
			w.Write(noise)
		}
		zw.Close()
		raw := zb.Bytes()
		raw[100<<10] ^= 0xff
		g := newFakeGoogle(t, raw)
		j := runUnzip(t, g)
		if j.State != "done" || j.FilesDone != 1 || len(j.Skipped) != 1 || !strings.HasPrefix(j.Skipped[0], "bad.bin: damaged") {
			t.Errorf("method %d: %+v", method, j)
		}
		if len(g.files) != 1 || strings.HasSuffix(keys(g.files)[0], "bad.bin") {
			t.Errorf("method %d: uploaded %v", method, keys(g.files))
		}
	}
}

// Google stops serving the zip halfway.
func TestUnzipStopsAtDownloadQuota(t *testing.T) {
	t.Parallel()
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	for i := range 5 {
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("f%d.bin", i), Method: zip.Store})
		w.Write(make([]byte, 20<<20))
	}
	zw.Close()
	g := newFakeGoogle(t, zb.Bytes())
	var n atomic.Int64
	j := runUnzip(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("alt") == "media" && n.Add(1) > 6 {
			w.WriteHeader(403)
			w.Write([]byte(`{"error":{"code":403,"message":"The download quota for this file has been exceeded.","errors":[{"reason":"downloadQuotaExceeded"}]}}`))
			return
		}
		g.ServeHTTP(w, r)
	}))
	if j.State != "failed" || !strings.Contains(j.Error, "paused downloads of this zip") || len(j.Skipped) != 0 {
		t.Errorf("%+v", j)
	}
}
