// Package cwasync makes a user's read status in CWA follow Hardcover, which is
// the source of truth, so the Kobo shows a book as finished when Hardcover has it
// as read. The Kobo learns of it through CWA's own sync. Nothing here touches the
// Kobo's traffic, and only CWA books can be covered, since the store's and Libby's
// books aren't in CWA.
package cwasync

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/dryrun"
	"github.com/fabianvf/kobo-progress-shim/internal/hardcover"
	"github.com/fabianvf/kobo-progress-shim/internal/match"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

// Kobo reading statuses.
const (
	statusFinished = "Finished"
	statusReading  = "Reading"
	statusUnread   = "ReadyToRead"
)

// Markers saved in place of a status in dry-run, so each intent is logged once.
const (
	wouldFinish = "would finish"
	wouldUnread = "would unread"
	wouldRead   = "would read"
)

// Hardcover is the read side the sync needs.
type Hardcover interface {
	match.Lookup
	Library(ctx context.Context) (hardcover.Library, error)
	Series(ctx context.Context) ([]hardcover.Series, error)
	WantToRead(ctx context.Context, bookID int) error
	CreatePrivateList(ctx context.Context, name, description string) (int, error)
	MakeListPrivate(ctx context.Context, listID int) error
	AddToList(ctx context.Context, listID, bookID int) error
	RemoveFromList(ctx context.Context, entryID int) error
}

type Library interface {
	Books(ctx context.Context) ([]Book, error)
	State(ctx context.Context, token, uuid string) (State, error)
	SetStatus(ctx context.Context, token, uuid string, current State, status string) error
	CreateTag(ctx context.Context, token, name string, items []string) (string, error)
	RenameTag(ctx context.Context, token, id, name string) error
	AddToTag(ctx context.Context, token, id string, items []string) error
	RemoveFromTag(ctx context.Context, token, id string, items []string) error
	DeleteTag(ctx context.Context, token, id string) error
}

// Shelves makes a shelf that syncs to the Kobo, which only its owner can do.
type Shelves interface {
	CreateSyncedShelf(ctx context.Context, user, password, name string) error
	MarkShelfSynced(ctx context.Context, user, password, name string) error
}

// Downloader requests what a user wants to read that the library lacks.
type Downloader interface {
	Want(ctx context.Context, user string, lib hardcover.Library, have map[int]bool) error
	Stalled(ctx context.Context, lib hardcover.Library, have map[int]bool) ([]int, error)
	Fetched(ctx context.Context, ids []int) (map[int]bool, error)
}

// Account is one user the sync runs for. Only an account with a Kobo token can
// be synced, because CWA's read status belongs to the user the token names.
// CWAUser and CWAPassword are set only for an account the shim created, whose
// Kobo syncs only its shelves.
type Account struct {
	Key         string
	KoboToken   string
	Hardcover   Hardcover
	CWAUser     string
	CWAPassword string
}

type Syncer struct {
	cwa      Library
	shelves  Shelves    // nil means no account syncs only shelves
	wanted   Downloader // nil means nothing is downloaded
	books    *store.Store
	accounts func() []Account
	dryRun   bool
	pause    time.Duration // between CWA calls, to stay out of the Kobo's way
	setupURL string        // named in the notice when Hardcover refuses a key
	soon     chan struct{} // asks Run for an early sync, see Soon
	soonWait time.Duration // how long Run waits after Soon
	// running is held by a run and by Moved, which both change collections.
	running sync.Mutex
	last    map[string]*lastRun // by account key, guarded by running
	started map[string]bool     // accounts whose collections a run resent, guarded by running
}

// lastRun is what Moved needs from an account's last full run.
type lastRun struct {
	account     Account
	lib         hardcover.Library // Status is Moved's own copy
	series      []hardcover.Series
	byHardcover map[int][]string
	nextOn      bool
}

func (s *Syncer) remember(a Account, lib hardcover.Library, series []hardcover.Series, byHardcover map[int][]string, nextOn bool) {
	lib.Status = maps.Clone(lib.Status)
	if s.last == nil {
		s.last = map[string]*lastRun{}
	}
	s.last[a.Key] = &lastRun{account: a, lib: lib, series: series, byHardcover: byHardcover, nextOn: nextOn}
}

