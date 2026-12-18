package cwasync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/hardcover"
	"github.com/fabianvf/kobo-progress-shim/internal/match"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

type fakeLibrary struct {
	books    []Book
	states   map[string]State
	sets     []string
	reads    int
	percents map[string]float64
	tags     map[string][]string // tag id to items
	names    map[string]string   // tag id to name
	calls    []string
}

func (f *fakeLibrary) CreateTag(_ context.Context, _, name string, items []string) (string, error) {
	if f.tags == nil {
		f.tags, f.names = map[string][]string{}, map[string]string{}
	}
	for id, n := range f.names {
		if n == name {
			f.tags[id] = append(f.tags[id], items...)
			return id, nil
		}
	}
	id := "tag-" + name
	f.tags[id], f.names[id] = append([]string{}, items...), name
	f.calls = append(f.calls, "create "+name)
	return id, nil
}
func (f *fakeLibrary) RenameTag(_ context.Context, _, id, name string) error {
	if _, ok := f.tags[id]; !ok {
		return ErrGone
	}
	f.names[id] = name
	f.calls = append(f.calls, "rename "+name)
	return nil
}
func (f *fakeLibrary) AddToTag(_ context.Context, _, id string, items []string) error {
	if _, ok := f.tags[id]; !ok {
		return ErrGone
	}
	f.tags[id] = append(f.tags[id], items...)
	f.calls = append(f.calls, "add "+f.names[id])
	return nil
}
func (f *fakeLibrary) RemoveFromTag(_ context.Context, _, id string, items []string) error {
	if _, ok := f.tags[id]; !ok {
		return ErrGone
	}
	var kept []string
	for _, u := range f.tags[id] {
		if !slices.Contains(items, u) {
			kept = append(kept, u)
		}
	}
	f.tags[id] = kept
	f.calls = append(f.calls, "remove "+f.names[id])
	return nil
}
func (f *fakeLibrary) DeleteTag(_ context.Context, _, id string) error {
	if _, ok := f.tags[id]; !ok {
		return ErrGone
	}
	f.calls = append(f.calls, "delete "+f.names[id])
	delete(f.tags, id)
	delete(f.names, id)
	return nil
}

func (f *fakeLibrary) Books(context.Context) ([]Book, error) { return f.books, nil }
func (f *fakeLibrary) State(_ context.Context, _, uuid string) (State, error) {
	f.reads++
	return f.states[uuid], nil
}
func (f *fakeLibrary) SetStatus(_ context.Context, _, uuid string, current State, status string) error {
	f.sets = append(f.sets, uuid+"="+status)
	if f.percents == nil {
		f.percents = map[string]float64{}
	}
	if current.Percent != nil {
		f.percents[uuid] = *current.Percent
	}
	f.states[uuid] = State{Status: status, Percent: current.Percent}
	return nil
}

type fakeHardcover struct {
	books    map[string]match.Book // by title
	statuses map[int]int
	progress map[int]float64
	lists    []hardcover.List
	series   []hardcover.Series
	wanted   *[]int
	rejected bool
	own      *fakeLists // lists the sync makes, nil if the key can't
	shelved  map[int]hardcover.ShelfBook
}

// fakeLists is the account's lists the sync can write, with every call made.
type fakeLists struct {
	lists []hardcover.List
	calls []string
	next  int
}

