package main

// A streaming simulator. It plays a movie through the real engine against a
// model of Google's servers (every connection gets a random speed, some are
// very slow) and of a player that keeps a few seconds buffered. Time is
// virtual (testing/synctest), so minutes of playback take a moment.
//
//	go test -tags nofuse -run TestSimulatedPlayback -v .

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const mb = 1 << 20

// link models the path to Google.
type link struct {
	capacity float64 // bytes/s for everything together
	slowOdds float64 // share of connections that are slow
	fast     [2]float64
	slow     [2]float64

	mu     sync.Mutex
	rng    *rand.Rand
	idle   []*simConn
	active map[*simConn]bool
	served int64
	down   bool // network unplugged: nothing answers
}

type simConn struct {
	speed float64
	dead  bool // no longer answers, as after sleep
}

func newLink(seed int64, capacityMB, slowOdds float64) *link {
	return &link{capacity: capacityMB * mb, slowOdds: slowOdds, fast: [2]float64{12 * mb, 33 * mb},
		slow: [2]float64{0.5 * mb, 1.5 * mb}, rng: rand.New(rand.NewSource(seed)), active: map[*simConn]bool{}}
}

func (l *link) set(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f()
}

func (l *link) between(r [2]float64) float64 { return r[0] + l.rng.Float64()*(r[1]-r[0]) }

// share is what one connection gets right now: its own speed, or a fair part
// of the line when the line is the limit.
func (l *link) share(c *simConn) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	speeds := make([]float64, 0, len(l.active))
	for a := range l.active {
		speeds = append(speeds, a.speed)
	}
	sort.Float64s(speeds)
	left, fair := l.capacity, 0.0
	for i, s := range speeds {
		fair = left / float64(len(speeds)-i)
		if s < fair {
			left -= s
			continue
		}
		break
	}
	return math.Min(c.speed, math.Max(fair, 1))
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (l *link) RoundTrip(r *http.Request) (*http.Response, error) {
	var a, b int64
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &a, &b); err != nil {
		return nil, errors.New("sim: only range requests")
	}
	l.mu.Lock()
	if l.down {
		l.mu.Unlock()
		if err := sleepCtx(r.Context(), 200*time.Millisecond); err != nil {
			return nil, err
		}
		return nil, errors.New("sim: network is down")
	}
	var c *simConn
	wait := time.Duration(0)
	if n := len(l.idle); n > 0 {
		c, l.idle = l.idle[n-1], l.idle[:n-1]
	} else {
		c = &simConn{speed: l.between(l.fast)}
		if l.rng.Float64() < l.slowOdds {
			c.speed = l.between(l.slow)
		}
		wait = 75 * time.Millisecond // TCP + TLS
	}
	// Time to first byte: usually 0.2-0.4 s, now and then a second or more.
	wait += time.Duration(250 * math.Exp(l.rng.NormFloat64()*0.45) * float64(time.Millisecond))
	if l.rng.Float64() < 0.02 {
		wait += time.Duration((1 + 2*l.rng.Float64()) * float64(time.Second))
	}
	l.mu.Unlock()
	if c.dead {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	if err := sleepCtx(r.Context(), wait); err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.active[c] = true
	l.mu.Unlock()
	return &http.Response{StatusCode: 206, Header: http.Header{}, Request: r, ContentLength: b - a + 1,
		Body: &simBody{l: l, c: c, ctx: r.Context(), off: a, end: b + 1}}, nil
}

func (l *link) CloseIdleConnections() {
	l.mu.Lock()
	l.idle = nil
	l.mu.Unlock()
}

type simBody struct {
	l        *link
	c        *simConn
	ctx      context.Context
	off, end int64
	closed   bool
}

func (b *simBody) Read(p []byte) (int, error) {
	if b.off >= b.end {
		return 0, io.EOF
	}
	// What 20 ms bring in, or less when the reader has no room for it.
	speed := b.l.share(b.c)
	n := max(1, min(int64(speed*0.02), int64(len(p)), b.end-b.off))
	if err := sleepCtx(b.ctx, time.Duration(float64(n)/speed*float64(time.Second))); err != nil {
		return 0, err
	}
	b.l.mu.Lock()
	down, dead := b.l.down, b.c.dead
	b.l.mu.Unlock()
	if down {
		return 0, errors.New("sim: connection reset")
	}
	if dead {
		<-b.ctx.Done()
		return 0, b.ctx.Err()
	}
	fill(p[:n], b.off)
	b.off += n
	b.l.mu.Lock()
	b.l.served += n
	b.l.mu.Unlock()
	return int(n), nil
}

func (b *simBody) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	b.l.mu.Lock()
	defer b.l.mu.Unlock()
	delete(b.l.active, b.c)
	if b.off >= b.end { // read to the end: the connection can be used again
		b.l.idle = append(b.l.idle, b.c)
	}
	return nil
}

