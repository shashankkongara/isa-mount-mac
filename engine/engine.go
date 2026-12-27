package main

import (
	"container/heap"
	"context"
	"errors"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ---------------------------------------------------------------------------
// Design
//
// Files are split into 4 MiB blocks cached in a sparse file on disk.
//
//   * A read that needs a missing block makes it URGENT: it jumps the queue, and
//     a few workers do nothing but urgent blocks, so it never waits for a slot.
//   * A reader gets its bytes as soon as they arrive, not when the whole block
//     is there.
//   * Reads are grouped into "streams" (runs of roughly sequential reads).
//     Only a stream that has read a meaningful amount sequentially gets
//     read-ahead, and the read-ahead window grows with it. Isolated probes
//     (thumbnailers, Spotlight, players scanning the index) fetch only the
//     blocks they touch — they can't trigger huge downloads.
//   * Read-ahead blocks are fetched by a pool of parallel workers, each on its
//     own HTTP/1.1 connection, nearest blocks first. On a slow line fewer run
//     at once, so the nearest block isn't starved by the others.
//   * Google takes about 0.3 s to answer a request, longer than a block takes to
//     arrive. In a long steady read (a file being copied) one request therefore
//     fetches a run of blocks. A block of the run that a reader needs long
//     before its turn goes back to the queue, as urgent.
//   * A download that is much slower than recent ones carries on from where it
//     is on a new connection (Google sometimes hands out a slow front-end). When
//     a reader is waiting, a second connection races the first instead.
//   * When a stream gets going, read-ahead of other streams in the same file
//     that went quiet is dropped (the user seeked away).
//   * The cache is trimmed block by block, least recently used first, also in
//     files that are open, and shrinks when the disk gets full.
// ---------------------------------------------------------------------------

const (
	blockSize      = 4 << 20
	flushSize      = 256 << 10 // downloaded bytes are handed to readers in steps of this
	prefetchBase   = int64(1_000_000)
	minStreamBytes = 1 << 20   // sequential bytes before any read-ahead
	steadyBytes    = 128 << 20 // sequential bytes that look like a copy: long requests, more connections
	maxRun         = 16        // blocks one request may fetch
	streamIdle     = 8 * time.Second
	streamQuiet    = time.Second // a stream unread for this long gives way to one that's being read
	maxStreams     = 8
	urgentWorkers  = 4
	minFreeDisk    = int64(5 << 30) // the cache never eats into the last 5 GB of the disk…
	minCache       = int64(1 << 30) // …but may always use this much
	idleFile       = 5 * time.Minute
)

var errCancelled = errors.New("cancelled")

type Engine struct {
	drives   map[string]*Drive // by account ID
	cacheDir string
	maxAhead int64
	cacheMax int64
	workers  int64
	sched    *scheduler
	ctx      context.Context // ends when the engine closes
	stop     context.CancelFunc
	started  time.Time
	freeDisk func(dir string) int64 // bytes free, or -1 when unknown (a variable for tests)

	mu    sync.Mutex
	files map[string]*File

	trimMu sync.Mutex

	// stats
	downloaded  atomic.Int64
	cached      atomic.Int64  // bytes in the cache
	limit       atomic.Int64  // what the cache may hold right now
	rate        atomic.Uint64 // float64 bits: typical bytes/s of one connection once data flows
	firstByte   atomic.Uint64 // float64 bits: typical seconds until data flows
	steady      atomic.Int64  // when a long steady read last asked for more (Unix nanoseconds)
	slowRetries atomic.Int64
	raced       atomic.Int64
	wakes       atomic.Int64 // times the Mac woke up: older connections are dead
	errors      atomic.Int64
	problem     atomic.Pointer[problem]
}

// problem is the last thing that went wrong for a player, for the app to show.
type problem struct {
	Text string `json:"text"`
	At   int64  `json:"at"`
}

type File struct {
	e    *Engine
	drv  *Drive
	id   string
	name string
	size int64
	nblk int64
	path string // cache file

	mu       sync.Mutex
	fd       *os.File
	have     []uint64
	used     []uint32 // per block: when it was last read or downloaded, in seconds since the engine started
	inflight map[int64]*job
	pins     map[int64]int // reads under way per block: those blocks can't be thrown away
	streams  []*stream
	opens    int
	lastUse  time.Time
	cached   int64
	noPunch  bool // the disk can't free part of a file

	// Held for reading while bytes are copied out of the cache file, and for writing
	// while blocks are thrown away or the file is closed, so a reader never sees a hole.
	trim sync.RWMutex
}

type stream struct {
	next  int64 // offset right after the last read
	seq   int64 // bytes read sequentially
	last  time.Time
	gap   time.Duration // longest recent pause between reads
	ahead bool          // has read-ahead queued or running
}

// quiet: not read for much longer than usual, so probably left behind.
func (s *stream) quiet(now time.Time) bool { return now.Sub(s.last) > max(streamQuiet, 3*s.gap) }

// job is one block being downloaded. Fields without a note are guarded by File.mu.
type job struct {
	f      *File
	blk    int64
	size   int64 // bytes in this block
	stream *stream

	got      int64         // bytes from the block's start that are in the cache file
	waiting  int           // readers waiting for this block…
	since    time.Time     // …since
	moved    chan struct{} // closed when got grows or the job ends
	finished bool
	err      error
	cancel   context.CancelFunc // set while a worker runs it
	dropped  bool               // cancelled by us, not failed

	// guarded by scheduler.mu
	prio    int64
	seq     uint64
	index   int // position in heap; -1 when not queued
	counted bool
	run     *run // set while it waits its turn in a run
}

// run is a row of neighbouring blocks that one worker fetches with one request.
type run struct {
	jobs []*job // still to do; guarded by scheduler.mu
	end  int64  // where the last block ends in the file

	// The answer to the request, while there is more in it. Only the worker's
	// own download uses these.
	body   io.ReadCloser
	at     int64 // the next byte's place in the file
	cancel context.CancelFunc
}

func (r *run) close() {
	if r.body != nil {
		r.cancel()
		r.body.Close()
		r.body = nil
	}
}

func NewEngine(drives map[string]*Drive, cacheDir string, maxAhead, cacheMax int64, workers int) (*Engine, error) {
	if err := os.RemoveAll(cacheDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, err
	}
	e := &Engine{drives: drives, cacheDir: cacheDir, maxAhead: maxAhead, cacheMax: cacheMax, workers: int64(workers),
		files: map[string]*File{}, started: time.Now(), freeDisk: diskFree}
	e.ctx, e.stop = context.WithCancel(context.Background())
	e.limit.Store(cacheMax)
	e.sched = newScheduler(func() int { return e.parallel(workers) })
	for i := 0; i < 2*workers; i++ { // parallel says how many of them have something to do
		go e.worker(false)
	}
	for i := 0; i < urgentWorkers; i++ {
		go e.worker(true)
	}
	go e.janitor()
	return e, nil
}

// Close stops every download and worker. Reads that are waiting fail.
func (e *Engine) Close() {
	e.stop()
	e.sched.close()
}

// Open returns the cached File for a node and counts the open. A file that was
// replaced on Drive (new content under the same ID) gets a cache of its own.
func (e *Engine) Open(n *Node) *File {
	key := n.Acct + "/" + n.ID + "/" + n.version()
	e.mu.Lock()
	defer e.mu.Unlock()
	f := e.files[key]
	if f == nil {
		nblk := (n.Size + blockSize - 1) / blockSize
		f = &File{e: e, drv: e.drives[n.Acct], id: n.ID, size: n.Size, nblk: nblk,
			path: filepath.Join(e.cacheDir, safeName(key)),
			have: make([]uint64, (nblk+63)/64), used: make([]uint32, nblk), inflight: map[int64]*job{}, pins: map[int64]int{}}
		e.files[key] = f
	}
	f.mu.Lock()
	f.name = n.Name
	f.opens++
	f.lastUse = time.Now()
	f.mu.Unlock()
	return f
}

func (f *File) Close() {
	f.mu.Lock()
	f.opens--
	f.lastUse = time.Now()
	f.mu.Unlock()
}

func (f *File) hasBlock(b int64) bool { return f.have[b/64]&(1<<(uint(b)%64)) != 0 }
func (f *File) setBlock(b int64)      { f.have[b/64] |= 1 << (uint(b) % 64) }
func (f *File) clearBlock(b int64)    { f.have[b/64] &^= 1 << (uint(b) % 64) }
func (f *File) blockLen(b int64) int64 {
	return min(blockSize, f.size-b*blockSize)
}

func (e *Engine) tick() uint32 { return uint32(time.Since(e.started) / time.Second) }

// ensureFD must be called with f.mu held.
func (f *File) ensureFD() error {
	if f.fd != nil {
		return nil
	}
	fd, err := os.OpenFile(f.path, os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		// New, or a cleaning app deleted it: whatever it held is gone.
		f.forget()
		if err = os.MkdirAll(f.e.cacheDir, 0o700); err == nil {
			fd, err = os.OpenFile(f.path, os.O_RDWR|os.O_CREATE, 0o600)
		}
	}
	if err != nil {
		return err
	}
	if err := fd.Truncate(f.size); err != nil { // sparse: no disk used until written
		fd.Close()
		return err
	}
	f.fd = fd
	return nil
}

// forget marks every block as missing. Called with f.mu held.
func (f *File) forget() {
	clear(f.have)
	f.e.cached.Add(-f.cached)
	f.cached = 0
}

func safeName(id string) string {
	b := []byte(id)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			b[i] = '_'
		}
	}
	return string(b)
}

