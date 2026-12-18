package capture

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
)

// Gate holds a reader's library sync while a book they just reported is still
// being handled, so a book finished on the Kobo moves between collections in
// the same sync rather than the next one. The Kobo sends the state PUT and
// starts its sync 150 ms later (seen 2026-12-18), too soon for anything to
// finish without the hold.
//
// A hold never outlasts its limit from when the PUT arrived, whatever happens to
// the report after it, so a dropped report, a panic or a slow CWA costs the Kobo
// at most the limit once and nothing after.
type Gate struct {
	limit   time.Duration
	mu      sync.Mutex
	holds   map[string]map[*hold]bool
	changed chan struct{} // closed and replaced on every release
}

type hold struct{ at time.Time }

func NewGate(limit time.Duration) *Gate {
	return &Gate{limit: limit, holds: map[string]map[*hold]bool{}, changed: make(chan struct{})}
}

// Open holds user's library syncs until the returned release is called, which
// may be called more than once.
func (g *Gate) Open(user string) (release func()) {
	h := &hold{at: time.Now()}
	g.mu.Lock()
	if g.holds[user] == nil {
		g.holds[user] = map[*hold]bool{}
	}
	g.holds[user][h] = true
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.holds[user], h)
			if len(g.holds[user]) == 0 {
				delete(g.holds, user)
			}
			close(g.changed)
			g.changed = make(chan struct{})
			g.mu.Unlock()
		})
	}
}

// Wait returns once user has no hold younger than the limit, or ctx ends.
func (g *Gate) Wait(ctx context.Context, user string) {
	start, waited, gaveUp := time.Now(), false, false
	for {
		g.mu.Lock()
		var until time.Time
		for h := range g.holds[user] {
			if end := h.at.Add(g.limit); end.After(until) {
				until = end
			}
		}
		changed := g.changed
		g.mu.Unlock()
		left := time.Until(until)
		if left <= 0 {
			switch {
			case gaveUp:
				log.Printf("held a library sync %s, the limit", time.Since(start).Round(time.Millisecond))
			case waited:
				log.Printf("held a library sync %s", time.Since(start).Round(time.Millisecond))
			}
			return
		}
		waited = true
		timer := time.NewTimer(left)
		select {
		case <-changed:
		case <-timer.C:
			gaveUp = true
		case <-ctx.Done():
			timer.Stop()
			return
		}
		timer.Stop()
	}
}

// gateOpen opens a hold for a state PUT, and gateWait waits on one for a
// library sync. Neither looks at anything but the method and path.
func (g *Gate) gateOpen(method, uri string) func() {
	if g == nil || method != "PUT" {
		return nil
	}
	if m := statePath.FindStringSubmatch(uri); m != nil {
		return g.Open(accounts.Key(m[1]))
	}
	return nil
}

func (g *Gate) gateWait(ctx context.Context, method, uri string) {
	if g == nil || method != "GET" {
		return
	}
	if m := syncPath.FindStringSubmatch(uri); m != nil {
		g.Wait(ctx, accounts.Key(m[1]))
	}
}
