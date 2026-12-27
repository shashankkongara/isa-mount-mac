package main

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------------------------------------------------------------------------
// Keep on this Mac
//
// Whole files and folders, downloaded to watch without a connection. Each one has
// a folder of its own and a note next to it that says how far it is. The app reads
// the notes itself when no engine is running, so what is kept opens at any time.
// ---------------------------------------------------------------------------

const (
	keepPiece       = int64(8 << 20)
	keepConnections = 8
	keepWhilePlayed = 2 // connections left to it while something is read from the drive
)

type keepDrive interface {
	remoteFile
	Lister
	Get(ctx context.Context, id string) (*Node, error)
}

type keepFile struct {
	ID     string    `json:"id"`
	Path   string    `json:"path"` // below the keep's own folder
	Size   int64     `json:"size"`
	MD5    string    `json:"md5,omitempty"`
	MTime  time.Time `json:"modified"`
	Have   []byte    `json:"have,omitempty"` // one bit per piece, until it is complete
	Whole  bool      `json:"complete"`
	missed bool      // its checksum was wrong once
}

func (f *keepFile) pieces() int64    { return (f.Size + keepPiece - 1) / keepPiece }
func (f *keepFile) has(p int64) bool { return f.Have[p/8]&(1<<(p%8)) != 0 }
func (f *keepFile) left() (n int64) {
	for p := range f.pieces() {
		if !f.has(p) {
			n += min(keepPiece, f.Size-p*keepPiece)
		}
	}
	return n
}

// keepNote is what the app sees, and what survives a restart.
type keepNote struct {
	ID      string     `json:"id"`
	Acct    string     `json:"account"`
	DriveID string     `json:"drive_id"`
	Name    string     `json:"name"`
	Folder  bool       `json:"folder"`
	State   string     `json:"state"` // waiting, reading, loading, paused, done, failed
	Error   string     `json:"error,omitempty"`
	Total   int64      `json:"total_bytes"`
	Done    int64      `json:"done_bytes"`
	Count   int        `json:"count"` // of files
	Listed  bool       `json:"listed"`
	Files   []keepFile `json:"files,omitempty"`
}

type keep struct {
	keepNote
	moving atomic.Int64 // bytes of pieces that aren't complete yet
	cancel context.CancelFunc
	ended  chan struct{}
	gone   bool
}

type Keeps struct {
	dir    string
	drives func(acct string) keepDrive
	limit  *Limit
	busy   func() bool // is something being read from the mounted drive?
	awake  func() func()

	mu     sync.Mutex
	all    []*keep
	active *keep
	closed bool
}

func NewKeeps(dir string, drives func(string) keepDrive, limit *Limit) *Keeps {
	return &Keeps{dir: dir, drives: drives, limit: limit, busy: func() bool { return false }, awake: stayAwake}
}

func (ks *Keeps) note(k *keep) string { return filepath.Join(ks.dir, k.ID+".json") }

// save writes the note. ks.mu held.
func (ks *Keeps) save(k *keep) {
	if k.gone {
		return
	}
	b, _ := json.Marshal(k.keepNote)
	tmp := ks.note(k) + ".new"
	err := os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, ks.note(k))
	}
	if err != nil {
		log.Printf("keep %s: %v", k.Name, err)
	}
}

// Load picks up what was kept before, and carries on with what isn't complete.
func (ks *Keeps) Load() {
	notes, _ := filepath.Glob(filepath.Join(ks.dir, "*.json"))
	slices.Sort(notes)
	ks.mu.Lock()
	for _, p := range notes {
		b, err := os.ReadFile(p)
		k := &keep{}
		if err != nil || json.Unmarshal(b, &k.keepNote) != nil || k.ID+".json" != filepath.Base(p) {
			log.Printf("keep: can't read %s", p)
			continue
		}
		if k.State == "reading" || k.State == "loading" {
			k.State = "waiting"
		}
		ks.all = append(ks.all, k)
	}
	ks.mu.Unlock()
	ks.next()
}

// Close stops downloading; the next engine carries on.
func (ks *Keeps) Close() {
	ks.mu.Lock()
	ks.closed = true
	k := ks.active
	if k != nil {
		k.cancel()
	}
	ks.mu.Unlock()
	if k != nil {
		<-k.ended
	}
}

