package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// Node is a file or folder in the Drive tree.
type Node struct {
	ID       string
	Name     string
	IsDir    bool
	Size     int64
	MTime    time.Time
	Acct     string // account the node belongs to (key into the Tree's backends)
	Shortcut bool   // a shortcut to a folder: ID is the target, so it can't be renamed or moved
}

// Drive talks to the Google Drive v3 REST API.
type Drive struct {
	client  *http.Client
	apiBase string

	rootMu sync.Mutex
	rootID string // real ID of My Drive's root ("root" is only an alias)
}

var (
	errRateLimit = errors.New("drive: rate limited")
	errNotFound  = errors.New("not found")
)

type httpError struct {
	code int
	body string
}

func (e *httpError) Error() string { return fmt.Sprintf("drive: HTTP %d: %s", e.code, e.body) }

// fatal errors are not worth retrying.
func isFatal(err error) bool {
	var he *httpError
	if errors.As(err, &he) {
		return he.code == 400 || he.code == 401 || he.code == 404 || he.code == 416 ||
			(he.code == 403 && !strings.Contains(he.body, "rateLimit"))
	}
	var re *oauth2.RetrieveError
	return errors.As(err, &re) // bad/expired refresh token: retrying won't help
}

func classify(code int, body []byte) error {
	b := string(body)
	if code == 429 || (code == 403 && (strings.Contains(b, "rateLimitExceeded") || strings.Contains(b, "userRateLimitExceeded"))) {
		return errRateLimit
	}
	if len(b) > 300 {
		b = b[:300]
	}
	return &httpError{code: code, body: strings.TrimSpace(b)}
}

// newTransport returns an HTTP/1.1 transport. HTTP/2 multiplexes every request
// onto ONE connection, so a single slow Google front-end would throttle all
// parallel downloads; with HTTP/1.1 each worker gets its own connection.
func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
}

// Scopes: full Drive access lets the engine rename, move, create folders and
// trash. An account signed in read-only gets 403 insufficientPermissions on
// those calls, which the filesystem reports as "permission denied".
const (
	scopeReadOnly = "https://www.googleapis.com/auth/drive.readonly"
	scopeFull     = "https://www.googleapis.com/auth/drive"
)

// NewDrive builds an authenticated client from an OAuth client and refresh token.
func NewDrive(clientID, clientSecret, refreshToken string) *Drive {
	oc := &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:   "https://accounts.google.com/o/oauth2/v2/auth",
			TokenURL:  "https://oauth2.googleapis.com/token",
			AuthStyle: oauth2.AuthStyleInParams,
		},
		// The refresh token carries whatever the user granted; scopes here are informational.
		Scopes: []string{scopeReadOnly},
	}
	base := &http.Client{Transport: newTransport()}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, base)
	ts := oc.TokenSource(ctx, &oauth2.Token{RefreshToken: refreshToken})
	return &Drive{client: oauth2.NewClient(ctx, ts), apiBase: "https://www.googleapis.com"}
}

// ---- API calls ------------------------------------------------------------

func (d *Drive) getJSON(ctx context.Context, u string, out any) error {
	var last error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 {
			backoff(attempt, last)
		}
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		resp, err := d.client.Do(req)
		if err != nil {
			last = err
			if isFatal(err) {
				return err
			}
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			last = err
			continue
		}
		if resp.StatusCode != 200 {
			last = classify(resp.StatusCode, body)
			if isFatal(last) {
				return last
			}
			continue
		}
		return json.Unmarshal(body, out)
	}
	return last
}

func backoff(attempt int, err error) {
	base := 200 * time.Millisecond
	if errors.Is(err, errRateLimit) {
		base = time.Second
	}
	d := base * time.Duration(1<<min(attempt-1, 5))
	time.Sleep(d + time.Duration(rand.Int63n(int64(d/2)+1)))
}