// ReadAt serves a read from the cache, downloading what's missing.
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	if off >= f.size || len(p) == 0 {
		return 0, nil
	}
	end := min(off+int64(len(p)), f.size)
	p = p[:end-off]
	first, last := off/blockSize, (end-1)/blockSize
	f.pin(first, last, 1)
	defer f.pin(first, last, -1)
	f.noteRead(off, end)

	type need struct {
		j    *job
		upto int64
	}
	for tries := 0; ; tries++ {
		// Request all missing blocks urgently first, then wait for them.
		var needs []need
		for b := first; b <= last; b++ {
			upto := min(end-b*blockSize, blockSize)
			if j := f.request(b, upto); j != nil {
				needs = append(needs, need{j, upto})
			}
		}
		var err error
		for _, n := range needs {
			if e := f.wait(n.j, n.upto); e != nil && err == nil {
				err = e
			}
		}
		if err == nil {
			var ok bool
			if ok, err = f.copyOut(p, off); ok {
				return len(p), nil
			}
		}
		if (err != nil && !errors.Is(err, errCancelled)) || tries > 20 {
			if err == nil {
				err = errors.New("the cache file was deleted")
			}
			f.e.failed(f, off, err)
			return 0, err
		}
		// Its download was dropped (a seek elsewhere) just before we asked for it: ask again.
	}
}

