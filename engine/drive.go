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
	"time"

	"golang.org/x/oauth2"
)

// Node is a file or folder in the Drive tree.
type Node struct {
	ID    string
	Name  string
	IsDir bool
	Size  int64
	MTime time.Time
}

// Drive talks to the Google Drive v3 REST API.
type Drive struct {
	client  *http.Client
	apiBase string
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
		Scopes: []string{"https://www.googleapis.com/auth/drive.readonly"},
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
		n.ID, n.IsDir = f.ShortcutDetails.TargetID, true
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
