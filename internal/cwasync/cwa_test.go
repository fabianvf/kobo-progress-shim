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

// fakeAPI is CWA 5.0's JSON API as far as a session uses it: a CSRF token for
// each change, a Secure session cookie, and errors in its one shape.
func fakeAPI(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, body map[string]any)) *url.URL {
	t.Helper()
	refuse := func(w http.ResponseWriter, status int, code string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"code":%q,"message":"refused"}}`, code)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/csrf" {
			io.WriteString(w, `{"csrf_token":"tok"}`)
			return
		}
		if r.Method != http.MethodGet && r.Header.Get("X-CSRFToken") != "tok" {
			refuse(w, http.StatusBadRequest, "bad_request")
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path == "/api/v1/auth/login" {
			if body["password"] != "pw" {
				refuse(w, http.StatusUnauthorized, "invalid_credentials")
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "s1", Secure: true, HttpOnly: true})
			io.WriteString(w, `{"id":1}`)
			return
		}
		if c, err := r.Cookie("session"); err != nil || c.Value != "s1" {
			refuse(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		handle(w, r, body)
	}))
	t.Cleanup(server.Close)
	base, _ := url.Parse(server.URL + "/")
	return base
}

func login(t *testing.T, base *url.URL) *Session {
	t.Helper()
	s, err := Login(context.Background(), base, "u", "pw")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSessionKeepsSecureCookiesOverHTTP(t *testing.T) {
	var made map[string]any
	base := fakeAPI(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		made = body
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":9}`)
	})
	_, err := Login(context.Background(), base, "u", "wrong-secret")
	if err == nil || strings.Contains(err.Error(), "wrong-secret") {
		t.Fatalf("a bad login: %v", err)
	}
	if err := login(t, base).CreateSyncedShelf(context.Background(), "Want to Read"); err != nil {
		t.Fatal(err)
	}
	if made["name"] != "Want to Read" || made["kobo_sync"] != true {
		t.Fatalf("made %v", made)
	}
}

func TestAnExistingShelfIsMarkedToSync(t *testing.T) {
	var patched string
	base := fakeAPI(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/shelves":
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":{"code":"duplicate_name","message":"exists"}}`)
		case "GET /api/v1/shelves":
			io.WriteString(w, `{"items":[
				{"id":6,"name":"Fabian's List","is_owner":false,"is_public":true},
				{"id":7,"name":"Fabian's List","is_owner":true,"is_public":true},
				{"id":9,"name":"Fabian's List","is_owner":true,"is_public":false}]}`)
		default:
			if len(body) != 1 || body["kobo_sync"] != true {
				t.Errorf("body %v", body)
			}
			patched = r.Method + " " + r.URL.Path
			io.WriteString(w, `{}`)
		}
	})
	s := login(t, base)
	if err := s.CreateSyncedShelf(context.Background(), "Fabian's List"); err != nil {
		t.Fatal(err)
	}
	if patched != "PATCH /api/v1/shelves/9" {
		t.Fatalf("patched %q", patched)
	}
	if err := s.MarkShelfSynced(context.Background(), "Missing"); err == nil {
		t.Error("a missing shelf wasn't an error")
	}
}

func TestAdoptUserSendsOnlyWhatItSets(t *testing.T) {
	var saved map[string]any
	base := fakeAPI(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/admin/users":
			io.WriteString(w, `{"items":[{"id":4,"name":"sis","email":"sister@example.com.au"},{"id":5,"name":"sister","email":"Sister@Example.com"}]}`)
		case "PATCH /api/v1/admin/users/5":
			saved = body
			io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	s, ctx := login(t, base), context.Background()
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
	// Anything else here would change a setting the reader chose.
	want := map[string]any{"password": "secret-password", "kobo_only_shelves_sync": true,
		"roles": map[string]any{"download": true, "viewer": true, "edit_shelfs": true}}
	if fmt.Sprint(saved) != fmt.Sprint(want) {
		t.Fatalf("saved\n%v\nwant\n%v", saved, want)
	}
}

func TestSessionErrorsSayWhyWithoutTheSecret(t *testing.T) {
	base := fakeAPI(t, func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"error":{"code":"name_taken","message":"This username is already taken"}}`)
	})
	_, err := login(t, base).CreateUser(context.Background(), NewUser{Name: "a", Email: "a@example.com", Password: "secret-password"})
	if err == nil || !strings.Contains(err.Error(), "already taken") || strings.Contains(err.Error(), "secret-password") {
		t.Fatalf("err = %v", err)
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
