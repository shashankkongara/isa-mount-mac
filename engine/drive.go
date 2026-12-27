package main

import (
	"bytes"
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
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/text/unicode/norm"
)

// Node is a file or folder in the Drive tree.
type Node struct {
	ID       string
	Name     string
	IsDir    bool
	Size     int64
	MTime    time.Time
	Created  time.Time
	MD5      string // of the content; empty for folders
	Acct     string // account the node belongs to (key into the Tree's backends)
	Shortcut bool   // a shortcut to a folder: ID is the target, so it can't be renamed or moved

	local *Upload // set while the file is only on this Mac, on its way to Drive
}

// version changes when a file's content is replaced, but not when it is renamed or moved.
func (n *Node) version() string {
	if n.MD5 != "" {
		return n.MD5
	}
	return fmt.Sprintf("%d-%d", n.Size, n.MTime.Unix())
}

// Google's addresses. Variables so that a test build can point at a stand-in:
// -ldflags "-X main.googleAPI=http://127.0.0.1:9000 -X main.googleToken=…"
var (
	googleAPI   = "https://www.googleapis.com"
	googleToken = "https://oauth2.googleapis.com/token"
)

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
	errChanged   = errors.New("the file was replaced on Google Drive")
)

type httpError struct {
	code   int
	reason string // Google's word for it, such as "downloadQuotaExceeded"
	msg    string
}

func (e *httpError) Error() string {
	if e.reason == "" {
		return fmt.Sprintf("drive: HTTP %d: %s", e.code, e.msg)
	}
	return fmt.Sprintf("drive: HTTP %d %s: %s", e.code, e.reason, e.msg)
}

// signInOver: Google no longer accepts this account's sign-in.
func signInOver(err error) bool {
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) {
		return false
	}
	switch re.ErrorCode {
	case "invalid_grant", "invalid_client", "unauthorized_client":
		return true
	}
	return re.Response != nil && (re.Response.StatusCode == 400 || re.Response.StatusCode == 401)
}

// fatal errors are not worth retrying.
func isFatal(err error) bool {
	var he *httpError
	if errors.As(err, &he) {
		return he.code == 400 || he.code == 401 || he.code == 403 || he.code == 404 || he.code == 416
	}
	var ce *cacheError
	return errors.As(err, &ce) || errors.Is(err, errChanged) || signInOver(err)
}

// classify turns a refusal from Google into an error.
func classify(code int, body []byte) error {
	var g struct {
		Error struct {
			Message string
			Errors  []struct{ Reason string }
		}
	}
	e := &httpError{code: code}
	if json.Unmarshal(body, &g) == nil && g.Error.Message != "" {
		e.msg = g.Error.Message
		if len(g.Error.Errors) > 0 {
			e.reason = g.Error.Errors[0].Reason
		}
	} else {
		e.msg = strings.TrimSpace(string(body))
	}
	if len(e.msg) > 300 {
		e.msg = strings.ToValidUTF8(e.msg[:300], "")
	}
	if code == 429 || (code == 403 && (e.reason == "rateLimitExceeded" || e.reason == "userRateLimitExceeded")) {
		return errRateLimit
	}
	return e
}

// friendlyError says what went wrong in words for the person watching.
func friendlyError(err error) string {
	var he *httpError
	errors.As(err, &he)
	switch {
	case signInOver(err):
		return "the Google sign-in has expired. Sign in again."
	case errors.Is(err, syscall.ENOSPC):
		return "this Mac's disk is full."
	case errors.Is(err, errChanged):
		return "it was replaced on Google Drive. Open it again."
	case errors.Is(err, errRateLimit):
		return "Google is limiting requests right now. Try again in a minute."
	case errors.Is(err, errNotFound):
		return "ISA Mount can't open this kind of file."
	case he == nil:
		return "couldn't reach Google Drive (" + err.Error() + ")."
	}
	switch he.reason {
	case "downloadQuotaExceeded":
		return "Google has paused downloads of this file for now (too many downloads in a day). Try again later, or make a copy of it on Drive."
	case "cannotDownloadFile":
		return "its owner doesn't allow downloading it."
	case "cannotDownloadAbusiveFile":
		return "Google has flagged this file as harmful and won't serve it."
	}
	switch he.code {
	case 404:
		return "it's no longer on Google Drive, or this account can't open it any more."
	case 403:
		return "Google refused: " + he.msg
	}
	return "Google Drive had a problem (" + strconv.Itoa(he.code) + ")."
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
		ReadBufferSize:        64 << 10,
		WriteBufferSize:       64 << 10,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
}

