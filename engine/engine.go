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
	"time"
)

// ---------------------------------------------------------------------------
// Design
//
// Files are split into 4 MiB blocks cached in a sparse file on disk.
//
//   * A read that needs a missing block makes it URGENT: it jumps the queue.
//   * Reads are grouped into "streams" (runs of roughly sequential reads).
//     Only a stream that has read a meaningful amount sequentially gets
//     read-ahead, and the read-ahead window grows with it. Isolated probes
//     (thumbnailers, Spotlight, players scanning the index) fetch only the
//     blocks they touch — they can't trigger huge downloads.
//   * Read-ahead blocks are fetched by a pool of parallel workers, each on its
//     own HTTP/1.1 connection, nearest blocks first.
//   * A download that is much slower than recent ones is cancelled and retried
//     on a new connection (Google sometimes hands out a slow front-end).
//   * When a stream becomes "playing", queued read-ahead of other streams in
//     the same file that went quiet is cancelled (the user seeked away).
// ---------------------------------------------------------------------------

const (
	blockSize      = 4 << 20
	prefetchBase   = int64(1_000_000)
	minStreamBytes = 1 << 20  // sequential bytes before any read-ahead
	playingBytes   = 16 << 20 // sequential bytes before a stream counts as "playing"
	streamIdle     = 8 * time.Second
	maxStreams     = 8
)

var errCancelled = errors.New("cancelled")

type Engine struct {
	drives   map[string]*Drive // by account ID
	cacheDir string
	maxAhead int64
	cacheMax int64
	sched    *scheduler

	mu    sync.Mutex
	files map[string]*File

	// stats
	downloaded  atomic.Int64
	rateEWMA    atomic.Uint64 // float64 bits: per-request bytes/sec
	slowRetries atomic.Int64
	errors      atomic.Int64
}

type File struct {
	e    *Engine
	drv  *Drive
	id   string
	name string
	size int64
	nblk int64

	mu       sync.Mutex
	fd       *os.File
	have     []uint64
	inflight map[int64]*job
	streams  []*stream
	opens    int
	lastUse  time.Time
	cached   int64
}

type stream struct {
	next    int64 // offset right after the last read
	seq     int64 // bytes read sequentially
	last    time.Time
	playing bool
}

type job struct {
	f       *File
	blk     int64
	prio    int64
	seq     uint64
	index   int // position in heap; -1 when not queued
	stream  *stream
	done    chan struct{}
	err     error
	started bool
}

func NewEngine(drives map[string]*Drive, cacheDir string, maxAhead, cacheMax int64, workers int) (*Engine, error) {
	if err := os.RemoveAll(cacheDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, err
	}
	e := &Engine{drives: drives, cacheDir: cacheDir, maxAhead: maxAhead, cacheMax: cacheMax,
		sched: newScheduler(), files: map[string]*File{}}
	for i := 0; i < workers; i++ {
		go e.worker()
	}
	go e.janitor()
	return e, nil
}

// Open returns the cached File for a node and counts the open.
func (e *Engine) Open(n *Node) *File {
	e.mu.Lock()
	f := e.files[n.ID]
	if f == nil {
		nblk := (n.Size + blockSize - 1) / blockSize
		f = &File{e: e, drv: e.drives[n.Acct], id: n.ID, name: n.Name, size: n.Size, nblk: nblk,
			have: make([]uint64, (nblk+63)/64), inflight: map[int64]*job{}}
		e.files[n.ID] = f
	}
	e.mu.Unlock()
	f.mu.Lock()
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

// ensureFD must be called with f.mu held.
func (f *File) ensureFD() error {
	if f.fd != nil {
		return nil
	}
	fd, err := os.OpenFile(filepath.Join(f.e.cacheDir, safeName(f.id)), os.O_RDWR|os.O_CREATE, 0o600)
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
	end := off + int64(len(p))
	if end > f.size {
		end = f.size
	}
	first, last := off/blockSize, (end-1)/blockSize
	f.noteRead(off, end)

	// Request all missing blocks urgently first, then wait for them.
	jobs := make([]*job, 0, last-first+1)
	for b := first; b <= last; b++ {
		if j := f.request(b); j != nil {
			jobs = append(jobs, j)
		}
	}
	for _, j := range jobs {
		if err := f.wait(j); err != nil {
			f.e.errors.Add(1)
			log.Printf("read %s @%d: %v", f.name, off, err)
			return 0, err
		}
	}
	f.mu.Lock()
	err := f.ensureFD()
	fd := f.fd
	f.mu.Unlock()
	if err != nil {
		return 0, err
	}
	n, err := fd.ReadAt(p[:end-off], off)
	if err == io.EOF {
		err = nil
	}
	return n, err
}

// request returns a job to wait on, or nil if the block is already cached.
func (f *File) request(b int64) *job {
	f.mu.Lock()
	if f.hasBlock(b) {
		f.mu.Unlock()
		return nil
	}
	j := f.inflight[b]
	if j == nil {
		j = f.newJob(b, 0, nil)
		f.inflight[b] = j
		f.mu.Unlock()
		f.e.sched.push(j)
		return j
	}
	f.mu.Unlock()
	f.e.sched.bump(j, 0) // make queued read-ahead urgent
	return j
}

func (f *File) wait(j *job) error {
	for tries := 0; ; tries++ {
		select {
		case <-j.done:
		case <-time.After(180 * time.Second):
			return errors.New("timed out waiting for download")
		}
		if j.err == nil {
			return nil
		}
		if !errors.Is(j.err, errCancelled) || tries > 5 {
			return j.err
		}
		if j = f.request(j.blk); j == nil {
			return nil
		}
	}
}

// newJob must be called with f.mu held.
func (f *File) newJob(b, prio int64, s *stream) *job {
	return &job{f: f, blk: b, prio: prio, index: -1, stream: s, done: make(chan struct{})}
}

// noteRead updates stream detection and schedules read-ahead.
var trace = os.Getenv("GDS_TRACE") != ""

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
		s = &stream{next: end}
		f.streams = append(f.streams, s)
		if len(f.streams) > maxStreams {
			sort.Slice(f.streams, func(i, j int) bool { return f.streams[i].last.After(f.streams[j].last) })
			for _, old := range f.streams[maxStreams:] {
				f.cancelStream(old)
			}
			f.streams = f.streams[:maxStreams]
		}
	}
	s.seq += end - off
	if end > s.next {
		s.next = end
	}
	s.last = now
	if !s.playing && s.seq >= playingBytes {
		s.playing = true
		// The user is watching here now: drop read-ahead queued for streams
		// that went quiet (e.g. where they were before seeking).
		for _, o := range f.streams {
			if o != s && now.Sub(o.last) > 2*time.Second {
				f.cancelStream(o)
				o.playing = false
				o.seq = 0
			}
		}
	}
	f.schedule(s)
}