// Add keeps a file or folder. One that is kept already is only tried again if it failed.
func (ks *Keeps) Add(ctx context.Context, acct, id string) error {
	d := ks.drives(acct)
	if d == nil {
		return errors.New("That Google account isn't signed in.")
	}
	n, err := d.Get(ctx, id)
	if err != nil {
		s := friendlyError(err)
		return errors.New(strings.ToUpper(s[:1]) + s[1:])
	}
	if err := os.MkdirAll(ks.dir, 0o700); err != nil {
		return err
	}
	ks.mu.Lock()
	for _, k := range ks.all {
		if k.Acct == acct && k.DriveID == n.ID {
			again := k.State == "failed" || k.State == "paused"
			ks.mu.Unlock()
			if again {
				ks.Resume(k.ID)
			}
			return nil
		}
	}
	r := make([]byte, 4)
	rand.Read(r)
	k := &keep{keepNote: keepNote{ID: fmt.Sprintf("%016x%s", time.Now().UnixNano(), hex.EncodeToString(r)),
		Acct: acct, DriveID: n.ID, Name: n.Name, Folder: n.IsDir, State: "waiting", Total: n.Size}}
	ks.all = append(ks.all, k)
	ks.save(k)
	ks.mu.Unlock()
	ks.next()
	return nil
}

func (ks *Keeps) each(id string, f func(*keep)) {
	for _, k := range slices.Clone(ks.all) {
		if id == "" || k.ID == id {
			f(k)
		}
	}
}

// Pause holds one, or with "" all of them. What has arrived stays.
func (ks *Keeps) Pause(id string) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	ks.each(id, func(k *keep) {
		if k.State == "waiting" || k == ks.active {
			k.State = "paused"
			ks.save(k)
		}
		if k == ks.active {
			k.cancel()
		}
	})
}

// Resume lets them go on, those that failed too.
func (ks *Keeps) Resume(id string) {
	ks.mu.Lock()
	ks.each(id, func(k *keep) {
		if k.State == "paused" || (k.State == "failed" && id != "") {
			k.State, k.Error = "waiting", ""
			ks.save(k)
		}
	})
	ks.mu.Unlock()
	ks.next()
}

// Remove deletes the copy on this Mac. The file on Google Drive isn't touched.
func (ks *Keeps) Remove(id string) bool {
	ks.mu.Lock()
	i := slices.IndexFunc(ks.all, func(k *keep) bool { return k.ID == id })
	if i < 0 {
		ks.mu.Unlock()
		return false
	}
	k := ks.all[i]
	ks.all = slices.Delete(ks.all, i, i+1)
	k.gone = true
	os.Remove(ks.note(k))
	running := k == ks.active
	if running {
		k.cancel()
	}
	ks.mu.Unlock()
	if running {
		<-k.ended
	}
	if err := os.RemoveAll(filepath.Join(ks.dir, k.ID)); err != nil {
		log.Printf("keep %s: %v", k.Name, err)
	}
	ks.next()
	return true
}

// Status lists them without their files, which are in the notes.
func (ks *Keeps) Status() []keepNote {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	out := make([]keepNote, 0, len(ks.all))
	for _, k := range ks.all {
		n := k.keepNote
		n.Files = nil
		n.Done = min(n.Total, n.Done+k.moving.Load())
		out = append(out, n)
	}
	return out
}

// next starts the first one waiting; one at a time has the whole line.
func (ks *Keeps) next() {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	if ks.closed || ks.active != nil {
		return
	}
	i := slices.IndexFunc(ks.all, func(k *keep) bool { return k.State == "waiting" })
	if i < 0 {
		return
	}
	k := ks.all[i]
	ctx, cancel := context.WithCancel(context.Background())
	k.State, k.cancel, k.ended = "reading", cancel, make(chan struct{})
	ks.active = k
	go func() {
		rest := ks.awake()
		err := ks.load(ctx, k)
		rest()
		ks.mu.Lock()
		stopped := ctx.Err() != nil
		cancel()
		switch {
		case err == nil:
			k.State = "done"
			log.Printf("keep %q: complete (%d MB)", k.Name, k.Total>>20)
		case k.State == "paused":
		case stopped:
			k.State = "waiting"
		default:
			k.State, k.Error = "failed", keepProblem(err)
			log.Printf("keep %s: %v", k.Name, err)
		}
		ks.save(k)
		ks.active = nil
		close(k.ended)
		ks.mu.Unlock()
		ks.next()
	}()
}

var errKeepRoom = errors.New("no room")

func keepProblem(err error) string {
	switch {
	case errors.Is(err, errKeepRoom):
		return strings.TrimPrefix(err.Error(), errKeepRoom.Error()+": ")
	case errors.Is(err, errDamaged):
		return "It didn't arrive intact."
	case errors.Is(err, errChanged):
		return "It was replaced on Google Drive. Remove it here and keep it again."
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		return "This Mac couldn't save it: " + pe.Err.Error()
	}
	s := friendlyError(err)
	return strings.ToUpper(s[:1]) + s[1:]
}