// NewDrive builds an authenticated client from an OAuth client and refresh token.
// report hears whether Google accepts the account's sign-in (nil: it does).
func NewDrive(clientID, clientSecret, refreshToken string, report func(error)) *Drive {
	base := newTransport()
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Transport: base, Timeout: 30 * time.Second})
	oc := &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		// The refresh token carries whatever scopes the user granted.
		Endpoint: oauth2.Endpoint{TokenURL: googleToken, AuthStyle: oauth2.AuthStyleInParams},
	}
	a := &authTransport{base: base, report: report, fresh: func() oauth2.TokenSource {
		return oc.TokenSource(ctx, &oauth2.Token{RefreshToken: refreshToken})
	}}
	a.src = a.fresh()
	return &Drive{client: &http.Client{Transport: a}, apiBase: googleAPI}
}

// authTransport adds the access token to every request, and gets a new one when
// Google turns down a token that should still have been valid.
type authTransport struct {
	base   *http.Transport
	fresh  func() oauth2.TokenSource
	report func(error)

	mu    sync.Mutex
	src   oauth2.TokenSource
	token string
}

func (a *authTransport) CloseIdleConnections() { a.base.CloseIdleConnections() }

func (a *authTransport) access() (string, error) {
	a.mu.Lock()
	src := a.src
	a.mu.Unlock()
	t, err := src.Token() // one request at a time; the others wait for its result
	if a.report != nil && (err == nil || signInOver(err)) {
		a.report(err)
	}
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	a.token = t.AccessToken
	a.mu.Unlock()
	return t.AccessToken, nil
}

// reject drops an access token Google didn't accept.
func (a *authTransport) reject(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token == token {
		a.src, a.token = a.fresh(), ""
	}
}

func (a *authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		token, err := a.access()
		if err != nil {
			if r.Body != nil {
				r.Body.Close()
			}
			return nil, err
		}
		q := r.Clone(r.Context())
		q.Header.Set("Authorization", "Bearer "+token)
		if attempt > 0 && r.GetBody != nil {
			if q.Body, err = r.GetBody(); err != nil {
				return nil, err
			}
		}
		resp, err := a.base.RoundTrip(q)
		if err != nil || resp.StatusCode != 401 || attempt > 0 || (r.Body != nil && r.GetBody == nil) {
			return resp, err
		}
		resp.Body.Close()
		a.reject(token)
	}
}

// ---- API calls ------------------------------------------------------------

