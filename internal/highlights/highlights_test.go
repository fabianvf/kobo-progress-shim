package highlights

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

const (
	banks  = "11111111-1111-1111-1111-111111111111" // in the library
	bought = "22222222-2222-2222-2222-222222222222" // from Kobo's store
	cookie = "session=reader-one-cwa-session"
)

type registry []accounts.Account

func (r registry) ByKey(key string) (accounts.Account, bool) {
	for _, a := range r {
		if a.Key() == key {
			return a, true
		}
	}
	return accounts.Account{}, false
}

type library struct{ err error }

func (l *library) Books(context.Context) ([]cwasync.Book, error) {
	if l.err != nil {
		return nil, l.err
	}
	return []cwasync.Book{{UUID: strings.ToUpper(banks), Title: "Matter", Authors: []string{"Iain M. Banks"}}}, nil
}

type seen struct {
	method, path, query, body string
	header                    http.Header
}

type world struct {
	t     *testing.T
	s     *Server
	books *store.Store
	cwa   *library
	url   string
	mu    sync.Mutex
	kobo  []seen // what reached Kobo
	toCWA []string
	reply func(seen) (int, string) // Kobo's answer
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, cwa: &library{}, reply: func(seen) (int, string) { return 200, `{"annotations":[],"nextPageOffsetToken":null}` }}
	kobo := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		got := seen{r.Method, r.URL.Path, r.URL.RawQuery, string(data), r.Header.Clone()}
		w.mu.Lock()
		w.kobo = append(w.kobo, got)
		reply := w.reply
		w.mu.Unlock()
		status, body := reply(got)
		rw.WriteHeader(status)
		if status != 204 && status != 304 {
			io.WriteString(rw, body)
		}
	}))
	t.Cleanup(kobo.Close)
	var err error
	if w.books, err = store.Open(filepath.Join(t.TempDir(), "s.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.books.Close() })
	readers := registry{{KoboToken: "one", HardcoverToken: "h"}, {KoboToken: "two", HardcoverToken: "h"}}
	if w.s, err = New(context.Background(), w.cwa, readers, w.books, kobo.URL); err != nil {
		t.Fatal(err)
	}
	next := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		w.toCWA = append(w.toCWA, r.URL.Path)
		w.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/kobo/two/") {
			rw.Header().Set("Set-Cookie", "session=reader-two-cwa-session; HttpOnly; Path=/")
		}
	})
	front := httptest.NewServer(w.s.Wrap(next))
	t.Cleanup(front.Close)
	w.url = front.URL
	return w
}

func (w *world) do(method, path, cookie, body string, more ...string) (int, string, http.Header) {
	w.t.Helper()
	req, _ := http.NewRequest(method, w.url+path, strings.NewReader(body))
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	for i := 0; i < len(more); i += 2 {
		req.Header.Set(more[i], more[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data), resp.Header
}

// known syncs a Kobo so its cookie is learned, and turns saving on.
func (w *world) known() {
	w.do("GET", "/kobo/one/v1/initialization", cookie, "")
	w.eventually(func() bool {
		_, ok := w.s.logins.who(&http.Request{Header: http.Header{"Cookie": {cookie}}}, time.Now())
		return ok
	})
	if err := w.books.SetHighlightsOn(context.Background(), accounts.Key("one"), true); err != nil {
		w.t.Fatal(err)
	}
}

// eventually waits out the learning, which happens after the Kobo is answered.
func (w *world) eventually(ok func() bool) {
	w.t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.t.Fatal("never happened")
}

func (w *world) reached() []seen {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]seen(nil), w.kobo...)
}

func (w *world) answer(f func(seen) (int, string)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reply = f
}

func at(id string) string { return "/api/v3/content/" + id + "/annotations" }

func change(ids ...string) string {
	var list []string
	for _, id := range ids {
		list = append(list, fmt.Sprintf(`{"id":%q,"type":"highlight","highlightedText":"text of %s","attachments":{},"odd":[1]}`, id, id))
	}
	return `{"updatedAnnotations":[` + strings.Join(list, ",") + `],"deletedAnnotationIds":[]}`
}

