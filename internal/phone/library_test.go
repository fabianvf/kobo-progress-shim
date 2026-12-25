package phone

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

func (r *rig) listed(library, page, size int) (cards []card, total int) {
	r.t.Helper()
	code, out := r.call("POST", fmt.Sprintf("/api/v1/libraries/%d/books", library), fmt.Sprintf(`{"pagination":{"page":%d,"size":%d}}`, page, size))
	var got struct {
		Items []card
		Total int
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 200 {
		r.t.Fatalf("library %d: %d %s", library, code, out)
	}
	return got.Items, got.Total
}

func TestLibraryListsShelvesGenresAndStatus(t *testing.T) {
	r := start(t)
	ctx := context.Background()
	r.cwa.more = []cwasync.Book{{UUID: "u-next", Title: "Next", ID: 4, Epub: true, Genres: []string{"Fantasy"}}}
	for _, c := range []store.Collection{{Key: "all", Name: "Hardcover", Items: []string{"u-want", "u-read", "u-next"}},
		{Key: "status:1", Name: "Want to Read", Items: []string{"u-next"}}, {Key: "next-up", Name: "Next Up", Items: []string{"u-next"}},
		{Key: "list:9", Name: "Favourites", Items: []string{"u-read"}}} {
		r.store.PutCollection(ctx, r.user, c)
	}
	_, out := r.call("GET", "/api/v1/libraries", "")
	for name, want := range map[string]bool{"Currently Reading": true, "Next Up": true, "Favourites": true, "Hardcover": false, "Key expired": false} {
		if strings.Contains(out, name) != want {
			t.Errorf("%s in libraries: %v", name, !want)
		}
	}
	reading, _ := r.listed(2, 0, 100)
	if len(reading) != 1 || reading[0].Progress != 1 || reading[0].Status != nil || !slices.Equal(reading[0].Tags, []string{"Currently Reading"}) {
		t.Fatalf("just started: %+v", reading)
	}
	r.store.Put(ctx, store.Book{User: r.user, EntitlementID: "u-want", Percent: 40})
	if reading, _ = r.listed(2, 0, 100); reading[0].Progress != 40 {
		t.Fatalf("reading: %+v", reading)
	}
	if read, _ := r.listed(3, 0, 100); len(read) != 1 || read[0].Status["status"] != "read" || len(read[0].Tags) != 2 {
		t.Fatalf("read: %+v", read)
	}
	next, _ := r.listed(100, 0, 100)
	if len(next) != 1 || next[0].Status != nil || next[0].Progress != 0 || len(next[0].Tags) != 2 || !slices.Equal(next[0].Genres, []string{"Fantasy"}) {
		t.Fatalf("next up: %+v", next)
	}
	for _, path := range []string{"/api/v1/books/files/3/download", "/api/v1/books/files/99/download", "/api/v1/books/3/cover", "/api/v1/books/files/x/download"} {
		if code, _ := r.call("GET", path, ""); code != 404 {
			t.Errorf("%s: %d", path, code)
		}
	}
	if code, data := r.call("GET", "/api/v1/books/files/1/download", ""); code != 200 || data != string(r.cwa.epub) {
		t.Errorf("download: %d", code)
	}
}

func TestLibraryPages(t *testing.T) {
	r := start(t)
	var items []string
	for i := range 250 {
		id := fmt.Sprint("u-", i)
		items = append(items, id)
		r.cwa.more = append(r.cwa.more, cwasync.Book{UUID: id, ID: 100 + i, Epub: true})
	}
	r.store.PutCollection(context.Background(), r.user, store.Collection{Key: "status:1", Name: "Want to Read", Items: items})
	seen := map[int]bool{}
	for page, want := range []int{100, 100, 50, 0} {
		got, total := r.listed(1, page, 100)
		if page < 3 && len(got) != want || total != 250 {
			t.Errorf("page %d: %d of %d", page, len(got), total)
		}
		for _, c := range got {
			seen[c.ID] = true
		}
	}
	if len(seen) != 250 {
		t.Errorf("%d books", len(seen))
	}
}

// The phone knows a book by the hash it was listed with, whatever file it gets.
func TestPlacesWorkByTheListedHash(t *testing.T) {
	r := start(t)
	reading, _ := r.listed(2, 0, 100)
	r.doc = reading[0].Files[0].Hash
	r.call("GET", "/api/v1/books/files/1/download", "")
	if again, _ := r.listed(2, 0, 100); again[0].Files[0].Hash != r.doc {
		t.Fatal("the hash changed after a download")
	}
	if _, out := r.call("GET", "/api/v1/koreader/plugin/catalog/manifest?size=200", ""); !strings.Contains(out, r.doc) {
		t.Fatalf("manifest %s", out)
	}
	if _, out := r.call("POST", "/api/v1/koreader/plugin/match-check", `{"hashes":["`+r.doc+`","nope"]}`); !strings.Contains(out, r.doc) || strings.Contains(out, "nope") {
		t.Fatalf("matches %s", out)
	}
	r.turn("/body/DocFragment[1]/body/p[2]/text().0", 0.5)
	r.s.passOn(context.Background())
	if len(r.cwa.placed) != 1 {
		t.Fatalf("placed %+v", r.cwa.placed)
	}

	// A book downloaded from the feed first keeps its real checksum.
	r = start(t)
	r.download()
	if reading, _ := r.listed(2, 0, 100); reading[0].Files[0].Hash != r.doc {
		t.Fatal("a downloaded book was listed under another hash")
	}
}

func TestLibraryNeedsALogin(t *testing.T) {
	r := start(t)
	call := func(method, path, token, body string) (int, string) {
		req, _ := http.NewRequest(method, r.http.URL+"/phone/api/v1"+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}
	routes := map[string]string{"/libraries": "GET", "/libraries/2/books": "POST", "/books/1/cover": "GET", "/books/files/1/download": "GET",
		"/koreader/users/auth": "GET", "/koreader/syncs/progress/x": "GET", "/koreader/syncs/progress": "PUT", "/koreader/plugin/version": "GET",
		"/koreader/plugin/catalog/manifest": "GET", "/koreader/plugin/match-check": "POST", "/koreader/plugin/annotations/exchange": "POST"}
	for path, method := range routes {
		for _, token := range []string{"", "%%", "bm9wZQ==", "YTpi"} {
			if code, _ := call(method, path, token, "{}"); code != 401 {
				t.Errorf("%s with %q: %d", path, token, code)
			}
		}
	}
	login := func(password string) (int, string) {
		body, _ := json.Marshal(map[string]string{"username": r.login.Username, "password": password})
		code, out := call("POST", "/auth/login", "", string(body))
		var got struct{ AccessToken string }
		json.Unmarshal([]byte(out), &got)
		return code, got.AccessToken
	}
	for _, password := range []string{"", "wrong"} {
		if code, token := login(password); code != 401 || token != "" {
			t.Errorf("password %q: %d", password, code)
		}
	}
	_, token := login(r.login.Password)
	if code, _ := call("GET", "/libraries", token, ""); code != 200 {
		t.Errorf("signed in: %d", code)
	}
	r.s.NewLogin(context.Background(), r.user)
	if code, _ := call("GET", "/libraries", token, ""); code != 401 {
		t.Errorf("a replaced login's token: %d", code)
	}
}