// schedule queues read-ahead for a stream. Called with f.mu held.
func (f *File) schedule(s *stream) {
	if s.seq < minStreamBytes {
		return
	}
	window := s.seq * 4
	if window > f.e.maxAhead {
		window = f.e.maxAhead
	}
	from := s.next / blockSize
	to := (s.next + window - 1) / blockSize
	if to >= f.nblk {
		to = f.nblk - 1
	}
	for b := from; b <= to; b++ {
		if f.hasBlock(b) {
			continue
		}
		if j := f.inflight[b]; j != nil {
			if j.stream == nil || j.stream != s {
				j.stream = s
			}
			continue
		}
		j := f.newJob(b, prefetchBase+(b-from), s)
		f.inflight[b] = j
		f.e.sched.push(j)
	}
}

// cancelStream removes still-queued read-ahead of a stream. Called with f.mu held.
func (f *File) cancelStream(s *stream) {
	for b, j := range f.inflight {
		if j.stream == s && j.prio >= prefetchBase && f.e.sched.remove(j) {
			delete(f.inflight, b)
			j.err = errCancelled
			close(j.done)
		}
	}
}

// ---- workers ----------------------------------------------------------------

func (e *Engine) worker() {
	buf := make([]byte, blockSize)
	for {
		j := e.sched.pop()
		f := j.f
		off := j.blk * blockSize
		n := int64(blockSize)
		if off+n > f.size {
			n = f.size - off
		}
		err := e.fetch(f.drv, f.id, off, buf[:n])
		if err == nil {
			f.mu.Lock()
			if err = f.ensureFD(); err == nil {
				_, err = f.fd.WriteAt(buf[:n], off)
			}
			f.mu.Unlock()
		}
		f.mu.Lock()
		delete(f.inflight, j.blk)
		if err == nil {
			f.setBlock(j.blk)
			f.cached += n
		} else {
			e.errors.Add(1)
			log.Printf("download %s block %d: %v", f.name, j.blk, err)
		}
		j.err = err
		close(j.done)
		f.mu.Unlock()
	}
}

func (e *Engine) fetch(d *Drive, id string, off int64, buf []byte) error {
	var last error
	for attempt := 0; attempt < 10; attempt++ {
		if attempt > 0 {
			backoff(attempt, last)
		}
		strict := attempt < 5 // later attempts accept slow connections
		err := e.fetchOnce(d, id, off, buf, strict)
		if err == nil {
			return nil
		}
		last = err
		if isFatal(err) {
			return err
		}
	}
	return last
}

var errSlow = errors.New("connection too slow")

func (e *Engine) fetchOnce(d *Drive, id string, off int64, buf []byte, strict bool) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	var got atomic.Int64
	var slow atomic.Bool
	if strict {
		threshold := e.slowThreshold()
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			t := time.NewTicker(250 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					el := time.Since(start).Seconds()
					if el > 2 && float64(got.Load())/el < threshold {
						slow.Store(true)
						cancel()
						return
					}
				}
			}
		}()
	}
	if d == nil {
		return errNotFound
	}
	resp, err := d.Range(ctx, id, off, int64(len(buf)))
	if err != nil {
		if slow.Load() {
			e.slowRetries.Add(1)
			return errSlow
		}
		return err
	}
	defer resp.Body.Close()
	var n int
	for n < len(buf) {
		m, err := resp.Body.Read(buf[n:])
		n += m
		got.Store(int64(n))
		if err == io.EOF {
			break
		}
		if err != nil {
			if slow.Load() {
				e.slowRetries.Add(1)
				return errSlow // body not drained: connection is discarded, next try gets a new one
			}
			return err
		}
	}
	if n != len(buf) {
		return io.ErrUnexpectedEOF
	}
	e.downloaded.Add(int64(n))
	if el := time.Since(start).Seconds(); el > 0.05 && n >= blockSize/2 {
		e.updateRate(float64(n) / el)
	}
	return nil
}

