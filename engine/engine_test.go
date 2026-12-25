package main

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// content is what fake files hold: a pattern that repeats, but not in step with
// blocks or chunks, so data from the wrong place is noticed.
var content = func() []byte {
	p := make([]byte, 64*1757)
	for i := range p {
		p[i] = byte((i*31 + i/7) % 251)
	}
	return p
}()

func fill(p []byte, off int64) {
	for len(p) > 0 {
		n := copy(p, content[off%int64(len(content)):])
		p, off = p[n:], off+int64(n)
	}
}

// fakeDrive serves deterministic content for any file id with Range support.
type fakeDrive struct {
	size     int64
	requests atomic.Int64
	served   atomic.Int64
	delay    time.Duration
}

func (fd *fakeDrive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/drive/v3/files/") || r.URL.Query().Get("alt") != "media" {
		http.Error(w, "nope", 404)
		return
	}
	fd.requests.Add(1)
	var a, b int64
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b); err != nil || a > b || b >= fd.size {
		http.Error(w, "bad range", 416)
		return
	}
	time.Sleep(fd.delay)
	w.Header().Set("Content-Length", strconv.FormatInt(b-a+1, 10))
	w.WriteHeader(206)
	buf := make([]byte, b-a+1)
	fill(buf, a)
	w.Write(buf)
	fd.served.Add(int64(len(buf)))
}

func newTestEngine(t *testing.T, size int64, ahead int64) (*Engine, *fakeDrive, *File) {
	fd := &fakeDrive{size: size, delay: 5 * time.Millisecond}
	srv := httptest.NewServer(fd)
	t.Cleanup(srv.Close)
	d := &Drive{client: srv.Client(), apiBase: srv.URL}
	e, err := NewEngine(map[string]*Drive{"": d}, t.TempDir()+"/cache", ahead, 1<<40, 8)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	f := e.Open(&Node{ID: "file1", Name: "movie.mkv", Size: size})
	return e, fd, f
}

func right(p []byte, off int64) bool {
	want := make([]byte, len(p))
	fill(want, off)
	return bytes.Equal(p, want)
}

func check(t *testing.T, p []byte, off int64) {
	t.Helper()
	if !right(p, off) {
		t.Errorf("wrong data in the %d bytes at %d", len(p), off)
	}
}

func TestSequentialPlaybackGetsReadAhead(t *testing.T) {
	t.Parallel()
	_, fd, f := newTestEngine(t, 300<<20, 64<<20)
	buf := make([]byte, 128<<10)
	for off := int64(0); off < 40<<20; off += int64(len(buf)) {
		n, err := f.ReadAt(buf, off)
		if err != nil || n != len(buf) {
			t.Fatalf("read @%d: n=%d err=%v", off, n, err)
		}
		check(t, buf, off)
	}
	time.Sleep(500 * time.Millisecond)
	if got := fd.served.Load(); got < 80<<20 {
		t.Fatalf("expected read-ahead beyond 40MB, server sent only %d MB", got>>20)
	}
}

func TestProbeDoesNotTriggerReadAhead(t *testing.T) {
	t.Parallel()
	e, fd, f := newTestEngine(t, 300<<20, 512<<20)
	buf := make([]byte, 32<<10)
	// thumbnailer-style probes across the file
	for _, off := range []int64{10 << 20, 70 << 20, 130 << 20, 190 << 20, 250 << 20} {
		if _, err := f.ReadAt(buf, off); err != nil {
			t.Fatal(err)
		}
		check(t, buf, off)
	}
	time.Sleep(500 * time.Millisecond)
	// A slow computer may race a download with a second one; nothing else is extra.
	if got, want := fd.served.Load(), (5+e.raced.Load())*blockSize; got > want {
		t.Fatalf("probes should fetch exactly 5 blocks, server sent %d MB", got>>20)
	}
}

func TestSeekCancelsOldReadAhead(t *testing.T) {
	t.Parallel()
	_, fd, f := newTestEngine(t, 2000<<20, 1024<<20)
	fd.delay = 50 * time.Millisecond // slow server so read-ahead queues up
	buf := make([]byte, 1<<20)
	for off := int64(0); off < 20<<20; off += 1 << 20 {
		f.ReadAt(buf, off)
	}
	time.Sleep(3 * time.Second) // let the first stream go quiet (>2s)
	start := time.Now()
	for off := int64(1500 << 20); off < 1520<<20; off += 1 << 20 {
		if _, err := f.ReadAt(buf, off); err != nil {
			t.Fatal(err)
		}
		check(t, buf, off)
	}
	f.mu.Lock()
	old := 0
	for b := range f.inflight {
		if b < 1500<<20/blockSize {
			old++
		}
	}
	f.mu.Unlock()
	if old > 0 {
		t.Fatalf("%d blocks of the old position still queued or downloading after a seek", old)
	}
	t.Logf("20MB after seek took %v", time.Since(start))
}

func TestReadAcrossBlocksAndEOF(t *testing.T) {
	t.Parallel()
	size := int64(3*blockSize + 12345)
	_, _, f := newTestEngine(t, size, 64<<20)
	buf := make([]byte, blockSize+100)
	n, err := f.ReadAt(buf, blockSize-50)
	if err != nil || n != len(buf) {
		t.Fatalf("n=%d err=%v", n, err)
	}
	check(t, buf, blockSize-50)
	n, err = f.ReadAt(buf, size-1000)
	if err != nil || n != 1000 {
		t.Fatalf("tail read n=%d err=%v", n, err)
	}
	check(t, buf[:n], size-1000)
	if n, _ := f.ReadAt(buf, size); n != 0 {
		t.Fatalf("read past EOF returned %d", n)
	}
}

