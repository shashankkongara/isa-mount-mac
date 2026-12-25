//go:build !nofuse

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// cloud is a small Google Drive, one per sign-in, kept in memory.
type cloud struct {
	mu       sync.Mutex
	accounts map[string]map[string]*item // by refresh token, then by ID
	next     int
	tokenErr int // HTTP status the sign-in server answers with instead of a token
	revoked  map[string]bool
}

type item struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Mime    string    `json:"mimeType"`
	Size    int64     `json:"size,string"`
	MD5     string    `json:"md5Checksum,omitempty"`
	Changed time.Time `json:"modifiedTime"`
	Created time.Time `json:"createdTime"`

	parent string
	gone   bool
}

func (c *cloud) add(acct, id, parent, name, mime string, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accounts[acct] == nil {
		c.accounts[acct] = map[string]*item{"root-" + acct: {ID: "root-" + acct, Name: "My Drive", Mime: folderMime}}
	}
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Add(time.Duration(c.next) * time.Hour)
	c.next++
	c.accounts[acct][id] = &item{ID: id, Name: name, Mime: mime, Size: size, Changed: when, Created: when, parent: c.real(acct, parent)}
}

func (c *cloud) real(acct, id string) string {
	if id == "root" {
		return "root-" + acct
	}
	return id
}

func refuse(w http.ResponseWriter, code int, reason string) {
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"error":{"code":%d,"message":"%s","errors":[{"reason":"%s"}]}}`, code, reason, reason)
}

func (c *cloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/token" {
		acct := r.FormValue("refresh_token")
		switch {
		case c.tokenErr != 0:
			w.WriteHeader(c.tokenErr)
		case c.revoked[acct]:
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`))
		default:
			fmt.Fprintf(w, `{"access_token":"%s","expires_in":3600,"token_type":"Bearer"}`, acct)
		}
		return
	}
	acct := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	files := c.accounts[acct]
	if files == nil || c.revoked[acct] {
		refuse(w, 401, "authError")
		return
	}
	id := c.real(acct, strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/drive/v3/files"), "/"))
	q := r.URL.Query()
	if id == "" && r.Method == "GET" { // a folder's contents
		folder, _, _ := strings.Cut(strings.TrimPrefix(q.Get("q"), "'"), "'")
		out := []*item{}
		for _, f := range files {
			if f.parent == c.real(acct, folder) && !f.gone {
				out = append(out, f)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"files": out})
		return
	}
	if id == "" { // new folder
		var in struct {
			Name, MimeType string
			Parents        []string
		}
		json.NewDecoder(r.Body).Decode(&in)
		c.next++
		f := &item{ID: "new" + strconv.Itoa(c.next), Name: in.Name, Mime: in.MimeType, Changed: time.Now(), Created: time.Now(), parent: in.Parents[0]}
		files[f.ID] = f
		json.NewEncoder(w).Encode(f)
		return
	}
	f := files[id]
	if f == nil {
		refuse(w, 404, "notFound")
		return
	}
	switch {
	case r.Method == "PATCH":
		var in struct {
			Name    *string
			Trashed bool
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.Name != nil {
			f.Name = *in.Name
		}
		if p := q.Get("addParents"); p != "" {
			if f.parent != q.Get("removeParents") {
				refuse(w, 400, "parentNotAParent")
				return
			}
			f.parent = p
		}
		f.gone = f.gone || in.Trashed
	case q.Get("alt") == "media":
		var a, b int64
		if n, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b); n != 2 || b >= f.Size {
			refuse(w, 416, "requestedRangeNotSatisfiable")
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, f.Size))
		w.Header().Set("Content-Length", strconv.FormatInt(b-a+1, 10))
		w.WriteHeader(206)
		buf := make([]byte, b-a+1)
		fill(buf, a)
		c.mu.Unlock() // downloads run side by side
		w.Write(buf)
		c.mu.Lock()
		return
	}
	json.NewEncoder(w).Encode(f)
}

// mac is the engine running as the app runs it, with a drive that is really mounted.
type mac struct {
	t      *testing.T
	mnt    string
	status string
	cmd    *exec.Cmd
	log    bytes.Buffer
	exited chan struct{}
}

