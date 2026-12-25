package phone

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

// Readest can list a BookOrbit server's whole library without downloading it,
// with each book's shelves, genres, progress and read status, none of which it
// takes from an OPDS feed. So the shim answers the few BookOrbit calls Readest
// makes. A shelf is both a library, which the reader can leave out, and a tag,
// which Readest can group by.
func (s *Server) bookOrbit(mux *http.ServeMux) {
	api := s.prefix + "/api/v1"
	mux.HandleFunc("POST "+api+"/auth/login", s.bearer)
	mux.HandleFunc("GET "+api+"/libraries", s.signedIn(s.libraries))
	mux.HandleFunc("POST "+api+"/libraries/{id}/books", s.signedIn(s.libraryBooks))
	mux.HandleFunc("GET "+api+"/books/{id}/cover", s.signedIn(s.cover))
	mux.HandleFunc("GET "+api+"/books/files/{id}/download", s.signedIn(s.file))

	// BookOrbit's KOReader side: the same sync as /sync, and a little more.
	ko := api + "/koreader"
	s.koreader(mux, ko)
	mux.HandleFunc("GET "+ko+"/plugin/version", s.signedIn(func(w http.ResponseWriter, _ *http.Request, _ accounts.Account) {
		answer(w, http.StatusOK, map[string]any{"pluginVersion": "0", "serverVersion": "0", "capabilities": []string{}})
	}))
	mux.HandleFunc("GET "+ko+"/plugin/catalog/manifest", s.signedIn(s.manifest))
	mux.HandleFunc("POST "+ko+"/plugin/match-check", s.signedIn(s.matchCheck))
	// Highlights aren't kept. Naming the book in neither list tells Readest that
	// they weren't taken, so it doesn't mark them as synced.
	mux.HandleFunc("POST "+ko+"/plugin/annotations/exchange", s.signedIn(func(w http.ResponseWriter, _ *http.Request, _ accounts.Account) {
		answer(w, http.StatusOK, map[string]any{"results": []any{}, "unmatched": []any{}})
	}))
}

// bearer answers a sign-in with a token that is the login itself, so there's
// nothing more to keep, and replacing the login stops the token too.
func (s *Server) bearer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var in Login
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&in); err != nil {
		answer(w, http.StatusBadRequest, map[string]any{"message": "Invalid fields"})
		return
	}
	if _, ok := s.check(r.Context(), in.Username, in.Password, false); !ok {
		answer(w, http.StatusUnauthorized, map[string]any{"message": "Unauthorized"})
		return
	}
	answer(w, http.StatusOK, map[string]any{"accessToken": base64.StdEncoding.EncodeToString([]byte(in.Username + ":" + in.Password))})
}

// libraryID numbers a shelf, 0 for one that isn't shown. The collection of
// everything only repeats the others, so it isn't.
func libraryID(key string) int {
	if key == "next-up" {
		return 100
	}
	if n, ok := strings.CutPrefix(key, "status:"); ok {
		id, _ := strconv.Atoi(n)
		return id
	}
	if n, ok := strings.CutPrefix(key, "list:"); ok {
		if id, _ := strconv.Atoi(n); id > 0 {
			return 1000 + id
		}
	}
	return 0
}

func (s *Server) libraries(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	shelves, err := s.store.Collections(r.Context(), a.Key())
	if err != nil {
		s.failed(w, a, err)
		return
	}
	out := []map[string]any{}
	for _, c := range shelves {
		if id := libraryID(c.Key); id != 0 {
			out = append(out, map[string]any{"id": id, "name": c.Name})
		}
	}
	answer(w, http.StatusOK, map[string]any{"items": out})
}

type cardFile struct {
	ID     int    `json:"id"`
	Format string `json:"format"`
	Role   string `json:"role"`
	Hash   string `json:"fileHash"`
}

type card struct {
	ID       int               `json:"id"`
	Library  int               `json:"libraryId"`
	Title    string            `json:"title"`
	Authors  []string          `json:"authors"`
	Genres   []string          `json:"genres"`
	Tags     []string          `json:"tags"`
	Files    []cardFile        `json:"files"`
	Progress int               `json:"readingProgress,omitempty"`
	Status   map[string]string `json:"readStatus,omitempty"`
}