// playback is what the viewer notices.
type playback struct {
	starts  []time.Duration // from pressing play (or seeking) to moving pictures
	stalls  int             // times the picture stopped to buffer
	stalled time.Duration
	played  time.Duration
}

// play watches secs of a movie from off at rate bytes/s with a player that
// reads up to 150 MB ahead, starts after 1 s of video is there, and pauses to
// buffer 1 s whenever it runs dry (mpv/IINA behaviour).
func (p *playback) play(t *testing.T, f *File, off int64, rate float64, watch time.Duration) {
	const chunk = 1 * mb
	begin := time.Now()
	var buffered float64 // seconds of video ready
	last := begin
	playing, started := false, false
	var pausedAt time.Time
	watched := time.Duration(0)
	drain := func() { // let the picture run until now
		now := time.Now()
		dt := now.Sub(last).Seconds()
		last = now
		if !playing {
			return
		}
		if dt >= buffered { // ran dry before now
			watched += time.Duration(buffered * float64(time.Second))
			pausedAt = now.Add(-time.Duration((dt - buffered) * float64(time.Second)))
			buffered, playing = 0, false
			p.stalls++
			return
		}
		buffered -= dt
		watched += time.Duration(dt * float64(time.Second))
	}
	buf := make([]byte, chunk)
	for watched < watch {
		if buffered*rate > 150*mb {
			time.Sleep(50 * time.Millisecond)
			drain()
			continue
		}
		n, err := f.ReadAt(buf, off)
		if err != nil || n == 0 {
			t.Errorf("read @%d MB: n=%d err=%v", off/mb, n, err)
			return
		}
		if !right(buf[:n], off) {
			t.Errorf("wrong data @%d MB", off/mb)
			return
		}
		off += int64(n)
		drain()
		buffered += float64(n) / rate
		if !playing && buffered >= 1 {
			playing = true
			if !started {
				started = true
				p.starts = append(p.starts, time.Since(begin))
			} else {
				p.stalled += time.Since(pausedAt)
			}
		}
	}
	p.played += watched
}

type simResult struct {
	playback
	mb int64
}

func simulate(t *testing.T, seed int64, l *link, run func(f *File, p *playback)) simResult {
	var res simResult
	dir := simDir(t)
	synctest.Test(t, func(t *testing.T) {
		d := &Drive{client: &http.Client{Transport: l}, apiBase: "http://sim"}
		e, err := NewEngine(map[string]*Drive{"": d}, dir, 1024*mb, 1<<40, 8)
		if err != nil {
			t.Fatal(err)
		}
		f := e.Open(&Node{ID: fmt.Sprintf("movie%d", seed), Name: "movie.mkv", Size: 91 << 30})
		run(f, &res.playback)
		f.Close()
		e.Close()
		time.Sleep(10 * time.Minute) // virtual: lets downloads that are under way wind down
	})
	os.RemoveAll(dir) // gigabytes, in memory
	res.mb = l.served / mb
	return res
}

func simDir(t *testing.T) string {
	base := ""
	if st, err := os.Stat("/dev/shm"); err == nil && st.IsDir() {
		base = "/dev/shm"
	}
	dir, err := os.MkdirTemp(base, "isasim")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir + "/blocks"
}

func avg(ds []time.Duration) time.Duration {
	var s time.Duration
	for _, d := range ds {
		s += d
	}
	return s / time.Duration(max(1, len(ds)))
}

func worst(ds []time.Duration) time.Duration {
	var m time.Duration
	for _, d := range ds {
		m = max(m, d)
	}
	return m
}

type scenario struct {
	name       string
	lineMB     float64 // the line's total speed
	slowOdds   float64
	rateMB     float64 // the movie's bitrate
	watch      time.Duration
	seeks      []float64
	seeds      int
	maxStart   time.Duration // average time to start or resume after a seek
	maxStalled float64       // seconds of buffering per minute watched
}

var scenarios = []scenario{
	{"4K remux, fast line", 60, 0.15, 11, 15 * time.Second, []float64{0, 0.5, 0.8}, 8, 2100 * time.Millisecond, 0.6},
	{"4K remux, many slow connections", 60, 0.4, 11, 15 * time.Second, []float64{0, 0.5, 0.8}, 8, 2600 * time.Millisecond, 2},
	{"high bitrate, tight line", 22, 0.15, 16, 20 * time.Second, []float64{0, 0.5, 0.8}, 8, 4200 * time.Millisecond, 1.8},
	{"slow line, HD video", 1.6, 0.15, 0.8, 60 * time.Second, []float64{0, 0.5}, 8, 2500 * time.Millisecond, 5},
}

