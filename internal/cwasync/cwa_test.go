package cwasync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const page1 = `<feed xmlns="http://www.w3.org/2005/Atom">
<link rel="next" href="/opds/new?offset=1"/>
<entry><title>Arm of the Sphinx</title><id>urn:uuid:3170863a-f50b-4453-b7fd-a36abe72d1f1</id><author><name>Josiah Bancroft</name></author></entry>
</feed>`

const page2 = `<feed xmlns="http://www.w3.org/2005/Atom">
<entry><title>Evershore</title><id>urn:uuid:aaaaaaaa-0000-0000-0000-000000000000</id><category scheme="http://www.bisg.org/standards/bisac_subject/index.html" term="Fantasy" label="Fantasy"/><category scheme="custom_column:x" term="x" label="1"/><author><name>Brandon Sanderson</name></author><author><name>Janci Patterson</name></author></entry>
</feed>`

func TestBooksFollowsPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); !ok || user != "robot" || pass != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("offset") == "1" {
			io.WriteString(w, page2)
			return
		}
		io.WriteString(w, page1)
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL + "/")
	books, err := NewCWA(base, "robot", "pw").Books(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 2 || books[0].UUID != "3170863a-f50b-4453-b7fd-a36abe72d1f1" || len(books[1].Authors) != 2 || fmt.Sprint(books[1].Genres) != "[Fantasy]" {
		t.Fatalf("books = %+v", books)
	}
}

func TestStateKeepsTheBookmark(t *testing.T) {
	const uuid = "3170863a-f50b-4453-b7fd-a36abe72d1f1"
	var put map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/kobo/tok/v1/library/"+uuid+"/state" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPut {
			json.NewDecoder(r.Body).Decode(&put)
			io.WriteString(w, `{"RequestResult":"Success"}`)
			return
		}
		io.WriteString(w, `[{"EntitlementId":"`+uuid+`","StatusInfo":{"Status":"ReadyToRead"},"CurrentBookmark":{"ProgressPercent":12,"ContentSourceProgressPercent":40}}]`)
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL + "/")
	c := NewCWA(base, "", "")
	st, err := c.State(context.Background(), "tok", uuid)
	if err != nil || st.Status != statusUnread || *st.Percent != 12 {
		t.Fatalf("state = %+v, err %v", st, err)
	}
	if err := c.SetStatus(context.Background(), "tok", uuid, st, statusFinished); err != nil {
		t.Fatal(err)
	}
	state := put["ReadingStates"].([]any)[0].(map[string]any)
	bookmark := state["CurrentBookmark"].(map[string]any)
	if state["StatusInfo"].(map[string]any)["Status"] != statusFinished || bookmark["ProgressPercent"] != 12.0 || bookmark["ContentSourceProgressPercent"] != 40.0 {
		t.Fatalf("put = %+v", put)
	}
	if _, ok := state["Statistics"]; !ok {
		t.Error("CWA's handler needs a Statistics key")
	}
}

func TestStoreAnswersMeanTheCollectionIsGone(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		base, _ := url.Parse(server.URL + "/")
		if err := NewCWA(base, "", "").RenameTag(context.Background(), "tok", "id", "Read"); !errors.Is(err, ErrGone) {
			t.Errorf("%d: err = %v", code, err)
		}
		server.Close()
	}
}