func TestReplacedFileIsReadAgain(t *testing.T) {
	t.Parallel()
	e, _, f := newTestEngine(t, 10<<20, 1<<20)
	if _, err := f.ReadAt(make([]byte, 100), 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	now := e.Open(&Node{ID: "file1", Name: "movie.mkv", Size: 20 << 20, MTime: time.Now()})
	defer now.Close()
	if now.size != 20<<20 || now == f {
		t.Errorf("the new version has 20 MB, the engine still uses %d MB", now.size>>20)
	}
	renamed := e.Open(&Node{ID: "file1", Name: "better name.mkv", Size: 10 << 20})
	defer renamed.Close()
	if renamed != f {
		t.Error("a renamed file lost its cache")
	}
}

func TestRereadingIsNotPlayback(t *testing.T) {
	t.Parallel()
	_, fd, f := newTestEngine(t, 300<<20, 512<<20)
	buf := make([]byte, 1<<20)
	for range 30 {
		if _, err := f.ReadAt(buf, 0); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(500 * time.Millisecond)
	if got := fd.served.Load() >> 20; got > 12 {
		t.Errorf("reading the same 1 MB again and again downloaded %d MB", got)
	}
}

// The limit also holds for a film that is open and larger than the cache.
func TestCacheLimitWhilePlaying(t *testing.T) {
	t.Parallel()
	const size, limit = 300 << 20, 40 << 20
	srv := httptest.NewServer(&fakeDrive{size: size})
	defer srv.Close()
	e, err := NewEngine(map[string]*Drive{"": {client: srv.Client(), apiBase: srv.URL}}, t.TempDir()+"/c", 8<<20, limit, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f := e.Open(&Node{ID: "big", Name: "big.mkv", Size: size})
	defer f.Close()
	buf := make([]byte, 1<<20)
	most := int64(0)
	for off := int64(0); off < size; off += 1 << 20 {
		if n, err := f.ReadAt(buf, off); err != nil || n != len(buf) {
			t.Fatalf("read @%d MB: %d %v", off>>20, n, err)
		}
		check(t, buf, off)
		if off%(16<<20) == 0 {
			e.checkLimit()
			most = max(most, diskUsed(t, f.path))
		}
	}
	if most > limit+16<<20 {
		t.Errorf("limit is %d MB, the cache file took %d MB on disk", limit>>20, most>>20)
	}
	// What was thrown away is downloaded again, not read as zeros.
	if _, err := f.ReadAt(buf, 0); err != nil {
		t.Fatal(err)
	}
	check(t, buf, 0)
}

func diskUsed(t *testing.T, path string) int64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Blocks * 512
}

// Reads stay right while the cache is trimmed under them.
func TestTrimmingUnderReaders(t *testing.T) {
	t.Parallel()
	e, _, f := newTestEngine(t, 64<<20, 8<<20)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(3 * time.Millisecond):
				e.trimCache(8 << 20)
			}
		}
	})
	var readers sync.WaitGroup
	for r := range 4 {
		readers.Go(func() {
			rng := rand.New(rand.NewSource(int64(r)))
			buf := make([]byte, 200<<10)
			for range 60 {
				off := rng.Int63n(f.size - int64(len(buf)))
				n, err := f.ReadAt(buf, off)
				if err != nil || n != len(buf) {
					t.Errorf("read @%d: %d %v", off, n, err)
					return
				}
				check(t, buf, off)
			}
		})
	}
	readers.Wait()
	close(stop)
	wg.Wait()
}

func TestCacheLeavesRoomOnTheDisk(t *testing.T) {
	t.Parallel()
	e, _, _ := newTestEngine(t, 64<<20, 8<<20)
	e.cached.Store(50 << 30)
	e.freeDisk = func(string) int64 { return 2 << 30 }
	e.checkLimit()
	if got := e.limit.Load(); got != 47<<30 {
		t.Errorf("with 2 GB free and 50 GB cached the limit is %d GB, want 47", got>>30)
	}
	e.cached.Store(0)
	e.checkLimit()
	if got := e.limit.Load(); got != minCache {
		t.Errorf("on a full disk the limit is %d MB", got>>20)
	}
}

// A reader gets the start of a block while the rest is still on its way.
func TestReadDoesNotWaitForTheWholeBlock(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	fd := &fakeDrive{size: 8 << 20}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 1<<20)
		fill(buf, 0)
		w.Header().Set("Content-Length", strconv.Itoa(blockSize))
		w.WriteHeader(206)
		w.Write(buf)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	e, err := NewEngine(map[string]*Drive{"": {client: srv.Client(), apiBase: srv.URL}}, t.TempDir()+"/c", 0, 1<<40, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f := e.Open(&Node{ID: "x", Name: "x", Size: fd.size})
	got := make(chan error, 1)
	buf := make([]byte, 512<<10)
	go func() { _, err := f.ReadAt(buf, 1000); got <- err }()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
		check(t, buf, 1000)
	case <-time.After(5 * time.Second):
		t.Fatal("the read waited for the whole block")
	}
}

func TestReplacedWhilePlaying(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-4194303/99999999")
		w.WriteHeader(206)
		w.Write(make([]byte, blockSize))
	}))
	defer srv.Close()
	e, err := NewEngine(map[string]*Drive{"": {client: srv.Client(), apiBase: srv.URL}}, t.TempDir()+"/c", 0, 1<<40, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f := e.Open(&Node{ID: "x", Name: "x.mkv", Size: 8 << 20})
	if _, err := f.ReadAt(make([]byte, 100), 0); !errors.Is(err, errChanged) {
		t.Errorf("read: %v", err)
	}
	if p := e.Status().Problem; p == nil || !strings.Contains(p.Text, "x.mkv") || !strings.Contains(p.Text, "replaced") {
		t.Errorf("problem shown: %+v", p)
	}
}