// Moved changes the Kobo's collections at once for a book the Kobo just
// reported reading or read, while its sync waits at the proxy, so the book
// moves between collections in the sync that reported it. It works from the
// last full run and what the Kobo said, without asking Hardcover, and changes
// only collections whose books differ. The full run that follows the Hardcover
// write puts right anything it missed, like a next book not on a shelf yet.
// While a full run is going it does nothing, since the Kobo's wait is short.
func (s *Syncer) Moved(ctx context.Context, user string, hardcoverID int, read bool) {
	if s.dryRun || !s.running.TryLock() {
		return
	}
	defer s.running.Unlock()
	last := s.last[user]
	if last == nil {
		return
	}
	status, was := statusReadingID, last.lib.Status[hardcoverID]
	if read {
		status = hardcover.StatusRead
	}
	if was == status || was == hardcover.StatusRead { // a re-read stays read, as on Hardcover
		return
	}
	start := time.Now()
	last.lib.Status[hardcoverID] = status
	var next []int
	if last.nextOn {
		next = nextInSeries(last.series, last.lib.Status, time.Now().UTC().Format(time.DateOnly))
	}
	if err := s.collections(ctx, last.account, desired(last.lib, last.byHardcover, next, last.nextOn), true); err != nil {
		log.Printf("cwa sync %s: moving Hardcover book %d: %v", user, hardcoverID, err)
		return
	}
	log.Printf("cwa sync %s: moved Hardcover book %d in the collections in %s", user, hardcoverID, time.Since(start).Round(time.Millisecond))
}

func New(cwa Library, shelves Shelves, wanted Downloader, books *store.Store, accounts func() []Account, dryRun bool) *Syncer {
	return &Syncer{cwa: cwa, shelves: shelves, wanted: wanted, books: books, accounts: accounts, dryRun: dryRun, pause: 200 * time.Millisecond, soon: make(chan struct{}, 1), soonWait: soonDelay}
}

// soonDelay is how long Run waits after Soon, so books one Kobo sync reports
// together go in one run.
const soonDelay = 10 * time.Second

// Soon asks Run to sync shortly, out of turn, because the Kobo moved a book to
// another Hardcover shelf and its collections would otherwise lag by up to an
// interval. It never blocks, and asks made while one is waiting are one.
func (s *Syncer) Soon() {
	select {
	case s.soon <- struct{}{}:
	default:
	}
}

// WithSetup names the setup page in the collection a reader gets when their
// Hardcover key stops working.
func (s *Syncer) WithSetup(url string) *Syncer {
	s.setupURL = url
	return s
}

// Run syncs after delay and then every interval until ctx ends, and soonDelay
// after a Soon. An early run restarts the interval.
func (s *Syncer) Run(ctx context.Context, delay, interval time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.soon:
			if !timer.Stop() {
				<-timer.C
			}
			timer.Reset(s.soonWait)
			continue
		}
		s.Once(ctx)
		timer.Reset(interval)
	}
}

// Once syncs every account. A failure is logged and the next run tries again.
func (s *Syncer) Once(ctx context.Context) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("cwa sync failed: %T", recovered)
		}
	}()
	for _, a := range s.accounts() {
		runCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		s.running.Lock()
		if err := s.account(runCtx, a); err != nil {
			log.Printf("cwa sync %s: %v", a.Key, err)
		}
		s.running.Unlock()
		cancel()
	}
}

