package main

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// cloud is a small Google Drive, one per sign-in, kept in memory. The mounted
// drive is tested on it, and so is the Mac app (see TestStandIn).
type cloud struct {
	mu       sync.Mutex
	accounts map[string]map[string]*item // by refresh token, then by ID
	uploads  map[string]*uploading
	next     int
	tokenErr int // HTTP status the sign-in server answers with instead of a token
	revoked  map[string]bool
	trouble  []trouble
}

type item struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Mime    string    `json:"mimeType"`
	Size    int64     `json:"size,string"`
	MD5     string    `json:"md5Checksum,omitempty"`
	Changed time.Time `json:"modifiedTime"`
	Created time.Time `json:"createdTime"`
	Parents []string  `json:"parents,omitempty"`
	Trashed bool      `json:"trashed"`
	Starred bool      `json:"starred"`

	data []byte // uploaded content; other files hold the test pattern
}

func (f *item) in(folder string) bool { return len(f.Parents) > 0 && f.Parents[0] == folder }

type uploading struct {
	acct string
	file *item
	size int64
}

// trouble makes requests whose path contains part fail.
type trouble struct {
	part  string
	code  int
	times int
}

func newCloud() *cloud {
	return &cloud{accounts: map[string]map[string]*item{}, uploads: map[string]*uploading{}, revoked: map[string]bool{}}
}

func (c *cloud) add(acct, id, parent, name, mime string, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accounts[acct] == nil {
		c.accounts[acct] = map[string]*item{"root-" + acct: {ID: "root-" + acct, Name: "My Drive", Mime: folderMime}}
	}
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC).Add(time.Duration(c.next) * time.Hour)
	f := c.make(acct, name, mime, parent)
	delete(c.accounts[acct], f.ID)
	f.ID, f.Size, f.Changed, f.Created = id, size, when, when
	c.accounts[acct][id] = f
}

