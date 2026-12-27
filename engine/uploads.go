package main

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---------------------------------------------------------------------------
// Files copied into the drive
//
// What Finder writes goes into a file on this Mac first: that takes seconds, and
// only then is it known how big the file is and that it is complete. From there it
// goes up in one long request, several files side by side.
//
// After a move that file is the only copy there is. So it is kept, together with a
// note of where it belongs, until Google has all of it and the checksum is right,
// whatever happens to the engine or the Mac meanwhile.
// ---------------------------------------------------------------------------

const (
	uploadsAtOnce    = 8
	bigUploadsAtOnce = 4 // of those over bigUpload; they fill the line by themselves
	bigUpload        = int64(64 << 20)
	uploadStall      = 60 * time.Second
	minFreeUpload    = int64(2 << 30) // left free on the disk when files are copied in
)

// uploadQuiet is how long a closed file rests before it goes up: Finder opens a
// file again right after copying it, to set its dates. A variable for tests.
var uploadQuiet = 1500 * time.Millisecond

var (
	errStalled = errors.New("the upload stopped moving")
	errDamaged = errors.New("the file didn't arrive intact")
	errNoRoom  = errors.New("not enough free space on this Mac")
)

type uploadDrive interface {
	Send(ctx context.Context, s *sending) (*Node, error)
	Move(ctx context.Context, id, oldParent, newParent, name string) (*Node, error)
	Trash(ctx context.Context, id string) error
	asked(ctx context.Context, session string, size int64) (*Node, int64, error)
}

// Upload is a file in the drive that isn't on Google Drive yet.
type Upload struct {
	up *Uploads
	uploadNote

	// guarded by up.mu
	size    int64
	checked int64 // size at the last look at the free disk space
	writers int
	state   string // writing, waiting, sending, failed
	err     string
	sent    int64
	ready   time.Time // may go up from then on
	gone    bool      // deleted, stopped or arrived
	cancel  context.CancelFunc
	ended   chan struct{} // closed when the running attempt is over

	fd *os.File // open from start to end; closed by the garbage collector
}

// uploadNote is what must survive a restart.
type uploadNote struct {
	ID       string    `json:"id"`
	Acct     string    `json:"account"`
	Dir      string    `json:"folder"` // Drive ID of the folder it's in
	Name     string    `json:"name"`
	MTime    time.Time `json:"modified"`
	Complete bool      `json:"complete"` // all of it was written
	Paused   bool      `json:"paused,omitempty"`

	// The upload under way, and where it will arrive.
	Session  string `json:"session,omitempty"`
	SentDir  string `json:"sent_folder,omitempty"`
	SentName string `json:"sent_name,omitempty"`
}

type Uploads struct {
	dir    string
	drives func(acct string) uploadDrive
	tree   *Tree
	awake  func() func()
	limit  *Limit

	mu        sync.Mutex
	all       []*Upload // oldest first
	active    int
	activeBig int
	sleep     func() // lets the Mac sleep again
	doneFiles int    // since the queue was last empty
	doneBytes int64
	landed    int64
	closed    bool
}

func NewUploads(dir string, drives func(string) uploadDrive, t *Tree) *Uploads {
	return &Uploads{dir: dir, drives: drives, tree: t, awake: stayAwake}
}

func (u *Upload) data() string { return filepath.Join(u.up.dir, u.ID+".data") }
func (u *Upload) note() string { return filepath.Join(u.up.dir, u.ID+".json") }

// save writes the note. up.mu held.
func (u *Upload) save() {
	b, _ := json.Marshal(u.uploadNote)
	tmp := u.note() + ".new"
	err := os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, u.note())
	}
	if err != nil {
		log.Printf("upload %s: %v", u.Name, err)
	}
}

func (u *Upload) node() *Node {
	return &Node{ID: "local:" + u.ID, Name: u.Name, Acct: u.Acct, MTime: u.MTime, local: u}
}