// pin keeps blocks first to last in the cache (by 1) until they are let go (by -1).
func (f *File) pin(first, last int64, by int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for b := first; b <= last; b++ {
		if f.pins[b] += by; f.pins[b] == 0 {
			delete(f.pins, b)
		}
	}
}

func (e *Engine) failed(f *File, off int64, err error) {
	if e.ctx.Err() != nil {
		return
	}
	e.errors.Add(1)
	log.Printf("read %s @%d: %v", f.name, off, err)
	e.problem.Store(&problem{Text: "“" + f.name + "”: " + friendlyError(err), At: time.Now().Unix()})
}

// copyOut reads [off, off+len(p)) from the cache file. It reports false when
// some of it isn't there (any more).
func (f *File) copyOut(p []byte, off int64) (bool, error) {
	f.trim.RLock()
	defer f.trim.RUnlock()
	end, now := off+int64(len(p)), f.e.tick()
	f.mu.Lock()
	if err := f.ensureFD(); err != nil {
		f.mu.Unlock()
		return false, err
	}
	for b := off / blockSize; b <= (end-1)/blockSize; b++ {
		if !f.hasBlock(b) {
			if j := f.inflight[b]; j == nil || j.got < min(end-b*blockSize, blockSize) {
				f.mu.Unlock()
				return false, nil
			}
		}
		f.used[b] = now
	}
	fd := f.fd
	f.mu.Unlock()
	n, err := fd.ReadAt(p, off)
	if n == len(p) {
		return true, nil
	}
	return false, err
}

// request returns a job to wait on, or nil if the block's first upto bytes are already here.
func (f *File) request(b, upto int64) *job {
	f.mu.Lock()
	if f.hasBlock(b) {
		f.mu.Unlock()
		return nil
	}
	j := f.inflight[b]
	fresh := j == nil
	if fresh {
		j = f.newJob(b, 0, nil)
	} else if j.got >= upto {
		f.mu.Unlock()
		return nil
	}
	if j.waiting == 0 {
		j.since = time.Now()
	}
	j.waiting++ // wait() takes it off again
	f.mu.Unlock()
	if fresh {
		f.e.sched.push(j)
	} else {
		f.e.sched.bump(j, 0) // make queued read-ahead urgent
	}
	return j
}

// wait returns once the first upto bytes of the job's block are in the cache.
func (f *File) wait(j *job, upto int64) error {
	timeout := time.NewTimer(180 * time.Second)
	defer timeout.Stop()
	f.mu.Lock()
	defer f.mu.Unlock()
	defer func() { j.waiting-- }()
	for {
		if j.got >= upto {
			return nil
		}
		if j.finished {
			return j.err
		}
		if j.moved == nil {
			j.moved = make(chan struct{})
		}
		moved := j.moved
		f.mu.Unlock()
		var err error
		select {
		case <-moved:
		case <-timeout.C:
			err = errors.New("timed out waiting for download")
		case <-f.e.ctx.Done():
			err = errCancelled
		}
		f.mu.Lock()
		if err != nil {
			return err
		}
	}
}

// newJob must be called with f.mu held. It puts the job in inflight; the caller queues it.
func (f *File) newJob(b, prio int64, s *stream) *job {
	j := &job{f: f, blk: b, size: f.blockLen(b), prio: prio, index: -1, stream: s}
	f.inflight[b] = j
	return j
}

// signal wakes the readers waiting for j. Called with f.mu held.
func (j *job) signal() {
	if j.moved != nil {
		close(j.moved)
		j.moved = nil
	}
}

var trace = os.Getenv("GDS_TRACE") != ""