func (s *Syncer) account(ctx context.Context, a Account) error {
	// Hardcover first: with a refused key every lookup below would fail too, and
	// the reader only finds out from the notice on their Kobo.
	lib, err := a.Hardcover.Library(ctx)
	if errors.Is(err, hardcover.ErrRejected) {
		return errors.Join(err, s.notice(ctx, a))
	} else if err != nil {
		return err
	}
	next, series, nextOn, err := s.nextUp(ctx, a, &lib)
	if err != nil {
		return err
	}
	library, err := s.cwa.Books(ctx)
	if err != nil {
		return err
	}
	requests, err := s.books.Requests(ctx)
	if err != nil {
		return err
	}
	var resolved []store.Book
	for _, cb := range library {
		b, err := s.identify(ctx, a, cb, requests)
		if err != nil {
			return err
		}
		if b.Resolved() {
			resolved = append(resolved, b)
		}
	}
	have := map[int]bool{}
	byHardcover := map[int][]string{}
	for _, b := range resolved {
		have[b.HardcoverID] = true
		byHardcover[b.HardcoverID] = append(byHardcover[b.HardcoverID], b.EntitlementID)
		if err := s.follow(ctx, a, b, lib.Status[b.HardcoverID] == hardcover.StatusRead); err != nil {
			return err
		}
		if err := s.progress(ctx, a, b, lib); err != nil {
			return err
		}
	}
	if s.wanted != nil {
		// A key without the write:lists scope can't keep the list, which
		// shouldn't stop the rest.
		if err := s.libraryList(ctx, a, &lib, have, next); err != nil {
			log.Printf("cwa sync %s: library list: %v", a.Key, err)
		}
	}
	if err := s.collections(ctx, a, desired(lib, byHardcover, next, nextOn), false); err != nil {
		return err
	}
	s.remember(a, lib, series, byHardcover, nextOn)
	if s.wanted != nil {
		return s.wanted.Want(ctx, a.Key, lib, have)
	}
	return nil
}

// identify matches a CWA book that has no match yet, the same way the worker
// does, so its decision shows in the review queue and serves the Kobo's reports
// too. A book already decided isn't searched again, review included.
func (s *Syncer) identify(ctx context.Context, a Account, cb Book, requests []store.Request) (store.Book, error) {
	var out store.Book
	err := s.books.Update(ctx, a.Key, cb.UUID, func(b *store.Book, ok bool) bool {
		b.User, b.EntitlementID = a.Key, cb.UUID
		defer func() { out = *b }()
		if b.Resolved() {
			return false
		}
		changed := !ok || b.Title != cb.Title || !slices.Equal(b.Authors, cb.Authors)
		if changed || b.Outcome == "" {
			// A decision is saved even with nothing else new, or a review is
			// never queued and the book is searched again every run.
			changed = true
			if !ok {
				b.RevisionID = cb.UUID // CWA's books use one id for both
			}
			b.Title, b.Authors, b.Outcome = cb.Title, cb.Authors, ""
			dryrun.Decide(ctx, a.Hardcover, b)
		}
		if b.Resolved() {
			return true
		}
		if r, found := requested(cb, requests); found {
			b.Outcome, b.HardcoverID, b.Reason, b.Suggestion = string(match.Automatic), r.HardcoverID, "requested from Want to Read", ""
			return true
		}
		return changed
	})
	return out, err
}

// seriesPrefix is a release-style series marker before the title, like
// "SS 04: " or "Laundry 05 - ".
var seriesPrefix = regexp.MustCompile(`^[^:]*\d[^:]*?\s*(:|\s-\s|\s–\s)\s*`)

// requested finds the Want to Read request a CWA import came from: exactly one
// requested book whose author agrees and whose title fits, once a series marker
// is dropped. Only books the shim asked for qualify, which is what makes the
// looser title safe, since an import's title is often its release name.
func requested(cb Book, requests []store.Request) (store.Request, bool) {
	titles := []string{cb.Title}
	if stripped := seriesPrefix.ReplaceAllString(cb.Title, ""); stripped != cb.Title && stripped != "" {
		titles = append(titles, stripped)
	}
	var hit []store.Request
	for _, r := range requests {
		if len(r.Authors) == 0 || r.HardcoverID == 0 {
			continue
		}
		for _, t := range titles {
			if match.Same(t, cb.Authors, match.Book{Title: r.Title, Authors: r.Authors}) {
				hit = append(hit, r)
				break
			}
		}
	}
	if len(hit) != 1 {
		return store.Request{}, false
	}
	return hit[0], true
}