func TestSimulatedPlayback(t *testing.T) {
	for _, sc := range scenarios {
		t.Run(strings.ReplaceAll(sc.name, " ", "_"), func(t *testing.T) {
			t.Parallel()
			var all playback
			var got int64
			for seed := 1; seed <= sc.seeds; seed++ {
				r := simulate(t, int64(seed), newLink(int64(seed), sc.lineMB, sc.slowOdds), func(f *File, p *playback) {
					for _, at := range sc.seeks {
						p.play(t, f, int64(at*float64(91<<30)), sc.rateMB*mb, sc.watch)
					}
				})
				all.starts = append(all.starts, r.starts...)
				all.stalls += r.stalls
				all.stalled += r.stalled
				all.played += r.played
				got += r.mb
			}
			perMin := all.stalled.Seconds() / all.played.Minutes()
			t.Logf("%-32s start avg %.2fs worst %.2fs | stalls %d, buffering %.2fs per minute | %d MB downloaded for %.0f MB watched",
				sc.name, avg(all.starts).Seconds(), worst(all.starts).Seconds(), all.stalls, perMin, got, all.played.Seconds()*sc.rateMB)
			if avg(all.starts) > sc.maxStart {
				t.Errorf("starting takes %v on average, want under %v", avg(all.starts), sc.maxStart)
			}
			if perMin > sc.maxStalled {
				t.Errorf("%.2fs of buffering per minute, want under %.2fs", perMin, sc.maxStalled)
			}
		})
	}
}

// A film keeps playing (after a pause to buffer) when the network goes away and
// comes back, and when kept-open connections died while the Mac slept.
func TestSimulatedOutages(t *testing.T) {
	for name, trouble := range map[string]func(e *Engine, l *link){
		"network down for 20 s": func(_ *Engine, l *link) {
			l.set(func() { l.down = true })
			time.Sleep(20 * time.Second)
			l.set(func() { l.down = false })
		},
		"connections dead after sleep": func(e *Engine, l *link) {
			l.set(func() {
				for _, c := range l.idle {
					c.dead = true
				}
				for c := range l.active {
					c.dead = true
				}
			})
			e.dropConnections()
		},
		"connections dead, unnoticed": func(e *Engine, l *link) {
			l.set(func() {
				for c := range l.active {
					c.dead = true
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := simDir(t)
			synctest.Test(t, func(t *testing.T) {
				l := newLink(1, 60, 0)
				e, err := NewEngine(map[string]*Drive{"": {client: &http.Client{Transport: l}, apiBase: "http://sim"}}, dir, 64*mb, 1<<40, 8)
				if err != nil {
					t.Fatal(err)
				}
				f := e.Open(&Node{ID: "movie", Name: "movie.mkv", Size: 8 << 30})
				go func() {
					time.Sleep(5 * time.Second)
					trouble(e, l)
				}()
				var p playback
				p.play(t, f, 0, 11*mb, 40*time.Second)
				if p.stalled > 35*time.Second {
					t.Errorf("the picture stood still for %v", p.stalled)
				}
				t.Logf("%d stalls, %v in all", p.stalls, p.stalled)
				f.Close()
				e.Close()
				time.Sleep(10 * time.Minute)
			})
		})
	}
}

// Copying a file to the Mac's own disk reads it front to back, as fast as it comes.
func TestSimulatedCopy(t *testing.T) {
	for _, sc := range []struct {
		name     string
		lineMB   float64
		slowOdds float64
		leastMB  float64 // average speed of the copy; the same line gives up to 15% more or less each run
	}{
		{"slow line", 6, 0.15, 5},
		{"100 MB/s line", 100, 0.15, 75},
		{"250 MB/s line", 250, 0.15, 120},
	} {
		t.Run(strings.ReplaceAll(sc.name, " ", "_"), func(t *testing.T) {
			t.Parallel()
			var speeds float64
			const seeds = 4
			for seed := int64(1); seed <= seeds; seed++ {
				size := int64(min(sc.lineMB*20, 2500)) * mb
				simulate(t, seed, newLink(seed, sc.lineMB, sc.slowOdds), func(f *File, _ *playback) {
					buf := make([]byte, mb)
					begin := time.Now()
					for off := int64(0); off < size; off += mb {
						if n, err := f.ReadAt(buf, off); n != mb || err != nil || !right(buf, off) {
							t.Fatalf("read @%d MB: n=%d err=%v", off/mb, n, err)
						}
					}
					speeds += float64(size/mb) / time.Since(begin).Seconds()
				})
			}
			t.Logf("%-16s copies at %.0f MB/s", sc.name, speeds/seeds)
			if speeds/seeds < sc.leastMB {
				t.Errorf("copies at %.0f MB/s, want at least %.0f", speeds/seeds, sc.leastMB)
			}
		})
	}
}