type apiFile struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	MimeType        string    `json:"mimeType"`
	Size            string    `json:"size"`
	ModifiedTime    time.Time `json:"modifiedTime"`
	ShortcutDetails *struct {
		TargetID       string `json:"targetId"`
		TargetMimeType string `json:"targetMimeType"`
	} `json:"shortcutDetails"`
}

const folderMime = "application/vnd.google-apps.folder"

// safeFileName makes a Drive name usable as a file name.
func safeFileName(s string) string {
	s = strings.ReplaceAll(s, "/", "／")
	if s == "" || s == "." || s == ".." {
		return ""
	}
	return s
}

func toNode(f apiFile) *Node {
	n := &Node{ID: f.ID, Name: safeFileName(f.Name), MTime: f.ModifiedTime}
	switch {
	case f.MimeType == folderMime:
		n.IsDir = true
	case f.MimeType == "application/vnd.google-apps.shortcut":
		if f.ShortcutDetails == nil || f.ShortcutDetails.TargetMimeType != folderMime {
			return nil // file shortcuts: skipped (size unknown without an extra call)
		}
		n.ID, n.IsDir, n.Shortcut = f.ShortcutDetails.TargetID, true, true
	case strings.HasPrefix(f.MimeType, "application/vnd.google-apps."):
		return nil // Google Docs/Sheets/etc. can't be streamed
	default:
		n.Size, _ = strconv.ParseInt(f.Size, 10, 64)
	}
	if n.Name == "" {
		return nil
	}
	return n
}

// dedupe renames duplicates: Drive allows them, a filesystem doesn't.
func dedupe(nodes []*Node) {
	seen := map[string]int{}
	for _, n := range nodes {
		seen[n.Name]++
		if c := seen[n.Name]; c > 1 {
			ext := ""
			if i := strings.LastIndex(n.Name, "."); i > 0 && !n.IsDir {
				ext = n.Name[i:]
				n.Name = n.Name[:i]
			}
			n.Name = fmt.Sprintf("%s (%d)%s", n.Name, c, ext)
		}
	}
}

// List returns the children of any folder: My Drive ("root"), a Shared Drive
// root (its drive ID), or any folder ID, including folders shared with you.
func (d *Drive) List(ctx context.Context, folderID string) ([]*Node, error) {
	var out []*Node
	token := ""
	for {
		v := url.Values{}
		v.Set("q", fmt.Sprintf("'%s' in parents and trashed=false", folderID))
		v.Set("fields", "nextPageToken,files(id,name,mimeType,size,modifiedTime,shortcutDetails)")
		v.Set("pageSize", "1000")
		v.Set("supportsAllDrives", "true")
		v.Set("includeItemsFromAllDrives", "true")
		v.Set("corpora", "allDrives")
		if token != "" {
			v.Set("pageToken", token)
		}
		var res struct {
			NextPageToken string    `json:"nextPageToken"`
			Files         []apiFile `json:"files"`
		}
		if err := d.getJSON(ctx, d.apiBase+"/drive/v3/files?"+v.Encode(), &res); err != nil {
			return nil, err
		}
		for _, f := range res.Files {
			if n := toNode(f); n != nil {
				out = append(out, n)
			}
		}
		if res.NextPageToken == "" {
			break
		}
		token = res.NextPageToken
	}
	dedupe(out)
	return out, nil
}

// Range starts a download of bytes [off, off+n) of a file.
func (d *Drive) Range(ctx context.Context, id string, off, n int64) (*http.Response, error) {
	u := d.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "?alt=media&supportsAllDrives=true"
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 206 || (resp.StatusCode == 200 && off == 0) {
		return resp, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	return nil, classify(resp.StatusCode, body)
}

// ---- writes -------------------------------------------------------------------

// send makes a JSON request that changes something. Rate limits are always
// retried (Google rejected the request, nothing happened); other server errors
// only when the call is idempotent, so a retried "create folder" can't make two.
func (d *Drive) send(ctx context.Context, method, u string, in any, out any, idempotent bool) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	var last error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 {
			backoff(attempt, last)
		}
		req, _ := http.NewRequestWithContext(ctx, method, u, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		resp, err := d.client.Do(req)
		if err != nil {
			if !idempotent || isFatal(err) {
				return err
			}
			last = err
			continue
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			if !idempotent {
				return err
			}
			last = err
			continue
		}
		if resp.StatusCode/100 != 2 {
			last = classify(resp.StatusCode, b)
			if isFatal(last) || (!idempotent && !errors.Is(last, errRateLimit)) {
				return last
			}
			continue
		}
		if out != nil {
			return json.Unmarshal(b, out)
		}
		return nil
	}
	return last
}

