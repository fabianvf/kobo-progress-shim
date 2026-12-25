package cwasync

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/hardcover"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

// keyAll is the collection holding every book on any of the user's shelves and
// lists. For an account whose Kobo syncs only shelves, it's what reaches the
// device, so a book anywhere on Hardcover is on the Kobo.
const keyAll = "all"

// dryTag marks a collection dry run only described, so it's described once.
const dryTag = "dry run"

// keyNotice is the empty collection that tells a reader on their Kobo that
// Hardcover refused their key. Nothing else the Kobo shows can carry a message,
// and the shim never changes the Kobo's traffic to fail a sync instead.
const keyNotice = "notice:key"

// notice keeps the key notice on the reader's Kobo. The other collections are
// left as they are, since without Hardcover there's nothing to follow. Once the
// key works, the notice is no longer desired and collections removes it.
func (s *Syncer) notice(ctx context.Context, a Account) error {
	have, err := s.books.Collections(ctx, a.Key)
	if err != nil {
		return err
	}
	var c store.Collection
	ok := false
	for _, saved := range have {
		if saved.Key == keyNotice {
			c, ok = saved, true
		}
	}
	name := "Hardcover key expired"
	if s.setupURL != "" {
		name += ", see " + strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(s.setupURL, "https://"), "http://"), "/")
	}
	return s.keep(ctx, a, c, ok, wantCollection{key: keyNotice, name: name})
}

// OnPhone says whether a collection is shown on a reader's phone, and whether
// the phone downloads its books by itself. Want to Read isn't: it can hold over a
// thousand books.
func OnPhone(key string) (show, download bool) {
	switch key {
	case keyNotice:
		return false, false
	case keyNextUp, "status:" + strconv.Itoa(statusReadingID):
		return true, true
	}
	return true, false
}

// MainShelf is the one collection a phone files a book under, given all those it's
// on: where the reader is with it, or else a list. The collection of everything
// says nothing, so it's never picked.
func MainShelf(on []store.Collection) string {
	name, best := "", 5
	for _, c := range on {
		rank := 5
		switch {
		case c.Key == "status:"+strconv.Itoa(statusReadingID):
			rank = 0
		case c.Key == keyNextUp: // before Want to Read, which its books are also on
			rank = 1
		case c.Key == "status:"+strconv.Itoa(hardcover.StatusWantToRead):
			rank = 2
		case strings.HasPrefix(c.Key, "status:"):
			rank = 3
		case strings.HasPrefix(c.Key, "list:"):
			rank = 4
		}
		if rank < best {
			name, best = c.Name, rank
		}
	}
	return name
}

var statusCollections = []struct {
	status int
	name   string
}{
	{hardcover.StatusWantToRead, "Want to Read"},
	{statusReadingID, "Currently Reading"},
	{hardcover.StatusRead, "Read"},
}

const statusReadingID = 2

type wantCollection struct {
	key, name string
	items     []string
}