func startEngine(t *testing.T, c *cloud, accounts []map[string]any, mounts []map[string]any) *mac {
	t.Helper()
	driver := map[string]string{"linux": "/dev/fuse", "darwin": "/usr/local/lib/libfuse-t.dylib"}[runtime.GOOS]
	if _, err := os.Stat(driver); err != nil {
		t.Skip("no FUSE here")
	}
	srv := httptest.NewServer(c)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	bin := filepath.Join(dir, "isa-mount")
	if out, err := exec.Command("go", "build", "-o", bin, "-ldflags",
		"-X main.version=test -X main.googleAPI="+srv.URL+" -X main.googleToken="+srv.URL+"/token", ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	for _, a := range accounts {
		p := filepath.Join(dir, a["id"].(string)+".json")
		os.WriteFile(p, []byte(`{"refresh_token":"`+a["id"].(string)+`"}`), 0o600)
		a["token_file"] = p
	}
	conf, _ := json.Marshal(map[string]any{"client_id": "c", "client_secret": "s", "accounts": accounts, "mounts": mounts})
	os.WriteFile(filepath.Join(dir, "config.json"), conf, 0o600)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &mac{t: t, mnt: filepath.Join(dir, "ISA Mount"), status: l.Addr().String(), exited: make(chan struct{})}
	l.Close()
	m.cmd = exec.Command(bin, "-config", filepath.Join(dir, "config.json"), "-mount", m.mnt,
		"-cache", filepath.Join(dir, "cache", "blocks"), "-status", m.status, "-dir-ttl", "1s")
	m.cmd.Stdout, m.cmd.Stderr = &m.log, &m.log
	if err := m.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { m.cmd.Wait(); close(m.exited) }()
	t.Cleanup(func() {
		m.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-m.exited:
		case <-time.After(15 * time.Second):
			t.Error("the engine did not stop when asked to")
			m.cmd.Process.Kill()
			<-m.exited
			if runtime.GOOS == "darwin" {
				exec.Command("/sbin/umount", "-f", m.mnt).Run()
			} else {
				exec.Command("fusermount", "-uz", m.mnt).Run()
			}
		}
		if t.Failed() {
			t.Logf("engine log:\n%s", m.log.String())
		}
	})
	return m
}