// noteRead updates stream detection and schedules read-ahead.
func (f *File) noteRead(off, end int64) {
	now := time.Now()
	if trace {
		log.Printf("TRACE read %s off=%d len=%d", f.id, off, end-off)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastUse = now
	var s *stream
	for _, st := range f.streams {
		if off >= st.next-(2<<20) && off <= st.next+(16<<20) {
			s = st
			break
		}
	}
	if s == nil {
		s = &stream{next: off, last: now}
		f.streams = append(f.streams, s)
		if len(f.streams) > maxStreams {
			sort.Slice(f.streams, func(i, j int) bool { return f.streams[i].last.After(f.streams[j].last) })
			for _, old := range f.streams[maxStreams:] {
				f.cancelStream(old)
			}
			f.streams = f.streams[:maxStreams]
		}
	}
	// Only new ground counts: reading the same spot again and again isn't playback.
	if end > s.next {
		s.seq += min(end-s.next, end-off)
		s.next = end
	}
	s.gap = max(now.Sub(s.last), s.gap*4/5)
	s.last = now
	if s.seq < minStreamBytes {
		return
	}
	// This is where the file is being read now: read-ahead for a place that went
	// quiet (where the user was before seeking) must not compete with it.
	for _, o := range f.streams {
		if o != s && o.quiet(now) {
			f.cancelStream(o)
		}
	}
	f.schedule(s)
}

// window is how far ahead of a stream to download. Called with File.mu held.
func (e *Engine) window(s *stream) int64 {
	return min(s.seq*4, e.maxAhead, max(e.limit.Load()/4, 64<<20))
}

// schedule queues read-ahead for a stream. Called with f.mu held.
func (f *File) schedule(s *stream) {
	window := f.e.window(s)
	from := s.next / blockSize
	to := min((s.next+window-1)/blockSize, f.nblk-1)
	for b := from; b <= to; b++ {
		if f.hasBlock(b) {
			continue
		}
		if j := f.inflight[b]; j != nil {
			j.stream = s
			continue
		}
		f.e.sched.push(f.newJob(b, prefetchBase+(b-from), s))
		s.ahead = true
	}
}

// cancelStream drops a stream's read-ahead, queued or under way, except blocks
// a reader is waiting for. Called with f.mu held.
func (f *File) cancelStream(s *stream) {
	if !s.ahead {
		return
	}
	s.ahead = false
	for b, j := range f.inflight {
		if j.stream != s || j.waiting > 0 || j.dropped {
			continue
		}
		if f.e.sched.remove(j) {
			delete(f.inflight, b)
			j.finished, j.err = true, errCancelled
			j.signal()
		} else if j.cancel != nil {
			j.dropped = true
			j.cancel()
		}
	}
}

// ---- workers ----------------------------------------------------------------

// parallel says how many read-ahead downloads may run at once. When every
// connection is slow the line itself is the limit: more downloads at a time
// would only make each block, and so the next one the player needs, arrive later.
func (e *Engine) parallel(workers int) int {
	r := load(&e.rate)
	if r == 0 {
		return workers
	}
	if r > 8<<20 && time.Now().UnixNano()-e.steady.Load() < int64(2*time.Second) {
		return 2 * workers // the line has room, and there is no picture to keep waiting
	}
	return max(2, min(workers, int(math.Ceil(r/(2<<20)*float64(workers)))))
}

func (e *Engine) worker(urgentOnly bool) {
	for {
		j := e.sched.pop(urgentOnly)
		if j == nil {
			return
		}
		r := &run{end: j.blk*blockSize + j.size}
		if !urgentOnly {
			e.extend(r, j)
		}
		for j != nil {
			err := e.download(j, r)
			next := e.sched.next(r, err == nil)
			if next == nil {
				e.sched.done(j)
			}
			j.f.finish(j, err)
			j = next
		}
		r.close()
	}
}

// extend adds the blocks after j to its run: about two seconds' worth, and few
// enough that every worker finds work in the stream's window.
func (e *Engine) extend(r *run, j *job) {
	f := j.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if j.stream == nil || j.waiting > 0 || j.stream.seq < steadyBytes {
		return
	}
	e.steady.Store(time.Now().UnixNano())
	n := min(maxRun, int64(load(&e.rate)*2/blockSize), e.window(j.stream)/blockSize/(2*e.workers))
	var more []*job
	for b := j.blk + 1; b < j.blk+n; b++ {
		q := f.inflight[b]
		if q == nil || q.stream != j.stream {
			break
		}
		more = append(more, q)
	}
	if n := e.sched.reserve(r, j, more); n > 0 {
		last := more[n-1]
		r.end = last.blk*blockSize + last.size
	}
}

func (f *File) finish(j *job, err error) {
	if err != nil {
		f.trim.Lock() // the unfinished block's data is thrown away below
		defer f.trim.Unlock()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.inflight, j.blk)
	if err == nil {
		f.setBlock(j.blk)
		f.used[j.blk] = f.e.tick()
		f.cached += j.size
		f.e.cached.Add(j.size)
	} else {
		if f.fd != nil && j.got > 0 {
			punchHole(f.fd, j.blk*blockSize, j.size)
		}
		if j.dropped {
			err = errCancelled
		} else if !errors.Is(err, errCancelled) {
			f.e.errors.Add(1)
			log.Printf("download %s block %d: %v", f.name, j.blk, err)
		}
	}
	j.err, j.finished = err, true
	j.signal()
}

// download fetches a job's block. It watches the connection: one that crawls is
// replaced, and when a reader is waiting a second one races it.
func (e *Engine) download(j *job, r *run) error {
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	f := j.f
	f.mu.Lock()
	j.cancel = cancel
	dropped := j.dropped
	err := f.ensureFD()
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if dropped {
		return errCancelled
	}
	if f.drv == nil {
		return errNotFound
	}

	ended := make(chan error, 2)
	meters := []*meter{{}}
	fetch := func(m *meter, r *run) { ended <- e.fetch(ctx, j, m, r) }
	go fetch(meters[0], r)
	running := 1
	wakes := e.wakes.Load()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case err := <-ended:
			running--
			if err != nil && running > 0 && !isFatal(err) {
				continue // the other connection may still make it
			}
			cancel()
			for ; running > 0; running-- {
				<-ended // nothing may write to the block after this
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if j.got >= j.size {
				return nil
			}
			return err
		case now := <-t.C:
			woke := e.wakes.Load() != wakes
			wakes = e.wakes.Load()
			for _, m := range meters {
				if woke {
					m.replace()
				} else if m.crawls(now, load(&e.rate), load(&e.firstByte)) {
					e.slowRetries.Add(1)
				}
			}
			if len(meters) == 1 && j.awaited(now) && meters[0].late(now, load(&e.rate), load(&e.firstByte)) {
				m := &meter{}
				meters = append(meters, m)
				running++
				e.raced.Add(1)
				go fetch(m, nil)
			}
		}
	}
}