// list finds every file below a folder. Shortcuts to folders are left out: they
// can lead back to where they are.
func (ks *Keeps) list(ctx context.Context, d keepDrive, id, dir string) ([]keepFile, error) {
	var kids []*Node
	for attempt := 1; ; attempt++ {
		var err error
		if kids, err = d.List(ctx, id); err == nil {
			break
		} else if isFatal(err) {
			return nil, err
		} else if backoffCtx(ctx, attempt, err) != nil {
			return nil, ctx.Err()
		}
	}
	dedupe(kids)
	slices.SortFunc(kids, func(a, b *Node) int { return strings.Compare(a.Name, b.Name) })
	var out []keepFile
	for _, n := range kids {
		p := path.Join(dir, n.Name)
		switch {
		case n.Shortcut:
		case n.IsDir:
			more, err := ks.list(ctx, d, n.ID, p)
			if err != nil {
				return nil, err
			}
			out = append(out, more...)
		default:
			out = append(out, newKeepFile(n, p))
		}
	}
	return out, nil
}

func newKeepFile(n *Node, p string) keepFile {
	f := keepFile{ID: n.ID, Path: p, Size: n.Size, MD5: n.MD5, MTime: n.MTime}
	f.Have = make([]byte, (f.pieces()+7)/8)
	return f
}

// load is one attempt at everything that is still missing.
func (ks *Keeps) load(ctx context.Context, k *keep) error {
	d := ks.drives(k.Acct)
	if d == nil {
		return errors.New("its Google account isn't signed in any more")
	}
	if !k.Listed {
		var files []keepFile
		var n *Node
		for attempt := 1; ; attempt++ {
			var err error
			if n, err = d.Get(ctx, k.DriveID); err == nil {
				break
			} else if isFatal(err) || errors.Is(err, errNotFound) {
				return err
			} else if backoffCtx(ctx, attempt, err) != nil {
				return ctx.Err()
			}
		}
		if n.IsDir {
			var err error
			if files, err = ks.list(ctx, d, n.ID, k.Name); err != nil {
				return err
			}
		} else {
			files = []keepFile{newKeepFile(n, k.Name)}
		}
		ks.mu.Lock()
		k.Files, k.Count, k.Listed, k.Total, k.Done = files, len(files), true, 0, 0
		for _, f := range files {
			k.Total += f.Size
		}
		ks.save(k)
		ks.mu.Unlock()
	}

	home := filepath.Join(ks.dir, k.ID)
	if err := os.MkdirAll(filepath.Join(home, dirOf(k)), 0o700); err != nil {
		return err
	}
	free := diskFree(ks.dir)
	if need := k.Total - k.Done; free >= 0 && need > free-minFreeUpload {
		return fmt.Errorf("%w: This Mac needs %.1f GB more free space for it.", errKeepRoom,
			float64(need+minFreeUpload-free)/1e9)
	}
	ks.mu.Lock()
	if k.State == "reading" { // or it was paused just now
		k.State = "loading"
		ks.save(k)
	}
	ks.mu.Unlock()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	type task struct {
		f     *openKeep
		piece int64
	}
	tasks := make(chan task)
	var wg sync.WaitGroup
	connections := keepConnections
	if r := ks.limit.Rate(); r > 0 && r < 16<<20 {
		connections = keepWhilePlayed // a pause loses the pieces on their way: at this speed, that counts
	}
	for w := range connections {
		wg.Go(func() {
			buf := make([]byte, 64<<10)
			for t := range tasks {
				for w >= keepWhilePlayed && ks.busy() && ctx.Err() == nil {
					select { // a film is on: leave the line to it
					case <-ctx.Done():
					case <-time.After(500 * time.Millisecond):
					}
				}
				if err := ks.fetch(ctx, d, k, t.f, t.piece, buf); err != nil {
					cancel(err)
				}
			}
		})
	}
	for again := true; again && ctx.Err() == nil; {
		again = false
		var open []*openKeep
		for i := range k.Files {
			f := &k.Files[i]
			if f.Whole {
				continue
			}
			again = true // until a round finds all of them complete
			ks.mu.Lock()
			var todo []int64
			for p := range f.pieces() {
				if !f.has(p) {
					todo = append(todo, p)
				}
			}
			ks.mu.Unlock()
			o := &openKeep{f: f, name: filepath.Join(home, f.Path)}
			o.left.Store(int64(len(todo)))
			if err := o.open(); err != nil {
				cancel(err)
				break
			}
			open = append(open, o)
			if len(todo) == 0 {
				if err := ks.finish(k, o); err != nil {
					cancel(err)
				}
			}
			for _, p := range todo {
				select {
				case tasks <- task{o, p}:
				case <-ctx.Done():
				}
			}
			// Finished ones needn't stay open: a folder can hold thousands.
			open = slices.DeleteFunc(open, func(o *openKeep) bool { return o.closeIfDone() })
			if ctx.Err() != nil {
				break
			}
		}
		if ctx.Err() == nil {
			for _, o := range open {
				o.wait(ctx)
			}
		}
	}
	close(tasks)
	wg.Wait()
	k.moving.Store(0)
	return context.Cause(ctx)
}