func ids(t *testing.T, body string) string {
	t.Helper()
	var a struct {
		Annotations []struct {
			ID  string `json:"id"`
			Odd []int  `json:"odd"`
		} `json:"annotations"`
		Next *string `json:"nextPageOffsetToken"`
	}
	if err := json.Unmarshal([]byte(body), &a); err != nil || a.Annotations == nil || a.Next != nil {
		t.Fatalf("answer %q: %v", body, err)
	}
	var out []string
	for _, one := range a.Annotations {
		out = append(out, one.ID)
	}
	return strings.Join(out, " ")
}

// The bug this exists for: Kobo knows nothing of the library's books, and a Kobo
// told so deletes its highlights.
func TestSavedHighlightsComeBackWhenKoboHasNone(t *testing.T) {
	w := newWorld(t)
	w.known()
	if status, _, _ := w.do("PATCH", at(banks), cookie, change("a", "b")); status != 204 {
		t.Fatalf("status %d", status)
	}
	for name, reply := range map[string]func(seen) (int, string){
		"empty":        func(seen) (int, string) { return 200, `{"annotations":[],"nextPageOffsetToken":null}` },
		"refused":      func(seen) (int, string) { return 401, `` },
		"unknown book": func(seen) (int, string) { return 404, `` },
		"not modified": func(seen) (int, string) { return 304, `` },
		"broken":       func(seen) (int, string) { return 200, `<html>` },
	} {
		w.answer(reply)
		status, body, h := w.do("GET", at(banks)+"?limit=100", cookie, "", "If-None-Match", `"x"`)
		if got := ids(t, body); status != 200 || got != "a b" || h.Get("ETag") == "" {
			t.Errorf("%s: %d %q", name, status, got)
		}
		if !strings.Contains(body, `"odd":[1]`) {
			t.Errorf("%s: a field we don't know was lost: %s", name, body)
		}
	}
	for _, r := range w.reached() {
		if r.header.Get("Cookie") != "" || r.header.Get("If-None-Match") != "" {
			t.Errorf("sent Kobo %v", r.header)
		}
	}
}

func TestKobosOwnAreKeptAndDeletedStayDeleted(t *testing.T) {
	w := newWorld(t)
	w.known()
	// Kobo has two pages, from before this was on.
	w.answer(func(r seen) (int, string) {
		if r.method == "PATCH" {
			return 204, ""
		}
		if strings.Contains(r.query, "pageOffsetToken=p2") {
			return 200, `{"annotations":[{"id":"old2"}],"nextPageOffsetToken":null}`
		}
		return 200, `{"annotations":[{"id":"old1"}],"nextPageOffsetToken":"p2"}`
	})
	if _, body, _ := w.do("GET", at(banks), cookie, ""); ids(t, body) != "old1 old2" {
		t.Fatalf("answer %s", body)
	}
	w.do("PATCH", at(banks), cookie, `{"updatedAnnotations":[{"id":"new"}],"deletedAnnotationIds":["old1"]}`)
	if _, body, _ := w.do("GET", at(banks), cookie, ""); ids(t, body) != "new old2" {
		t.Fatalf("a deleted highlight came back: %s", body)
	}
	// Kobo's older copy doesn't replace a newer one.
	w.do("PATCH", at(banks), cookie, `{"updatedAnnotations":[{"id":"old2","noteText":"edited"}]}`)
	if _, body, _ := w.do("GET", at(banks), cookie, ""); !strings.Contains(body, "edited") {
		t.Fatalf("the edit was lost: %s", body)
	}
}