// make adds a file or folder. c.mu held.
func (c *cloud) make(acct, name, mime, parent string) *item {
	c.next++
	now := time.Now().UTC().Truncate(time.Second)
	f := &item{ID: "new" + strconv.Itoa(c.next), Name: name, Mime: mime, Parents: []string{c.real(acct, parent)}, Changed: now, Created: now}
	c.accounts[acct][f.ID] = f
	return f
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

// matches handles the few queries the engine and the app make.
func (c *cloud) matches(acct, q string, f *item) bool {
	if f.ID == "root-"+acct || f.Trashed != strings.Contains(q, "trashed = true") {
		return false
	}
	if rest, ok := strings.CutPrefix(q, "'"); ok {
		folder, _, _ := strings.Cut(rest, "'")
		if !f.in(c.real(acct, folder)) {
			return false
		}
	}
	if rest, ok := strings.CutPrefix(q, "name contains '"); ok {
		text, _, _ := strings.Cut(rest, "'")
		if !strings.Contains(strings.ToLower(f.Name), strings.ToLower(text)) {
			return false
		}
	}
	return !(strings.Contains(q, "mimeType != '"+folderMime+"'") && f.Mime == folderMime) &&
		!(strings.Contains(q, "mimeType = '"+folderMime+"' and") && f.Mime != folderMime) &&
		!(strings.Contains(q, "starred = true") && !f.Starred) && !strings.Contains(q, "sharedWithMe")
}

func (c *cloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	q := r.URL.Query()
	if r.URL.Path == "/trouble" { // for the app's tests
		code, _ := strconv.Atoi(q.Get("code"))
		times, _ := strconv.Atoi(q.Get("times"))
		c.trouble = append(c.trouble, trouble{q.Get("path"), code, times})
		return
	}
	if strings.HasPrefix(r.URL.Path, "/session/") {
		c.receive(w, r)
		return
	}
	for i := range c.trouble {
		if t := &c.trouble[i]; t.times > 0 && strings.Contains(r.URL.Path, t.part) {
			t.times--
			refuse(w, t.code, "backendError")
			return
		}
	}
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
	switch r.URL.Path {
	case "/drive/v3/about":
		fmt.Fprintf(w, `{"user":{"emailAddress":"%s@example.com"}}`, acct)
		return
	case "/drive/v3/drives":
		w.Write([]byte(`{"drives":[]}`))
		return
	case "/drive/v3/files":
		if r.Method == "POST" {
			var in struct {
				Name, MimeType string
				Parents        []string
			}
			json.NewDecoder(r.Body).Decode(&in)
			json.NewEncoder(w).Encode(c.make(acct, in.Name, in.MimeType, in.Parents[0]))
			return
		}
		out := []*item{}
		for _, f := range files {
			if c.matches(acct, q.Get("q"), f) {
				out = append(out, f)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"files": out})
		return
	case "/upload/drive/v3/files":
		var in struct {
			Name    string
			Parents []string
		}
		json.NewDecoder(r.Body).Decode(&in)
		size, _ := strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64)
		f := c.make(acct, in.Name, "application/octet-stream", in.Parents[0])
		delete(files, f.ID) // not there until all of it has arrived
		c.uploads[f.ID] = &uploading{acct: acct, file: f, size: size}
		w.Header().Set("Location", "http://"+r.Host+"/session/"+f.ID)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/drive/v3/files/")
	id, copying := strings.CutSuffix(id, "/copy")
	f := files[c.real(acct, id)]
	if f == nil {
		refuse(w, 404, "notFound")
		return
	}
	var in struct {
		Name             *string
		Trashed, Starred *bool
		Parents          []string
	}
	if r.Method != "GET" {
		json.NewDecoder(r.Body).Decode(&in)
	}
	switch {
	case copying:
		in.Parents = append(in.Parents, f.Parents[0])
		n := c.make(acct, *in.Name, f.Mime, in.Parents[0])
		n.Size, n.data = f.Size, f.data
		f = n
	case r.Method == "PATCH":
		if in.Name != nil {
			f.Name = *in.Name
		}
		if in.Trashed != nil {
			f.Trashed = *in.Trashed
		}
		if in.Starred != nil {
			f.Starred = *in.Starred
		}
		if p := q.Get("addParents"); p != "" {
			if !f.in(q.Get("removeParents")) {
				refuse(w, 400, "parentNotAParent")
				return
			}
			f.Parents = []string{p}
		}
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
		if f.data != nil {
			copy(buf, f.data[a:])
		} else {
			fill(buf, a)
		}
		c.mu.Unlock() // downloads run side by side
		w.Write(buf)
		c.mu.Lock()
		return
	}
	json.NewEncoder(w).Encode(f)
}

// receive takes a piece of an upload. When there is trouble for "session", Google
// keeps only half of the piece and the answer gets lost. Trouble for "slow" makes
// every answer that many milliseconds late.
func (c *cloud) receive(w http.ResponseWriter, r *http.Request) {
	u := c.uploads[strings.TrimPrefix(r.URL.Path, "/session/")]
	if u == nil {
		refuse(w, 404, "notFound")
		return
	}
	c.mu.Unlock()
	body, err := io.ReadAll(r.Body)
	c.mu.Lock()
	if err != nil {
		return
	}
	if cr := r.Header.Get("Content-Range"); !strings.HasPrefix(cr, "bytes */") {
		var a, b, size int64
		fmt.Sscanf(cr, "bytes %d-%d/%d", &a, &b, &size)
		if a != int64(len(u.file.data)) || b-a+1 != int64(len(body)) || size != u.size {
			refuse(w, 400, "badContentRange")
			return
		}
		for i := range c.trouble {
			if t := &c.trouble[i]; t.times > 0 && t.part == "session" {
				t.times--
				u.file.data = append(u.file.data, body[:len(body)/2]...)
				refuse(w, t.code, "backendError")
				return
			}
		}
		u.file.data = append(u.file.data, body...)
		if int64(len(u.file.data)) == u.size { // there from now on, also if nobody hears the answer
			u.file.Size, u.file.MD5 = u.size, checksum(u.file.data)
			c.accounts[u.acct][u.file.ID] = u.file
		}
		for i := range c.trouble {
			if t := &c.trouble[i]; t.times > 0 && t.part == "slow" {
				t.times--
				c.mu.Unlock()
				time.Sleep(time.Duration(t.code) * time.Millisecond)
				c.mu.Lock()
				break
			}
		}
	}
	if got := int64(len(u.file.data)); got < u.size {
		if got > 0 {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", got-1))
		}
		w.WriteHeader(308)
		return
	}
	u.file.Size = u.size
	c.accounts[u.acct][u.file.ID] = u.file
	json.NewEncoder(w).Encode(u.file)
}

func checksum(b []byte) string {
	h := md5.Sum(b)
	return hex.EncodeToString(h[:])
}

const video = "video/x-matroska"

// TestStandIn is not a test: with ISAMOUNT_STAND_IN=127.0.0.1:9000 it plays Google
// Drive at that address until it is stopped, to try the Mac app without an account.
func TestStandIn(t *testing.T) {
	addr := os.Getenv("ISAMOUNT_STAND_IN")
	if addr == "" {
		t.Skip("only on request")
	}
	c := newCloud()
	c.add("anna", "films", "root", "Films", folderMime, 0)
	c.add("anna", "seen", "root", "Seen", folderMime, 0)
	c.add("anna", "notes", "root", "Shooting notes", "application/vnd.google-apps.document", 0)
	for i, name := range []string{"Ame\u0301lie (2001).mkv", "Heat (1995).mkv", "Heat (1995).mkv", "Paprika (2006).mkv",
		"Playtime (1967).mkv", "Ran (1985).mkv", "Stalker (1979).mkv", "The Red Shoes (1948).mkv"} {
		c.add("anna", "film"+strconv.Itoa(i), "films", name, video, int64(i+1)*40<<20+int64(i))
	}
	c.add("ben", "clip", "root", "Holiday 2026.mp4", "video/mp4", 30<<20)
	t.Fatal(http.ListenAndServe(addr, c))
}

type signedIn string

func (a signedIn) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(a))
	return http.DefaultTransport.RoundTrip(r)
}

// testDrive is a Drive for one of the cloud's accounts.
func testDrive(srv *httptest.Server, acct string) *Drive {
	return &Drive{client: &http.Client{Transport: signedIn(acct)}, apiBase: srv.URL}
}
