package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// version is set by build.sh to the app's version, so the app can tell when an
// older engine is still running after an update.
var version = "dev"

// control is the engine's local web address (127.0.0.1:5574), which the app
// uses to show what is going on and to ask for things.
type control struct {
	health *accountHealth
	state  atomic.Value // string: starting, waiting, mounted, sign_in

	// Set once the drive is up.
	drive atomic.Pointer[running]

	// There from the start: what is kept on this Mac needs no connection.
	keeps    *Keeps
	up, down *Limit

	mu    sync.Mutex
	items []itemProblem
}

// itemProblem is a picked drive, folder or file that can't be opened.
type itemProblem struct {
	Account string `json:"account"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Error   string `json:"error"`
}

type running struct {
	e  *Engine
	t  *Tree
	u  *Unzipper
	up *Uploads
}

func newControl(h *accountHealth) *control {
	c := &control{health: h, up: &Limit{}, down: &Limit{}}
	c.state.Store("starting")
	return c
}

func (c *control) setLimit(mb int64) {
	c.up.Set(mb << 20)
	c.down.Set(mb << 20)
}

// checkItem looks a picked item up on Drive and remembers it if it can't be
// opened: moved to the trash, or no longer shared with this account.
func (c *control) checkItem(d *Drive, m Mount) *Node {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	n, err := d.Get(ctx, m.ID)
	if err != nil {
		log.Printf("item %s: %v", m.Name, err)
		c.mu.Lock()
		c.items = append(c.items, itemProblem{m.Account, m.ID, m.Name, friendlyError(err)})
		c.mu.Unlock()
		return nil
	}
	return n
}

// local only lets programs on this Mac in, not web pages: a page can make a
// browser call 127.0.0.1, under that name or (DNS rebinding) one of its own.
// Requests that change something must also be POSTs with the X-ISA-Mount
// header, which a page can't send.
func local(changes bool, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		site := r.Header.Get("Sec-Fetch-Site")
		if (host != "127.0.0.1" && host != "localhost") || r.Header.Get("Origin") != "" || (site != "" && site != "none") ||
			(changes && (r.Method != "POST" || r.Header.Get("X-ISA-Mount") != "1")) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func (c *control) handler() http.Handler {
	mux := http.NewServeMux()
	// up answers 503 until the drive is there.
	up := func(h func(d *running, w http.ResponseWriter, r *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			d := c.drive.Load()
			if d == nil {
				http.Error(w, "The drive isn't ready yet.", http.StatusServiceUnavailable)
				return
			}
			h(d, w, r)
		}
	}

	mux.HandleFunc("/status", local(false, func(w http.ResponseWriter, r *http.Request) {
		var st status
		if d := c.drive.Load(); d != nil {
			st = d.e.Status()
			st.Listings = d.t.Listings.Load()
			st.Uploads = d.up.Status()
		}
		st.Version, st.Pid = version, os.Getpid()
		if c.keeps != nil {
			st.Keeps = c.keeps.Status()
		}
		st.LimitMB = c.up.Rate() >> 20
		st.State, st.Accounts = c.state.Load().(string), c.health.list()
		c.mu.Lock()
		st.Items = slices.Clone(c.items)
		c.mu.Unlock()
		reply(w, st)
	}))
	// The app calls this from its Refresh button and after it changes
	// something on Drive itself (the built-in file browser).
	mux.HandleFunc("/refresh", local(true, up(func(d *running, w http.ResponseWriter, r *http.Request) {
		d.t.Refresh()
		w.Write([]byte("ok\n"))
	})))
	// Where a file is inside the mount: ids = picked item, folders, file.
	mux.HandleFunc("/locate", local(false, up(func(d *running, w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		p, err := d.t.Locate(q.Get("account"), strings.Split(q.Get("ids"), ","))
		switch {
		case errors.Is(err, errNotFound):
			http.Error(w, "not in the drive", http.StatusNotFound)
		case err != nil:
			http.Error(w, friendlyError(err), http.StatusBadGateway)
		default:
			reply(w, map[string]string{"path": p})
		}
	})))
	mux.HandleFunc("/locate/in", local(false, up(func(d *running, w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		paths, err := d.t.LocateIn(q.Get("account"), strings.Split(q.Get("ids"), ","))
		if err != nil {
			http.Error(w, friendlyError(err), http.StatusNotFound)
			return
		}
		reply(w, paths)
	})))
	mux.HandleFunc("/unzip", local(true, up(func(d *running, w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		j, err := d.u.Start(q.Get("account"), q.Get("id"), q.Get("parent"), q.Get("folder"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reply(w, map[string]string{"id": j.ID})
	})))
	// Several files and folders into one zip on Drive, or copied to another folder or account.
	mux.HandleFunc("/zip", local(true, up(func(d *running, w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		j, err := d.u.Zip(q.Get("account"), strings.Split(q.Get("ids"), ","), q.Get("parent"), q.Get("name"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reply(w, map[string]string{"id": j.ID})
	})))
	mux.HandleFunc("/copy", local(true, up(func(d *running, w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		j, err := d.u.Copy(q.Get("account"), strings.Split(q.Get("ids"), ","), q.Get("to"), q.Get("parent"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reply(w, map[string]string{"id": j.ID})
	})))
	mux.HandleFunc("/jobs", local(false, up(func(d *running, w http.ResponseWriter, r *http.Request) {
		reply(w, d.u.List())
	})))
	mux.HandleFunc("/jobs/cancel", local(true, up(func(d *running, w http.ResponseWriter, r *http.Request) {
		if !d.u.Cancel(r.URL.Query().Get("id")) {
			http.Error(w, "no such running job", http.StatusNotFound)
			return
		}
		w.Write([]byte("ok\n"))
	})))
	// Files copied into the drive. The app puts what Stop leaves behind in the Trash.
	for path, do := range map[string]func(*Uploads, string){"stop": (*Uploads).Stop, "retry": (*Uploads).Retry,
		"pause": (*Uploads).Pause, "resume": (*Uploads).Resume} {
		mux.HandleFunc("/uploads/"+path, local(true, up(func(d *running, w http.ResponseWriter, r *http.Request) {
			do(d.up, r.URL.Query().Get("id"))
			w.Write([]byte("ok\n"))
		})))
	}
	// Keep on this Mac.
	mux.HandleFunc("/keeps/add", local(true, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if err := c.keeps.Add(r.Context(), q.Get("account"), q.Get("id")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Write([]byte("ok\n"))
	}))
	for path, do := range map[string]func(string){"pause": c.keeps.Pause, "resume": c.keeps.Resume,
		"remove": func(id string) { c.keeps.Remove(id) }} {
		mux.HandleFunc("/keeps/"+path, local(true, func(w http.ResponseWriter, r *http.Request) {
			do(r.URL.Query().Get("id"))
			w.Write([]byte("ok\n"))
		}))
	}
	// The speed limit, and permission for what the app itself is about to send.
	mux.HandleFunc("/limit", local(true, func(w http.ResponseWriter, r *http.Request) {
		mb, err := strconv.ParseInt(r.URL.Query().Get("mb"), 10, 32)
		if err != nil || mb < 0 {
			http.Error(w, "mb must be a number", http.StatusBadRequest)
			return
		}
		c.setLimit(mb)
		w.Write([]byte("ok\n"))
	}))
	mux.HandleFunc("/limit/take", local(true, func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64)
		if c.up.Wait(r.Context(), max(0, n)) == nil {
			w.Write([]byte("ok\n"))
		}
	}))
	return mux
}
