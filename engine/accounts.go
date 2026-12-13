package main

import "sync"

// acctStatus is reported in /status so the app can show which account needs
// signing in again.
type acctStatus struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	OK       bool   `json:"ok"`
	CanWrite bool   `json:"can_write"`
	Error    string `json:"error,omitempty"`
}

type accountHealth struct {
	mu    sync.Mutex
	order []string
	st    map[string]*acctStatus
	errs  map[string]error
}

func newAccountHealth(accts []Account) *accountHealth {
	h := &accountHealth{st: map[string]*acctStatus{}, errs: map[string]error{}}
	for _, a := range accts {
		h.order = append(h.order, a.ID)
		h.st[a.ID] = &acctStatus{ID: a.ID, Email: a.Email, CanWrite: a.CanWrite}
	}
	return h
}

func (h *accountHealth) set(id string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.st[id]
	if s == nil {
		return
	}
	s.OK, s.Error = err == nil, ""
	h.errs[id] = err
	if err != nil {
		s.Error = err.Error()
		if len(s.Error) > 300 {
			s.Error = s.Error[:300]
		}
	}
}

func (h *accountHealth) anyOK() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.st {
		if s.OK {
			return true
		}
	}
	return false
}

func (h *accountHealth) firstErr() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range h.order {
		if e := h.errs[id]; e != nil {
			return e
		}
	}
	return nil
}

func (h *accountHealth) list() []acctStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]acctStatus, 0, len(h.order))
	for _, id := range h.order {
		out = append(out, *h.st[id])
	}
	return out
}