func (m *mac) call(method, path string, out any) (int, string) {
	r, _ := http.NewRequest(method, "http://"+m.status+path, nil)
	if method == "POST" {
		r.Header.Set("X-ISA-Mount", "1")
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil {
		json.Unmarshal(b, out)
	}
	return resp.StatusCode, string(b)
}

func (m *mac) waitFor(state string) status {
	m.t.Helper()
	var st status
	for range 200 {
		st = status{}
		if m.call("GET", "/status", &st); st.State == state {
			return st
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.t.Fatalf("state is %q, want %q", st.State, state)
	return st
}

func (m *mac) ls(dir string) string {
	m.t.Helper()
	es, err := os.ReadDir(filepath.Join(m.mnt, dir))
	if err != nil {
		m.t.Errorf("ls %q: %v", dir, err)
	}
	var s []string
	for _, e := range es {
		s = append(s, e.Name())
	}
	slices.Sort(s)
	return strings.Join(s, "|")
}

const video = "video/x-matroska"

func TestMountedDrive(t *testing.T) {
	c := &cloud{accounts: map[string]map[string]*item{}, tokenErr: 503}
	const size = 120<<20 + 4321
	c.add("anna", "mov", "root", "Movies", folderMime, 0)
	c.add("anna", "film", "mov", "Ame\u0301lie.mkv", video, size)
	c.add("anna", "twin", "mov", "Ame\u0301lie.mkv", video, 1000)
	c.add("anna", "docs", "root", "Plans", folderMime, 0)
	c.add("anna", "doc", "docs", "Budget", "application/vnd.google-apps.document", 0)
	c.add("ben", "clip", "root", "clip.mp4", video, 5<<20)
	m := startEngine(t, c, []map[string]any{{"id": "anna", "email": "anna@x", "can_write": true}, {"id": "ben", "email": "ben@x"}},
		[]map[string]any{{"name": "Anna", "id": "root", "account": "anna"}, {"name": "Ben", "id": "root", "account": "ben"},
			{"name": "Lost", "id": "nowhere", "account": "ben"}})
	in := func(p string) string { return filepath.Join(m.mnt, p) }

	// Google's sign-in server has a bad moment: wait for it, don't ask to sign in again.
	if st := m.waitFor("waiting"); st.Accounts[0].SignIn {
		t.Error("a 503 from the sign-in server was taken for a dead sign-in")
	}
	c.mu.Lock()
	c.tokenErr = 0
	c.mu.Unlock()
	m.waitFor("mounted")

	if got := m.ls(""); got != ".metadata_never_index|Anna|Ben|Lost" {
		t.Errorf("top: %s", got)
	}
	if got := m.ls("Ben"); got != "clip.mp4" {
		t.Errorf("Ben: %s", got)
	}
	if got := m.ls("Anna/Movies"); got != "Am\u00e9lie (2).mkv|Am\u00e9lie.mkv" {
		t.Errorf("Movies: %s", got)
	}

	// The film, front to back and then here and there.
	f, err := os.Open(in("Anna/Movies/Am\u00e9lie.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := f.Stat(); st.Size() != size {
		t.Errorf("size %d", st.Size())
	}
	buf := make([]byte, 1<<20)
	var off int64
	for {
		n, err := f.Read(buf)
		if n > 0 && !right(buf[:n], off) {
			t.Fatalf("wrong data at %d", off)
		}
		if off += int64(n); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	if off != size {
		t.Errorf("read %d bytes of %d", off, size)
	}
	rng := rand.New(rand.NewSource(3))
	for range 100 {
		off := rng.Int63n(size - 70000)
		if _, err := f.ReadAt(buf[:70000], off); err != nil || !right(buf[:70000], off) {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
	var st status
	if m.call("GET", "/status", &st); len(st.OpenFiles) != 1 || st.OpenFiles[0].Name != "Am\u00e9lie.mkv" || st.Errors != 0 || st.Version != "test" {
		t.Errorf("status while the film is open: %+v", st)
	}
	f.Close()

	// The app finds a file by its ID, also one that is shown under another name.
	var at struct{ Path string }
	if m.call("GET", "/locate?account=anna&ids=root,mov,twin", &at); at.Path != "/Anna/Movies/Am\u00e9lie (2).mkv" {
		t.Errorf("locate: %q", at.Path)
	} else if st, err := os.Stat(in(at.Path)); err != nil || st.Size() != 1000 {
		t.Errorf("located file: %v", err)
	}

	// Changes, as Finder and Terminal make them.
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	must("mkdir", os.Mkdir(in("Anna/Seen"), 0o755))
	must("move", os.Rename(in("Anna/Movies/Am\u00e9lie.mkv"), in("Anna/Seen/Am\u00e9lie.mkv")))
	must("rename", os.Rename(in("Anna/Seen"), in("Anna/Watched")))
	if got := m.ls("Anna/Watched"); got != "Am\u00e9lie.mkv" {
		t.Errorf("Watched: %s", got)
	}
	if f := c.accounts["anna"]["film"]; f.Name != "Ame\u0301lie.mkv" || !strings.HasPrefix(f.parent, "new") {
		t.Errorf("the film is now %+v", f)
	}
	if err := os.Remove(in("Anna/Plans")); !errors.Is(err, syscall.ENOTEMPTY) || c.accounts["anna"]["docs"].gone {
		t.Errorf("rmdir of a folder that holds a Google Doc: %v", err)
	}
	must("rm", os.Remove(in("Anna/Watched/Am\u00e9lie.mkv")))
	must("rmdir", os.Remove(in("Anna/Watched")))
	if !c.accounts["anna"]["film"].gone {
		t.Error("the deleted film isn't in Drive's trash")
	}
	if err := os.Remove(in("Ben/clip.mp4")); !errors.Is(err, syscall.EACCES) {
		t.Errorf("rm in a read-only account: %v", err)
	}
	if err := os.WriteFile(in("Anna/new.txt"), []byte("x"), 0o644); !errors.Is(err, syscall.EACCES) {
		t.Errorf("writing a file: %v", err)
	}

	// Something new on Drive shows up by itself after a while, or at once with Refresh.
	c.add("ben", "two", "root", "two.mp4", video, 10)
	if code, _ := m.call("POST", "/refresh", nil); code != 200 {
		t.Errorf("refresh: %d", code)
	}
	if got := m.ls("Ben"); got != "clip.mp4|two.mp4" {
		t.Errorf("Ben after a refresh: %s", got)
	}
	c.add("ben", "three", "root", "three.mp4", video, 10)
	time.Sleep(1200 * time.Millisecond)
	os.Stat(in("Ben"))
	time.Sleep(300 * time.Millisecond)
	if got := m.ls("Ben"); got != "clip.mp4|three.mp4|two.mp4" {
		t.Errorf("Ben a while later: %s", got)
	}

	// What can't be opened is named.
	if m.call("GET", "/status", &st); len(st.Items) != 1 || st.Items[0].Name != "Lost" {
		t.Errorf("unavailable: %+v", st.Items)
	}

	// Google ends a sign-in while the drive is running.
	c.mu.Lock()
	c.revoked = map[string]bool{"ben": true}
	c.mu.Unlock()
	m.call("POST", "/refresh", nil)
	os.ReadDir(in("Ben"))
	st = status{}
	if m.call("GET", "/status", &st); st.Accounts[0].SignIn || !st.Accounts[1].SignIn {
		t.Errorf("accounts after Ben's sign-in ended: %+v", st.Accounts)
	}
}

func TestEngineWaitsForSignIn(t *testing.T) {
	c := &cloud{accounts: map[string]map[string]*item{}, revoked: map[string]bool{"anna": true}}
	c.add("anna", "x", "root", "x.mkv", video, 10)
	m := startEngine(t, c, []map[string]any{{"id": "anna", "email": "anna@x"}},
		[]map[string]any{{"name": "Anna", "id": "root", "account": "anna"}})
	if st := m.waitFor("sign_in"); !st.Accounts[0].SignIn {
		t.Errorf("accounts: %+v", st.Accounts)
	}
	select {
	case <-m.exited:
		t.Error("the engine quit, so macOS would keep starting it again")
	case <-time.After(time.Second):
	}
}
