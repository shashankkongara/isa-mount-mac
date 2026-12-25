package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/oauth2"
)

func nameList(ns []*Node) string {
	var s []string
	for _, n := range ns {
		s = append(s, n.ID+"="+n.Name)
	}
	return strings.Join(s, " ")
}

func TestDuplicateNamesAreUniqueAndStable(t *testing.T) {
	a := []*Node{{ID: "1", Name: "A.mkv"}, {ID: "2", Name: "A.mkv"}, {ID: "3", Name: "A (2).mkv"}, {ID: "4", Name: "A.mkv", IsDir: true}}
	b := []*Node{{ID: "4", Name: "A.mkv", IsDir: true}, {ID: "3", Name: "A (2).mkv"}, {ID: "2", Name: "A.mkv"}, {ID: "1", Name: "A.mkv"}}
	dedupe(a)
	dedupe(b)
	if got := nameList(a); got != "1=A.mkv 2=A (3).mkv 3=A (2).mkv 4=A.mkv (2)" {
		t.Errorf("names: %s", got)
	}
	// Whatever order Google lists them in, a name means the same file.
	for i := range a {
		if a[i].Name != b[len(b)-1-i].Name {
			t.Errorf("file %s is called %q or %q, depending on the order", a[i].ID, a[i].Name, b[len(b)-1-i].Name)
		}
	}
}

func TestSafeFileName(t *testing.T) {
	for in, want := range map[string]string{
		"AC/DC.mkv":         "AC／DC.mkv",
		"Ame\u0301lie.mkv":  "Am\u00e9lie.mkv",
		"..":                "",
		"bad\xffbyte":       "bad\uFFFDbyte",
		"plain (2026).mp4":  "plain (2026).mp4",
		"zero\x00width.txt": "zerowidth.txt",
	} {
		if got := safeFileName(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
	long := safeFileName(strings.Repeat("é", 300) + ".mkv")
	if len(long) > maxNameBytes || !strings.HasSuffix(long, "….mkv") || strings.Contains(long, "\uFFFD") {
		t.Errorf("long name: %d bytes, %q", len(long), long)
	}
}

func TestClassifyReadsGooglesReason(t *testing.T) {
	// Longer than any cut-off, as Google's messages about permissions are.
	msg := strings.Repeat("The user does not have sufficient permissions for this file. ", 10)
	body := `{"error":{"code":403,"message":"` + msg + `","errors":[{"message":"` + msg + `","domain":"global","reason":"insufficientFilePermissions"}]}}`
	if got := friendlyUnzipError(classify(403, []byte(body))); got != "This account can't add files here." {
		t.Errorf("message shown: %q", got)
	}
	if err := classify(403, []byte(`{"error":{"message":"x","errors":[{"reason":"userRateLimitExceeded"}]}}`)); !errors.Is(err, errRateLimit) {
		t.Errorf("rate limit read as %v", err)
	}
	if got := friendlyError(classify(403, []byte(`{"error":{"message":"x","errors":[{"reason":"downloadQuotaExceeded"}]}}`))); !strings.Contains(got, "too many downloads") {
		t.Errorf("quota: %q", got)
	}
}

func TestOnlyADeadSignInIsFatal(t *testing.T) {
	for _, c := range []struct {
		code int
		word string
		dead bool
	}{{503, "", false}, {500, "internal_failure", false}, {429, "", false}, {400, "invalid_grant", true}, {401, "invalid_client", true}} {
		err := error(&oauth2.RetrieveError{Response: &http.Response{StatusCode: c.code}, ErrorCode: c.word})
		if isFatal(err) != c.dead {
			t.Errorf("HTTP %d %s from the sign-in server: fatal = %v", c.code, c.word, !c.dead)
		}
	}
}

// signInServer is a stand-in for Google that hands out numbered access tokens
// and accepts only the latest.
type signInServer struct {
	mu      sync.Mutex
	issued  int
	valid   string
	revoked bool
	refused atomic.Int64
}

func (s *signInServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/token" {
		if s.revoked {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`))
			return
		}
		s.issued++
		s.valid = "t" + string(rune('0'+s.issued))
		w.Write([]byte(`{"access_token":"` + s.valid + `","expires_in":3600,"token_type":"Bearer"}`))
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+s.valid {
		s.refused.Add(1)
		w.WriteHeader(401)
		w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials","errors":[{"reason":"authError"}]}}`))
		return
	}
	w.Write([]byte(`{"id":"x","name":"X.mkv","mimeType":"video/x-matroska","size":"5"}`))
}

func TestAccessTokenIsRenewedWhenGoogleTurnsItDown(t *testing.T) {
	s := &signInServer{}
	srv := httptest.NewServer(s)
	defer srv.Close()
	defer func(a, b string) { googleAPI, googleToken = a, b }(googleAPI, googleToken)
	googleAPI, googleToken = srv.URL, srv.URL+"/token"

	h := newAccountHealth([]Account{{ID: "a", Email: "a@x"}})
	d := NewDrive("id", "secret", "refresh", func(err error) { h.signIn("a", err) })
	ctx := context.Background()
	if _, err := d.Get(ctx, "x"); err != nil {
		t.Fatal(err)
	}
	// Google forgets the token long before it expires; many requests notice at once.
	s.mu.Lock()
	s.valid = "none"
	s.mu.Unlock()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := d.Get(ctx, "x"); err != nil {
				t.Errorf("after the token was dropped: %v", err)
			}
		})
	}
	wg.Wait()
	if s.issued > 4 {
		t.Errorf("%d tokens fetched for one renewal", s.issued)
	}

	s.mu.Lock()
	s.valid, s.revoked = "none", true
	s.mu.Unlock()
	if _, err := d.Get(ctx, "x"); !signInOver(err) {
		t.Errorf("revoked sign-in: %v", err)
	}
	if st := h.list()[0]; !st.SignIn || !strings.Contains(st.Error, "invalid_grant") {
		t.Errorf("status after the sign-in was revoked: %+v", st)
	}
}
