package main

import (
	"context"
	"sync"
	"time"
)

// Limit holds transfers to a speed, so they leave room for a film. Reading from the
// mounted drive is never held back: nobody can tell a film from a copy there.
type Limit struct {
	mu   sync.Mutex
	rate int64 // bytes per second; 0: as fast as it goes
	next time.Time
}

func (l *Limit) Set(rate int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rate, l.next = max(0, rate), time.Time{}
}

func (l *Limit) Rate() int64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rate
}

// Wait returns when n more bytes may be on their way. A nil Limit never waits.
func (l *Limit) Wait(ctx context.Context, n int64) error {
	if l == nil {
		return ctx.Err()
	}
	l.mu.Lock()
	if l.rate == 0 {
		l.mu.Unlock()
		return ctx.Err()
	}
	now := time.Now()
	if l.next.Before(now) {
		l.next = now
	}
	wait := l.next.Sub(now)
	l.next = l.next.Add(time.Duration(float64(n) / float64(l.rate) * float64(time.Second)))
	l.mu.Unlock()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