func (f fakeHardcover) CreatePrivateList(_ context.Context, name, _ string) (int, error) {
	if f.own == nil {
		return 0, errors.New("no write:lists")
	}
	f.own.next++
	id := 900 + f.own.next
	f.own.lists = append(f.own.lists, hardcover.List{ID: id, Name: name, Privacy: hardcover.PrivacyPrivate, Entries: map[int]int{}})
	f.own.calls = append(f.own.calls, fmt.Sprintf("create %s", name))
	return id, nil
}
func (f fakeHardcover) MakeListPrivate(_ context.Context, id int) error {
	for i := range f.own.lists {
		if f.own.lists[i].ID == id {
			f.own.lists[i].Privacy = hardcover.PrivacyPrivate
		}
	}
	f.own.calls = append(f.own.calls, fmt.Sprintf("private %d", id))
	return nil
}
func (f fakeHardcover) AddToList(_ context.Context, list, book int) error {
	for i := range f.own.lists {
		if f.own.lists[i].ID == list {
			f.own.lists[i].BookIDs = append(f.own.lists[i].BookIDs, book)
			f.own.lists[i].Entries[book] = 5000 + book
		}
	}
	f.own.calls = append(f.own.calls, fmt.Sprintf("add %d", book))
	return nil
}
func (f fakeHardcover) RemoveFromList(_ context.Context, entry int) error {
	for i := range f.own.lists {
		for book, e := range f.own.lists[i].Entries {
			if e == entry {
				delete(f.own.lists[i].Entries, book)
				f.own.lists[i].BookIDs = slices.DeleteFunc(f.own.lists[i].BookIDs, func(b int) bool { return b == book })
			}
		}
	}
	f.own.calls = append(f.own.calls, fmt.Sprintf("remove %d", entry-5000))
	return nil
}

func (f fakeHardcover) Series(context.Context) ([]hardcover.Series, error) { return f.series, nil }
func (f fakeHardcover) WantToRead(_ context.Context, id int) error {
	*f.wanted = append(*f.wanted, id)
	f.statuses[id] = hardcover.StatusWantToRead
	return nil
}

func (f fakeHardcover) BooksByISBN(context.Context, string) ([]match.Book, error) { return nil, nil }
func (f fakeHardcover) Search(_ context.Context, title, _ string) ([]match.Book, error) {
	if b, ok := f.books[title]; ok {
		return []match.Book{b}, nil
	}
	return nil, nil
}
func (f fakeHardcover) Library(context.Context) (hardcover.Library, error) {
	if f.rejected {
		return hardcover.Library{}, hardcover.ErrRejected
	}
	lists := slices.Clone(f.lists)
	if f.own != nil {
		for _, l := range f.own.lists { // copies, as a fresh read would be
			l.BookIDs, l.Entries = slices.Clone(l.BookIDs), maps.Clone(l.Entries)
			lists = append(lists, l)
		}
	}
	return hardcover.Library{Status: f.statuses, Progress: f.progress, Lists: lists, Books: f.shelved}, nil
}

func syncer(lib *fakeLibrary, s *store.Store, hc fakeHardcover, dryRun bool) *Syncer {
	accounts := []Account{{Key: me, KoboToken: "sekrit", Hardcover: hc}}
	sync := New(lib, nil, nil, s, func() []Account { return accounts }, dryRun)
	return sync
}

const me = "me"

