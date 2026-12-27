package main

// Unzip: unpack a .zip that lives on Drive into a new folder next to it.
//
// Google Drive can't unzip on its servers, so the bytes pass through the Mac,
// but nothing touches the disk: the zip's table of contents (at the end of the
// file) is read with range requests, each file inside is inflated as it is
// downloaded, and streamed straight into a resumable upload.

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---- reading the zip in place -------------------------------------------------

const (
	zipChunk    = 8 << 20 // bytes per range request
	zipAhead    = 3       // chunks fetched ahead of the reader
	zipKeep     = 16      // chunks kept in memory (128 MB)
	uploadChunk = 32 << 20
)

// remoteFile is an io.ReaderAt over a Drive file. It fetches fixed chunks and
// reads ahead, so inflating a file inside the zip runs at download speed.
type remoteFile interface {
	Range(ctx context.Context, id string, off, n int64) (*http.Response, error)
}

type zipSource struct {
	ctx  context.Context
	d    remoteFile
	id   string
	size int64

	mu     sync.Mutex
	chunks map[int64]*zipChunkData
	used   int64 // clock for LRU
}

type zipChunkData struct {
	ready chan struct{}
	data  []byte
	err   error
	last  int64
}

func newZipSource(ctx context.Context, d remoteFile, id string, size int64) *zipSource {
	return &zipSource{ctx: ctx, d: d, id: id, size: size, chunks: map[int64]*zipChunkData{}}
}

// downloadError is Google failing to deliver the zip, as opposed to something
// wrong inside it: the job stops instead of skipping one file after another.
type downloadError struct{ error }

func (e *downloadError) Unwrap() error { return e.error }