// Load picks up what an earlier engine didn't finish.
func (up *Uploads) Load() {
	notes, _ := filepath.Glob(filepath.Join(up.dir, "*.json"))
	for _, p := range notes {
		b, err := os.ReadFile(p)
		u := &Upload{up: up, state: "waiting"}
		if err != nil || json.Unmarshal(b, &u.uploadNote) != nil || u.ID+".json" != filepath.Base(p) {
			log.Printf("uploads: can't read %s", p)
			continue
		}
		if u.fd, err = os.OpenFile(u.data(), os.O_RDWR, 0o600); err != nil {
			log.Printf("upload %s: %v", u.Name, err)
			continue
		}
		if st, err := u.fd.Stat(); err == nil {
			u.size = st.Size()
		}
		if !u.Complete {
			u.state, u.err = "failed", "ISA Mount stopped while this was being copied, so it may be incomplete."
		}
		up.mu.Lock()
		up.all = append(up.all, u)
		up.mu.Unlock()
		up.tree.addLocal(u.Acct+"/"+u.Dir, u.node())
		log.Printf("upload %s: carrying on", u.Name)
	}
	slices.SortFunc(up.all, func(a, b *Upload) int { return strings.Compare(a.ID, b.ID) })
	up.next()
}

// Close stops sending. Everything stays on this Mac for the next start.
func (up *Uploads) Close() {
	up.mu.Lock()
	up.closed = true
	var wait []chan struct{}
	for _, u := range up.all {
		if u.cancel != nil {
			u.cancel()
			wait = append(wait, u.ended)
		} else if u.state == "waiting" && u.writers == 0 && !u.Complete {
			u.Complete = true
			u.save()
		}
	}
	up.mu.Unlock()
	for _, c := range wait {
		<-c
	}
}

// Free is the room there is for files copied in.
func (up *Uploads) Free() int64 {
	os.MkdirAll(up.dir, 0o700)
	return max(0, diskFree(up.dir)-minFreeUpload)
}

// Create makes a new, empty file in a folder of the drive.
func (up *Uploads) Create(path string) (*Upload, error) {
	p, base, err := up.tree.place(path)
	if err != nil {
		return nil, err
	}
	if up.Free() == 0 {
		return nil, errNoRoom
	}
	id := make([]byte, 4)
	rand.Read(id)
	u := &Upload{up: up, state: "writing", writers: 1}
	u.uploadNote = uploadNote{ID: fmt.Sprintf("%016x%s", time.Now().UnixNano(), hex.EncodeToString(id)),
		Acct: p.Acct, Dir: p.ID, Name: base, MTime: time.Now()}
	if u.fd, err = os.OpenFile(u.data(), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600); err != nil {
		return nil, err
	}
	up.mu.Lock()
	u.save()
	up.all = append(up.all, u)
	up.mu.Unlock()
	up.tree.addLocal(key(p), u.node())
	return u, nil
}

// Open counts a writer. An upload under way starts again once the file is closed.
func (u *Upload) Open(truncate bool) error {
	up := u.up
	up.mu.Lock()
	defer up.mu.Unlock()
	for u.cancel != nil {
		u.cancel()
		ended := u.ended
		up.mu.Unlock()
		<-ended
		up.mu.Lock()
	}
	if u.gone {
		return errNotFound
	}
	u.writers++
	u.state, u.err, u.Complete, u.sent = "writing", "", false, 0
	up.forgetSession(u)
	u.save()
	if truncate {
		return u.truncate(0)
	}
	return nil
}

// forgetSession drops an upload that began with other content. up.mu held.
func (up *Uploads) forgetSession(u *Upload) {
	if u.Session != "" {
		go up.takeBack(u.uploadNote, u.size)
		u.Session = ""
	}
}

// Done takes a writer off. The last one to close the file sends it on its way.
func (u *Upload) Done() {
	up := u.up
	up.mu.Lock()
	defer up.mu.Unlock()
	if u.writers--; u.writers > 0 || u.gone {
		return
	}
	u.state, u.ready = "waiting", time.Now().Add(uploadQuiet)
	time.AfterFunc(uploadQuiet+10*time.Millisecond, up.next)
}

func (u *Upload) WriteAt(p []byte, off int64) (int, error) {
	up := u.up
	end := off + int64(len(p))
	up.mu.Lock()
	look := end-u.checked > 64<<20
	if look {
		u.checked = end
	}
	up.mu.Unlock()
	if look && up.Free() == 0 {
		return 0, errNoRoom
	}
	n, err := u.fd.WriteAt(p, off)
	up.mu.Lock()
	u.size = max(u.size, off+int64(n))
	u.MTime = time.Now()
	up.mu.Unlock()
	return n, err
}