// follow sets Finished when Hardcover has the book as read, unless the Kobo is
// partway through it, which is a re-read. It only undoes a Finished it set itself,
// so a book finished on the Kobo or in CWA's web page is never unmarked.
func (s *Syncer) follow(ctx context.Context, a Account, b store.Book, read bool) error {
	st, err := s.books.CWAState(ctx, a.Key, b.EntitlementID)
	if err != nil {
		return err
	}
	switch {
	case read && st.Status != statusFinished:
		if s.dryRun {
			if st.Status == wouldFinish {
				return nil
			}
			st.Status = wouldFinish
			return s.save(ctx, a, b, st, "would mark finished in CWA, read on Hardcover")
		}
		current, err := s.state(ctx, a, b)
		if err != nil {
			return err
		}
		switch current.Status {
		case statusFinished:
			st.Status = statusFinished
			return s.books.SetCWAState(ctx, a.Key, b.EntitlementID, st)
		case statusReading:
			if st.Status == statusReading {
				return nil
			}
			st.Status = statusReading
			return s.save(ctx, a, b, st, "read on Hardcover but being read on the Kobo, left alone")
		}
		if err := s.cwa.SetStatus(ctx, a.KoboToken, b.EntitlementID, current, statusFinished); err != nil {
			return err
		}
		return s.save(ctx, a, b, store.CWAState{Status: statusFinished, Marked: true}, "marked finished in CWA, read on Hardcover")
	case !read && st.Marked && !b.Pending:
		if s.dryRun {
			if st.Status == wouldUnread {
				return nil
			}
			st.Status = wouldUnread
			return s.save(ctx, a, b, st, "would mark unread in CWA, not read on Hardcover")
		}
		current, err := s.state(ctx, a, b)
		if err != nil {
			return err
		}
		if current.Status != statusFinished {
			return s.books.SetCWAState(ctx, a.Key, b.EntitlementID, store.CWAState{Status: current.Status})
		}
		if err := s.cwa.SetStatus(ctx, a.KoboToken, b.EntitlementID, current, statusUnread); err != nil {
			return err
		}
		return s.save(ctx, a, b, store.CWAState{Status: statusUnread}, "marked unread in CWA, not read on Hardcover")
	}
	return nil
}

// progress sets Reading and Hardcover's percent on a book Hardcover has as being
// read, but only while the Kobo has never opened this copy. Once it has a place
// in the book the Kobo owns its progress, because a percent with no place could
// move the reader somewhere wrong.
func (s *Syncer) progress(ctx context.Context, a Account, b store.Book, lib hardcover.Library) error {
	percent, reading := lib.Progress[b.HardcoverID]
	if lib.Status[b.HardcoverID] != statusReadingID || !reading || percent <= 0 {
		return nil
	}
	st, err := s.books.CWAState(ctx, a.Key, b.EntitlementID)
	if err != nil {
		return err
	}
	if st.Status == statusFinished || st.Status == "kobo has it" {
		return nil
	}
	if s.dryRun {
		if st.Status == wouldRead {
			return nil
		}
		return s.save(ctx, a, b, store.CWAState{Status: wouldRead}, fmt.Sprintf("would set reading at %.0f%% in CWA", percent))
	}
	current, err := s.state(ctx, a, b)
	if err != nil {
		return err
	}
	if current.Located || current.Status == statusFinished {
		return s.books.SetCWAState(ctx, a.Key, b.EntitlementID, store.CWAState{Status: "kobo has it"})
	}
	if current.Status == statusReading && current.Percent != nil && int(*current.Percent) == int(percent) {
		return nil
	}
	current.Percent, current.SourcePercent = &percent, &percent
	if err := s.cwa.SetStatus(ctx, a.KoboToken, b.EntitlementID, current, statusReading); err != nil {
		return err
	}
	return s.save(ctx, a, b, store.CWAState{Status: statusReading, Marked: true}, fmt.Sprintf("set reading at %.0f%% in CWA, as on Hardcover", percent))
}

func (s *Syncer) state(ctx context.Context, a Account, b store.Book) (State, error) {
	select {
	case <-time.After(s.pause):
	case <-ctx.Done():
		return State{}, ctx.Err()
	}
	return s.cwa.State(ctx, a.KoboToken, b.EntitlementID)
}

func (s *Syncer) save(ctx context.Context, a Account, b store.Book, st store.CWAState, detail string) error {
	if err := s.books.SetCWAState(ctx, a.Key, b.EntitlementID, st); err != nil {
		return err
	}
	log.Printf("cwa sync %s %q: %s", b.EntitlementID, b.Title, detail)
	return s.books.AddEvent(ctx, store.Event{Time: time.Now(), User: a.Key, EntitlementID: b.EntitlementID, Title: b.Title,
		Detail: fmt.Sprintf("%s (Hardcover book %d)", detail, b.HardcoverID)})
}