func (z *zipSource) ReadAt(p []byte, off int64) (int, error) {
	if off >= z.size {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && off < z.size {
		idx := off / zipChunk
		c := z.chunk(idx, true)
		select {
		case <-c.ready:
		case <-z.ctx.Done():
			return n, z.ctx.Err()
		}
		if c.err != nil {
			z.mu.Lock()
			delete(z.chunks, idx) // let a later read try again
			z.mu.Unlock()
			return n, &downloadError{c.err}
		}
		k := copy(p[n:], c.data[off-idx*zipChunk:])
		n += k
		off += int64(k)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// chunk returns chunk idx, starting its download if needed; ahead also starts
// the next few so they're ready when the reader gets there.
func (z *zipSource) chunk(idx int64, ahead bool) *zipChunkData {
	z.mu.Lock()
	defer z.mu.Unlock()
	c := z.start(idx)
	if ahead {
		for i := idx + 1; i <= idx+zipAhead && i*zipChunk < z.size; i++ {
			z.start(i)
		}
	}
	return c
}

func (z *zipSource) start(idx int64) *zipChunkData {
	z.used++
	if c, ok := z.chunks[idx]; ok {
		c.last = z.used
		return c
	}
	if len(z.chunks) >= zipKeep { // drop the least recently used finished chunk
		var old int64 = -1
		for i, c := range z.chunks {
			select {
			case <-c.ready:
				if old < 0 || c.last < z.chunks[old].last {
					old = i
				}
			default:
			}
		}
		if old >= 0 {
			delete(z.chunks, old)
		}
	}
	c := &zipChunkData{ready: make(chan struct{}), last: z.used}
	z.chunks[idx] = c
	off := idx * zipChunk
	n := min(int64(zipChunk), z.size-off)
	go func() {
		c.data, c.err = z.fetch(off, n)
		close(c.ready)
	}()
	return c
}

func (z *zipSource) fetch(off, n int64) ([]byte, error) {
	var last error
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 && backoffCtx(z.ctx, attempt, last) != nil {
			return nil, z.ctx.Err()
		}
		buf, err := z.fetchOnce(off, n)
		if err == nil {
			return buf, nil
		}
		if last = err; isFatal(err) || z.ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, last
}

func (z *zipSource) fetchOnce(off, n int64) ([]byte, error) {
	ctx, cancel := context.WithCancel(z.ctx)
	defer cancel()
	// A connection that goes silent (sleep, a network change) would hang here for minutes.
	stalled := time.AfterFunc(stallTime, cancel)
	defer stalled.Stop()
	resp, err := z.d.Range(ctx, z.id, off, n)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if total := contentTotal(resp); total >= 0 && total != z.size {
		return nil, errChanged
	}
	buf := make([]byte, n)
	for got := 0; got < len(buf); {
		m, err := resp.Body.Read(buf[got:])
		if got += m; m > 0 {
			stalled.Reset(stallTime)
		}
		if err != nil && got < len(buf) {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
	}
	return buf, nil
}

const stallTime = 30 * time.Second

// ---- uploading ------------------------------------------------------------------

// Upload creates a file named name in parentID from r (exactly size bytes),
// using Drive's resumable upload so a dropped connection only resends a chunk.
// Errors from r come back unchanged, and then no file is created.
func (d *Drive) Upload(ctx context.Context, parentID, name string, size int64, mtime time.Time, r io.Reader, progress func(int64)) (*Node, error) {
	parentID, err := d.realID(ctx, parentID)
	if err != nil {
		return nil, err
	}
	session, err := d.newSession(ctx, parentID, name, size, mtime)
	if err != nil {
		return nil, err
	}

	buf := make([]byte, min(int64(uploadChunk), max(size, 1)))
	var sent int64 // bytes Google has confirmed
	retries := 0
	for sent < size || size == 0 {
		want := min(int64(len(buf)), size-sent)
		n, err := io.ReadFull(r, buf[:want])
		if err == nil && sent+int64(n) == size {
			// The end of the data comes with its checksum: look at it before the last
			// chunk goes out, because that chunk is what makes the file appear on Drive.
			if _, end := io.ReadFull(r, make([]byte, 1)); end != io.EOF {
				if err = end; end == nil {
					err = errTooLong
				}
			}
		}
		if err != nil {
			return nil, err
		}
		chunk, start := buf[:n], sent
		needStatus := false
		for {
			var node *Node
			var got int64
			var err error
			if needStatus { // after a failure, ask Google how much arrived
				node, got, err = d.putChunk(ctx, session, nil, -1, size)
			} else {
				node, got, err = d.putChunk(ctx, session, chunk, start, size)
			}
			if err != nil {
				if isFatal(err) || ctx.Err() != nil {
					return nil, err
				}
				if retries++; retries > 12 || backoffCtx(ctx, min(retries, 5), err) != nil {
					return nil, err
				}
				needStatus = true
				continue
			}
			needStatus = false
			if node != nil {
				if progress != nil {
					progress(size - sent)
				}
				return node, nil
			}
			if got < start || got > start+int64(len(chunk)) {
				return nil, fmt.Errorf("drive: upload of %s lost its place", name)
			}
			if progress != nil {
				progress(got - sent)
			}
			if got > sent {
				retries = 0 // a long upload may meet many hiccups, just not many in a row
			}
			chunk, start, sent = chunk[got-start:], got, got
			if len(chunk) == 0 {
				break
			}
		}
	}
	return nil, fmt.Errorf("drive: upload of %s didn't finish", name)
}

// newSession announces an upload to Google and returns the address to send it to.
func (d *Drive) newSession(ctx context.Context, parentID, name string, size int64, mtime time.Time) (string, error) {
	meta := map[string]any{"name": driveName(name), "parents": []string{parentID}}
	if !mtime.IsZero() {
		meta["modifiedTime"] = mtime.UTC().Format(time.RFC3339)
	}
	body, _ := json.Marshal(meta)
	initURL := d.apiBase + "/upload/drive/v3/files?uploadType=resumable&supportsAllDrives=true&fields=" + nodeFields

	// Creating a session makes nothing on Drive yet, so it's safe to retry.
	var session string
	var last error
	for attempt := 0; attempt < 6 && session == ""; attempt++ {
		if attempt > 0 && backoffCtx(ctx, attempt, last) != nil {
			return "", ctx.Err()
		}
		req, _ := http.NewRequestWithContext(ctx, "POST", initURL, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
		resp, err := d.client.Do(req)
		if err != nil {
			if last = err; isFatal(err) || ctx.Err() != nil {
				return "", err
			}
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode != 200 {
			if last = classify(resp.StatusCode, b); isFatal(last) {
				return "", last
			}
			continue
		}
		session = resp.Header.Get("Location")
		if session == "" {
			return "", errors.New("drive: upload session has no address")
		}
	}
	if session == "" {
		return "", last
	}
	return session, nil
}

// putChunk sends data at offset start. start < 0 asks for the upload's state.
// It returns the finished file, or how many bytes Google now has.
func (d *Drive) putChunk(ctx context.Context, session string, data []byte, start, total int64) (*Node, int64, error) {
	req, _ := http.NewRequestWithContext(ctx, "PUT", session, bytes.NewReader(data))
	req.ContentLength = int64(len(data))
	switch {
	case start < 0 || total == 0:
		req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", total))
	default:
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+int64(len(data))-1, total))
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	return sessionReply(resp, total)
}

// sessionReply reads Google's answer to a piece of an upload.
func sessionReply(resp *http.Response, total int64) (*Node, int64, error) {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	switch {
	case resp.StatusCode == 200 || resp.StatusCode == 201:
		var f apiFile
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, 0, err
		}
		n := toNode(f)
		if n == nil {
			return nil, 0, errors.New("drive: unexpected reply finishing upload")
		}
		return n, total, nil
	case resp.StatusCode == 308:
		// "Range: bytes=0-N" says Google has N+1 bytes; no header means none.
		var got int64
		if rg := resp.Header.Get("Range"); rg != "" {
			if i := strings.LastIndex(rg, "-"); i >= 0 {
				if v, err := strconv.ParseInt(rg[i+1:], 10, 64); err == nil {
					got = v + 1
				}
			}
		}
		return nil, got, nil
	case resp.StatusCode == 404 || resp.StatusCode == 410:
		return nil, 0, &httpError{code: 404, msg: "upload session expired"}
	}
	return nil, 0, classify(resp.StatusCode, b)
}

// ---- jobs ---------------------------------------------------------------------------

type zipDrive interface {
	remoteFile
	Get(ctx context.Context, id string) (*Node, error)
	Mkdir(ctx context.Context, parentID, name string) (*Node, error)
	Upload(ctx context.Context, parentID, name string, size int64, mtime time.Time, r io.Reader, progress func(int64)) (*Node, error)
	Lister
	Contents(ctx context.Context, folderID string) ([]string, error)
	Copy(ctx context.Context, id, parentID, name string) (*Node, error)
	Trash(ctx context.Context, id string) error
}

// UnzipJob is one unpacking, packing or copying, as the app sees it on /jobs.
type UnzipJob struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"` // unzip, zip, copy
	Account   string   `json:"account"`
	Zip       string   `json:"zip"`
	ZipID     string   `json:"zip_id"`
	Folder    string   `json:"folder"`
	FolderID  string   `json:"folder_id,omitempty"`
	Parent    string   `json:"parent"`
	State     string   `json:"state"` // reading, running, done, failed, cancelled
	Error     string   `json:"error,omitempty"`
	Skipped   []string `json:"skipped,omitempty"`
	Files     int      `json:"files"`
	FilesDone int      `json:"files_done"`
	Total     int64    `json:"total_bytes"`
	Done      int64    `json:"done_bytes"`
	Current   string   `json:"current,omitempty"`
	Started   int64    `json:"started"`
	Finished  int64    `json:"finished,omitempty"`

	done   *atomic.Int64
	cancel context.CancelFunc
}

type Unzipper struct {
	drives  func(acct string) zipDrive
	changed func()        // called when files appear on Drive (refreshes the mount)
	awake   func() func() // keeps the Mac awake during a job

	mu   sync.Mutex
	jobs []*UnzipJob
}

func NewUnzipper(drives func(string) zipDrive, changed func()) *Unzipper {
	return &Unzipper{drives: drives, changed: changed, awake: stayAwake}
}

// Start begins unpacking zip zipID (in folder parent) into a new folder.
func (u *Unzipper) Start(acct, zipID, parent, folder string) (*UnzipJob, error) {
	d := u.drives(acct)
	if d == nil {
		return nil, fmt.Errorf("unknown account %q", acct)
	}
	if parent == "" {
		return nil, errors.New("missing parent folder")
	}
	j := &UnzipJob{Kind: "unzip", Account: acct, ZipID: zipID, Parent: parent, Folder: folder}
	u.begin(j, func(ctx context.Context) error { return u.unpack(ctx, d, j) })
	return j, nil
}

// begin puts a job in the list and starts its work.
func (u *Unzipper) begin(j *UnzipJob, work func(context.Context) error) {
	id := make([]byte, 6)
	rand.Read(id)
	ctx, cancel := context.WithCancel(context.Background())
	j.ID, j.State, j.Started = hex.EncodeToString(id), "reading", time.Now().Unix()
	j.cancel, j.done = cancel, new(atomic.Int64)
	u.mu.Lock()
	// keep the list short: drop old finished jobs
	if len(u.jobs) > 20 {
		keep := u.jobs[:0]
		for _, o := range u.jobs {
			if o.Finished == 0 || len(u.jobs)-len(keep) <= 10 {
				keep = append(keep, o)
			}
		}
		u.jobs = keep
	}
	u.jobs = append(u.jobs, j)
	u.mu.Unlock()
	go func() {
		defer u.awake()()
		u.run(ctx, j, work)
	}()
}

// Running says whether any unzip is still going.
func (u *Unzipper) Running() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, j := range u.jobs {
		if j.Finished == 0 {
			return true
		}
	}
	return false
}

// stayAwake keeps the Mac from going to sleep by itself until the returned
// function is called (macOS's own caffeinate does it, and ends with the engine).
func stayAwake() func() {
	if runtime.GOOS != "darwin" {
		return func() {}
	}
	c := exec.Command("/usr/bin/caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
	if err := c.Start(); err != nil {
		log.Printf("caffeinate: %v", err)
		return func() {}
	}
	return func() {
		c.Process.Kill()
		c.Wait()
	}
}

func (u *Unzipper) Cancel(id string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, j := range u.jobs {
		if j.ID == id && j.Finished == 0 {
			j.cancel()
			return true
		}
	}
	return false
}

// List returns a snapshot of every job, newest last.
func (u *Unzipper) List() []UnzipJob {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]UnzipJob, 0, len(u.jobs))
	for _, j := range u.jobs {
		s := UnzipJob{ID: j.ID, Kind: j.Kind, Account: j.Account, Zip: j.Zip, ZipID: j.ZipID, Folder: j.Folder,
			FolderID: j.FolderID, Parent: j.Parent, State: j.State, Error: j.Error,
			Skipped: append([]string(nil), j.Skipped...), Files: j.Files, FilesDone: j.FilesDone,
			Total: j.Total, Current: j.Current, Started: j.Started, Finished: j.Finished}
		s.Done = j.done.Load()
		out = append(out, s)
	}
	return out
}

func (u *Unzipper) set(j *UnzipJob, f func()) {
	u.mu.Lock()
	f()
	u.mu.Unlock()
}

// cleanPath turns a name inside the zip into safe folder parts ("a/../b" can't escape).
func cleanPath(name string) []string {
	var parts []string
	for _, p := range strings.Split(strings.ReplaceAll(name, "\\", "/"), "/") {
		switch p {
		case "", ".", "..":
		default:
			parts = append(parts, p)
		}
	}
	return parts
}

// junk is Mac and Windows clutter that zips carry along.
func junkEntry(parts []string) bool {
	if len(parts) == 0 {
		return true
	}
	last := parts[len(parts)-1]
	return parts[0] == "__MACOSX" || last == ".DS_Store" || last == "Thumbs.db" || strings.HasPrefix(last, "._")
}

func (u *Unzipper) run(ctx context.Context, j *UnzipJob, work func(context.Context) error) {
	err := work(ctx)
	// Refresh the mount before reporting the end, so the new folder is there
	// when the app looks.
	if j.FolderID != "" && u.changed != nil {
		u.changed()
	}
	u.set(j, func() {
		j.Finished = time.Now().Unix()
		j.Current = ""
		switch {
		case ctx.Err() != nil:
			j.State = "cancelled"
		case err != nil:
			j.State = "failed"
			j.Error = friendlyUnzipError(err)
		default:
			j.State = "done"
		}
	})
	j.cancel()
	log.Printf("%s %s (%s): %s %v", j.Kind, j.Zip, j.ID, j.State, err)
}

func friendlyUnzipError(err error) string {
	var he *httpError
	if errors.As(err, &he) {
		switch he.reason {
		case "uploadLimitExceeded", "dailyLimitExceeded":
			return "Google Drive's daily upload limit is reached. Try again tomorrow."
		case "storageQuotaExceeded", "teamDriveFileLimitExceeded":
			return "This Google Drive is full."
		case "downloadQuotaExceeded":
			return "Google has paused downloads of this zip for now (download quota). Try again later."
		case "insufficientPermissions", "insufficientFilePermissions", "insufficientParentPermissions":
			return "This account can't add files here."
		}
	}
	var de *downloadError
	switch {
	case errors.Is(err, zip.ErrFormat):
		return "This doesn't look like a zip file, or it's incomplete."
	case errors.As(err, &de), he != nil:
		s := friendlyError(err)
		return strings.ToUpper(s[:1]) + s[1:]
	}
	return err.Error()
}

func (u *Unzipper) unpack(ctx context.Context, d zipDrive, j *UnzipJob) error {
	n, err := d.Get(ctx, j.ZipID)
	if err != nil {
		return err
	}
	u.set(j, func() {
		j.Zip = n.Name
		if j.Folder == "" {
			if j.Folder = n.Name; strings.EqualFold(path.Ext(n.Name), ".zip") {
				j.Folder = n.Name[:len(n.Name)-len(".zip")]
			}
		}
	})
	zr, err := zip.NewReader(newZipSource(ctx, d, j.ZipID, n.Size), n.Size)
	if err != nil {
		return err
	}

	type entry struct {
		f     *zip.File
		parts []string
	}
	var files []entry
	dirs := map[string]bool{}
	var total int64
	for _, f := range zr.File {
		parts := cleanPath(f.Name)
		if junkEntry(parts) {
			continue
		}
		if f.FileInfo().IsDir() {
			dirs[strings.Join(parts, "/")] = true
			continue
		}
		for i := 1; i < len(parts); i++ {
			dirs[strings.Join(parts[:i], "/")] = true
		}
		files = append(files, entry{f, parts})
		total += int64(f.UncompressedSize64)
	}
	u.set(j, func() { j.Files = len(files); j.Total = total; j.State = "running" })

	root, err := d.Mkdir(ctx, j.Parent, j.Folder)
	if err != nil {
		return err
	}
	u.set(j, func() { j.FolderID = root.ID })

	// Folders first, parents before children.
	ids := map[string]string{"": root.ID}
	order := make([]string, 0, len(dirs))
	for p := range dirs {
		order = append(order, p)
	}
	sort.Slice(order, func(a, b int) bool {
		return strings.Count(order[a], "/") < strings.Count(order[b], "/") || (strings.Count(order[a], "/") == strings.Count(order[b], "/") && order[a] < order[b])
	})
	for _, p := range order {
		parent := ids[path.Dir(p)]
		if path.Dir(p) == "." {
			parent = root.ID
		}
		f, err := d.Mkdir(ctx, parent, path.Base(p))
		if err != nil {
			return err
		}
		ids[p] = f.ID
	}

	// Files: three at a time keeps the connection busy when there are many small ones.
	// A fatal error stops the other workers through wctx; the job then reads
	// "failed", while the user's Cancel (ctx) reads "cancelled".
	wctx, stop := context.WithCancel(ctx)
	defer stop()
	work := make(chan entry)
	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once
	for w := 0; w < 3; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for e := range work {
				dir := strings.Join(e.parts[:len(e.parts)-1], "/")
				name := e.parts[len(e.parts)-1]
				u.set(j, func() { j.Current = strings.Join(e.parts, "/") })
				err := u.one(wctx, d, j, e.f, ids[dir], name)
				if err == nil {
					u.set(j, func() { j.FilesDone++ })
					continue
				}
				if wctx.Err() != nil {
					return
				}
				if !skippable(err) {
					errOnce.Do(func() { firstErr = err; stop() })
					return
				}
				u.set(j, func() { j.Skipped = append(j.Skipped, strings.Join(e.parts, "/")+": "+err.Error()) })
			}
		}()
	}
	for _, e := range files {
		select {
		case work <- e:
		case <-wctx.Done():
		}
		if wctx.Err() != nil {
			break
		}
	}
	close(work)
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return firstErr
}