// realID turns the "root" alias into My Drive's real folder ID (needed for
// removeParents, which must name the parent exactly).
func (d *Drive) realID(ctx context.Context, id string) (string, error) {
	if id != "root" {
		return id, nil
	}
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	if d.rootID != "" {
		return d.rootID, nil
	}
	var f apiFile
	if err := d.getJSON(ctx, d.apiBase+"/drive/v3/files/root?fields=id", &f); err != nil {
		return "", err
	}
	d.rootID = f.ID
	return f.ID, nil
}

const nodeFields = "id,name,mimeType,size,modifiedTime,shortcutDetails"

// driveName undoes safeFileName: Finder can't show "/", Drive names can hold it.
func driveName(s string) string { return strings.ReplaceAll(s, "／", "/") }

// Get returns one file or folder's metadata.
func (d *Drive) Get(ctx context.Context, id string) (*Node, error) {
	var f apiFile
	u := d.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "?supportsAllDrives=true&fields=" + nodeFields
	if err := d.getJSON(ctx, u, &f); err != nil {
		return nil, err
	}
	n := toNode(f)
	if n == nil {
		return nil, errNotFound
	}
	return n, nil
}

// Mkdir creates a folder inside parentID (a folder, "root", or a shared drive ID).
func (d *Drive) Mkdir(ctx context.Context, parentID, name string) (*Node, error) {
	parentID, err := d.realID(ctx, parentID)
	if err != nil {
		return nil, err
	}
	var f apiFile
	u := d.apiBase + "/drive/v3/files?supportsAllDrives=true&fields=" + nodeFields
	in := map[string]any{"name": driveName(name), "mimeType": folderMime, "parents": []string{parentID}}
	if err := d.send(ctx, "POST", u, in, &f, false); err != nil {
		return nil, err
	}
	n := toNode(f)
	if n == nil {
		return nil, fmt.Errorf("drive: unexpected reply creating %q", name)
	}
	return n, nil
}

// Move renames id and/or moves it from oldParent to newParent. Works inside
// and between My Drive and shared drives (Google decides what's allowed).
func (d *Drive) Move(ctx context.Context, id, oldParent, newParent, name string) (*Node, error) {
	v := url.Values{}
	v.Set("supportsAllDrives", "true")
	v.Set("fields", nodeFields)
	if oldParent != newParent {
		op, err := d.realID(ctx, oldParent)
		if err != nil {
			return nil, err
		}
		np, err := d.realID(ctx, newParent)
		if err != nil {
			return nil, err
		}
		v.Set("addParents", np)
		v.Set("removeParents", op)
	}
	var f apiFile
	u := d.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "?" + v.Encode()
	if err := d.send(ctx, "PATCH", u, map[string]any{"name": driveName(name)}, &f, true); err != nil {
		return nil, err
	}
	n := toNode(f)
	if n == nil {
		return nil, fmt.Errorf("drive: unexpected reply moving %q", name)
	}
	return n, nil
}

// Trash moves a file or folder to Drive's trash (recoverable for 30 days).
func (d *Drive) Trash(ctx context.Context, id string) error {
	u := d.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "?supportsAllDrives=true&fields=id"
	return d.send(ctx, "PATCH", u, map[string]any{"trashed": true}, nil, true)
}
