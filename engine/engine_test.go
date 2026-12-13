package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func byteAt(i int64) byte { return byte((i*31 + i/7) % 251) }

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
	for i := range buf {
		buf[i] = byteAt(a + int64(i))
	}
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
	f := e.Open(&Node{ID: "file1", Name: "movie.mkv", Size: size})
	return e, fd, f
}

func check(t *testing.T, p []byte, off int64) {
	t.Helper()
	for i, c := range p {
		if c != byteAt(off+int64(i)) {
			t.Fatalf("wrong byte at %d", off+int64(i))
		}
	}
}

func TestSequentialPlaybackGetsReadAhead(t *testing.T) {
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
	_, fd, f := newTestEngine(t, 300<<20, 512<<20)
	buf := make([]byte, 32<<10)
	// thumbnailer-style probes across the file
	for _, off := range []int64{10 << 20, 70 << 20, 130 << 20, 190 << 20, 250 << 20} {
		if _, err := f.ReadAt(buf, off); err != nil {
			t.Fatal(err)
		}
		check(t, buf, off)
	}
	time.Sleep(500 * time.Millisecond)
	if got := fd.served.Load(); got != 5*blockSize {
		t.Fatalf("probes should fetch exactly 5 blocks, server sent %d MB", got>>20)
	}
}

func TestSeekCancelsOldReadAhead(t *testing.T) {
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
	if old > 8 { // at most the ones already being downloaded by workers
		t.Fatalf("%d blocks of the old position still queued after seek", old)
	}
	t.Logf("20MB after seek took %v", time.Since(start))
}

func TestReadAcrossBlocksAndEOF(t *testing.T) {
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