func TestErrorsNeverCarryTheToken(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://storeapi.kobo.com/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	base, _ := url.Parse(redirect.URL + "/")
	_, err := NewCWA(base, "", "").State(context.Background(), "sekrit", "id")
	if err == nil || strings.Contains(err.Error(), "sekrit") || !strings.Contains(err.Error(), "307") {
		t.Fatalf("err = %v", err)
	}
	closed, _ := url.Parse("http://127.0.0.1:1/")
	_, err = NewCWA(closed, "", "").State(context.Background(), "sekrit", "id")
	if err == nil || strings.Contains(err.Error(), "sekrit") {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionKeepsSecureCookiesOverHTTP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/login" && r.Method == http.MethodGet:
			io.WriteString(w, `<form><input type="hidden" name="csrf_token" value="tok"></form>`)
		case r.URL.Path == "/login":
			if r.FormValue("csrf_token") != "tok" || r.FormValue("password") != "pw" {
				io.WriteString(w, `<div class="alert alert-danger">Wrong Username or Password</div>`)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "s1", Secure: true, HttpOnly: true})
			http.Redirect(w, r, "/", http.StatusFound)
		case r.URL.Path == "/shelf/create" && r.Method == http.MethodGet:
			if c, err := r.Cookie("session"); err != nil || c.Value != "s1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			io.WriteString(w, `<input type="hidden" name="csrf_token" value="tok2">`)
		case r.URL.Path == "/shelf/create":
			if c, err := r.Cookie("session"); err != nil || c.Value != "s1" || r.FormValue("kobo_sync") != "on" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/shelf/9", http.StatusFound)
		}
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL + "/")
	if _, err := Login(context.Background(), base, "u", "wrong"); err == nil {
		t.Fatal("a bad login worked")
	}
	s, err := Login(context.Background(), base, "u", "pw")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSyncedShelf(context.Background(), "Want to Read"); err != nil {
		t.Fatal(err)
	}
}