type entryError struct{ msg string }

func (e *entryError) Error() string { return e.msg }

// skippable errors belong to one file in the zip, not the whole job.
func skippable(err error) bool {
	var ee *entryError
	return errors.As(err, &ee)
}

func (u *Unzipper) one(ctx context.Context, d zipDrive, j *UnzipJob, f *zip.File, parent, name string) error {
	if f.Flags&1 != 0 {
		return &entryError{"password-protected, skipped"}
	}
	r, err := f.Open()
	if err != nil {
		if errors.Is(err, zip.ErrAlgorithm) {
			return &entryError{"uses a compression method ISA Mount can't unpack, skipped"}
		}
		if reason := damaged(err); reason != "" {
			return &entryError{reason}
		}
		return err
	}
	defer r.Close()
	var sent int64
	_, err = d.Upload(ctx, parent, name, int64(f.UncompressedSize64), f.Modified, r, func(n int64) {
		sent += n
		j.done.Add(n)
	})
	if err != nil {
		j.done.Add(-sent)
		if reason := damaged(err); reason != "" {
			return &entryError{reason}
		}
	}
	return err
}

// damaged tells a bad file inside the zip, which is skipped and reported, from
// trouble with Google or the network, which ends the job.
func damaged(err error) string {
	var de *downloadError
	var he *httpError
	var corrupt flate.CorruptInputError
	switch {
	case errors.As(err, &de), errors.As(err, &he):
		return ""
	case errors.Is(err, zip.ErrChecksum):
		return "damaged inside the zip (checksum mismatch), skipped"
	case errors.As(err, &corrupt), errors.Is(err, zip.ErrFormat), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, errTooLong):
		return "damaged inside the zip, skipped"
	}
	return ""
}

var errTooLong = errors.New("longer than the zip says")