// truncate: up.mu held.
func (u *Upload) truncate(size int64) error {
	if err := u.fd.Truncate(size); err != nil {
		return err
	}
	u.size = size
	return nil
}

// Truncate may come without an open file; then it counts as a short write.
func (u *Upload) Truncate(size int64) error {
	u.up.mu.Lock()
	same := size == u.size
	u.up.mu.Unlock()
	if same {
		return nil
	}
	if err := u.Open(false); err != nil {
		return err
	}
	defer u.Done()
	u.up.mu.Lock()
	defer u.up.mu.Unlock()
	return u.truncate(size)
}

func (u *Upload) Stat() (size int64, mtime time.Time) {
	u.up.mu.Lock()
	defer u.up.mu.Unlock()
	return u.size, u.MTime
}

func (u *Upload) SetTime(t time.Time) {
	u.up.mu.Lock()
	defer u.up.mu.Unlock()
	u.MTime = t
	u.save()
}

// moveTo notes a new name or folder. What is under way isn't disturbed: it is put
// right on Drive once it has arrived.
func (u *Upload) moveTo(dir, name string) {
	u.up.mu.Lock()
	defer u.up.mu.Unlock()
	u.Dir, u.Name = dir, name
	u.save()
}

// Discard forgets a file that was deleted.
func (u *Upload) Discard() { u.up.drop(u, "") }

// drop takes a file out of the queue. With keep it is moved there instead of deleted.
func (up *Uploads) drop(u *Upload, keep string) {
	up.mu.Lock()
	if u.gone {
		up.mu.Unlock()
		return
	}
	u.gone = true
	if u.cancel != nil {
		u.cancel()
		ended := u.ended
		up.mu.Unlock()
		<-ended // it may have arrived just now
		up.mu.Lock()
	}
	up.forgetSession(u)
	if keep != "" {
		dir := filepath.Join(keep, u.ID)
		err := os.MkdirAll(dir, 0o700)
		if err == nil {
			err = os.Rename(u.data(), filepath.Join(dir, u.Name))
		}
		if err != nil {
			log.Printf("upload %s: %v", u.Name, err)
			u.gone, u.state, u.err = false, "failed", "It couldn't be stopped: "+err.Error()
			up.mu.Unlock()
			return
		}
	}
	up.remove(u)
	up.mu.Unlock()
	up.tree.dropLocal(u.Acct+"/"+u.Dir, u, nil)
	up.next()
}

// remove deletes the file and its note. up.mu held.
func (up *Uploads) remove(u *Upload) {
	os.Remove(u.note())
	os.Remove(u.data())
	up.all = slices.DeleteFunc(up.all, func(o *Upload) bool { return o == u })
}

// Stop ends an upload, or with "" every one that isn't being written, and leaves the files in a
// folder of their own: after a move they are the only copy. The app puts them in
// the Trash.
func (up *Uploads) Stop(id string) {
	up.mu.Lock()
	var stop []*Upload
	for _, u := range up.all {
		if u.writers == 0 && (id == "" || u.ID == id) {
			stop = append(stop, u)
		}
	}
	up.mu.Unlock()
	for _, u := range slices.Backward(stop) { // or the next one would start each time
		up.drop(u, filepath.Join(up.dir, "Stopped"))
	}
}

// Pause holds one upload, or with "" all of them. Google keeps what it has.
func (up *Uploads) Pause(id string) {
	up.mu.Lock()
	for _, u := range up.all {
		if u.state != "failed" && !u.Paused && (id == "" || u.ID == id) {
			u.Paused = true
			u.save()
			if u.cancel != nil {
				u.cancel()
			}
		}
	}
	up.mu.Unlock()
	up.next()
}

// Resume lets paused uploads carry on.
func (up *Uploads) Resume(id string) {
	up.mu.Lock()
	for _, u := range up.all {
		if u.Paused && (id == "" || u.ID == id) {
			u.Paused = false
			u.save()
		}
	}
	up.mu.Unlock()
	up.next()
}

// Retry sends what failed once more: one file, or with "" everything.
func (up *Uploads) Retry(id string) {
	up.mu.Lock()
	for _, u := range up.all {
		if u.state == "failed" && (id == "" || u.ID == id) {
			u.state, u.err, u.ready = "waiting", "", time.Time{}
		}
	}
	up.mu.Unlock()
	up.next()
}

