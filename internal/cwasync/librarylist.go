package cwasync

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/hardcover"
)

// The private Hardcover list of books to borrow from a public library instead,
// because the downloader's indexer doesn't seem to have them.
const (
	libraryListName = "Check out from the library"
	libraryListDesc = "Want to Read books the downloads can't find. Kept by the Kobo shim, private."
)

// Hardcover's statuses that keep a book on the list, as does being next up.
// Moving between them, as a library loan does, doesn't take it off.
var libraryKeeps = []int{hardcover.StatusWantToRead, statusReadingID}

// minLibraryPages is the shortest book a library would lend on its own. Shorter
// is a short story or novella that only comes inside a collection.
const minLibraryPages = 100

// omnibus is a compilation of books also listed on their own, like "Throne of
// Glass: Books 0.1-7". Hardcover marks story collections, like Side Jobs, as
// compilations too, and a library lends those, so the title decides.
var omnibus = regexp.MustCompile(`(?i)\bbooks?\s+[\d.]+\s*[-–]|\bbox(ed)?\s+set\b|\bomnibus\b`)

// borrowable is whether a library could lend the book: it's out, it isn't a
// short story, and it isn't an omnibus. Hardcover not knowing the page count
// doesn't count against it.
func borrowable(b hardcover.ShelfBook, today string) bool {
	return b.Released != "" && b.Released <= today && !(b.Compilation && omnibus.MatchString(b.Title)) &&
		(b.Pages == 0 || b.Pages >= minLibraryPages)
}

// libraryList keeps the private list of stalled books. A book goes on when
// LazyLibrarian has had it Wanted for two weeks with nothing snatched, and comes
// off when it's in none of Want to Read, Currently Reading and Next Up (read,
// paused, did not finish or removed), or LazyLibrarian finds it after all. It
// stays while being read, since a library copy can go back unfinished, and when
// it reaches CWA some other way, which may be a fake. Like the
// collections, only what the sync added is taken off, and each book is added
// once, so one the reader removes stays off. lib's lists are kept up to date
// for the collections that follow.
func (s *Syncer) libraryList(ctx context.Context, a Account, lib *hardcover.Library, have map[int]bool, next []int) error {
	stalled, err := s.wanted.Stalled(ctx, *lib, have)
	if err != nil {
		return err
	}
	listID, added, err := s.books.LibraryList(ctx, a.Key)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(lib.Lists, func(l hardcover.List) bool { return l.ID == listID })
	if listID != 0 && at < 0 { // deleted on Hardcover, so made again when a book stalls
		if !s.dryRun {
			if err := s.books.SetLibraryList(ctx, a.Key, 0); err != nil {
				return err
			}
		}
		listID, added = 0, map[int]bool{}
	}
	if at >= 0 && lib.Lists[at].Privacy != hardcover.PrivacyPrivate {
		if s.dryRun {
			log.Printf("cwa sync %s: would make %q private again", a.Key, libraryListName)
		} else if err := a.Hardcover.MakeListPrivate(ctx, listID); err != nil {
			return err
		} else {
			lib.Lists[at].Privacy = hardcover.PrivacyPrivate
			s.note(ctx, a, fmt.Sprintf("made %q on Hardcover private again", libraryListName))
		}
	}

	var ids []int
	for id := range added {
		ids = append(ids, id)
	}
	fetched, err := s.wanted.Fetched(ctx, ids)
	if err != nil {
		return err
	}
	today := time.Now().UTC().Format(time.DateOnly)
	var off []int
	for _, id := range ids {
		st := lib.Status[id]
		_, known := lib.Books[id]
		if fetched[id] || (known && !borrowable(lib.Books[id], today)) ||
			(!slices.Contains(libraryKeeps, st) && !slices.Contains(next, id)) {
			off = append(off, id)
		}
	}
	slices.Sort(off)
	for _, id := range off {
		title := lib.Books[id].Title
		if s.dryRun {
			log.Printf("cwa sync %s: would take %q off %q", a.Key, title, libraryListName)
			continue
		}
		if at >= 0 {
			if entry, on := lib.Lists[at].Entries[id]; on {
				if err := a.Hardcover.RemoveFromList(ctx, entry); err != nil {
					return err
				}
				delete(lib.Lists[at].Entries, id)
				lib.Lists[at].BookIDs = slices.DeleteFunc(lib.Lists[at].BookIDs, func(b int) bool { return b == id })
			}
		}
		if err := s.books.MarkLibraryList(ctx, a.Key, id, false); err != nil {
			return err
		}
		why := "no longer wanted"
		switch {
		case fetched[id]:
			why = "LazyLibrarian found it"
		case !borrowable(lib.Books[id], today):
			why = "not something a library lends"
		}
		s.note(ctx, a, fmt.Sprintf("took %s off %q on Hardcover, %s (Hardcover book %d)", title, libraryListName, why, id))
	}

	for _, id := range stalled {
		if added[id] || fetched[id] || !borrowable(lib.Books[id], today) || (at >= 0 && slices.Contains(lib.Lists[at].BookIDs, id)) {
			continue
		}
		title := lib.Books[id].Title
		if s.dryRun {
			log.Printf("cwa sync %s: would add %q to %q, the downloads can't find it", a.Key, title, libraryListName)
			continue
		}
		if at < 0 {
			if listID, err = a.Hardcover.CreatePrivateList(ctx, libraryListName, libraryListDesc); err != nil {
				return err
			}
			if err := s.books.SetLibraryList(ctx, a.Key, listID); err != nil {
				return err
			}
			lib.Lists = append(lib.Lists, hardcover.List{ID: listID, Name: libraryListName, Privacy: hardcover.PrivacyPrivate, Entries: map[int]int{}})
			at = len(lib.Lists) - 1
			s.note(ctx, a, fmt.Sprintf("made the private list %q on Hardcover", libraryListName))
		}
		if err := a.Hardcover.AddToList(ctx, listID, id); err != nil {
			return err
		}
		if err := s.books.MarkLibraryList(ctx, a.Key, id, true); err != nil {
			return err
		}
		lib.Lists[at].BookIDs = append(lib.Lists[at].BookIDs, id)
		s.note(ctx, a, fmt.Sprintf("added %s to %q on Hardcover, wanted for two weeks and not found to download (Hardcover book %d)", title, libraryListName, id))
	}
	return nil
}
