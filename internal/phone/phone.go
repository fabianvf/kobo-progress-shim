// Package phone lets a reader read the library's books on their phone, in an app
// that speaks OPDS and KOReader's progress sync, like Readest. The feed holds
// their Hardcover shelves and lists, as their Kobo's collections do. Their place
// goes to Hardcover the way a Kobo's does, and to and from their Kobo through
// CWA's own Kobo state. It never touches the Kobo's traffic.
package phone

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/capture"
	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

// Library is CWA.
type Library interface {
	Books(ctx context.Context) ([]cwasync.Book, error)
	Download(ctx context.Context, id int, format string, w io.Writer) error
	Cover(ctx context.Context, id int, w io.Writer) error
	State(ctx context.Context, token, uuid string) (cwasync.State, error)
	SetPlace(ctx context.Context, token, uuid string, at cwasync.Location, percent, sourcePercent float64, status string) error
}

// Accounts is the registry, which also seals logins for the store.
type Accounts interface {
	ByKey(key string) (accounts.Account, bool)
	Seal(plain []byte) ([]byte, error)
	Open(sealed []byte) ([]byte, error)
}

// Reporter is the worker that sends progress to Hardcover.
type Reporter interface {
	Progress(capture.Progress)
}

type Server struct {
	cwa      Library
	accounts Accounts
	store    *store.Store
	reporter Reporter
	files    *files
	prefix   string
	dryRun   bool
	now      func() time.Time

	mu     sync.Mutex
	listed []cwasync.Book
	when   time.Time
}

// New serves under prefix, such as "/phone", keeping up to limit bytes of books
// in dir.
func New(cwa Library, registry Accounts, books *store.Store, reporter Reporter, prefix, dir string, limit int64, dryRun bool) *Server {
	return &Server{cwa: cwa, accounts: registry, store: books, reporter: reporter, prefix: "/" + strings.Trim(prefix, "/"),
		files: &files{cwa: cwa, dir: dir, limit: limit}, dryRun: dryRun, now: time.Now}
}

type handler func(w http.ResponseWriter, r *http.Request, a accounts.Account)

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	feed := func(path string, h handler) { mux.HandleFunc("GET "+s.prefix+"/books"+path, s.signedIn(h)) }
	feed("", s.root)
	feed("/now", s.readingNow)
	feed("/shelf/{key}", s.shelf)
	feed("/file/{uuid}", s.file)
	feed("/cover/{uuid}", s.cover)
	mux.HandleFunc("GET "+s.prefix+"/sync/users/auth", s.signedIn(func(w http.ResponseWriter, _ *http.Request, _ accounts.Account) {
		answer(w, http.StatusOK, map[string]any{"authorized": "OK"})
	}))
	// An app tries this after a login fails. 402 makes Readest say so plainly.
	mux.HandleFunc("POST "+s.prefix+"/sync/users/create", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusPaymentRequired, map[string]any{"message": "Use the login from the library's setup page."})
	})
	mux.HandleFunc("GET "+s.prefix+"/sync/syncs/progress/{document}", s.signedIn(s.getPlace))
	mux.HandleFunc("PUT "+s.prefix+"/sync/syncs/progress", s.signedIn(s.putPlace))
	return mux
}