func (j *job) awaited(now time.Time) bool {
	j.f.mu.Lock()
	defer j.f.mu.Unlock()
	return j.waiting > 0 && now.Sub(j.since) > 300*time.Millisecond
}

var errSlow = errors.New("connection too slow")

// fetch downloads the rest of a job's block, trying again until it is there.
// Every attempt carries on where the block's downloads have got to.
// Only the block's first connection fetches the rest of its run (r) as well.
func (e *Engine) fetch(ctx context.Context, j *job, m *meter, r *run) error {
	const patience = 5 // times a slow connection is replaced before we live with it
	buf := make([]byte, flushSize)
	failures, slow := 0, 0
	for {
		before := j.progress()
		err := e.fetchOnce(ctx, j, m, r, buf, slow < patience)
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return errCancelled
		case errors.Is(err, errSlow):
			slow++
			continue // at once: a new connection usually lands on a faster server
		case isFatal(err):
			return err
		}
		if j.progress() > before {
			failures = 0
		}
		if failures++; failures >= 10 {
			return err
		}
		if backoffCtx(ctx, failures, err) != nil {
			return errCancelled
		}
	}
}

func (j *job) progress() int64 {
	j.f.mu.Lock()
	defer j.f.mu.Unlock()
	return j.got
}

// fetchOnce is one request, on one connection, or the next part of a run's.
func (e *Engine) fetchOnce(ctx context.Context, j *job, m *meter, r *run, buf []byte, picky bool) (err error) {
	f := j.f
	at, base := j.progress(), j.blk*blockSize
	if at >= j.size {
		return nil // the other connection got there first
	}
	if r == nil {
		r = &run{end: base + j.size}
	}
	if r.body != nil && r.at != base+at {
		r.close()
	}
	goingOn := r.body != nil
	own := ctx
	if !goingOn {
		own, r.cancel = context.WithCancel(e.ctx) // the answer may outlive this block
	}
	// The block's own context still ends the request while the block is under way.
	stop := context.AfterFunc(ctx, r.cancel)
	defer func() {
		if !stop() || err != nil || r.at >= r.end {
			r.cancel()
			r.close()
		}
	}()
	m.begin(r.cancel, picky, goingOn)
	defer e.learn(m)
	if !goingOn {
		resp, err := f.drv.Range(own, f.id, base+at, r.end-base-at)
		if err != nil {
			if m.slow() {
				return errSlow
			}
			return err
		}
		if total := contentTotal(resp); total >= 0 && total != f.size {
			resp.Body.Close()
			return errChanged
		}
		r.body, r.at = resp.Body, base+at
	}
	pending := 0
	for at < j.size {
		n, rerr := r.body.Read(buf[pending:min(int64(len(buf)), j.size-at)])
		pending += n
		r.at += int64(n)
		m.add(n)
		if pending == len(buf) || at+int64(pending) == j.size || (rerr != nil && pending > 0) {
			if err := f.store(j, buf[:pending], at); err != nil {
				return err
			}
			at += int64(pending)
			e.downloaded.Add(int64(pending))
			pending = 0
		}
		if at >= j.size {
			if r.at >= r.end {
				// Take the end of the body too, so the connection can be used again.
				r.body.Read(buf[:1])
			}
			return nil
		}
		if rerr != nil {
			if m.slow() {
				return errSlow // body not drained: this connection is discarded
			}
			if rerr == io.EOF {
				return io.ErrUnexpectedEOF
			}
			return rerr
		}
	}
	return nil
}

// store writes downloaded bytes to the cache file and hands them to readers.
func (f *File) store(j *job, p []byte, at int64) error {
	f.mu.Lock()
	fd := f.fd // stays open while the job is in flight
	f.mu.Unlock()
	_, err := fd.WriteAt(p, j.blk*blockSize+at)
	if errors.Is(err, syscall.ENOSPC) {
		log.Printf("cache: the disk is full, making room")
		f.e.trimCache(f.e.cached.Load() - 512<<20)
		_, err = fd.WriteAt(p, j.blk*blockSize+at)
	}
	if err != nil {
		return &cacheError{err}
	}
	f.mu.Lock()
	if end := at + int64(len(p)); end > j.got {
		j.got = end
		j.signal()
	}
	f.mu.Unlock()
	return nil
}

// cacheError is a problem with this Mac's disk, not with the download.
type cacheError struct{ error }

func (e *cacheError) Unwrap() error { return e.error }

// meter follows one connection so that a slow one can be replaced.
type meter struct {
	mu     sync.Mutex
	start  time.Time // request sent
	first  time.Time // first bytes in
	last   time.Time // latest bytes in
	bytes  int64
	past   []int64 // bytes at each look, for the speed right now
	picky  bool
	cancel context.CancelFunc
	gaveUp bool
	warm   bool // more of an answer that was already coming in
}

