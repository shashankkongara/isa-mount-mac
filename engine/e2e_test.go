//go:build !nofuse

package main

import (
	"bytes"
	"encoding/json"
	"errors"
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
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"
)

// mac is the engine running as the app runs it, with a drive that is really mounted.
type mac struct {
	t      *testing.T
	mnt    string
	status string
	cmd    *exec.Cmd
	log    bytes.Buffer
	exited chan struct{}
	args   []string
	upDir  string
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
	m := &mac{t: t, mnt: filepath.Join(dir, "ISA Mount"), status: l.Addr().String(), upDir: filepath.Join(dir, "uploads")}
	l.Close()
	m.args = []string{bin, "-config", filepath.Join(dir, "config.json"), "-mount", m.mnt,
		"-cache", filepath.Join(dir, "cache", "blocks"), "-uploads", m.upDir, "-keep", filepath.Join(dir, "keep"), "-status", m.status, "-dir-ttl", "1s"}
	m.start()
	t.Cleanup(func() {
		m.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-m.exited:
		case <-time.After(15 * time.Second):
			t.Error("the engine did not stop when asked to")
			m.cmd.Process.Kill()
			<-m.exited
			forceUnmount(m.mnt)
		}
		if t.Failed() {
			t.Logf("engine log:\n%s", m.log.String())
		}
	})
	return m
}

func (m *mac) start() {
	m.cmd = exec.Command(m.args[0], m.args[1:]...)
	m.cmd.Stdout, m.cmd.Stderr = &m.log, &m.log
	if err := m.cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	exited, cmd := make(chan struct{}), m.cmd
	m.exited = exited
	go func() { cmd.Wait(); close(exited) }()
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
		s = append(s, norm.NFC.String(e.Name())) // macOS lists accents as separate characters
	}
	slices.Sort(s)
	return strings.Join(s, "|")
}

