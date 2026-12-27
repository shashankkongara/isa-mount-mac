package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testControl(t *testing.T) *control {
	m := newMem([3]string{"s", "D1", "Shows/"}, [3]string{"e", "s", "E/01.mkv"}, [3]string{"f", "D1", "film.mkv"})
	m.nodes["e"].Name = "E／01.mkv"
	b := map[string]*Backend{"a": {Lister: m, W: m, CanWrite: true}}
	e, _, _ := newTestEngine(t, 1<<20, 1<<20)
	c := newControl(newAccountHealth([]Account{{ID: "a", Email: "a@x"}}))
	c.keeps = NewKeeps(t.TempDir(), func(string) keepDrive { return nil }, c.down)
	tree := NewTree(b, []Mount{{Name: "Team", ID: "D1", Account: "a"}, {Name: "B", ID: "D1", Account: "b"}}, time.Hour)
	c.drive.Store(&running{e: e, t: tree, up: NewUploads(t.TempDir(), nil, tree),
		u: NewUnzipper(func(string) zipDrive { return nil }, nil)})
	return c
}

func TestControlOnlyAnswersThisMac(t *testing.T) {
	t.Parallel()
	h := testControl(t).handler()
	app := map[string]string{"X-ISA-Mount": "1"}
	for _, c := range []struct {
		method, url string
		hdr         map[string]string
		code        int
	}{
		{"GET", "/status", nil, 200},
		{"GET", "/status", map[string]string{"Origin": "https://evil.example"}, 403},
		{"GET", "/status", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"GET", "/status", map[string]string{"Host": "evil.example"}, 403}, // DNS rebinding
		{"GET", "/jobs", map[string]string{"Host": "evil.example:5574"}, 403},
		{"GET", "/refresh", nil, 403},
		{"GET", "/refresh", app, 403},
		{"POST", "/refresh", nil, 403},
		{"POST", "/refresh", app, 200},
		{"POST", "/unzip?account=x&id=y&parent=z", nil, 403},
		{"POST", "/unzip?account=x&id=y&parent=z", map[string]string{"X-ISA-Mount": "1", "Origin": "https://evil.example"}, 403},
		{"POST", "/unzip?account=x&id=y&parent=z", app, 400}, // allowed, but no such account
		{"POST", "/jobs/cancel?id=nope", app, 404},
		{"POST", "/keeps/add?account=x&id=y", nil, 403},
		{"POST", "/keeps/add?account=x&id=y", app, 400},
		{"POST", "/keeps/remove?id=nope", app, 200},
		{"GET", "/limit?mb=5", app, 403},
		{"POST", "/limit?mb=x", app, 400},
		{"POST", "/limit?mb=5", app, 200},
	} {
		r := httptest.NewRequest(c.method, c.url, nil)
		r.Host = "127.0.0.1:5574"
		for k, v := range c.hdr {
			if k == "Host" {
				r.Host = v
			}
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code {
			t.Errorf("%s %s %v: %d, want %d", c.method, c.url, c.hdr, w.Code, c.code)
		}
	}
}

func get(t *testing.T, c *control, url string, out any) int {
	t.Helper()
	r := httptest.NewRequest("GET", url, nil)
	r.Host = "127.0.0.1:5574"
	w := httptest.NewRecorder()
	c.handler().ServeHTTP(w, r)
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v in %s", url, err, w.Body)
		}
	}
	return w.Code
}

func TestLocate(t *testing.T) {
	t.Parallel()
	c := testControl(t)
	var got struct{ Path string }
	if code := get(t, c, "/locate?account=a&ids=D1,s,e", &got); code != 200 || got.Path != "/Team/Shows/E／01.mkv" {
		t.Errorf("%d %q", code, got.Path)
	}
	var in map[string]string
	if code := get(t, c, "/locate/in?account=a&ids=D1,s", &in); code != 200 || in["e"] != "/Team/Shows/E／01.mkv" || len(in) != 1 {
		t.Errorf("%d %v", code, in)
	}
	if code := get(t, c, "/locate?account=a&ids=D1,nope", &got); code != 404 {
		t.Errorf("missing file: %d", code)
	}
	if code := get(t, c, "/locate?account=c&ids=D1,s", &got); code != 404 {
		t.Errorf("item of another account: %d", code)
	}
}

func TestStatusBeforeTheDriveIsUp(t *testing.T) {
	t.Parallel()
	c := newControl(newAccountHealth([]Account{{ID: "a", Email: "a@x"}}))
	c.state.Store("waiting")
	var st status
	if code := get(t, c, "/status", &st); code != 200 || st.State != "waiting" || len(st.Accounts) != 1 {
		t.Errorf("%d %+v", code, st)
	}
	if code := get(t, c, "/jobs", nil); code != 503 {
		t.Errorf("/jobs before the drive is up: %d", code)
	}
	if strings.Contains(version, " ") {
		t.Errorf("version %q", version)
	}
}