func (m *meter) begin(cancel context.CancelFunc, picky, warm bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.start, m.first, m.last, m.bytes, m.past = now, time.Time{}, now, 0, m.past[:0]
	m.cancel, m.picky, m.gaveUp, m.warm = cancel, picky, false, warm
}

func (m *meter) add(n int) {
	if n == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = time.Now()
	if m.first.IsZero() {
		m.first = m.last
	}
	m.bytes += int64(n)
}

// replace ends the request so that it carries on over a new connection.
func (m *meter) replace() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		m.gaveUp = true
		m.cancel()
	}
}

func (m *meter) slow() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gaveUp
}

// crawls is called ten times a second. It ends the request when the connection
// has been far slower than usual for a while, or silent for a long time.
func (m *meter) crawls(now time.Time, rate, firstByte float64) bool {
	const looks, least = 15, 6 // judged on the last 1.5 s, but after 0.6 s of data already
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel == nil || m.gaveUp {
		return false
	}
	give := now.Sub(m.last) > max(15*time.Second, seconds(10*firstByte)) // silent
	if m.first.IsZero() {
		give = give || (m.picky && now.Sub(m.start) > max(1500*time.Millisecond, seconds(4*firstByte)))
	} else {
		m.past = append(m.past, m.bytes)
		if n := min(len(m.past)-1, looks); m.picky && n >= least {
			// A quarter of a connection's usual speed, but never pickier than 2 MB/s.
			floor := min(rate/4, 2<<20)
			if rate == 0 {
				floor = 256 << 10
			}
			speed := float64(m.bytes-m.past[len(m.past)-1-n]) / (float64(n) * 0.1)
			give = give || speed < floor
		}
	}
	if give {
		m.gaveUp = true
		m.cancel()
	}
	return give
}

// late says whether a connection a reader is waiting on looks like a bad draw,
// so that racing it with a second one is worth the extra data.
func (m *meter) late(now time.Time, rate, firstByte float64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.start.IsZero() {
		return false
	}
	if m.first.IsZero() {
		wait := time.Second
		if firstByte > 0 {
			wait = max(500*time.Millisecond, seconds(2*firstByte))
		}
		return now.Sub(m.start) > wait
	}
	el := now.Sub(m.first).Seconds()
	return rate > 0 && el > 0.3 && float64(m.bytes)/el < rate/3
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// learn updates what a normal connection looks like. Slow ones count as well:
// when all of them are slow, that is what this line gives.
func (e *Engine) learn(m *meter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if m.first.IsZero() {
		return
	}
	if !m.warm {
		average(&e.firstByte, m.first.Sub(m.start).Seconds())
	}
	if el := now.Sub(m.first).Seconds(); el > 0.02 && (m.bytes >= 1<<20 || el > 1) {
		average(&e.rate, float64(m.bytes)/el)
	}
}

func load(a *atomic.Uint64) float64 { return math.Float64frombits(a.Load()) }

// average moves a running average a fifth of the way to v.
func average(a *atomic.Uint64, v float64) {
	for {
		old := a.Load()
		cur := math.Float64frombits(old)
		nv := v
		if cur > 0 {
			nv = cur*0.8 + v*0.2
		}
		if a.CompareAndSwap(old, math.Float64bits(nv)) {
			return
		}
	}
}

// ---- housekeeping ------------------------------------------------------------

func (e *Engine) janitor() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	wall := time.Now().Round(0) // no monotonic part: it stands still while the Mac sleeps
	for n := 1; ; n++ {
		select {
		case <-e.ctx.Done():
			return
		case <-tick.C:
		}
		now := time.Now()
		if gap := now.Round(0).Sub(wall); gap > 20*time.Second {
			log.Printf("woke up after %v: opening new connections", gap.Round(time.Second))
			e.dropConnections()
		}
		wall = now.Round(0)
		for _, f := range e.allFiles() {
			f.mu.Lock()
			for _, s := range f.streams {
				// Stop read-ahead for streams nobody is reading any more.
				if idle := now.Sub(s.last); idle > streamIdle || (f.opens == 0 && idle > 2*time.Second) {
					f.cancelStream(s)
				}
			}
			f.mu.Unlock()
		}
		if n%5 == 0 {
			e.checkLimit()
		}
		if n%60 == 0 {
			e.closeIdle(now)
		}
	}
}

// dropConnections forgets kept-open connections (they are dead after sleep or a
// network change) and moves running downloads to new ones.
func (e *Engine) dropConnections() {
	e.wakes.Add(1)
	for _, d := range e.drives {
		d.client.CloseIdleConnections()
	}
}

func (e *Engine) allFiles() []*File {
	e.mu.Lock()
	defer e.mu.Unlock()
	files := make([]*File, 0, len(e.files))
	for _, f := range e.files {
		files = append(files, f)
	}
	return files
}

