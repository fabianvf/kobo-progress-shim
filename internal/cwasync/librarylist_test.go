package cwasync

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/fabianvf/kobo-progress-shim/internal/hardcover"
)

// fakeDownloads reports what's stalled and fetched, and requests nothing. As in
// LazyLibrarian, a fetched book isn't Wanted, so it isn't stalled.
type fakeDownloads struct{ stalled, fetched []int }

func (f *fakeDownloads) Want(context.Context, string, hardcover.Library, map[int]bool) error {
	return nil
}
func (f *fakeDownloads) Stalled(context.Context, hardcover.Library, map[int]bool) ([]int, error) {
	return slices.DeleteFunc(slices.Clone(f.stalled), func(id int) bool { return slices.Contains(f.fetched, id) }), nil
}
func (f *fakeDownloads) Fetched(_ context.Context, ids []int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, id := range ids {
		out[id] = slices.Contains(f.fetched, id)
	}
	return out, nil
}

func TestLibraryListKeepsStalledBooksPrivately(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	hc.own = &fakeLists{}
	hc.statuses[20], hc.statuses[21], hc.statuses[22] = hardcover.StatusWantToRead, hardcover.StatusWantToRead, hardcover.StatusWantToRead
	dl := &fakeDownloads{stalled: []int{20, 21, 22}}
	run := func(dryRun bool) {
		accounts := []Account{{Key: me, KoboToken: "sekrit", Hardcover: hc}}
		New(lib, nil, dl, s, func() []Account { return accounts }, dryRun).Once(ctx)
	}
	onList := func() []int {
		if len(hc.own.lists) == 0 {
			return nil
		}
		got := slices.Clone(hc.own.lists[0].BookIDs)
		slices.Sort(got)
		return got
	}

	run(true)
	if len(hc.own.calls) != 0 {
		t.Fatalf("dry run: %v", hc.own.calls)
	}
	run(false)
	if strings.Join(hc.own.calls, ",") != "create Check out from the library,add 20,add 21,add 22" {
		t.Fatalf("calls = %v", hc.own.calls)
	}
	if l := hc.own.lists[0]; l.Privacy != hardcover.PrivacyPrivate {
		t.Fatalf("list = %+v", l)
	}

	// Being read keeps it, LazyLibrarian finding one takes it off, and the
	// reader taking one off by hand isn't undone.
	hc.statuses[20] = statusReadingID
	dl.fetched = []int{21}
	hc.RemoveFromList(ctx, 5022)
	hc.own.calls = nil
	run(false)
	if got := onList(); !slices.Equal(got, []int{20}) || strings.Join(hc.own.calls, ",") != "remove 21" {
		t.Fatalf("on list %v, calls %v", got, hc.own.calls)
	}

	// Paused, it comes off. Made public by hand, it's made private again.
	hc.statuses[20] = statusPaused
	hc.own.lists[0].Privacy = 1
	hc.own.calls = nil
	run(false)
	if got := onList(); len(got) != 0 || strings.Join(hc.own.calls, ",") != "private 901,remove 20" {
		t.Fatalf("on list %v, calls %v", got, hc.own.calls)
	}

	// Deleted on Hardcover, it's made again for what's still stalled.
	hc.own.lists = nil
	dl.stalled, dl.fetched = []int{22}, nil
	hc.own.calls = nil
	run(false)
	if strings.Join(hc.own.calls, ",") != "create Check out from the library,add 22" {
		t.Fatalf("calls = %v", hc.own.calls)
	}
}

func TestLibraryListLeavesNextUpBooksOn(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	hc.own = &fakeLists{}
	s.SetNextUp(ctx, me, true)
	hc.series = []hardcover.Series{{ID: 1, Name: "Other", Books: []hardcover.SeriesBook{
		{ID: 1, Position: 1, Released: "2001-01-01"}, {ID: 10, Title: "Sequel", Position: 2, Released: "2002-01-01"}}}}
	hc.statuses[10] = hardcover.StatusWantToRead
	dl := &fakeDownloads{stalled: []int{10}}
	accounts := []Account{{Key: me, KoboToken: "sekrit", Hardcover: hc}}
	sync := New(lib, nil, dl, s, func() []Account { return accounts }, false)
	sync.Once(ctx)
	// Taken off Want to Read, it's still next up, so it stays.
	delete(hc.statuses, 10)
	dl.stalled = nil
	sync.Once(ctx)
	if got := hc.own.lists[0].BookIDs; !slices.Equal(got, []int{10}) {
		t.Fatalf("on list %v, calls %v", got, hc.own.calls)
	}
}

func TestLibraryListWithoutListScopeStillSyncs(t *testing.T) {
	s, lib, hc, logged := setup(t)
	hc.statuses[20] = hardcover.StatusWantToRead
	accounts := []Account{{Key: me, KoboToken: "sekrit", Hardcover: hc}}
	New(lib, nil, &fakeDownloads{stalled: []int{20}}, s, func() []Account { return accounts }, false).Once(context.Background())
	if strings.Join(lib.sets, ",") != "u-read=Finished" || !strings.Contains(logged.String(), "library list: no write:lists") {
		t.Fatalf("sets %v, log %s", lib.sets, logged)
	}
}