func setup(t *testing.T) (*store.Store, *fakeLibrary, fakeHardcover, *bytes.Buffer) {
	t.Helper()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	s, err := store.Open(filepath.Join(t.TempDir(), "shim.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	lib := &fakeLibrary{
		books: []Book{
			{UUID: "u-read", Title: "Fool Moon", Authors: []string{"Jim Butcher"}},
			{UUID: "u-reading", Title: "Grave Peril", Authors: []string{"Jim Butcher"}},
			{UUID: "u-unread", Title: "Summer Knight", Authors: []string{"Jim Butcher"}},
			{UUID: "u-unknown", Title: "Untitled 6619", Authors: []string{"Penguin Random House"}},
		},
		states: map[string]State{"u-reading": {Status: statusReading}},
	}
	hc := fakeHardcover{
		books: map[string]match.Book{
			"Fool Moon":     {ID: 1, Title: "Fool Moon", Authors: []string{"Jim Butcher"}},
			"Grave Peril":   {ID: 2, Title: "Grave Peril", Authors: []string{"Jim Butcher"}},
			"Summer Knight": {ID: 3, Title: "Summer Knight", Authors: []string{"Jim Butcher"}},
		},
		statuses: map[int]int{1: 3, 2: 3, 3: 1},
		wanted:   new([]int),
	}
	return s, lib, hc, &logged
}

func TestFinishesWhatHardcoverHasAsRead(t *testing.T) {
	s, lib, hc, logged := setup(t)
	sync := syncer(lib, s, hc, false)
	sync.Once(context.Background())
	if strings.Join(lib.sets, ",") != "u-read=Finished" {
		t.Fatalf("sets = %v", lib.sets)
	}
	unknown, ok, _ := s.Get(context.Background(), me, "u-unknown")
	if !ok || unknown.Outcome != string(match.Review) {
		t.Errorf("unmatched book = %+v", unknown)
	}

	// A second run reads only the book being read, and changes nothing.
	lib.reads = 0
	sync.Once(context.Background())
	if len(lib.sets) != 1 || lib.reads != 1 {
		t.Fatalf("second run: sets %v, reads %d", lib.sets, lib.reads)
	}
	events := bookEvents(t, s)
	if len(events) != 2 {
		t.Errorf("events = %+v", events)
	}
	if strings.Contains(logged.String(), "sekrit") {
		t.Error("token logged")
	}
}

func TestUndoesOnlyItsOwnFinished(t *testing.T) {
	s, lib, hc, _ := setup(t)
	lib.states["u-unread"] = State{Status: statusFinished} // finished on the Kobo
	sync := syncer(lib, s, hc, false)
	sync.Once(context.Background())

	hc.statuses = map[int]int{} // both taken off Hardcover's read shelf
	sync = syncer(lib, s, hc, false)
	sync.Once(context.Background())
	if strings.Join(lib.sets, ",") != "u-read=Finished,u-read=ReadyToRead" {
		t.Fatalf("sets = %v", lib.sets)
	}
	if lib.states["u-unread"].Status != statusFinished {
		t.Error("unmarked a book the Kobo finished")
	}
}

func TestPendingKoboFinishIsNotUndone(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	sync := syncer(lib, s, hc, false)
	sync.Once(ctx)
	// The Kobo reports it finished but Hardcover hasn't got the write yet.
	s.Update(ctx, me, "u-read", func(b *store.Book, _ bool) bool { b.Pending = true; return true })
	hc.statuses = map[int]int{}
	sync = syncer(lib, s, hc, false)
	sync.Once(ctx)
	if len(lib.sets) != 1 {
		t.Fatalf("sets = %v", lib.sets)
	}
}

func TestDryRunCallsNothingThenLiveActs(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	dry := syncer(lib, s, hc, true)
	dry.Once(ctx)
	dry.Once(ctx)
	if lib.reads != 0 || len(lib.sets) != 0 {
		t.Fatalf("dry run: reads %d, sets %v", lib.reads, lib.sets)
	}
	events := bookEvents(t, s)
	if len(events) != 2 || !strings.Contains(events[0].Detail, "would") {
		t.Fatalf("events = %+v", events)
	}
	live := syncer(lib, s, hc, false)
	live.Once(ctx)
	if strings.Join(lib.sets, ",") != "u-read=Finished" {
		t.Fatalf("live sets = %v", lib.sets)
	}
}

func TestAnUndecidedBookIsQueuedForReview(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	// Saved with no outcome and its title already known, as after a resync.
	s.Put(ctx, store.Book{User: me, EntitlementID: "u-unknown", Title: "Untitled 6619", Authors: []string{"Penguin Random House"}})
	syncer(lib, s, hc, false).Once(ctx)
	if b, _, _ := s.Get(ctx, me, "u-unknown"); b.Outcome != string(match.Review) {
		t.Fatalf("book = %+v", b)
	}
}

func TestHandChosenMatchIsKept(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	s.Put(ctx, store.Book{User: me, EntitlementID: "u-unknown", Outcome: "review"})
	s.Confirm(ctx, me, "u-unknown", 3)
	sync := syncer(lib, s, hc, false)
	sync.Once(ctx)
	b, _, _ := s.Get(ctx, me, "u-unknown")
	if b.HardcoverID != 3 || b.Outcome != store.Confirmed || b.Title != "" {
		t.Fatalf("book = %+v", b)
	}
}

func bookEvents(t *testing.T, s *store.Store) []store.Event {
	t.Helper()
	all, err := s.RecentEvents(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Event
	for _, e := range all {
		if e.EntitlementID != "" {
			out = append(out, e)
		}
	}
	return out
}

func TestCollectionsFollowHardcover(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	hc.lists = []hardcover.List{{ID: 7, Name: "Dresden", BookIDs: []int{1, 3}}, {ID: 8, Name: "Read", BookIDs: []int{2}}}
	syncer(lib, s, hc, false).Once(ctx)
	if got := lib.tags["tag-Hardcover"]; strings.Join(got, ",") != "u-read,u-reading,u-unread" {
		t.Fatalf("Hardcover collection = %v", got)
	}
	if got := lib.tags["tag-Dresden"]; strings.Join(got, ",") != "u-read,u-unread" {
		t.Fatalf("Dresden = %v", got)
	}
	if _, ok := lib.tags["tag-Read (2)"]; !ok {
		t.Fatalf("a list named like a status shared its shelf: %v", lib.names)
	}

	// A second run with nothing changed only checks each collection is there.
	lib.calls = nil
	syncer(lib, s, hc, false).Once(ctx)
	for _, c := range lib.calls {
		if !strings.HasPrefix(c, "rename ") {
			t.Fatalf("calls = %v", lib.calls)
		}
	}

	// One deleted on the Kobo, with nothing else changed, is made again.
	delete(lib.tags, "tag-Hardcover")
	delete(lib.names, "tag-Hardcover")
	syncer(lib, s, hc, false).Once(ctx)
	if got := lib.tags["tag-Hardcover"]; len(got) != 3 {
		t.Fatalf("Hardcover not made again: %v", got)
	}

	// Moved shelves, a renamed list, a deleted list, and one deleted on the Kobo.
	hc.statuses = map[int]int{1: 3, 2: 3, 3: 3}
	hc.lists = []hardcover.List{{ID: 7, Name: "The Dresden Files", BookIDs: []int{1}}}
	delete(lib.tags, "tag-Want to Read")
	delete(lib.names, "tag-Want to Read")
	syncer(lib, s, hc, false).Once(ctx)
	if got := lib.tags["tag-Dresden"]; strings.Join(got, ",") != "u-read" || lib.names["tag-Dresden"] != "The Dresden Files" {
		t.Fatalf("renamed list = %v %q", got, lib.names["tag-Dresden"])
	}
	if _, ok := lib.tags["tag-Read (2)"]; ok {
		t.Error("deleted list's collection kept")
	}
	if got := lib.tags["tag-Read"]; len(got) != 3 {
		t.Fatalf("Read = %v", got)
	}
}

func TestOnlyUnopenedCopiesGetHardcoverProgress(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	hc.statuses = map[int]int{1: 2, 2: 2}
	hc.progress = map[int]float64{1: 37.5, 2: 60}
	twelve := 12.0
	lib.states["u-reading"] = State{Status: statusReading, Percent: &twelve, Located: true}
	syncer(lib, s, hc, false).Once(ctx)
	if strings.Join(lib.sets, ",") != "u-read=Reading" {
		t.Fatalf("sets = %v", lib.sets)
	}
	if p := lib.percents["u-read"]; p != 37.5 {
		t.Errorf("percent = %v", p)
	}
	lib.sets = nil
	syncer(lib, s, hc, false).Once(ctx)
	if len(lib.sets) != 0 {
		t.Fatalf("unchanged progress sent again: %v", lib.sets)
	}
}

func TestImportsMatchTheirRequest(t *testing.T) {
	requests := []store.Request{
		{HardcoverID: 430150, Title: "Devil Said Bang", Authors: []string{"Richard Kadrey"}},
		{HardcoverID: 459296, Title: "The Rhesus Chart", Authors: []string{"Charles Stross"}},
		{HardcoverID: 459290, Title: "Scourged", Authors: []string{"Kevin Hearne"}},
		{HardcoverID: 1, Title: "Legion", Authors: []string{"Brandon Sanderson"}},
	}
	cases := []struct {
		title, author string
		want          int
	}{
		{"SS 04: Devil Said Bang: A Sandman Slim Novel", "Richard Kadrey", 430150},
		{"Laundry 05 - Rhesus Chart", "Charles Stross", 459296},
		{"Scourged: The Iron Druid Chronicles, Book Nine", "Kevin Hearne", 459290},
		{"Devil Said Bang", "Someone Else", 0},     // the author must agree
		{"Rhesus Chart", "Charles Stross", 459296}, // a missing "The" is fine
		{"Book 2: Legion Rising", "Brandon Sanderson", 0},
	}
	for _, c := range cases {
		r, ok := requested(Book{Title: c.title, Authors: []string{c.author}}, requests)
		if (c.want == 0) == ok || (ok && r.HardcoverID != c.want) {
			t.Errorf("%q by %s: got %d, %v; want %d", c.title, c.author, r.HardcoverID, ok, c.want)
		}
	}
}

func TestRequestedImportIsSyncedWithoutReview(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	s.PutRequest(ctx, store.Request{HardcoverID: 3, Title: "Summer Knight", Authors: []string{"Jim Butcher"}, State: "queued"})
	lib.books = append(lib.books, Book{UUID: "u-import", Title: "Dresden 04 - Summer Knight", Authors: []string{"Jim Butcher"}})
	hc.statuses = map[int]int{3: 3}
	syncer(lib, s, hc, false).Once(ctx)
	b, _, _ := s.Get(ctx, me, "u-import")
	if !b.Resolved() || b.HardcoverID != 3 || b.Reason != "requested from Want to Read" {
		t.Fatalf("book = %+v", b)
	}
	if !slices.Contains(lib.sets, "u-import=Finished") {
		t.Errorf("sets = %v", lib.sets)
	}
}

func TestARefusedKeyPutsANoticeOnTheKobo(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	syncer(lib, s, hc, false).Once(ctx)
	const notice = "Hardcover key expired, see library.example/setup"

	hc.rejected = true
	lib.sets, lib.calls = nil, nil
	syncer(lib, s, hc, false).WithSetup("https://library.example/setup/").Once(ctx)
	if _, ok := lib.tags["tag-"+notice]; !ok {
		t.Fatalf("no notice: %v", lib.names)
	}
	if len(lib.sets) != 0 || lib.tags["tag-Hardcover"] == nil || slices.ContainsFunc(lib.calls, func(c string) bool { return strings.HasPrefix(c, "delete") }) {
		t.Fatalf("changed more than the notice: sets %v, calls %v", lib.sets, lib.calls)
	}

	// Deleted on the Kobo while the key is still refused, it comes back.
	delete(lib.tags, "tag-"+notice)
	delete(lib.names, "tag-"+notice)
	syncer(lib, s, hc, false).WithSetup("https://library.example/setup/").Once(ctx)
	if _, ok := lib.tags["tag-"+notice]; !ok {
		t.Fatal("notice not made again")
	}

	hc.rejected = false
	syncer(lib, s, hc, false).Once(ctx)
	if _, ok := lib.tags["tag-"+notice]; ok || lib.tags["tag-Hardcover"] == nil {
		t.Fatalf("after a new key: %v", lib.names)
	}
}

type fakeShelves struct{ created, marked []string }

func (f *fakeShelves) CreateSyncedShelf(_ context.Context, _, _, name string) error {
	f.created = append(f.created, name)
	return nil
}
func (f *fakeShelves) MarkShelfSynced(_ context.Context, _, _, name string) error {
	f.marked = append(f.marked, name)
	return nil
}

func TestCollectionsMadeBeforeTheLoginGetMarked(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	syncer(lib, s, hc, false).Once(ctx) // no CWA login yet, so unmarked
	shelves := &fakeShelves{}
	accounts := []Account{{Key: me, KoboToken: "t", Hardcover: hc, CWAUser: "fabian", CWAPassword: "pw"}}
	sync := New(lib, shelves, nil, s, func() []Account { return accounts }, false)
	sync.pause = 0
	sync.Once(ctx)
	sync.Once(ctx)
	slices.Sort(shelves.marked)
	if strings.Join(shelves.marked, ",") != "Hardcover,Read,Want to Read" || len(shelves.created) != 0 {
		t.Fatalf("marked %v, created %v", shelves.marked, shelves.created)
	}
}

// CWA drops a book from a shelf without changing the shelf, so the Kobo is only
// sent the shorter collection if the shelf is renamed away and back.
func TestRemovalTouchesTheCollection(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	hc.lists = []hardcover.List{{ID: 7, Name: "Dresden", BookIDs: []int{1, 3}}}
	syncer(lib, s, hc, false).Once(ctx)
	hc.lists = []hardcover.List{{ID: 7, Name: "Dresden", BookIDs: []int{1}}}
	lib.calls = nil
	syncer(lib, s, hc, false).Once(ctx)
	i := slices.Index(lib.calls, "remove Dresden")
	if i < 0 || i+2 >= len(lib.calls) || lib.calls[i+1] != "rename Dresden " || lib.calls[i+2] != "rename Dresden" {
		t.Fatalf("calls = %v", lib.calls)
	}
	if lib.names["tag-Dresden"] != "Dresden" || len(lib.tags["tag-Dresden"]) != 1 {
		t.Fatalf("Dresden = %q %v", lib.names["tag-Dresden"], lib.tags["tag-Dresden"])
	}
}

func TestSoonRunsEarly(t *testing.T) {
	s, lib, hc, _ := setup(t)
	sync := syncer(lib, s, hc, false)
	sync.soonWait = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { sync.Run(ctx, time.Hour, time.Hour); close(done) }()
	sync.Soon()
	sync.Soon() // a second ask while one waits is the same run
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got, _ := s.Collections(context.Background(), me); len(got) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Soon didn't run a sync")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// A book the Kobo just finished moves between collections at once, from the
// last run, touching only the collections that changed.
func TestMovedChangesOnlyWhatMoved(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	sync := syncer(lib, s, hc, false)
	sync.Moved(ctx, me, 3, true) // before any run there's nothing to go on
	if len(lib.calls) != 0 {
		t.Fatalf("calls before a run = %v", lib.calls)
	}
	sync.Once(ctx)
	lib.calls = nil
	sync.Moved(ctx, me, 3, true)
	if got := strings.Join(lib.calls, ", "); got != "remove Want to Read, rename Want to Read , rename Want to Read, add Read" {
		t.Fatalf("calls = %s", got)
	}
	if got := lib.tags["tag-Read"]; !slices.Contains(got, "u-unread") {
		t.Fatalf("Read = %v", got)
	}
	if got := lib.tags["tag-Want to Read"]; slices.Contains(got, "u-unread") {
		t.Fatalf("Want to Read = %v", got)
	}

	// Reading a book already read is a re-read, which stays read, and a book
	// reported where it already is changes nothing.
	lib.calls = nil
	sync.Moved(ctx, me, 1, false)
	sync.Moved(ctx, me, 3, true)
	if len(lib.calls) != 0 {
		t.Fatalf("calls = %v", lib.calls)
	}

	// A full run going on means the full run will see to it.
	sync.running.Lock()
	sync.Moved(ctx, me, 2, false)
	sync.running.Unlock()
	if len(lib.calls) != 0 {
		t.Fatalf("calls during a run = %v", lib.calls)
	}
}

// A restarted shim resends every collection once, for removals the Kobo never
// heard of, and after that only checks each is there.
func TestFirstRunResendsEveryCollection(t *testing.T) {
	s, lib, hc, _ := setup(t)
	ctx := context.Background()
	syncer(lib, s, hc, false).Once(ctx) // made by an earlier process
	restarted := syncer(lib, s, hc, false)
	lib.calls = nil
	restarted.Once(ctx)
	if !slices.Contains(lib.calls, "rename Want to Read ") || !slices.Contains(lib.calls, "rename Hardcover ") {
		t.Fatalf("first run calls = %v", lib.calls)
	}
	if lib.names["tag-Want to Read"] != "Want to Read" {
		t.Fatalf("left renamed: %v", lib.names)
	}
	lib.calls = nil
	restarted.Once(ctx)
	for _, c := range lib.calls {
		if strings.HasSuffix(c, " ") {
			t.Fatalf("second run calls = %v", lib.calls)
		}
	}
}