// closeIdle closes cache files that weren't used for a while, and forgets files
// with nothing left in the cache, so browsing thousands of files leaves nothing behind.
func (e *Engine) closeIdle(now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for key, f := range e.files {
		if !f.trim.TryLock() {
			continue
		}
		f.mu.Lock()
		if f.opens == 0 && len(f.inflight)+len(f.pins) == 0 && now.Sub(f.lastUse) > idleFile {
			if f.fd != nil {
				f.fd.Close()
				f.fd = nil
			}
			if f.cached == 0 {
				os.Remove(f.path)
				delete(e.files, key)
			}
		}
		f.mu.Unlock()
		f.trim.Unlock()
	}
}

// diskFree returns the free bytes on dir's disk, or -1.
func diskFree(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// checkLimit works out how big the cache may be right now (the chosen size, or
// less when the disk is filling up) and trims it.
func (e *Engine) checkLimit() {
	limit := e.cacheMax
	if free := e.freeDisk(e.cacheDir); free >= 0 {
		limit = min(limit, max(e.cached.Load()+free-minFreeDisk, min(minCache, e.cacheMax)))
	}
	e.limit.Store(limit)
	if e.cached.Load() > limit {
		e.trimCache(limit * 9 / 10)
	}
}

// trimCache throws away the blocks that were read longest ago, in open files as
// well, until at most target bytes are left.
func (e *Engine) trimCache(target int64) {
	e.trimMu.Lock()
	defer e.trimMu.Unlock()
	type block struct {
		f    *File
		b    int64
		used uint32
	}
	var blocks []block
	for _, f := range e.allFiles() {
		f.mu.Lock()
		if !f.noPunch || (f.opens == 0 && len(f.inflight) == 0) {
			for b := int64(0); b < f.nblk; b++ {
				if f.hasBlock(b) && f.pins[b] == 0 {
					blocks = append(blocks, block{f, b, f.used[b]})
				}
			}
		}
		f.mu.Unlock()
	}
	sort.Slice(blocks, func(i, j int) bool {
		if blocks[i].used != blocks[j].used {
			return blocks[i].used < blocks[j].used
		}
		return blocks[i].b < blocks[j].b
	})
	excess := e.cached.Load() - target
	drop := map[*File][]int64{}
	for _, bl := range blocks {
		if excess <= 0 {
			break
		}
		drop[bl.f] = append(drop[bl.f], bl.b)
		excess -= bl.f.blockLen(bl.b)
	}
	for f, bs := range drop {
		if freed := f.discard(bs); freed > 0 {
			log.Printf("cache: dropped %d MB of %s", freed>>20, f.name)
		}
	}
}

// discard removes blocks from the cache file and returns the bytes freed.
func (f *File) discard(blocks []int64) (freed int64) {
	f.trim.Lock()
	defer f.trim.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	var bytes int64
	for _, b := range blocks {
		bytes += f.blockLen(b)
	}
	if f.opens == 0 && len(f.inflight)+len(f.pins) == 0 && (bytes >= f.cached || f.noPunch) {
		if f.fd != nil {
			f.fd.Close()
			f.fd = nil
		}
		os.Remove(f.path)
		freed = f.cached
		f.forget()
		f.streams = nil
		return freed
	}
	if f.noPunch || f.ensureFD() != nil {
		return 0
	}
	for _, b := range blocks {
		if !f.hasBlock(b) || f.pins[b] > 0 {
			continue
		}
		if err := punchHole(f.fd, b*blockSize, f.blockLen(b)); err != nil {
			log.Printf("cache: this disk can't free part of a file (%v)", err)
			f.noPunch = true
			break
		}
		f.clearBlock(b)
		freed += f.blockLen(b)
	}
	f.cached -= freed
	f.e.cached.Add(-freed)
	return freed
}

// ---- status -----------------------------------------------------------------

type fileStatus struct {
	Name     string  `json:"name"`
	Opens    int     `json:"opens"`
	CachedMB int64   `json:"cached_mb"`
	Inflight int     `json:"inflight"`
	Streams  []int64 `json:"stream_positions_mb"`
}

type status struct {
	Version       string        `json:"version"`
	Pid           int           `json:"pid"`
	State         string        `json:"state"` // starting, waiting, mounted, sign_in
	DownloadedMB  int64         `json:"downloaded_mb"`
	ConnSpeedMBps float64       `json:"typical_connection_mb_s"`
	SlowRetries   int64         `json:"slow_connection_retries"`
	Raced         int64         `json:"raced_downloads"`
	Errors        int64         `json:"errors"`
	Queued        int           `json:"queued_blocks"`
	CacheMB       int64         `json:"cache_mb"`
	CacheLimitMB  int64         `json:"cache_limit_mb"`
	OpenFiles     []fileStatus  `json:"open_files"`
	Accounts      []acctStatus  `json:"accounts"`
	Listings      int64         `json:"folder_listings"`
	Uploads       uploadStatus  `json:"uploads"`
	Problem       *problem      `json:"problem,omitempty"` // the last failed read
	Items         []itemProblem `json:"unavailable_items,omitempty"`
	Keeps         []keepNote    `json:"keeps"`
	LimitMB       int64         `json:"limit_mb"`
}

// Reading says whether a player (or Finder) is reading from the drive right now.
func (e *Engine) Reading() bool {
	for _, f := range e.allFiles() {
		f.mu.Lock()
		on := f.opens > 0 && time.Since(f.lastUse) < 10*time.Second
		for _, s := range f.streams {
			on = on || (f.opens > 0 && time.Since(s.last) < 10*time.Second)
		}
		f.mu.Unlock()
		if on {
			return true
		}
	}
	return false
}

func (e *Engine) Status() status {
	st := status{
		DownloadedMB:  e.downloaded.Load() >> 20,
		ConnSpeedMBps: math.Round(load(&e.rate)/(1<<20)*10) / 10,
		SlowRetries:   e.slowRetries.Load(),
		Raced:         e.raced.Load(),
		Errors:        e.errors.Load(),
		Queued:        e.sched.len(),
		CacheMB:       e.cached.Load() >> 20,
		CacheLimitMB:  e.limit.Load() >> 20,
		Problem:       e.problem.Load(),
	}
	for _, f := range e.allFiles() {
		f.mu.Lock()
		if f.opens > 0 || len(f.inflight) > 0 {
			fs := fileStatus{Name: f.name, Opens: f.opens, CachedMB: f.cached >> 20, Inflight: len(f.inflight)}
			for _, s := range f.streams {
				if time.Since(s.last) < streamIdle {
					fs.Streams = append(fs.Streams, s.next>>20)
				}
			}
			st.OpenFiles = append(st.OpenFiles, fs)
		}
		f.mu.Unlock()
	}
	sort.Slice(st.OpenFiles, func(i, j int) bool { return st.OpenFiles[i].Name < st.OpenFiles[j].Name })
	return st
}

// ---- priority queue ------------------------------------------------------------

type scheduler struct {
	mu     sync.Mutex
	cond   *sync.Cond
	h      jobHeap
	seq    uint64
	active int        // read-ahead downloads running
	limit  func() int // how many may run
	closed bool
}

func newScheduler(limit func() int) *scheduler {
	s := &scheduler{limit: limit}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *scheduler) push(j *job) {
	s.mu.Lock()
	s.seq++
	j.seq = s.seq
	heap.Push(&s.h, j)
	s.mu.Unlock()
	s.cond.Broadcast() // not every worker takes every job
}

func (s *scheduler) bump(j *job, prio int64) {
	s.mu.Lock()
	if j.index >= 0 && prio < j.prio {
		j.prio = prio
		heap.Fix(&s.h, j.index)
	} else if r := j.run; r != nil && r.jobs[0] != j { // too long until its turn in the run
		j.run, j.prio = nil, prio
		heap.Push(&s.h, j)
	}
	s.mu.Unlock()
	s.cond.Broadcast()
}

func (s *scheduler) remove(j *job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.run != nil {
		j.run = nil
		return true
	}
	if j.index < 0 {
		return false
	}
	heap.Remove(&s.h, j.index)
	return true
}

// pop waits for the next job. An urgentOnly worker leaves read-ahead to the others.
func (s *scheduler) pop(urgentOnly bool) *job {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		if s.closed {
			return nil
		}
		if len(s.h) > 0 {
			if s.h[0].prio < prefetchBase {
				return heap.Pop(&s.h).(*job)
			}
			if !urgentOnly && s.active < s.limit() {
				s.active++
				j := heap.Pop(&s.h).(*job)
				j.counted = true
				return j
			}
		}
		s.cond.Wait()
	}
}