// next starts as many uploads as there is room for.
func (up *Uploads) next() {
	up.mu.Lock()
	defer up.mu.Unlock()
	busy := false
	for _, u := range up.all {
		big := u.size > bigUpload
		if u.state == "waiting" && !u.gone && !u.Paused && !up.closed && !time.Now().Before(u.ready) &&
			up.active < uploadsAtOnce && (!big || up.activeBig < bigUploadsAtOnce) {
			ctx, cancel := context.WithCancel(context.Background())
			u.state, u.cancel, u.ended = "sending", cancel, make(chan struct{})
			up.active++
			if big {
				up.activeBig++
			}
			go up.run(ctx, u, big)
		}
		busy = busy || u.state == "writing" || (u.state != "failed" && !u.Paused)
	}
	if !busy && !slices.ContainsFunc(up.all, func(u *Upload) bool { return u.Paused && u.state != "failed" }) {
		up.doneFiles, up.doneBytes = 0, 0
	}
	if busy && up.sleep == nil && !up.closed {
		up.sleep = up.awake()
	} else if (!busy || up.closed) && up.sleep != nil {
		up.sleep()
		up.sleep = nil
	}
}

// run is one attempt to get a file onto Drive.
func (up *Uploads) run(ctx context.Context, u *Upload, big bool) {
	n, err := up.send(ctx, u)

	up.mu.Lock()
	up.active--
	if big {
		up.activeBig--
	}
	stopped := ctx.Err() != nil && n == nil
	u.cancel()
	u.cancel = nil
	dir := u.Acct + "/" + u.Dir
	switch {
	case n != nil:
		// Also when it was deleted or changed just now: then it is trashed below.
		if !u.gone {
			u.gone = true
			up.landed++
			up.doneFiles++
			up.doneBytes += u.size
			up.remove(u)
			n.Name, n.Acct = u.Name, u.Acct
			up.tree.dropLocal(dir, u, n)
			log.Printf("uploaded %q (%d MB)", u.Name, u.size>>20)
		} else {
			u.Session = "" // nothing left to take back
			go up.trash(u.uploadNote, n)
		}
	case stopped:
		u.state = "waiting"
	default:
		u.state, u.err = "failed", uploadProblem(err)
		log.Printf("upload %s: %v", u.Name, err)
	}
	close(u.ended)
	up.mu.Unlock()
	up.next()
}

func (up *Uploads) send(ctx context.Context, u *Upload) (*Node, error) {
	d := up.drives(u.Acct)
	if d == nil {
		return nil, errors.New("its Google account isn't signed in any more.")
	}
	if err := u.fd.Sync(); err != nil {
		return nil, err
	}
	up.mu.Lock()
	u.Complete = true
	if u.Session == "" {
		u.SentDir, u.SentName = u.Dir, u.Name
	}
	u.save()
	s := &sending{session: u.Session, parent: u.SentDir, name: u.SentName, size: u.size, mtime: u.MTime, data: u.fd, limit: up.limit,
		opened: func(session string) {
			up.mu.Lock()
			defer up.mu.Unlock()
			u.Session = session
			u.save()
		},
		progress: func(sent int64) {
			up.mu.Lock()
			defer up.mu.Unlock()
			u.sent = sent
		}}
	up.mu.Unlock()
	var n *Node
	for attempt := 1; ; attempt++ {
		var err error
		if n, err = d.Send(ctx, s); err != nil {
			return nil, err
		}
		if n.MD5 == "" || n.MD5 == s.sum() {
			break
		}
		log.Printf("upload %s: wrong checksum on Drive", u.Name)
		if err := d.Trash(context.WithoutCancel(ctx), n.ID); err != nil {
			return nil, err
		}
		s.session = ""
		s.opened("")
		if attempt == 3 {
			return nil, errDamaged
		}
	}
	// It may have been renamed or moved in Finder on the way.
	for {
		up.mu.Lock()
		dir, name, was, wasName := u.Dir, u.Name, u.SentDir, u.SentName
		up.mu.Unlock()
		if dir == was && name == wasName {
			return n, nil
		}
		if name == wasName {
			name = ""
		}
		wctx, cancel := opCtx()
		got, err := d.Move(wctx, n.ID, was, dir, name)
		cancel()
		if err != nil {
			log.Printf("upload %s: it arrived, but couldn't be moved: %v", u.Name, err)
			return n, nil
		}
		n.MTime = got.MTime
		up.mu.Lock()
		u.SentDir = dir
		if name != "" {
			u.SentName = name
		}
		up.mu.Unlock()
	}
}

