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
	SignIn   bool   `json:"sign_in_needed,omitempty"` // Google no longer accepts the sign-in
}

type accountHealth struct {
	mu    sync.Mutex
	order []string
	st    map[string]*acctStatus
}

func newAccountHealth(accts []Account) *accountHealth {
	h := &accountHealth{st: map[string]*acctStatus{}}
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
	s.OK, s.Error, s.SignIn = err == nil, "", signInOver(err)
	if err != nil {
		s.Error = err.Error()
		if len(s.Error) > 300 {
			s.Error = s.Error[:300]
		}
	}
}

// signIn records whether Google accepts an account's sign-in, as seen in normal
// use. It only touches what the sign-in explains, so other errors stay visible.
func (h *accountHealth) signIn(id string, err error) {
	h.mu.Lock()
	s := h.st[id]
	changed := s != nil && s.SignIn != (err != nil)
	h.mu.Unlock()
	if changed {
		h.set(id, err)
	}
}

// signInNeeded says whether every account has to sign in again.
func (h *accountHealth) signInNeeded() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.st {
		if !s.SignIn {
			return false
		}
	}
	return true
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