// reserve takes the queued jobs that follow j into its run, up to the first that
// isn't in the queue any more, and returns how many.
func (s *scheduler) reserve(r *run, j *job, more []*job) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !j.counted {
		return 0 // urgent
	}
	for i, q := range more {
		if q.index < 0 || q.prio < prefetchBase {
			return i
		}
		heap.Remove(&s.h, q.index)
		q.run = r
		r.jobs = append(r.jobs, q)
	}
	return len(more)
}

// next returns the run's next job, or nil when the run ends here: it is done, it
// went wrong, or the job was needed elsewhere. What is left goes back to the queue.
func (s *scheduler) next(r *run, ok bool) *job {
	s.mu.Lock()
	defer s.mu.Unlock()
	jobs := r.jobs
	r.jobs = nil
	if len(jobs) == 0 {
		return nil
	}
	if q := jobs[0]; ok && !s.closed && q.run == r {
		q.run, q.counted = nil, true // takes over the place of the one before it
		r.jobs = jobs[1:]
		return q
	}
	for _, q := range jobs {
		if q.run == r {
			q.run = nil
			heap.Push(&s.h, q)
		}
	}
	s.cond.Broadcast()
	return nil
}

func (s *scheduler) done(j *job) {
	s.mu.Lock()
	if j.counted {
		s.active--
	}
	s.mu.Unlock()
	s.cond.Broadcast()
}

func (s *scheduler) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cond.Broadcast()
}

func (s *scheduler) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.h.Len()
}

type jobHeap []*job

func (h jobHeap) Len() int { return len(h) }
func (h jobHeap) Less(i, j int) bool {
	if h[i].prio != h[j].prio {
		return h[i].prio < h[j].prio
	}
	return h[i].seq < h[j].seq
}
func (h jobHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *jobHeap) Push(x any) {
	j := x.(*job)
	j.index = len(*h)
	*h = append(*h, j)
}
func (h *jobHeap) Pop() any {
	old := *h
	n := len(old)
	j := old[n-1]
	old[n-1] = nil
	j.index = -1
	*h = old[:n-1]
	return j
}