func (e *Engine) updateRate(r float64) {
	for {
		old := e.rateEWMA.Load()
		cur := math.Float64frombits(old)
		nv := r
		if cur > 0 {
			nv = cur*0.8 + r*0.2
		}
		if e.rateEWMA.CompareAndSwap(old, math.Float64bits(nv)) {
			return
		}
	}
}

// slowThreshold: a download is "slow" below 25% of the typical per-connection
// speed, clamped to [256 KB/s, 2 MB/s].
func (e *Engine) slowThreshold() float64 {
	t := math.Float64frombits(e.rateEWMA.Load()) * 0.25
	return math.Max(256<<10, math.Min(t, 2<<20))
}

// ---- housekeeping ------------------------------------------------------------

func (e *Engine) janitor() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	n := 0
	for now := range tick.C {
		e.mu.Lock()
		files := make([]*File, 0, len(e.files))
		for _, f := range e.files {
			files = append(files, f)
		}
		e.mu.Unlock()
		// Stop read-ahead for streams nobody is reading any more.
		for _, f := range files {
			f.mu.Lock()
			for _, s := range f.streams {
				if now.Sub(s.last) > streamIdle {
					f.cancelStream(s)
				}
			}
			f.mu.Unlock()
		}
		if n++; n%30 == 0 {
			e.evict(files)
		}
	}
}

// evict deletes cache files of closed files, least recently used first,
// until the cache is under its size limit.
func (e *Engine) evict(files []*File) {
	var total int64
	for _, f := range files {
		f.mu.Lock()
		total += f.cached
		f.mu.Unlock()
	}
	if total <= e.cacheMax {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].lastUse.Before(files[j].lastUse) })
	for _, f := range files {
		if total <= e.cacheMax*9/10 {
			break
		}
		f.mu.Lock()
		if f.opens == 0 && len(f.inflight) == 0 && f.cached > 0 {
			if f.fd != nil {
				f.fd.Close()
				f.fd = nil
			}
			os.Remove(filepath.Join(e.cacheDir, safeName(f.id)))
			for i := range f.have {
				f.have[i] = 0
			}
			total -= f.cached
			log.Printf("cache: evicted %s (%d MB)", f.name, f.cached>>20)
			f.cached = 0
			f.streams = nil
		}
		f.mu.Unlock()
	}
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
	DownloadedMB  int64        `json:"downloaded_mb"`
	ConnSpeedMBps float64      `json:"typical_connection_mb_s"`
	SlowRetries   int64        `json:"slow_connection_retries"`
	Errors        int64        `json:"errors"`
	Queued        int          `json:"queued_blocks"`
	CacheMB       int64        `json:"cache_mb"`
	OpenFiles     []fileStatus `json:"open_files"`
	Accounts      []acctStatus `json:"accounts"`
	Listings      int64        `json:"folder_listings"`
}

func (e *Engine) Status() status {
	st := status{
		DownloadedMB:  e.downloaded.Load() >> 20,
		ConnSpeedMBps: math.Round(math.Float64frombits(e.rateEWMA.Load())/(1<<20)*10) / 10,
		SlowRetries:   e.slowRetries.Load(),
		Errors:        e.errors.Load(),
		Queued:        e.sched.len(),
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, f := range e.files {
		f.mu.Lock()
		st.CacheMB += f.cached >> 20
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
	return st
}

// ---- priority queue ------------------------------------------------------------

type scheduler struct {
	mu   sync.Mutex
	cond *sync.Cond
	h    jobHeap
	seq  uint64
}

func newScheduler() *scheduler {
	s := &scheduler{}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *scheduler) push(j *job) {
	s.mu.Lock()
	s.seq++
	j.seq = s.seq
	heap.Push(&s.h, j)
	s.mu.Unlock()
	s.cond.Signal()
}

func (s *scheduler) bump(j *job, prio int64) {
	s.mu.Lock()
	if j.index >= 0 && prio < j.prio {
		j.prio = prio
		heap.Fix(&s.h, j.index)
	}
	s.mu.Unlock()
}

func (s *scheduler) remove(j *job) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.index < 0 {
		return false
	}
	heap.Remove(&s.h, j.index)
	return true
}

func (s *scheduler) pop() *job {
	s.mu.Lock()
	for s.h.Len() == 0 {
		s.cond.Wait()
	}
	j := heap.Pop(&s.h).(*job)
	j.started = true
	s.mu.Unlock()
	return j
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
