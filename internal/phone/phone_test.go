package phone

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/capture"
	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

const chapter = "OEBPS/c.xhtml"

func zipped(body string) []byte {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, text := range map[string]string{
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="OEBPS/p.opf"/></rootfiles></container>`,
		"OEBPS/p.opf":            `<package><manifest><item id="c" href="c.xhtml"/></manifest><spine><itemref idref="c"/></spine></package>`,
		chapter:                  "<html><body>" + body + "</body></html>",
	} {
		w, _ := z.Create(name)
		w.Write([]byte(text))
	}
	z.Close()
	return buf.Bytes()
}

type fakeCWA struct {
	epub, kepub []byte
	more        []cwasync.Book
	state       cwasync.State
	err         error
	placed      []cwasync.Location
	status      string
	downloads   int
	states      int
}

func (f *fakeCWA) Books(context.Context) ([]cwasync.Book, error) {
	return append([]cwasync.Book{
		{UUID: "u-want", Title: "A & B", Authors: []string{"Ann"}, ID: 1, Epub: true, Cover: true, Updated: "2026-12-01T00:00:00+00:00"},
		{UUID: "u-read", Title: "Old", ID: 2, Epub: true},
		{UUID: "u-other", Title: "Someone else's", ID: 3, Epub: true},
	}, f.more...), nil
}

func (f *fakeCWA) Download(_ context.Context, _ int, format string, w io.Writer) error {
	f.downloads++
	data := f.epub
	if format == "kepub" {
		data = f.kepub
	}
	_, err := w.Write(data)
	return err
}
func (f *fakeCWA) Cover(context.Context, int, io.Writer) error { return errors.New("none") }
func (f *fakeCWA) State(context.Context, string, string) (cwasync.State, error) {
	f.states++
	return f.state, f.err
}

func (f *fakeCWA) SetPlace(_ context.Context, token, uuid string, at cwasync.Location, percent, _ float64, status string) error {
	if token != "kobo-token" || uuid != "u-want" {
		return errors.New("wrong reader or book")
	}
	f.placed, f.status = append(f.placed, at), status
	f.state = cwasync.State{Status: status, Percent: &percent, Located: true, Location: at, Modified: f.state.Modified.Add(time.Hour)}
	return f.err
}

type reports []capture.Progress

func (r *reports) Progress(p capture.Progress) { *r = append(*r, p) }

type rig struct {
	t     *testing.T
	s     *Server
	cwa   *fakeCWA
	sent  *reports
	store *store.Store
	http  *httptest.Server
	login Login
	user  string
	doc   string
	clock time.Time
}

func start(t *testing.T) *rig {
	ctx := context.Background()
	books, err := store.Open(filepath.Join(t.TempDir(), "shim.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { books.Close() })
	a := accounts.Account{Name: "Reader One", KoboToken: "kobo-token", HardcoverToken: "h"}
	registry, err := accounts.NewRegistry(ctx, []accounts.Account{a, {Name: "two", KoboToken: "other", HardcoverToken: "h2"}}, books, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []store.Collection{{Key: "status:2", Name: "Currently Reading", Items: []string{"u-want"}}, {Key: "status:1", Name: "Want to Read", Items: []string{"u-read"}}, {Key: "status:3", Name: "Read", Items: []string{"u-read"}}, {Key: "notice:key", Name: "Key expired"}} {
		books.PutCollection(ctx, a.Key(), c)
	}
	r := &rig{t: t, store: books, sent: &reports{}, user: a.Key(), clock: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	r.cwa = &fakeCWA{
		epub:  zipped(`<p>Alpha beta.</p><p>Gamma delta.</p><p>The end.</p>`),
		kepub: zipped(`<div><p><span class="koboSpan" id="kobo.1.1">Alpha beta.</span></p><p><span class="koboSpan" id="kobo.2.1">Gamma delta.</span></p><p><span class="koboSpan" id="kobo.3.1">The end.</span></p></div>`),
	}
	r.s = New(r.cwa, registry, books, r.sent, "/phone", t.TempDir(), 1<<20, false)
	r.s.now = func() time.Time { return r.clock }
	r.http = httptest.NewServer(r.s.Handler())
	t.Cleanup(r.http.Close)
	if err := r.s.NewLogin(ctx, r.user); err != nil {
		t.Fatal(err)
	}
	r.login, _, _ = r.s.Login(ctx, r.user)
	return r
}

func (r *rig) call(method, path, body string) (int, string) {
	r.t.Helper()
	req, _ := http.NewRequest(method, r.http.URL+"/phone"+path, strings.NewReader(body))
	req.SetBasicAuth(r.login.Username, r.login.Password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// download fetches the book, which is how the phone's checksum gets known.
func (r *rig) download() {
	r.t.Helper()
	code, data := r.call("GET", "/books/file/u-want", "")
	if code != 200 || data != string(r.cwa.epub) {
		r.t.Fatalf("download: %d, %d bytes", code, len(data))
	}
	r.doc, _ = checksum(strings.NewReader(data), int64(len(data)))
}

func (r *rig) turn(pointer string, percentage float64) {
	r.t.Helper()
	body, _ := json.Marshal(map[string]any{"document": r.doc, "progress": pointer, "percentage": percentage, "device": "Phone", "device_id": "p1"})
	if code, out := r.call("PUT", "/sync/syncs/progress", string(body)); code != 200 {
		r.t.Fatalf("put: %d %s", code, out)
	}
}

func (r *rig) place() map[string]any {
	r.t.Helper()
	code, out := r.call("GET", "/sync/syncs/progress/"+r.doc, "")
	got := map[string]any{}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 200 {
		r.t.Fatalf("get: %d %s", code, out)
	}
	return got
}

func TestOnlyTheReadersLoginWorks(t *testing.T) {
	r := start(t)
	good := r.login
	md := md5.Sum([]byte(good.Password))
	try := func(set func(*http.Request)) int {
		req, _ := http.NewRequest("GET", r.http.URL+"/phone/sync/users/auth", nil)
		set(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	koreader := func(user, key string) func(*http.Request) {
		return func(q *http.Request) { q.Header.Set("X-Auth-User", user); q.Header.Set("X-Auth-Key", key) }
	}
	basic := func(user, pass string) func(*http.Request) {
		return func(q *http.Request) { q.SetBasicAuth(user, pass) }
	}
	for name, c := range map[string]struct {
		set  func(*http.Request)
		want int
	}{
		"basic":             {basic(good.Username, good.Password), 200},
		"koreader":          {koreader(good.Username, hex.EncodeToString(md[:])), 200},
		"none":              {func(*http.Request) {}, 401},
		"wrong":             {basic(good.Username, "x"), 401},
		"empty":             {basic(good.Username, ""), 401},
		"plain as koreader": {koreader(good.Username, good.Password), 401},
		"md5 as basic":      {basic(good.Username, hex.EncodeToString(md[:])), 401},
	} {
		if got := try(c.set); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
	ctx := context.Background()
	if err := r.s.NewLogin(ctx, r.user); err != nil {
		t.Fatal(err)
	}
	if got := try(basic(good.Username, good.Password)); got != 401 {
		t.Errorf("replaced login: %d", got)
	}
	r.login, _, _ = r.s.Login(ctx, r.user)
	r.s.RemoveLogin(ctx, r.user)
	if got := try(basic(r.login.Username, r.login.Password)); got != 401 {
		t.Errorf("removed login: %d", got)
	}
	logins, _ := r.store.PhoneLogins(ctx)
	for _, l := range logins {
		if bytes.Contains(l.Sealed, []byte(good.Password)) {
			t.Error("a password is in the store unsealed")
		}
	}
}

func TestEveryRouteNeedsALogin(t *testing.T) {
	r := start(t)
	for _, path := range []string{"/books", "/books/now", "/books/kindle", "/books/shelf/status:1", "/books/file/u-want", "/books/cover/u-want", "/sync/users/auth", "/sync/syncs/progress/x"} {
		resp, err := http.Get(r.http.URL + "/phone" + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Errorf("%s: %d", path, resp.StatusCode)
		}
	}
}

func TestFeedHoldsTheReadersShelves(t *testing.T) {
	r := start(t)
	_, root := r.call("GET", "/books", "")
	if !strings.Contains(root, `rel="http://opds-spec.org/sort/new" href="/phone/books/now"`) || !strings.Contains(root, "/phone/books/shelf/status:3") || strings.Contains(root, "Key expired") {
		t.Fatalf("root = %s", root)
	}
	_, unread := r.call("GET", "/books/now", "")
	if !strings.Contains(unread, "A &amp; B") || !strings.Contains(unread, "/phone/books/file/u-want") || strings.Contains(unread, "Old") {
		t.Fatalf("reading now = %s", unread)
	}
	if strings.Contains(unread, "<category") { // it would replace the book's own genres on the phone
		t.Fatalf("a category in %s", unread)
	}
	if _, read := r.call("GET", "/books/shelf/status:3", ""); !strings.Contains(read, "Old") || strings.Contains(read, "A &amp; B") {
		t.Fatalf("read = %s", read)
	}
	for _, path := range []string{"/books/file/u-other", "/books/shelf/status:9", "/books/shelf/notice:key"} {
		if code, _ := r.call("GET", path, ""); code != 404 {
			t.Errorf("%s: %d", path, code)
		}
	}
	r.download()
	r.download()
	if r.cwa.downloads != 1 {
		t.Errorf("CWA was asked for the file %d times", r.cwa.downloads)
	}
}

func TestLongShelvesComeInPages(t *testing.T) {
	r := start(t)
	var items []string
	for i := range 2*pageSize + 1 {
		id := "u-" + strconv.Itoa(i)
		items = append(items, id)
		r.cwa.more = append(r.cwa.more, cwasync.Book{UUID: id, Title: id, ID: 100 + i, Epub: true})
	}
	r.store.PutCollection(context.Background(), r.user, store.Collection{Key: "status:1", Name: "Want to Read", Items: items})
	seen := 0
	for page, want := range []int{pageSize, pageSize, 1} {
		_, feed := r.call("GET", "/books/shelf/status:1?page="+strconv.Itoa(page), "")
		got := strings.Count(feed, "<entry>")
		if next := strings.Contains(feed, `rel="next" href="/phone/books/shelf/status:1?page=`+strconv.Itoa(page+1)+`"`); got != want || next != (page < 2) {
			t.Errorf("page %d: %d books, next %v", page, got, next)
		}
		seen += got
	}
	if seen != len(items) {
		t.Errorf("%d of %d books", seen, len(items))
	}
	for _, page := range []string{"-1", "99", "x"} {
		if code, _ := r.call("GET", "/books/shelf/status:1?page="+page, ""); code != 200 {
			t.Errorf("page %s: %d", page, code)
		}
	}
}

func TestPhoneMovesTheKoboForwardOnly(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	r.download()
	r.turn("/body/DocFragment[1]/body/p[2]/text().0", 0.5)
	r.s.passOn(ctx)
	if len(r.cwa.placed) != 1 || r.cwa.placed[0] != (cwasync.Location{Value: "kobo.2.1", Type: "KoboSpan", Source: chapter}) || r.cwa.status != "Reading" {
		t.Fatalf("placed %+v as %s", r.cwa.placed, r.cwa.status)
	}
	r.s.passOn(ctx)
	r.clock = r.clock.Add(time.Second)
	r.turn("/body/DocFragment[1]/body/p[1]/text().0", 0.1)
	r.s.passOn(ctx)
	if len(r.cwa.placed) != 1 {
		t.Fatalf("moved the Kobo back, or twice: %+v", r.cwa.placed)
	}
	r.turn("/body/DocFragment[1]/body/p[9]/text().0", 0.9)
	for range maxTries + 2 {
		r.s.passOn(ctx)
	}
	if len(r.cwa.placed) != 1 {
		t.Fatalf("an unreadable place reached the Kobo: %+v", r.cwa.placed)
	}
	if waiting, _ := r.store.WaitingPhonePlaces(ctx); len(waiting) != 1 || waiting[0].Kobo {
		t.Fatalf("still trying: %+v", waiting)
	}
	r.turn("/body/DocFragment[1]/body/p[3]/text().0", 1)
	r.s.passOn(ctx)
	if len(r.cwa.placed) != 2 || r.cwa.status != "Finished" {
		t.Fatalf("finishing: %+v %s", r.cwa.placed, r.cwa.status)
	}
	r.clock = r.clock.Add(time.Second)
	r.turn("/body/DocFragment[1]/body/p[2]/text().0", 0.5)
	r.s.passOn(ctx)
	if len(r.cwa.placed) != 2 {
		t.Fatal("a finished book was reopened")
	}
}

func TestHardcoverHearsOnceTheReaderStops(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	r.download()
	r.turn("/body/DocFragment[1]/body/p[2]/text().0", 0.5)
	r.s.passOn(ctx)
	if len(*r.sent) != 0 {
		t.Fatal("reported mid-page")
	}
	r.clock = r.clock.Add(settle)
	r.s.passOn(ctx)
	r.s.passOn(ctx)
	if len(*r.sent) != 1 || (*r.sent)[0].Percent != 50 || (*r.sent)[0].Status != "Reading" || !(*r.sent)[0].Library || (*r.sent)[0].User != r.user {
		t.Fatalf("reports %+v", *r.sent)
	}
	// Reading on without a pause still reports now and then.
	for i := range 12 {
		r.clock = r.clock.Add(time.Minute)
		r.turn("/body/DocFragment[1]/body/p[2]/text().0", 0.51+float64(i)/100)
		r.s.passOn(ctx)
	}
	if len(*r.sent) != 2 {
		t.Fatalf("%d reports while reading on", len(*r.sent))
	}
	r.turn("/body/DocFragment[1]/body/p[3]/text().0", 1)
	r.s.passOn(ctx)
	if last := (*r.sent)[len(*r.sent)-1]; last.Status != "Finished" {
		t.Fatalf("last report %+v", last)
	}
}

func TestPhoneGetsTheNewerPlace(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	r.download()
	if got := r.place(); len(got) != 0 || r.cwa.states != 0 {
		t.Fatalf("a book nobody opened: %v, CWA asked %d times", got, r.cwa.states)
	}
	percent := 40.0
	r.store.Put(ctx, store.Book{User: r.user, EntitlementID: "u-want", Status: "Reading"})
	r.cwa.state = cwasync.State{Status: "Reading", Percent: &percent, Located: true, Location: cwasync.Location{Value: "kobo.2.1", Type: "KoboSpan", Source: chapter}, Modified: r.clock}
	if got := r.place(); got["progress"] != "/body/DocFragment[1]/body/p[2]/text().0" || got["percentage"] != 0.4 || got["device"] != "Kobo" {
		t.Fatalf("from the Kobo: %v", got)
	}
	r.clock = r.clock.Add(time.Minute)
	r.turn("/body/DocFragment[1]/body/p[3]/text().1", 0.8)
	r.s.passOn(ctx)
	// CWA now holds the phone's place, dated later than the phone's own report.
	if len(r.cwa.placed) != 1 || !r.cwa.state.Modified.After(r.clock) {
		t.Fatalf("placed %+v", r.cwa.placed)
	}
	if got := r.place(); got["device_id"] != "p1" || got["progress"] != "/body/DocFragment[1]/body/p[3]/text().1" {
		t.Fatalf("the phone's own place came back as the Kobo's: %v", got)
	}
	r.cwa.state.Location.Value, r.cwa.state.Modified = "kobo.99.1", r.clock.Add(2*time.Hour)
	if got := r.place(); got["device"] != "Kobo" || got["progress"] != nil || got["percentage"] != 0.8 {
		t.Fatalf("an unknown span: %v", got)
	}
	r.cwa.err = errors.New("down")
	if code, _ := r.call("GET", "/sync/syncs/progress/"+r.doc, ""); code != 502 {
		t.Fatalf("CWA down: %d", code)
	}
}

func TestOtherBooksAndBadReports(t *testing.T) {
	r := start(t)
	r.doc = strings.Repeat("ab", 16)
	r.turn("/body/DocFragment[1]/body/p", 0.5)
	if got := r.place(); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
	for _, body := range []string{"", "{}", `{"document":"../x","percentage":0.5}`, `{"document":"` + r.doc + `","percentage":7}`} {
		if code, _ := r.call("PUT", "/sync/syncs/progress", body); code != 400 {
			t.Errorf("%q: %d", body, code)
		}
	}
	if waiting, _ := r.store.WaitingPhonePlaces(context.Background()); len(waiting) != 0 {
		t.Fatalf("waiting %+v", waiting)
	}
}

func TestChecksumIsKOReaders(t *testing.T) {
	data := make([]byte, 20000)
	for i := range data {
		data[i] = byte(i % 251)
	}
	sum := md5.New()
	for _, at := range []int{0, 1024, 4096, 16384} {
		sum.Write(data[at : at+1024])
	}
	if got, err := checksum(bytes.NewReader(data), int64(len(data))); err != nil || got != hex.EncodeToString(sum.Sum(nil)) {
		t.Fatalf("got %s, err %v", got, err)
	}
}

func TestKindleGetsReadingNow(t *testing.T) {
	r := start(t)
	_, out := r.call("GET", "/books/kindle", "")
	var got struct {
		Books  []kindleBook
		Notice string
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Notice != "Key expired" || len(got.Books) != 1 ||
		got.Books[0] != (kindleBook{"u-want", "A & B", "Ann", "/books/file/u-want"}) {
		t.Fatalf("got %s, err %v", out, err)
	}
}

func TestPluginHoldsTheLogin(t *testing.T) {
	r := start(t)
	var out bytes.Buffer
	if err := r.s.Plugin(context.Background(), r.user, "https://library.example/phone", &out); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	unpack(t, out.Bytes(), dir)
	for _, name := range []string{"main.lua", "_meta.lua"} {
		if data, err := os.ReadFile(filepath.Join(dir, "library.koplugin", name)); err != nil || len(data) == 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	login, _ := os.ReadFile(filepath.Join(dir, "library.koplugin/login.lua"))
	if want := `library = "https://library.example/phone", username = "` + r.login.Username + `", password = "` + r.login.Password + `"`; !strings.Contains(string(login), want) {
		t.Fatalf("login.lua = %s", login)
	}
	r.s.RemoveLogin(context.Background(), r.user)
	if r.s.Plugin(context.Background(), r.user, "x", io.Discard) == nil {
		t.Error("a plugin with no login")
	}
}

// With only a Kindle, CWA is never asked for a kepub or told a Kobo's place.
func TestOnlyAKindleLeavesCWAAlone(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	r.store.SetDevice(ctx, r.user, store.Kindle)
	r.store.Put(ctx, store.Book{User: r.user, EntitlementID: "u-want", Status: "Reading"})
	r.download()
	r.turn("/body/DocFragment[1]/body/p[2]/text().0", 0.5)
	r.clock = r.clock.Add(settle)
	r.s.passOn(ctx)
	if got := r.place(); got["device_id"] != "p1" {
		t.Errorf("place = %v", got)
	}
	if len(r.cwa.placed) != 0 || r.cwa.states != 0 || r.cwa.downloads != 1 {
		t.Errorf("placed %v, %d states, %d downloads", r.cwa.placed, r.cwa.states, r.cwa.downloads)
	}
	if len(*r.sent) != 1 {
		t.Errorf("Hardcover heard %d times", len(*r.sent))
	}
	if waiting, _ := r.store.WaitingPhonePlaces(ctx); len(waiting) != 0 {
		t.Errorf("waiting %+v", waiting)
	}
}