func (d *Drive) getJSON(ctx context.Context, u string, out any) error {
	var last error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 && backoffCtx(ctx, attempt, last) != nil {
			return last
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

// backoffCtx waits before the next attempt: longer each time, and longer still
// when Google asked us to slow down. It returns early when ctx ends.
func backoffCtx(ctx context.Context, attempt int, err error) error {
	base := 200 * time.Millisecond
	if errors.Is(err, errRateLimit) {
		base = time.Second
	}
	d := base * time.Duration(1<<min(attempt-1, 5))
	t := time.NewTimer(d + time.Duration(rand.Int63n(int64(d/2)+1)))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type apiFile struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	MimeType        string    `json:"mimeType"`
	Size            string    `json:"size"`
	ModifiedTime    time.Time `json:"modifiedTime"`
	CreatedTime     time.Time `json:"createdTime"`
	MD5             string    `json:"md5Checksum"`
	ShortcutDetails *struct {
		TargetID       string `json:"targetId"`
		TargetMimeType string `json:"targetMimeType"`
	} `json:"shortcutDetails"`
}

const folderMime = "application/vnd.google-apps.folder"

// safeFileName makes a Drive name usable as a file name. Accented letters are
// put in their composed form (NFC): names in the other form, common in files
// uploaded from a Mac, can't be opened through FUSE-T.
func safeFileName(s string) string {
	s = norm.NFC.String(strings.ToValidUTF8(s, "\uFFFD"))
	s = strings.NewReplacer("/", "／", "\x00", "").Replace(s)
	if s == "" || s == "." || s == ".." {
		return ""
	}
	if len(s) > maxNameBytes { // longer than a file system allows: shorten it, keeping the extension
		ext := path.Ext(s)
		if len(ext) > 12 {
			ext = ""
		}
		s = strings.ToValidUTF8(s[:maxNameBytes-len(ext)-len("…")], "") + "…" + ext
	}
	return s
}

const maxNameBytes = 255

func toNode(f apiFile) *Node {
	n := &Node{ID: f.ID, Name: safeFileName(f.Name), MTime: f.ModifiedTime, Created: f.CreatedTime, MD5: f.MD5}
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

// dedupe renames duplicates: Drive allows them, a filesystem doesn't. The oldest
// file keeps the plain name, whatever order Google lists them in, so a path
// always means the same file.
func dedupe(nodes []*Node) {
	taken := map[string]bool{}
	twins := map[string][]*Node{}
	for _, n := range nodes {
		taken[n.Name] = true
		twins[n.Name] = append(twins[n.Name], n)
	}
	var clashes []string
	for name, ns := range twins {
		if len(ns) > 1 {
			clashes = append(clashes, name)
		}
	}
	sort.Strings(clashes)
	for _, name := range clashes {
		ns := twins[name]
		sort.SliceStable(ns, func(i, j int) bool {
			if !ns[i].Created.Equal(ns[j].Created) {
				return ns[i].Created.Before(ns[j].Created)
			}
			return ns[i].ID < ns[j].ID
		})
		for _, n := range ns[1:] {
			stem, ext := name, ""
			if i := strings.LastIndex(name, "."); i > 0 && !n.IsDir {
				stem, ext = name[:i], name[i:]
			}
			for c := 2; taken[n.Name]; c++ {
				n.Name = fmt.Sprintf("%s (%d)%s", stem, c, ext)
			}
			taken[n.Name] = true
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
		v.Set("fields", "nextPageToken,files("+nodeFields+")")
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
	return out, nil
}

// Contents returns the IDs of everything in a folder, also what List leaves out
// (Google Docs, shortcuts to files). The first page is enough to tell whether a
// folder is empty.
func (d *Drive) Contents(ctx context.Context, folderID string) ([]string, error) {
	v := url.Values{}
	v.Set("q", fmt.Sprintf("'%s' in parents and trashed=false", folderID))
	v.Set("fields", "files(id)")
	v.Set("pageSize", "1000")
	v.Set("supportsAllDrives", "true")
	v.Set("includeItemsFromAllDrives", "true")
	v.Set("corpora", "allDrives")
	var res struct {
		Files []apiFile `json:"files"`
	}
	if err := d.getJSON(ctx, d.apiBase+"/drive/v3/files?"+v.Encode(), &res); err != nil {
		return nil, err
	}
	var ids []string
	for _, f := range res.Files {
		ids = append(ids, f.ID)
	}
	return ids, nil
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

// contentTotal returns the file size Google states in a range reply, or -1.
func contentTotal(resp *http.Response) int64 {
	cr := resp.Header.Get("Content-Range")
	if i := strings.LastIndex(cr, "/"); i >= 0 {
		if n, err := strconv.ParseInt(cr[i+1:], 10, 64); err == nil {
			return n
		}
	}
	return -1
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
		if attempt > 0 && backoffCtx(ctx, attempt, last) != nil {
			return last
		}
		req, _ := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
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

const nodeFields = "id,name,mimeType,size,modifiedTime,createdTime,md5Checksum,shortcutDetails"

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

// Move renames id and/or moves it from oldParent to newParent; name "" keeps the
// name it has on Drive. Works inside and between My Drive and shared drives
// (Google decides what's allowed).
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
	in := map[string]any{}
	if name != "" {
		in["name"] = driveName(name)
	}
	if err := d.send(ctx, "PATCH", u, in, &f, true); err != nil {
		return nil, err
	}
	n := toNode(f)
	if n == nil {
		return nil, fmt.Errorf("drive: unexpected reply moving %q", name)
	}
	return n, nil
}

// Copy has Google copy a file into a folder; nothing goes over the line.
func (d *Drive) Copy(ctx context.Context, id, parentID, name string) (*Node, error) {
	parentID, err := d.realID(ctx, parentID)
	if err != nil {
		return nil, err
	}
	var f apiFile
	u := d.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "/copy?supportsAllDrives=true&fields=" + nodeFields
	in := map[string]any{"name": driveName(name), "parents": []string{parentID}}
	if err := d.send(ctx, "POST", u, in, &f, false); err != nil {
		return nil, err
	}
	n := toNode(f)
	if n == nil {
		return nil, fmt.Errorf("drive: unexpected reply copying %q", name)
	}
	return n, nil
}

// Trash moves a file or folder to Drive's trash (recoverable for 30 days).
func (d *Drive) Trash(ctx context.Context, id string) error {
	u := d.apiBase + "/drive/v3/files/" + url.PathEscape(id) + "?supportsAllDrives=true&fields=id"
	return d.send(ctx, "PATCH", u, map[string]any{"trashed": true}, nil, true)
}