func TestNothingIsAcceptedUnsaved(t *testing.T) {
	w := newWorld(t)
	w.known()
	for _, bad := range []string{`{`, `{"updatedAnnotations":[{"type":"highlight"}]}`} {
		if status, _, h := w.do("PATCH", at(banks), cookie, bad); status != 503 || h.Get("Retry-After") == "" {
			t.Errorf("%s: %d", bad, status)
		}
	}
	if n := len(w.reached()); n != 0 {
		t.Errorf("%d reached Kobo", n)
	}
	// Saved, but Kobo wants a fresh login, so the Kobo has to hear that.
	w.answer(func(seen) (int, string) { return 401, "" })
	if status, _, _ := w.do("PATCH", at(banks), cookie, change("a")); status != 401 {
		t.Errorf("status %d", status)
	}
	w.answer(func(seen) (int, string) { return 500, "" })
	if status, _, _ := w.do("PATCH", at(banks), cookie, change("a")); status != 204 {
		t.Errorf("status %d", status)
	}
	if got, _ := w.books.Highlights(context.Background(), accounts.Key("one"), banks); len(got) != 1 || got[0].Title != "Matter" {
		t.Errorf("saved %v", got)
	}
}

// Books from Kobo, and readers who didn't turn this on, are as they were.
func TestTheRestGoesToKoboUnchanged(t *testing.T) {
	w := newWorld(t)
	w.known()
	w.do("GET", "/kobo/two/v1/initialization", "", "")
	two := "session=reader-two-cwa-session" // learned from what CWA set
	w.eventually(func() bool {
		_, ok := w.s.logins.who(&http.Request{Header: http.Header{"Cookie": {two}}}, time.Now())
		return ok
	})
	w.answer(func(r seen) (int, string) { return 207, "kobo says " + r.path })
	for _, c := range []struct{ method, path, cookie, body string }{
		{"GET", at(bought) + "?limit=5", cookie, ""},
		{"PATCH", at(bought), cookie, change("x")},
		{"GET", at(banks), two, ""},
		{"PATCH", at(banks), two, change("x")},
		{"POST", "/api/v3/content/checkforchanges", two, `[{"ContentId":"` + banks + `"}]`},
		{"GET", "/api/UserStorage/Metadata", cookie, ""},
		{"GET", "/API/V3/anything", "", ""},
		{"GET", "/api/v1/overdrive/x", "", ""},
	} {
		before := len(w.reached())
		status, body, _ := w.do(c.method, c.path, c.cookie, c.body, "Authorization", "Bearer kobos-own-login-value", "Cf-Connecting-Ip", "1.2.3.4")
		got := w.reached()
		if status != 207 || !strings.HasPrefix(body, "kobo says") || len(got) != before+1 {
			t.Errorf("%s %s: %d %q", c.method, c.path, status, body)
			continue
		}
		last := got[len(got)-1]
		path, query, _ := strings.Cut(c.path, "?")
		if last.path != path || last.query != query || last.body != c.body || last.header.Get("Authorization") == "" || last.header.Get("Cookie") != "" || last.header.Get("Cf-Connecting-Ip") != "" {
			t.Errorf("%s %s reached Kobo as %+v", c.method, c.path, last)
		}
	}
	for _, user := range []string{"one", "two"} {
		if got, _ := w.books.Highlights(context.Background(), accounts.Key(user), ""); len(got) != 0 {
			t.Errorf("saved %v for %s", got, user)
		}
	}
	for _, path := range w.toCWA {
		if !strings.HasPrefix(path, "/kobo/") {
			t.Errorf("%s reached CWA", path)
		}
	}
}

func TestCheckForChangesLeavesOutTheLibrary(t *testing.T) {
	w := newWorld(t)
	w.known()
	w.answer(func(seen) (int, string) { return 200, `["` + bought + `"]` })
	both := `[{"ContentId":"` + banks + `","etag":"1"},{"ContentId":"` + bought + `","etag":"2"}]`
	if _, body, _ := w.do("POST", "/api/v3/content/checkforchanges", cookie, both); body != `["`+bought+`"]` {
		t.Errorf("answer %s", body)
	}
	if got := w.reached(); len(got) != 1 || got[0].body != `[{"ContentId":"`+bought+`","etag":"2"}]` {
		t.Errorf("reached Kobo: %+v", got)
	}
	if _, body, _ := w.do("POST", "/api/v3/content/checkforchanges", cookie, `[{"ContentId":"`+banks+`"}]`); body != "[]" || len(w.reached()) != 1 {
		t.Errorf("answer %s", body)
	}
}