// cards is every book on the reader's shelves, and the shelf keys each is on.
func (s *Server) cards(ctx context.Context, a accounts.Account) ([]card, []map[int]bool, error) {
	shelves, err := s.store.Collections(ctx, a.Key())
	if err != nil {
		return nil, nil, err
	}
	on := map[string][]store.Collection{}
	for _, c := range shelves {
		if libraryID(c.Key) == 0 {
			continue
		}
		for _, uuid := range c.Items {
			on[uuid] = append(on[uuid], c)
		}
	}
	library, err := s.books(ctx)
	if err != nil {
		return nil, nil, err
	}
	var books []cwasync.Book
	var ids []string
	for _, b := range library {
		if b.ID != 0 && b.Epub && len(on[b.UUID]) > 0 {
			books, ids = append(books, b), append(ids, b.UUID)
		}
	}
	documents, err := s.store.PhoneDocuments(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	saved, err := s.store.UserBooks(ctx, a.Key())
	if err != nil {
		return nil, nil, err
	}
	percent := map[string]int{}
	for _, b := range saved {
		percent[b.EntitlementID] = b.Percent
	}
	var out []card
	var in []map[int]bool
	for _, b := range books {
		c := card{ID: b.ID, Title: b.Title, Authors: b.Authors, Genres: b.Genres,
			Files: []cardFile{{ID: b.ID, Format: "epub", Role: "primary", Hash: documents[b.UUID]}}}
		libraries := map[int]bool{}
		for _, shelf := range on[b.UUID] {
			id := libraryID(shelf.Key)
			libraries[id] = true
			c.Tags = append(c.Tags, shelf.Name)
			// Readest keeps the first status and progress it gets, so it's told only
			// what won't change: "read", never "unread" or "reading". A book with
			// progress shows as being read, and 1% stands for just started.
			switch id {
			case 2:
				c.Progress = min(max(percent[b.UUID], 1), 99)
			case 3:
				c.Status = map[string]string{"status": "read"}
			}
		}
		out, in = append(out, c), append(in, libraries)
	}
	return out, in, nil
}

func (s *Server) libraryBooks(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	var ask struct {
		Pagination struct{ Page, Size int }
	}
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&ask) != nil {
		answer(w, http.StatusBadRequest, map[string]any{"message": "Invalid fields"})
		return
	}
	all, in, err := s.cards(r.Context(), a)
	if err != nil {
		s.failed(w, a, err)
		return
	}
	items := []card{}
	for i, c := range all {
		if in[i][id] {
			c.Library = id
			items = append(items, c)
		}
	}
	total, size := len(items), min(max(ask.Pagination.Size, 1), 200)
	page := min(max(ask.Pagination.Page, 0), total/size)
	items = items[page*size : min((page+1)*size, total)]
	answer(w, http.StatusOK, map[string]any{"items": items, "total": total, "page": page, "size": size})
}

// manifest is where Readest looks up the hash it will know each file by.
func (s *Server) manifest(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	all, _, err := s.cards(r.Context(), a)
	if err != nil {
		s.failed(w, a, err)
		return
	}
	items := []map[string]any{}
	for _, c := range all {
		items = append(items, map[string]any{"id": c.ID, "files": c.Files})
	}
	answer(w, http.StatusOK, map[string]any{"items": items, "hasNext": false, "nextCursor": nil})
}

// matchCheck says which open books are the library's. Readest warns the reader
// about any other, whose place isn't saved.
func (s *Server) matchCheck(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	var ask struct {
		Hashes []string `json:"hashes"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&ask) != nil || len(ask.Hashes) > 1000 {
		answer(w, http.StatusBadRequest, map[string]any{"message": "Invalid fields"})
		return
	}
	matches := []map[string]any{}
	for _, hash := range ask.Hashes {
		uuid, ok, err := s.store.PhoneFile(r.Context(), hash)
		if err == nil && ok {
			var b cwasync.Book
			if b, ok, err = s.byUUID(r.Context(), uuid); ok {
				matches = append(matches, map[string]any{"hash": hash, "bookId": b.ID, "bookFileId": b.ID})
			}
		}
		if err != nil {
			s.failed(w, a, err)
			return
		}
	}
	answer(w, http.StatusOK, map[string]any{"matches": matches, "libraryVersion": "0"})
}