// takeBack trashes a file that arrived although it was no longer wanted.
func (up *Uploads) takeBack(u uploadNote, size int64) {
	d := up.drives(u.Acct)
	if d == nil {
		return
	}
	for attempt := 1; attempt <= 3; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		n, _, err := d.asked(ctx, u.Session, size)
		cancel()
		if n != nil {
			up.trash(u, n)
		}
		if err == nil || isFatal(err) {
			return
		}
		time.Sleep(time.Duration(attempt) * time.Second)
	}
}

func (up *Uploads) trash(u uploadNote, n *Node) {
	ctx, cancel := opCtx()
	defer cancel()
	if err := up.drives(u.Acct).Trash(ctx, n.ID); err != nil {
		log.Printf("upload %s: it was deleted here, but is on Drive: %v", u.Name, err)
		return
	}
	// A listing may have caught it in the moment it was there.
	up.tree.noteGone(u.Acct+"/"+u.SentDir, n)
}

func uploadProblem(err error) string {
	var he *httpError
	var pe *os.PathError
	switch {
	case errors.Is(err, errDamaged):
		return "It didn't arrive intact."
	case errors.As(err, &he) && he.code == 404:
		return "The folder it belongs in is no longer on Google Drive."
	case errors.As(err, &he), signInOver(err):
		return friendlyUnzipError(err)
	case errors.As(err, &pe), errors.Is(err, syscall.EIO):
		return "This Mac couldn't read it: " + err.Error()
	}
	s := err.Error()
	return strings.ToUpper(s[:1]) + s[1:]
}

type failedUpload struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

// uploadItem is one file in the app's list of transfers.
type uploadItem struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"` // writing, waiting, sending, paused, failed
	Error string `json:"error,omitempty"`
	Size  int64  `json:"size"`
	Sent  int64  `json:"sent"`
}

const maxUploadItems = 200 // listed one by one

type uploadStatus struct {
	Files   int            `json:"files"` // those that arrived since the queue was empty, and those to go
	ToGo    int            `json:"to_go"`
	Total   int64          `json:"total_bytes"`
	Sent    int64          `json:"sent_bytes"`
	Current string         `json:"current,omitempty"`
	Writing []string       `json:"writing,omitempty"` // still being copied in
	Failed  []failedUpload `json:"failed,omitempty"`
	Landed  int64          `json:"landed"` // files that arrived since the engine started
	Items   []uploadItem   `json:"items,omitempty"`
}

func (up *Uploads) Status() uploadStatus {
	up.mu.Lock()
	defer up.mu.Unlock()
	st := uploadStatus{Files: up.doneFiles, Total: up.doneBytes, Sent: up.doneBytes, Landed: up.landed}
	for _, u := range up.all {
		if len(st.Items) < maxUploadItems {
			it := uploadItem{u.ID, u.Name, u.state, u.err, u.size, min(u.sent, u.size)}
			if u.Paused && (u.state == "waiting" || u.state == "sending") {
				it.State = "paused"
			}
			st.Items = append(st.Items, it)
		}
		if u.state == "failed" {
			st.Failed = append(st.Failed, failedUpload{u.Name, u.err})
			continue
		}
		st.Files++
		st.ToGo++
		st.Total += u.size
		st.Sent += min(u.sent, u.size)
		if u.state == "writing" {
			st.Writing = append(st.Writing, u.Name)
		}
		if st.Current == "" || (u.state == "sending" && u.sent > 0 && st.Sent == up.doneBytes+u.sent) {
			st.Current = u.Name
		}
	}
	return st
}

// ---- sending to Drive ---------------------------------------------------------

// sending is a file on its way to Drive.
type sending struct {
	session      string // set when an upload is carried on
	parent, name string
	size         int64
	mtime        time.Time
	data         io.ReaderAt
	limit        *Limit
	opened       func(session string)
	progress     func(sent int64)

	mu     sync.Mutex
	hash   hash.Hash // of the first hashed bytes
	hashed int64
	failed error // reading the file went wrong
}

// see adds bytes at off to the checksum; bytes sent for the second time don't count.
func (s *sending) see(p []byte, off int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hash == nil {
		s.hash = md5.New()
	}
	if skip := s.hashed - off; skip >= 0 && skip < int64(len(p)) {
		s.hash.Write(p[skip:])
		s.hashed += int64(len(p)) - skip
	}
}