// Whatever can't be settled must not look like "no highlights".
func TestUncertaintyIsRefused(t *testing.T) {
	w := newWorld(t)
	if status, _, _ := w.do("GET", at(banks), "session=nobody-has-seen-this", ""); status != 503 {
		t.Errorf("an unknown Kobo got %d", status)
	}
	w.known()
	w.s.listed, w.cwa.err = nil, errors.New("cwa is down")
	if status, _, _ := w.do("GET", at(bought), cookie, ""); status != 503 {
		t.Errorf("with CWA down got %d", status)
	}
	if n := len(w.reached()); n != 0 {
		t.Errorf("%d reached Kobo", n)
	}
	// A book with highlights saved is the library's even once it's out of CWA.
	if err := w.books.SaveHighlights(context.Background(), accounts.Key("one"), nil, bought, []string{"x"}); err != nil {
		t.Fatal(err)
	}
	if status, body, _ := w.do("GET", at(bought), cookie, ""); status != 200 || ids(t, body) != "" {
		t.Errorf("got %d %s", status, body)
	}
}

func TestWhoseKobo(t *testing.T) {
	w := newWorld(t)
	who := func(header ...string) string {
		h := http.Header{}
		for i := 0; i < len(header); i += 2 {
			h.Set(header[i], header[i+1])
		}
		user, _ := w.s.logins.who(&http.Request{Header: h}, time.Now())
		return user
	}
	const shared, own = "a-placeholder-everyone-gets", "kobo-one-own-user-key"
	w.do("GET", "/kobo/one/v1/library/sync", "", "", "X-Kobo-Userkey", own, "Authorization", shared)
	w.eventually(func() bool { return who("X-Kobo-Userkey", own) == accounts.Key("one") })
	w.do("GET", "/kobo/two/v1/library/sync", "", "", "Authorization", shared)
	w.eventually(func() bool { return who("Authorization", shared) == "" })
	// Someone without an account can't claim, or spoil, a login.
	w.do("GET", "/kobo/made-up/v1/library/sync", "", "", "X-Kobo-Userkey", own)
	w.do("GET", "/kobo/one/v1/library/sync", "", "", "Authorization", "another-one-to-wait-for")
	w.eventually(func() bool { return who("Authorization", "another-one-to-wait-for") != "" })
	if who("X-Kobo-Userkey", own) != accounts.Key("one") || who("X-Kobo-Deviceid", own) != "" {
		t.Error("whose Kobo it is changed")
	}
	// It lasts over a restart, and nothing secret is kept.
	again, err := New(context.Background(), w.cwa, w.s.accounts, w.books, KoboURL)
	if err != nil {
		t.Fatal(err)
	}
	if user, _ := again.logins.who(&http.Request{Header: http.Header{"X-Kobo-Userkey": {own}}}, time.Now()); user != accounts.Key("one") {
		t.Error("forgotten over a restart")
	}
	if _, ok := again.logins.who(&http.Request{Header: http.Header{"X-Kobo-Userkey": {own}}}, time.Now().Add(keepLogins+time.Hour)); ok {
		t.Error("remembered too long")
	}
	saved, _ := w.books.KoboLogins(context.Background(), time.Time{})
	if text := fmt.Sprint(saved); strings.Contains(text, own) || strings.Contains(text, shared) {
		t.Error("a login was saved as it is")
	}
}

func TestUnavailableNeverReachesCWA(t *testing.T) {
	h := Unavailable(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(299) }))
	for path, want := range map[string]int{at(banks): 503, "/API/UserStorage/Metadata": 503, "/api/v3": 503, "/kobo/one/v1/library/sync": 299, "/": 299} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != want {
			t.Errorf("%s: %d, want %d", path, rec.Code, want)
		}
	}
}