// desired is the collections Hardcover implies, holding only books CWA has, and
// Next Up when the reader turned it on.
// Names are made unique, since CWA returns an existing shelf by name and two
// lists with one name would otherwise share it.
func desired(lib hardcover.Library, byHardcover map[int][]string, next []int, nextOn bool) []wantCollection {
	uuids := func(ids []int) []string {
		var out []string
		for _, id := range ids {
			out = append(out, byHardcover[id]...)
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	var everything []int
	for id := range lib.Status {
		everything = append(everything, id)
	}
	out := []wantCollection{{key: keyAll, name: "Hardcover"}}
	for _, sc := range statusCollections {
		var ids []int
		for id, status := range lib.Status {
			if status == sc.status {
				ids = append(ids, id)
			}
		}
		out = append(out, wantCollection{key: "status:" + strconv.Itoa(sc.status), name: sc.name, items: uuids(ids)})
	}
	for _, l := range lib.Lists {
		everything = append(everything, l.BookIDs...)
		out = append(out, wantCollection{key: "list:" + strconv.Itoa(l.ID), name: l.Name, items: uuids(l.BookIDs)})
	}
	out[0].items = uuids(everything)
	if nextOn {
		out = append(out, wantCollection{key: keyNextUp, name: "Next Up", items: uuids(next)})
	}
	used := map[string]bool{}
	for i := range out {
		name := out[i].name
		for n := 2; used[name]; n++ {
			name = fmt.Sprintf("%s (%d)", out[i].name, n)
		}
		used[name] = true
		out[i].name = name
	}
	return out
}

// collections keeps one Kobo collection per Hardcover shelf and list. It only
// changes what it added itself, so a book someone adds by hand on the Kobo stays,
// and a collection deleted on the Kobo is made again on the next run.
//
// quick, for Moved, only changes the books of collections that already exist,
// skipping the rename that checks each is still there, and leaves making and
// deleting collections to the full run.
func (s *Syncer) collections(ctx context.Context, a Account, wanted []wantCollection, quick bool) error {
	have, err := s.books.Collections(ctx, a.Key)
	if err != nil {
		return err
	}
	saved := map[string]store.Collection{}
	for _, c := range have {
		saved[c.Key] = c
	}
	for _, want := range wanted {
		c, ok := saved[want.key]
		delete(saved, want.key)
		if quick {
			if !ok || c.TagID == "" || c.TagID == dryTag {
				continue
			}
			if err := s.change(ctx, a, c, want); err != nil {
				return err
			}
			continue
		}
		if (!ok || c.TagID == "" || c.TagID == dryTag) && len(want.items) == 0 {
			continue // an empty collection isn't made until it has a book
		}
		if err := s.keep(ctx, a, c, ok, want); err != nil {
			return err
		}
	}
	if quick {
		return nil
	}
	if s.started == nil {
		s.started = map[string]bool{}
	}
	s.started[a.Key] = true
	for _, gone := range saved { // a list deleted on Hardcover
		if !s.dryRun && gone.TagID != "" && gone.TagID != dryTag {
			if err := s.cwa.DeleteTag(ctx, a.KoboToken, gone.TagID); err != nil && !errors.Is(err, ErrGone) {
				return err
			}
		}
		if err := s.books.DeleteCollection(ctx, a.Key, gone.Key); err != nil {
			return err
		}
		switch gone.Key {
		case keyNotice:
			s.note(ctx, a, "collection "+gone.Name+" removed, Hardcover accepts the key again")
		case keyNextUp:
			s.note(ctx, a, "collection "+gone.Name+" removed, next up turned off")
		default:
			s.note(ctx, a, "collection "+gone.Name+" removed, gone from Hardcover")
		}
	}
	return nil
}

func (s *Syncer) keep(ctx context.Context, a Account, c store.Collection, ok bool, want wantCollection) error {
	if s.dryRun {
		if ok {
			return nil
		}
		s.note(ctx, a, fmt.Sprintf("would make collection %s with %d books", want.name, len(want.items)))
		return s.books.PutCollection(ctx, a.Key, store.Collection{Key: want.key, Name: want.name, TagID: dryTag})
	}
	if !ok || c.TagID == "" || c.TagID == dryTag {
		return s.create(ctx, a, want)
	}
	// Made before the shim knew this account's CWA password, so not yet marked
	// to sync. A shelf-only Kobo would otherwise lose every book in it.
	if !c.Synced && a.CWAUser != "" && s.shelves != nil {
		if err := s.shelves.MarkShelfSynced(ctx, a.CWAUser, a.CWAPassword, c.Name); err != nil {
			return err
		}
		c.Synced = true
		s.note(ctx, a, "collection "+c.Name+" marked to sync to the Kobo")
		if err := s.books.PutCollection(ctx, a.Key, c); err != nil {
			return err
		}
	}
	// The first run after a start renames each collection away first, so the
	// rename back below changes it and CWA sends the whole collection to the
	// Kobo again. That clears a removal the Kobo never heard of, from before
	// touch existed or a crash between a removal and its touch.
	name := want.name
	if !s.started[a.Key] {
		name += " "
	}
	// The rename runs every time, unchanged or not, because it's also how a
	// collection deleted on the Kobo is noticed: CWA deletes the shelf with it,
	// and there's no other way to ask whether a shelf still exists.
	err := s.cwa.RenameTag(ctx, a.KoboToken, c.TagID, name)
	if err == nil && name != want.name {
		err = s.cwa.RenameTag(ctx, a.KoboToken, c.TagID, want.name)
	}
	if errors.Is(err, ErrGone) {
		s.note(ctx, a, "collection "+want.name+" was deleted, making it again")
		return s.create(ctx, a, want)
	} else if err != nil {
		return err
	}
	c.Name = want.name
	return s.change(ctx, a, c, want)
}

// change adds and removes books so the collection holds want's.
func (s *Syncer) change(ctx context.Context, a Account, c store.Collection, want wantCollection) error {
	add, remove := diff(c.Items, want.items)
	if len(add) == 0 && len(remove) == 0 {
		return s.books.PutCollection(ctx, a.Key, c)
	}
	if len(add) > 0 {
		if err := s.cwa.AddToTag(ctx, a.KoboToken, c.TagID, add); errors.Is(err, ErrGone) {
			return s.create(ctx, a, want)
		} else if err != nil {
			return err
		}
	}
	if len(remove) > 0 {
		if err := s.cwa.RemoveFromTag(ctx, a.KoboToken, c.TagID, remove); errors.Is(err, ErrGone) {
			return s.create(ctx, a, want)
		} else if err != nil {
			return err
		}
		if err := s.touch(ctx, a, c.TagID, want.name); err != nil {
			return err
		}
	}
	c.Items = want.items
	s.note(ctx, a, fmt.Sprintf("collection %s: %d added, %d removed", want.name, len(add), len(remove)))
	return s.books.PutCollection(ctx, a.Key, c)
}

// touch makes CWA send the collection to the Kobo again. CWA's removal deletes
// the shelf's links without changing the shelf, and the Kobo sync only sends a
// shelf modified since the device's last sync or holding a newly added book, so
// a removal alone never reaches the Kobo. Renaming does change the shelf, but
// only to a different name, so it's renamed away and back.
func (s *Syncer) touch(ctx context.Context, a Account, tagID, name string) error {
	if err := s.cwa.RenameTag(ctx, a.KoboToken, tagID, name+" "); err != nil {
		return err
	}
	return s.cwa.RenameTag(ctx, a.KoboToken, tagID, name)
}

// create makes the collection. For an account the shim set up, the shelf is made
// through the web first so it's marked to sync, and the Kobo API then returns
// it by name.
func (s *Syncer) create(ctx context.Context, a Account, want wantCollection) error {
	synced := false
	if a.CWAUser != "" && s.shelves != nil {
		if err := s.shelves.CreateSyncedShelf(ctx, a.CWAUser, a.CWAPassword, want.name); err != nil {
			return err
		}
		synced = true
	}
	id, err := s.cwa.CreateTag(ctx, a.KoboToken, want.name, want.items)
	if err != nil {
		return err
	}
	s.note(ctx, a, fmt.Sprintf("collection %s made with %d books", want.name, len(want.items)))
	return s.books.PutCollection(ctx, a.Key, store.Collection{Key: want.key, Name: want.name, TagID: id, Items: want.items, Synced: synced})
}

func diff(old, want []string) (add, remove []string) {
	for _, u := range want {
		if !slices.Contains(old, u) {
			add = append(add, u)
		}
	}
	for _, u := range old {
		if !slices.Contains(want, u) {
			remove = append(remove, u)
		}
	}
	return add, remove
}

func (s *Syncer) note(ctx context.Context, a Account, detail string) {
	log.Printf("cwa sync %s: %s", a.Key, detail)
	if err := s.books.AddEvent(ctx, store.Event{Time: time.Now(), User: a.Key, Detail: detail}); err != nil {
		log.Printf("cwa sync %s: %v", a.Key, err)
	}
}