func (s *Server) signedIn(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		a, ok := s.authenticate(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="library"`)
			answer(w, http.StatusUnauthorized, map[string]any{"message": "Unauthorized"})
			return
		}
		h(w, r, a)
	}
}

func answer(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func (s *Server) failed(w http.ResponseWriter, a accounts.Account, err error) {
	log.Printf("phone %s: %v", a.Key(), err)
	answer(w, http.StatusBadGateway, map[string]any{"message": "The library isn't answering. Try again soon."})
}

// books is CWA's library, asked at most once a minute, since an app opens
// several feeds in a row.
func (s *Server) books(ctx context.Context) ([]cwasync.Book, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listed != nil && s.now().Sub(s.when) < time.Minute {
		return s.listed, nil
	}
	list, err := s.cwa.Books(ctx)
	if err != nil {
		return nil, err
	}
	s.listed, s.when = list, s.now()
	return list, nil
}

func (s *Server) byUUID(ctx context.Context, uuid string) (cwasync.Book, bool, error) {
	list, err := s.books(ctx)
	for _, b := range list {
		if b.UUID == uuid && b.ID != 0 && b.Epub {
			return b, true, nil
		}
	}
	return cwasync.Book{}, false, err
}

type link struct {
	Rel  string `xml:"rel,attr"`
	Href string `xml:"href,attr"`
	Type string `xml:"type,attr"`
}

type author struct {
	Name string `xml:"name"`
}

type category struct {
	Term  string `xml:"term,attr"`
	Label string `xml:"label,attr"`
}

type entry struct {
	Title   string     `xml:"title"`
	ID      string     `xml:"id"`
	Updated string     `xml:"updated"`
	Authors []author   `xml:"author"`
	Summary string     `xml:"summary,omitempty"`
	Shelf   []category `xml:"category"`
	Links   []link     `xml:"link"`
}

type feed struct {
	XMLName xml.Name `xml:"http://www.w3.org/2005/Atom feed"`
	ID      string   `xml:"id"`
	Title   string   `xml:"title"`
	Updated string   `xml:"updated"`
	Links   []link   `xml:"link"`
	Entries []entry  `xml:"entry"`
}

// pageSize is how many books a feed lists before a link to the rest.
const pageSize = 60

const (
	navigation  = "application/atom+xml;profile=opds-catalog;kind=navigation"
	acquisition = "application/atom+xml;profile=opds-catalog;kind=acquisition"
)

func (s *Server) send(w http.ResponseWriter, kind, path, title string, links []link, entries []entry) {
	f := feed{ID: "urn:library:" + strings.Trim(path, "/"), Title: title, Updated: s.now().UTC().Format(time.RFC3339), Entries: entries,
		Links: append([]link{{"self", s.prefix + "/books" + path, kind}, {"start", s.prefix + "/books", navigation}}, links...)}
	w.Header().Set("Content-Type", kind+";charset=utf-8")
	io.WriteString(w, xml.Header)
	if err := xml.NewEncoder(w).Encode(f); err != nil {
		log.Printf("phone: writing feed: %v", err)
	}
}

// root lists the reader's shelves. Its "new" link is what an app that downloads
// new books by itself follows, and it follows only that, so whole shelves aren't
// put on their phone.
func (s *Server) root(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	shelves, err := s.store.Collections(r.Context(), a.Key())
	if err != nil {
		s.failed(w, a, err)
		return
	}
	updated := s.now().UTC().Format(time.RFC3339)
	entries := []entry{{Title: "Reading Now", ID: "urn:library:now", Updated: updated,
		Links: []link{{"http://opds-spec.org/sort/new", s.prefix + "/books/now", acquisition}}}}
	for _, c := range shelves {
		if show, _ := cwasync.OnPhone(c.Key); show {
			entries = append(entries, entry{Title: c.Name, ID: "urn:library:shelf:" + c.Key, Updated: updated,
				Links: []link{{"subsection", s.prefix + "/books/shelf/" + url.PathEscape(c.Key), acquisition}}})
		}
	}
	s.send(w, navigation, "", "Library", nil, entries)
}

func (s *Server) readingNow(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	s.list(w, r, a, "/now", "Reading Now", func(c store.Collection) bool {
		_, download := cwasync.OnPhone(c.Key)
		return download
	})
}

func (s *Server) shelf(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	key := r.PathValue("key")
	s.list(w, r, a, "/shelf/"+url.PathEscape(key), "", func(c store.Collection) bool {
		show, _ := cwasync.OnPhone(c.Key)
		return show && c.Key == key
	})
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, a accounts.Account, path, title string, in func(store.Collection) bool) {
	shelves, err := s.store.Collections(r.Context(), a.Key())
	if err != nil {
		s.failed(w, a, err)
		return
	}
	wanted := map[string]bool{}
	on := map[string][]store.Collection{}
	for _, c := range shelves {
		for _, uuid := range c.Items {
			on[uuid] = append(on[uuid], c)
		}
		if !in(c) {
			continue
		}
		if title == "" {
			title = c.Name
		}
		for _, uuid := range c.Items {
			wanted[uuid] = true
		}
	}
	if title == "" {
		http.NotFound(w, r)
		return
	}
	library, err := s.books(r.Context())
	if err != nil {
		s.failed(w, a, err)
		return
	}
	library = slices.DeleteFunc(slices.Clone(library), func(b cwasync.Book) bool { return !wanted[b.UUID] || b.ID == 0 || !b.Epub })
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	first := min(max(page, 0), len(library)/pageSize) * pageSize
	last := min(first+pageSize, len(library))
	var links []link
	if last < len(library) {
		links = []link{{"next", s.prefix + "/books" + path + "?page=" + strconv.Itoa(last/pageSize), acquisition}}
	}
	library = library[first:last] // newest first, as CWA lists them

	// An app keeps the shelf as the book's subject and can group by it. It only
	// looks at a book again once the entry's date moves, so a new shelf moves it.
	main := map[string]string{}
	for _, b := range library {
		main[b.UUID] = cwasync.MainShelf(on[b.UUID])
	}
	since, err := s.store.PhoneShelves(r.Context(), a.Key(), main, s.now())
	if err != nil {
		s.failed(w, a, err)
		return
	}
	var entries []entry
	for _, b := range library {
		e := entry{Title: b.Title, ID: "urn:uuid:" + b.UUID, Updated: b.Updated, Summary: b.Summary,
			Links: []link{{"http://opds-spec.org/acquisition", s.prefix + "/books/file/" + b.UUID, "application/epub+zip"}}}
		if b.Cover {
			cover := s.prefix + "/books/cover/" + b.UUID
			e.Links = append(e.Links, link{"http://opds-spec.org/image", cover, "image/jpeg"}, link{"http://opds-spec.org/image/thumbnail", cover, "image/jpeg"})
		}
		if shelf := main[b.UUID]; shelf != "" {
			e.Shelf = []category{{shelf, shelf}}
		}
		if at, err := time.Parse(time.RFC3339, b.Updated); err != nil || at.Before(since[b.UUID]) {
			e.Updated = since[b.UUID].UTC().Format(time.RFC3339)
		}
		for _, name := range b.Authors {
			e.Authors = append(e.Authors, author{name})
		}
		entries = append(entries, e)
	}
	s.send(w, acquisition, path, title, links, entries)
}

// theirs finds a book on one of the reader's own shelves.
func (s *Server) theirs(w http.ResponseWriter, r *http.Request, a accounts.Account) (cwasync.Book, bool) {
	uuid := r.PathValue("uuid")
	shelves, err := s.store.Collections(r.Context(), a.Key())
	if err != nil {
		s.failed(w, a, err)
		return cwasync.Book{}, false
	}
	if !slices.ContainsFunc(shelves, func(c store.Collection) bool { return slices.Contains(c.Items, uuid) }) {
		http.NotFound(w, r)
		return cwasync.Book{}, false
	}
	b, ok, err := s.byUUID(r.Context(), uuid)
	if err != nil {
		s.failed(w, a, err)
	} else if !ok {
		http.NotFound(w, r)
	}
	return b, ok && err == nil
}

func (s *Server) file(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	b, ok := s.theirs(w, r, a)
	if !ok {
		return
	}
	f, err := s.files.open(r.Context(), b, "epub")
	if err != nil {
		s.failed(w, a, err)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		s.failed(w, a, err)
		return
	}
	// The phone names the book by this from now on, so it's saved first.
	sum, err := checksum(f, info.Size())
	if err == nil {
		err = s.store.PutPhoneFile(r.Context(), sum, b.UUID)
	}
	if err != nil {
		s.failed(w, a, err)
		return
	}
	w.Header().Set("Content-Type", "application/epub+zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\"book.epub\"; filename*=UTF-8''"+url.PathEscape(strings.ReplaceAll(b.Title, "/", "-"))+".epub")
	http.ServeContent(w, r, "", time.Time{}, f)
}

func (s *Server) cover(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	b, ok := s.theirs(w, r, a)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	if err := s.cwa.Cover(r.Context(), b.ID, w); err != nil {
		log.Printf("phone %s: %v", a.Key(), err)
		http.Error(w, "no cover", http.StatusBadGateway)
	}
}