func TestMarkShelfSyncedFindsTheShelfByName(t *testing.T) {
	var edited url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/":
			io.WriteString(w, `<li><a href="/shelf/7" title="Want to Read (12)">Want to Read</a></li><li><a href="/shelf/9" title="Fabian&#39;s List (2)">x</a></li>`)
		case r.URL.Path == "/shelf/edit/9" && r.Method == http.MethodGet:
			io.WriteString(w, `<input type="hidden" name="csrf_token" value="tok">`)
		case r.URL.Path == "/shelf/edit/9":
			r.ParseForm()
			edited = r.PostForm
			http.Redirect(w, r, "/shelf/9", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL + "/")
	s := &Session{base: base, http: &http.Client{Jar: &oneHostJar{cookies: map[string]*http.Cookie{}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if err := s.MarkShelfSynced(context.Background(), "Fabian's List"); err != nil {
		t.Fatal(err)
	}
	if edited.Get("kobo_sync") != "on" || edited.Get("title") != "Fabian's List" || edited.Get("csrf_token") != "tok" {
		t.Fatalf("edited = %v", edited)
	}
	if err := s.MarkShelfSynced(context.Background(), "Missing"); err == nil {
		t.Error("a missing shelf wasn't an error")
	}
}

func TestSessionHidesALoopbackHost(t *testing.T) {
	var hosts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		switch {
		case r.URL.Path == "/login" && r.Method == http.MethodGet:
			io.WriteString(w, `<input type="hidden" name="csrf_token" value="tok">`)
		case r.URL.Path == "/login":
			http.Redirect(w, r, "/", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/kobo_auth/generate_auth_token/"):
			if strings.HasPrefix(r.Host, "127.") || strings.HasPrefix(r.Host, "localhost") {
				io.WriteString(w, `Please access Calibre-Web Automated from non localhost`)
				return
			}
			io.WriteString(w, `api_endpoint=https://x/kobo/0123456789abcdef0123456789abcdef`)
		}
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL + "/") // 127.0.0.1:<port>
	s, err := Login(context.Background(), base, "robot", "pw")
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.KoboToken(context.Background(), 6)
	if err != nil || token != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("token %q, err %v", token, err)
	}
	for _, h := range hosts {
		if !strings.HasPrefix(h, "cwa.internal:") {
			t.Fatalf("CWA saw Host %q", h)
		}
	}
}

// As CWA v4.0.8's edit-user page has it, trimmed: the search form comes first.
const editUserPage = `<form class="navbar-form" role="search" action="/search" method="GET"><input type="text" name="query"></form>
<form role="form" method="POST" autocomplete="off" style="margin-top: 3rem;">
<input type="hidden" name="csrf_token" value="tok">
<input type="text" class="form-control" name="name" id="name" value="sister">
<input type="email" class="form-control" name="email" id="email" value="sister@example.com">
<input type="password" class="form-control" name="password" id="password" value="">
<select name="locale" id="locale"><option value="de">German</option><option value="en" selected>English</option></select>
<select name="magic_shelf_order_mode"><option value="manual">Manual</option><option value="auto">Auto</option></select>
<input type="checkbox" name="kobo_only_shelves_sync" id="kobo_only_shelves_sync">
<input type="checkbox" name="show_16" id="show_16" checked>
<input type="checkbox" name="show_32" id="show_32">
<input type="hidden" name="opds_root_order" value="books,hot">
<input type="checkbox" name="admin_role" id="admin_role" checked>
<input type="checkbox" name="download_role" id="download_role">
<input type="checkbox" name="upload_role" id="upload_role" checked>
<button id="user_submit" class="btn btn-default" type="button">Save</button>
</form>
<form id="add_restriction" action="" method="POST"><input type="text" name="add_element"></form>`

func TestAdoptUserKeepsWhatItDoesntSet(t *testing.T) {
	var saved url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/ajax/listusers":
			io.WriteString(w, `{"rows":[{"id":4,"name":"sis","email":"sister@example.com.au"},{"id":5,"name":"sister","email":"Sister@Example.com"}]}`)
		case r.URL.Path == "/admin/user/5" && r.Method == http.MethodGet:
			io.WriteString(w, editUserPage)
		case r.URL.Path == "/admin/user/5":
			r.ParseForm()
			saved = r.PostForm
			io.WriteString(w, `<div class="alert alert-success">User 'sister' updated</div>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL + "/")
	s := &Session{base: base, http: &http.Client{Jar: &oneHostJar{cookies: map[string]*http.Cookie{}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	ctx := context.Background()
	id, name, found, err := s.UserByEmail(ctx, "sister@example.com")
	if err != nil || !found || id != 5 || name != "sister" {
		t.Fatalf("found %v %d %q, %v", found, id, name, err)
	}
	if _, _, found, _ := s.UserByEmail(ctx, "brother@example.com"); found {
		t.Fatal("found a user with another email")
	}
	if err := s.AdoptUser(ctx, 5, "secret-password"); err != nil {
		t.Fatal(err)
	}
	want := url.Values{
		"csrf_token": {"tok"}, "name": {"sister"}, "email": {"sister@example.com"}, "password": {"secret-password"},
		"locale": {"en"}, "magic_shelf_order_mode": {"manual"}, "opds_root_order": {"books,hot"},
		"show_16": {"on"}, "admin_role": {"on"}, "upload_role": {"on"},
		"download_role": {"on"}, "viewer_role": {"on"}, "edit_shelf_role": {"on"}, "kobo_only_shelves_sync": {"on"},
	}
	if fmt.Sprint(saved) != fmt.Sprint(want) {
		t.Fatalf("saved\n%v\nwant\n%v", saved, want)
	}
}

func TestSetPlaceSendsTheLocation(t *testing.T) {
	var sent map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			json.NewDecoder(r.Body).Decode(&sent)
			w.Write([]byte("{}"))
			return
		}
		w.Write([]byte(`[{"EntitlementId":"u","StatusInfo":{"Status":"Reading"},"CurrentBookmark":{"ProgressPercent":72,"ContentSourceProgressPercent":69,"LastModified":"2026-12-25T15:05:24Z","Location":{"Source":"OEBPS/c.xhtml","Type":"KoboSpan","Value":"kobo.41.1"}}}]`))
	}))
	defer s.Close()
	base, _ := url.Parse(s.URL + "/")
	c := NewCWA(base, "robot", "pw")
	st, err := c.State(context.Background(), "tok", "u")
	want := Location{Value: "kobo.41.1", Type: "KoboSpan", Source: "OEBPS/c.xhtml"}
	if err != nil || !st.Located || st.Location != want || st.Modified.Unix() != 1798211124 {
		t.Fatalf("state %+v, err %v", st, err)
	}
	if err := c.SetPlace(context.Background(), "tok", "u", want, 80, 10, "Reading"); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(sent["ReadingStates"].([]any)[0].(map[string]any)["CurrentBookmark"])
	if string(got) != `{"ContentSourceProgressPercent":10,"Location":{"Source":"OEBPS/c.xhtml","Type":"KoboSpan","Value":"kobo.41.1"},"ProgressPercent":80}` {
		t.Fatalf("bookmark %s", got)
	}
}