func dirOf(k *keep) string {
	if k.Folder {
		return k.Name
	}
	return ""
}

// openKeep is a file being filled.
type openKeep struct {
	f    *keepFile
	name string
	fd   *os.File
	left atomic.Int64 // pieces
	done chan struct{}
}

func (o *openKeep) open() (err error) {
	if err = os.MkdirAll(filepath.Dir(o.name), 0o700); err != nil {
		return err
	}
	o.done = make(chan struct{})
	if o.fd, err = os.OpenFile(o.name, os.O_RDWR|os.O_CREATE, 0o600); err == nil {
		err = o.fd.Truncate(o.f.Size)
	}
	return err
}

func (o *openKeep) wait(ctx context.Context) {
	select {
	case <-o.done:
	case <-ctx.Done():
	}
}

func (o *openKeep) closeIfDone() bool {
	select {
	case <-o.done:
		return true
	default:
		return false
	}
}

// fetch downloads one piece, for as long as it takes.
func (ks *Keeps) fetch(ctx context.Context, d keepDrive, k *keep, o *openKeep, piece int64, buf []byte) error {
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return nil // whoever ended it knows why
		}
		err := ks.fetchOnce(ctx, d, k, o, piece, buf)
		if err == nil {
			break
		}
		var pe *os.PathError
		if ctx.Err() == nil && (isFatal(err) || errors.As(err, &pe)) {
			return err
		}
		backoffCtx(ctx, attempt, err)
	}
	size := min(keepPiece, o.f.Size-piece*keepPiece)
	ks.mu.Lock()
	o.f.Have[piece/8] |= 1 << (piece % 8)
	k.Done += size
	k.moving.Add(-size)
	ks.save(k)
	ks.mu.Unlock()
	if o.left.Add(-1) == 0 {
		return ks.finish(k, o)
	}
	return nil
}

func (ks *Keeps) fetchOnce(ctx context.Context, d keepDrive, k *keep, o *openKeep, piece int64, buf []byte) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	off := piece * keepPiece
	n := min(keepPiece, o.f.Size-off)
	stalled := time.AfterFunc(stallTime, cancel)
	defer stalled.Stop()
	var resp *http.Response
	if resp, err = d.Range(ctx, o.f.ID, off, n); err != nil {
		return err
	}
	defer resp.Body.Close()
	if total := contentTotal(resp); total >= 0 && total != o.f.Size {
		return errChanged
	}
	var got int64
	defer func() {
		if err != nil {
			k.moving.Add(-got)
		}
	}()
	for got < n {
		m, rerr := resp.Body.Read(buf[:min(int64(len(buf)), n-got)])
		if m > 0 {
			if _, err := o.fd.WriteAt(buf[:m], off+got); err != nil {
				return err
			}
			got += int64(m)
			k.moving.Add(int64(m))
			stalled.Stop() // waiting for the limit isn't a stall
			if err := ks.limit.Wait(ctx, int64(m)); err != nil {
				return err
			}
			stalled.Reset(stallTime)
		}
		if rerr != nil && got < n {
			if rerr == io.EOF {
				rerr = io.ErrUnexpectedEOF
			}
			return rerr
		}
	}
	return nil
}

// finish checks a file that has all its pieces.
func (ks *Keeps) finish(k *keep, o *openKeep) error {
	defer close(o.done)
	defer o.fd.Close()
	f := o.f
	ok := true
	if f.MD5 != "" {
		h := md5.New()
		if _, err := io.Copy(h, io.NewSectionReader(o.fd, 0, f.Size)); err != nil {
			return err
		}
		ok = hex.EncodeToString(h.Sum(nil)) == f.MD5
	}
	ks.mu.Lock()
	defer ks.mu.Unlock()
	if !ok {
		log.Printf("keep %s: wrong checksum", f.Path)
		k.Done -= f.Size
		clear(f.Have)
		ks.save(k)
		if f.missed {
			return errDamaged
		}
		f.missed = true // the next round loads it again
		return nil
	}
	o.fd.Chmod(0o400) // changes to it wouldn't reach Drive
	os.Chtimes(o.name, f.MTime, f.MTime)
	f.Whole, f.Have = true, nil
	ks.save(k)
	return nil
}