// within looks again until ok: macOS remembers a folder for a while itself.
func (m *mac) within(limit time.Duration, what string, ok func() bool) {
	m.t.Helper()
	start := time.Now()
	for !ok() {
		if time.Since(start) > limit {
			m.t.Errorf("not after %v: %s", limit, what)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	m.t.Logf("after %.1f s: %s", time.Since(start).Seconds(), what)
}

func TestMountedDrive(t *testing.T) {
	c := newCloud()
	c.tokenErr = 503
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
	if f := c.accounts["anna"]["film"]; f.Name != "Ame\u0301lie.mkv" || !strings.HasPrefix(f.Parents[0], "new") {
		t.Errorf("the film is now %+v", f)
	}
	if err := os.Remove(in("Anna/Plans")); !errors.Is(err, syscall.ENOTEMPTY) || c.accounts["anna"]["docs"].Trashed {
		t.Errorf("rmdir of a folder that holds a Google Doc: %v", err)
	}
	must("rm", os.Remove(in("Anna/Watched/Am\u00e9lie.mkv")))
	must("rmdir", os.Remove(in("Anna/Watched")))
	if !c.accounts["anna"]["film"].Trashed {
		t.Error("the deleted film isn't in Drive's trash")
	}
	if err := os.Remove(in("Ben/clip.mp4")); !errors.Is(err, syscall.EACCES) {
		t.Errorf("rm in a read-only account: %v", err)
	}
	for _, p := range []string{"Ben/new.txt", "Ben/clip.mp4", "Anna/Movies/Am\u00e9lie (2).mkv", "new.txt"} {
		if err := os.WriteFile(in(p), []byte("x"), 0o644); !errors.Is(err, syscall.EACCES) {
			t.Errorf("writing %s: %v", p, err)
		}
	}

	// Something new on Drive shows up by itself after a while, or at once with Refresh.
	c.add("ben", "two", "root", "two.mp4", video, 10)
	if code, _ := m.call("POST", "/refresh", nil); code != 200 {
		t.Errorf("refresh: %d", code)
	}
	m.within(5*time.Second, "a new file shows up after Refresh", func() bool { return m.ls("Ben") == "clip.mp4|two.mp4" })
	c.add("ben", "three", "root", "three.mp4", video, 10)
	m.within(70*time.Second, "a new file shows up by itself", func() bool { return m.ls("Ben") == "clip.mp4|three.mp4|two.mp4" })

	// What can't be opened is named.
	if m.call("GET", "/status", &st); len(st.Items) != 1 || st.Items[0].Name != "Lost" {
		t.Errorf("unavailable: %+v", st.Items)
	}

	// Google ends a sign-in while the drive is running.
	c.mu.Lock()
	c.revoked["ben"] = true
	c.mu.Unlock()
	m.call("POST", "/refresh", nil)
	m.within(10*time.Second, "Ben has to sign in again, Anna doesn't", func() bool {
		os.ReadDir(in("Ben"))
		st = status{}
		m.call("GET", "/status", &st)
		return !st.Accounts[0].SignIn && st.Accounts[1].SignIn
	})
}

// Files copied and moved into the drive the way Finder does it end up on Google Drive.
func TestCopyIntoDrive(t *testing.T) {
	c := newCloud()
	c.add("anna", "mov", "root", "Movies", folderMime, 0)
	c.add("anna", "old", "mov", "old.mkv", video, 1000)
	m := startEngine(t, c, []map[string]any{{"id": "anna", "email": "anna@x", "can_write": true}},
		[]map[string]any{{"name": "Anna", "id": "root", "account": "anna"}})
	m.waitFor("mounted")
	in := func(p string) string { return filepath.Join(m.mnt, p) }
	src := t.TempDir()
	random := func(name string, size int) []byte {
		t.Helper()
		b := make([]byte, size)
		rand.New(rand.NewSource(int64(size))).Read(b)
		os.MkdirAll(filepath.Dir(filepath.Join(src, name)), 0o755)
		if err := os.WriteFile(filepath.Join(src, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
		when := time.Date(2020, 5, 6, 7, 8, 9, 0, time.UTC)
		os.Chtimes(filepath.Join(src, name), when, when)
		return b
	}
	sh := func(cmd string, args ...string) {
		t.Helper()
		if out, err := exec.Command(cmd, args...).CombinedOutput(); err != nil {
			t.Errorf("%s %v: %v %s", cmd, args, err, out)
		}
	}
	onDrive := func(name string) *item { // the one that isn't in the trash
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, f := range c.accounts["anna"] {
			if f.Name == name && !f.Trashed {
				return f
			}
		}
		return nil
	}
	arrives := func(name string, want []byte, folder string) {
		t.Helper()
		m.within(20*time.Second, name+" is on Drive", func() bool { return onDrive(name) != nil })
		if f := onDrive(name); f != nil {
			if !bytes.Equal(f.data, want) {
				t.Errorf("%s arrived with other content (%d bytes, want %d)", name, len(f.data), len(want))
			}
			if folder != "" && !f.in(folder) {
				t.Errorf("%s is in %v", name, f.Parents)
			}
		}
	}
	idle := func() {
		t.Helper()
		m.within(20*time.Second, "nothing is left to upload", func() bool {
			var st status
			m.call("GET", "/status", &st)
			left, _ := filepath.Glob(m.upDir + "/*")
			return st.Uploads.ToGo == 0 && len(st.Uploads.Failed) == 0 && len(left) == 0
		})
	}

	// A copy, on a connection that drops twice.
	big := random("film.mkv", 90<<20+123)
	c.mu.Lock()
	c.trouble = append(c.trouble, trouble{"session", 503, 2})
	c.mu.Unlock()
	sh("cp", "-p", src+"/film.mkv", in("Movies/film.mkv"))
	if st, err := os.Stat(in("Movies/film.mkv")); err != nil || st.Size() != int64(len(big)) || st.ModTime().Year() != 2020 {
		t.Errorf("right after copying: %v %v", st, err)
	}
	if got, err := os.ReadFile(in("Movies/film.mkv")); err != nil || !bytes.Equal(got, big) {
		t.Errorf("reading it before it's on Drive: %d bytes, %v", len(got), err)
	}
	arrives("film.mkv", big, "mov")
	idle()
	if got, err := os.ReadFile(in("Movies/film.mkv")); err != nil || !bytes.Equal(got, big) {
		t.Errorf("reading it from Drive: %d bytes, %v", len(got), err)
	}
	if got := m.ls("Movies"); got != "film.mkv|old.mkv" {
		t.Errorf("Movies: %s", got)
	}

	// A folder is moved in; an empty file and one with an accent are in it.
	one, two := random("Season/E\u0301 1.txt", 5000), random("Season/Extras/two.bin", 3<<20)
	random("Season/empty", 0)
	sh("mv", src+"/Season", in("Season"))
	arrives("\u00c9 1.txt", one, "")
	arrives("two.bin", two, "")
	arrives("empty", nil, "")
	idle()
	if got := m.ls("Season") + " " + m.ls("Season/Extras"); got != "empty|\u00c9 1.txt|Extras two.bin" && got != "Extras|empty|\u00c9 1.txt two.bin" {
		t.Errorf("Season: %s", got)
	}

	// Renamed and moved while it goes up; another is deleted, a third written to again.
	slow := func(n int) {
		c.mu.Lock()
		c.trouble = append(c.trouble, trouble{"slow", 1500, n})
		c.mu.Unlock()
	}
	sending := func(name string) {
		t.Helper()
		m.within(10*time.Second, name+" goes up", func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			for _, u := range c.uploads {
				if u.file.Name == name && int64(len(u.file.data)) == u.size {
					return true
				}
			}
			return false
		})
	}
	a := random("a.bin", 1<<20)
	slow(1)
	sh("cp", src+"/a.bin", in("a.bin"))
	sending("a.bin")
	if err := os.Rename(in("a.bin"), in("Movies/b.bin")); err != nil {
		t.Error(err)
	}
	arrives("b.bin", a, "mov")
	idle()
	random("c.bin", 2<<20)
	slow(1)
	sh("cp", src+"/c.bin", in("c.bin"))
	sending("c.bin")
	if err := os.Remove(in("c.bin")); err != nil {
		t.Error(err)
	}
	idle()
	m.within(5*time.Second, "a file deleted on its way isn't on Drive", func() bool { return onDrive("c.bin") == nil })
	if got := m.ls(""); got != ".metadata_never_index|Movies|Season" {
		t.Errorf("top: %s", got)
	}

	// A program saves by writing a new file over the last one.
	os.WriteFile(in("note.txt"), []byte("first"), 0o644)
	os.WriteFile(in("note.tmp"), []byte("second"), 0o644)
	if err := os.Rename(in("note.tmp"), in("note.txt")); err != nil {
		t.Error(err)
	}
	f, err := os.OpenFile(in("note.txt"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(" thoughts")
	f.Close()
	arrives("note.txt", []byte("second thoughts"), "")
	idle()

	// The engine is killed in the middle: the next one carries on.
	moved := random("moved.bin", 70<<20)
	c.mu.Lock()
	c.trouble = append(c.trouble, trouble{"session", 503, 1 << 30})
	c.mu.Unlock()
	sh("mv", src+"/moved.bin", in("Movies/moved.bin"))
	m.within(10*time.Second, "half of it is there", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, u := range c.uploads {
			if u.file.Name == "moved.bin" && len(u.file.data) > 0 {
				return true
			}
		}
		return false
	})
	m.cmd.Process.Kill()
	<-m.exited
	forceUnmount(m.mnt)
	c.mu.Lock()
	c.trouble = nil
	c.mu.Unlock()
	m.start()
	m.waitFor("mounted")
	arrives("moved.bin", moved, "mov")
	idle()

	// Drive is full: it says so, keeps the file, and Try Again sends it.
	d := random("d.bin", 1000)
	c.mu.Lock()
	c.trouble = []trouble{{"/upload", 403, 1}}
	c.mu.Unlock()
	sh("mv", src+"/d.bin", in("d.bin"))
	m.within(10*time.Second, "a refused upload is listed", func() bool {
		var st status
		m.call("GET", "/status", &st)
		return len(st.Uploads.Failed) == 1 && st.Uploads.Failed[0].Name == "d.bin"
	})
	if got, _ := os.ReadFile(in("d.bin")); !bytes.Equal(got, d) {
		t.Error("the refused file can't be read any more")
	}
	m.call("POST", "/uploads/retry", nil)
	arrives("d.bin", d, "")
	idle()

	// Pause holds an upload, also over a restart; Resume sends the rest.
	p := random("p.bin", 80<<20)
	if code, _ := m.call("POST", "/limit?mb=20", nil); code != 200 {
		t.Errorf("limit: %d", code)
	}
	item := func() uploadItem {
		var st status
		m.call("GET", "/status", &st)
		if len(st.Uploads.Items) != 1 {
			return uploadItem{}
		}
		return st.Uploads.Items[0]
	}
	sh("mv", src+"/p.bin", in("p.bin"))
	m.within(10*time.Second, "p.bin goes up", func() bool { return item().Sent > 10<<20 })
	m.call("POST", "/uploads/pause?id="+item().ID, nil)
	m.within(5*time.Second, "it is paused", func() bool { return item().State == "paused" })
	m.cmd.Process.Signal(syscall.SIGTERM)
	<-m.exited
	m.start()
	m.waitFor("mounted")
	time.Sleep(time.Second)
	if it := item(); it.State != "paused" || onDrive("p.bin") != nil {
		t.Errorf("paused, after a restart: %+v", it)
	}
	m.call("POST", "/uploads/resume", nil)
	arrives("p.bin", p, "")
	idle()

	// Stop leaves the file on this Mac.
	e := random("e.bin", 1000)
	slow(1)
	sh("mv", src+"/e.bin", in("e.bin"))
	sending("e.bin")
	m.call("POST", "/uploads/stop", nil)
	kept, _ := filepath.Glob(m.upDir + "/Stopped/*/e.bin")
	if len(kept) != 1 {
		t.Fatalf("kept: %v", kept)
	}
	if got, _ := os.ReadFile(kept[0]); !bytes.Equal(got, e) {
		t.Error("the stopped file isn't whole")
	}
	m.within(5*time.Second, "a stopped file isn't on Drive", func() bool { return onDrive("e.bin") == nil })
}

func TestEngineWaitsForSignIn(t *testing.T) {
	c := newCloud()
	c.revoked["anna"] = true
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
