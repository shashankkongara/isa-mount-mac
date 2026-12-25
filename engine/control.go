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
	e *Engine
	t *Tree
	u *Unzipper
}

func newControl(h *accountHealth) *control {
	c := &control{health: h}
	c.state.Store("starting")
	return c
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
		}
		st.Version, st.Pid = version, os.Getpid()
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
	mux.HandleFunc("/unzip", local(true, up(func(d *running, w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		j, err := d.u.Start(q.Get("account"), q.Get("id"), q.Get("parent"), q.Get("folder"))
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
	return mux
}