// sum is the file's checksum. It reads what wasn't sent in this session of the engine.
func (s *sending) sum() string {
	buf := make([]byte, 1<<20)
	for {
		s.see(nil, 0)
		s.mu.Lock()
		at := s.hashed
		s.mu.Unlock()
		n, _ := s.data.ReadAt(buf[:min(int64(len(buf)), s.size-at)], at)
		if n == 0 {
			return hex.EncodeToString(s.hash.Sum(nil))
		}
		s.see(buf[:n], at)
	}
}

// rest is the request body: the file from off on.
type rest struct {
	ctx   context.Context
	s     *sending
	off   int64
	moved func()
}

func (r *rest) Read(p []byte) (int, error) {
	if r.off >= r.s.size {
		return 0, io.EOF
	}
	n, err := r.s.data.ReadAt(p[:min(int64(len(p)), r.s.size-r.off)], r.off)
	if n == 0 {
		if err == nil || err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		r.s.mu.Lock()
		r.s.failed = fmt.Errorf("this Mac couldn't read the file: %w", err)
		r.s.mu.Unlock()
		return 0, err
	}
	if err := r.s.limit.Wait(r.ctx, int64(n)); err != nil {
		return 0, err
	}
	r.s.see(p[:n], r.off)
	r.off += int64(n)
	r.s.progress(r.off)
	r.moved()
	return n, nil
}

// Send uploads a file in one request, without a pause between pieces. When the
// connection drops it carries on from what Google has, for as long as it takes.
func (d *Drive) Send(ctx context.Context, s *sending) (*Node, error) {
	carryOn := s.session != ""
	lost, best := 0, int64(0)
	for failures := 0; ; {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var n *Node
		var at int64
		var err error
		if s.session == "" {
			parent, e := d.realID(ctx, s.parent)
			if e == nil {
				s.session, e = d.newSession(ctx, parent, s.name, s.size, s.mtime)
			}
			if err = e; err == nil {
				s.opened(s.session)
			}
		} else if carryOn {
			n, at, err = d.asked(ctx, s.session, s.size)
		}
		if err == nil && n == nil {
			carryOn = true
			if at > best {
				best, failures = at, 0
			}
			s.progress(at)
			var got int64
			if n, got, err = d.sendRest(ctx, s, at); err == nil && n == nil && got <= at {
				err = errStalled
			}
		}
		if n != nil {
			s.progress(s.size)
			return n, nil
		}
		s.mu.Lock()
		failed := s.failed
		s.mu.Unlock()
		if failed != nil {
			return nil, failed
		}
		var he *httpError
		if errors.As(err, &he) && he.code == 404 && s.session != "" && lost < 3 {
			lost++ // Google forgets an upload after a week
			s.session, carryOn = "", false
			s.opened("")
			continue
		}
		if err != nil && isFatal(err) {
			return nil, err
		}
		if err != nil && ctx.Err() == nil {
			if failures == 0 {
				log.Printf("upload %s: %v (trying again)", s.name, err)
			}
			failures++
			if backoffCtx(ctx, failures, err) != nil {
				return nil, ctx.Err()
			}
		}
	}
}

// asked finds out how much of an upload Google has, or that the file is there.
func (d *Drive) asked(ctx context.Context, session string, size int64) (*Node, int64, error) {
	return d.putChunk(ctx, session, nil, -1, size)
}

// sendRest sends everything from at on. It returns the finished file, or how many
// bytes Google has when it stopped short.
func (d *Drive) sendRest(ctx context.Context, s *sending, at int64) (*Node, int64, error) {
	if at >= s.size { // empty, or all there: this ends the upload
		return d.asked(ctx, s.session, s.size)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(uploadStall, func() { cancel(errStalled) })
	defer stall.Stop()
	body := func() *rest { return &rest{ctx: ctx, s: s, off: at, moved: func() { stall.Reset(uploadStall) }} }
	req, _ := http.NewRequestWithContext(ctx, "PUT", s.session, io.NopCloser(body()))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(body()), nil }
	req.ContentLength = s.size - at
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", at, s.size-1, s.size))
	resp, err := d.client.Do(req)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		return nil, 0, err
	}
	return sessionReply(resp, s.size)
}
