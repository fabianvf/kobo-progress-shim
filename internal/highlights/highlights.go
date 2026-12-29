// Package highlights saves the highlights and notes readers make on their Kobo
// in the library's books, and gives them back when the Kobo asks. It answers for
// Kobo's "reading services", which CWA points the Kobo at when its annotation
// sync is on. Kobo doesn't know the library's books, and a Kobo that's told a
// book has no highlights deletes the ones it has.
//
// Anything that isn't a highlight in one of the library's books, by a reader who
// turned this on, goes to Kobo and back unchanged.
package highlights

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

// KoboURL is where these requests go without the shim.
const KoboURL = "https://readingservices.kobo.com"

const (
	maxBody  = 16 << 20
	maxPages = 50
	// koboWait is short enough that the Kobo is still there for the answer.
	koboWait = 10 * time.Second
	// listFor is how long the library's list is trusted to say a book isn't in it.
	listFor = time.Minute
)

type Accounts interface {
	ByKey(key string) (accounts.Account, bool)
}

type Library interface {
	Books(ctx context.Context) ([]cwasync.Book, error)
}

type Server struct {
	cwa      Library
	accounts Accounts
	store    *store.Store
	kobo     *url.URL
	client   *http.Client
	forward  http.Handler
	logins   *logins
	now      func() time.Time

	mu     sync.Mutex
	listed map[string]cwasync.Book // by lower case uuid, nil until first read
	when   time.Time
}

func New(ctx context.Context, cwa Library, registry Accounts, books *store.Store, kobo string) (*Server, error) {
	base, err := url.Parse(kobo)
	if err != nil {
		return nil, err
	}
	s := &Server{cwa: cwa, accounts: registry, store: books, kobo: base, now: time.Now,
		logins: &logins{store: books, by: map[string]store.KoboLogin{}},
		client: &http.Client{Timeout: koboWait, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	saved, err := books.KoboLogins(ctx, s.now().Add(-keepLogins))
	if err != nil {
		return nil, err
	}
	for _, l := range saved {
		s.logins.by[l.Hash] = l
	}
	s.forward = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = base.Scheme, base.Host, base.Host
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			r.Out.Header = koboHeaders(r.Out.Header)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("highlights: Kobo didn't answer: %v", bare(err))
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return s, nil
}

// bare drops the address from an error, since a query can hold a secret.
func bare(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		return u.Err
	}
	return err
}

// koboHeaders is what the Kobo sent, less what's between it and us: CWA's
// session, and what the tunnel added.
func koboHeaders(in http.Header) http.Header {
	out := in.Clone()
	for name := range out {
		if strings.HasPrefix(name, "X-Forwarded-") || strings.HasPrefix(name, "Cf-") {
			delete(out, name)
		}
	}
	for _, name := range []string{"Cookie", "Forwarded", "X-Real-Ip", "Cdn-Loop", "Connection"} {
		out.Del(name)
	}
	return out
}

// ours are the paths a Kobo asks its reading services host for. Its case is
// ignored, because Cloudflare Access ignores it too: a path let past the sign-in
// must never reach CWA by being spelled another way.
var ours = []string{"/api/v3/", "/api/userstorage/", "/api/v1/overdrive/"}

var annotationsPath = regexp.MustCompile(`(?i)^/api/v3/content/([0-9a-f-]{36})/annotations/?$`)

// Wrap answers the Kobo's reading services requests and leaves the rest to next.
func (s *Server) Wrap(next http.Handler) http.Handler {
	answer := learn(http.HandlerFunc(s.answer))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isOurs(r.URL.Path) {
			answer.ServeHTTP(w, r)
			return
		}
		path := strings.ToLower(r.URL.Path)
		if strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, "/api/v1/") {
			// Maybe another path a Kobo expects its reading services host to have.
			// Not /api/v1, which every page of CWA 5.0 calls.
			log.Printf("learn: %s %s went to CWA", r.Method, r.URL.EscapedPath())
		}
		s.watch(w, r, next)
	})
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	path := strings.ToLower(r.URL.Path)
	m := annotationsPath.FindStringSubmatch(r.URL.Path)
	switch {
	case m != nil && (r.Method == http.MethodGet || r.Method == http.MethodPatch):
		s.annotations(w, r, strings.ToLower(m[1]))
	case r.Method == http.MethodPost && strings.TrimSuffix(path, "/") == "/api/v3/content/checkforchanges":
		s.checkForChanges(w, r)
	default:
		s.forward.ServeHTTP(w, r)
	}
}

// reader is who's asking, and whether they turned this on.
func (s *Server) reader(r *http.Request) (user string, known, on bool, err error) {
	user, known = s.logins.who(r, s.now())
	if !known {
		return "", false, false, nil
	}
	on, err = s.store.HighlightsOn(r.Context(), user)
	return user, true, on, err
}

// book says whether id is one of the library's. An error means it can't be
// ruled out, and then nothing may tell the Kobo it has no highlights.
func (s *Server) book(ctx context.Context, id string) (cwasync.Book, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.listed[id]
	if ok {
		return b, true, nil
	}
	var failed error
	if s.listed == nil || s.now().Sub(s.when) >= listFor {
		ctx, cancel := context.WithTimeout(ctx, koboWait)
		defer cancel()
		list, err := s.cwa.Books(ctx)
		if err == nil {
			s.listed, s.when = map[string]cwasync.Book{}, s.now()
			for _, b := range list {
				s.listed[strings.ToLower(b.UUID)] = b
			}
			if b, ok = s.listed[id]; ok {
				return b, true, nil
			}
		}
		failed = err
	}
	// Taken out of CWA, but still on a Kobo with highlights in it.
	if has, err := s.store.HasHighlights(ctx, id); err != nil || has {
		return cwasync.Book{}, has, err
	}
	return cwasync.Book{}, false, failed
}

// later refuses for now, which leaves the Kobo to try again.
func later(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	w.WriteHeader(http.StatusServiceUnavailable)
}

func (s *Server) annotations(w http.ResponseWriter, r *http.Request, id string) {
	user, known, on, err := s.reader(r)
	if err != nil {
		log.Printf("highlights: %v", err)
		later(w)
		return
	}
	if known && !on {
		s.forward.ServeHTTP(w, r)
		return
	}
	b, ok, err := s.book(r.Context(), id)
	switch {
	case err != nil:
		log.Printf("highlights: can't tell whose book %s is: %v", id, err)
		later(w)
	case !ok:
		s.forward.ServeHTTP(w, r)
	case !known:
		log.Printf("highlights: %s for library book %s from a Kobo not seen syncing yet", r.Method, id)
		later(w)
	case r.Method == http.MethodPatch:
		s.save(w, r, user, id, b)
	default:
		s.give(w, r, user, id, b)
	}
}

type annotation struct {
	ID          string          `json:"id"`
	Type        string          `json:"type"`
	Attachments json.RawMessage `json:"attachments"`
}

func parse(raw []json.RawMessage, id string, b cwasync.Book) ([]store.Highlight, string, error) {
	var out []store.Highlight
	kinds, attached := map[string]int{}, 0
	for _, one := range raw {
		var a annotation
		if err := json.Unmarshal(one, &a); err != nil || a.ID == "" {
			return nil, "", errors.New("a highlight with no id")
		}
		kinds[a.Type]++
		if at := string(a.Attachments); at != "" && at != "{}" && at != "[]" && at != "null" {
			attached++
		}
		out = append(out, store.Highlight{EntitlementID: id, ID: a.ID, Title: b.Title, Authors: b.Authors, Raw: one})
	}
	return out, fmt.Sprintf("%v, %d with attachments", kinds, attached), nil
}

// save keeps what the Kobo changed before Kobo hears of it. The Kobo sends
// again whatever wasn't accepted, so nothing is accepted unsaved.
func (s *Server) save(w http.ResponseWriter, r *http.Request, user, id string, b cwasync.Book) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		log.Printf("highlights %s: reading: %v", user, err)
		later(w)
		return
	}
	var change struct {
		Updated []json.RawMessage `json:"updatedAnnotations"`
		Deleted []string          `json:"deletedAnnotationIds"`
	}
	err = json.Unmarshal(body, &change)
	var list []store.Highlight
	var kinds string
	if err == nil {
		list, kinds, err = parse(change.Updated, id, b)
	}
	if err == nil {
		err = s.store.SaveHighlights(r.Context(), user, list, id, change.Deleted)
	}
	if err != nil {
		log.Printf("highlights %s: %d bytes for book %s not saved: %v", user, len(body), id, err)
		later(w)
		return
	}
	log.Printf("highlights %s: book %s, saved %s, deleted %d", user, id, kinds, len(change.Deleted))
	// Kobo gets it as well, as it would without us, so turning this off doesn't
	// leave Kobo with less than it would have had.
	status := 0
	resp, err := s.ask(r, http.MethodPatch, r.URL.RawQuery, body)
	if err == nil {
		status = resp.StatusCode
		resp.Body.Close()
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		// Passed on, or the Kobo never renews its login. It sends this again.
		w.WriteHeader(status)
		return
	}
	if status < 200 || status >= 300 {
		log.Printf("highlights %s: Kobo didn't take book %s: status %d, %v", user, id, status, bare(err))
	}
	w.WriteHeader(http.StatusNoContent)
}

// give answers with everything known: what's saved, and anything only Kobo has.
// The Kobo replaces a book's highlights with this, so it never gets an error or a
// partial list from Kobo, and never a "not modified", which empties the book too.
func (s *Server) give(w http.ResponseWriter, r *http.Request, user, id string, b cwasync.Book) {
	found, koboErr := s.fromKobo(r, id)
	list, _, err := parse(found, id, b)
	if err != nil {
		koboErr, list = err, nil
	}
	if len(list) > 0 {
		if err := s.store.AddHighlights(r.Context(), user, list); err != nil {
			log.Printf("highlights %s: saving Kobo's for book %s: %v", user, id, err)
			later(w)
			return
		}
	}
	saved, err := s.store.Highlights(r.Context(), user, id)
	if err != nil {
		log.Printf("highlights %s: %v", user, err)
		later(w)
		return
	}
	log.Printf("highlights %s: book %s, gave %d, Kobo had %d (%v)", user, id, len(saved), len(list), bare(koboErr))
	answer := struct {
		Annotations []json.RawMessage `json:"annotations"`
		Next        *string           `json:"nextPageOffsetToken"`
	}{Annotations: []json.RawMessage{}}
	for _, h := range saved {
		answer.Annotations = append(answer.Annotations, h.Raw)
	}
	body, err := json.Marshal(answer)
	if err != nil {
		log.Printf("highlights %s: %v", user, err)
		later(w)
		return
	}
	sum := sha256.Sum256(body)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:16])+`"`)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Write(body)
}

// ask sends Kobo the Kobo's own request, under its own login.
func (s *Server) ask(r *http.Request, method, query string, body []byte) (*http.Response, error) {
	target := *s.kobo
	target.Path, target.RawQuery = r.URL.Path, query
	req, err := http.NewRequestWithContext(r.Context(), method, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = koboHeaders(r.Header)
	// Go undoes compression only when it asked for it. A "not modified" would be
	// no answer, so nothing that allows one is passed on.
	for _, name := range []string{"Accept-Encoding", "Content-Length", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"} {
		req.Header.Del(name)
	}
	return s.client.Do(req)
}

// fromKobo reads every page Kobo has for a book. With an error, what it returns
// is still real, only maybe not all.
func (s *Server) fromKobo(r *http.Request, id string) ([]json.RawMessage, error) {
	var out []json.RawMessage
	query := url.Values{"limit": {"100"}}
	deadline := s.now().Add(koboWait)
	for range maxPages {
		resp, err := s.ask(r, http.MethodGet, query.Encode(), nil)
		if err != nil {
			return out, err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
		if err != nil {
			return out, err
		}
		if resp.StatusCode != http.StatusOK {
			return out, fmt.Errorf("status %d", resp.StatusCode)
		}
		var page struct {
			Annotations []json.RawMessage `json:"annotations"`
			Next        string            `json:"nextPageOffsetToken"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return out, errors.New("an answer that isn't highlights")
		}
		out = append(out, page.Annotations...)
		if page.Next == "" {
			return out, nil
		}
		if s.now().After(deadline) {
			break
		}
		query.Set("pageOffsetToken", page.Next)
	}
	return out, errors.New("too many pages")
}

// checkForChanges asks Kobo which books' highlights changed elsewhere, leaving
// out the library's, which Kobo can't know about. Being named makes the Kobo
// fetch a book's highlights again.
func (s *Server) checkForChanges(w http.ResponseWriter, r *http.Request) {
	_, known, on, err := s.reader(r)
	if err == nil && known && !on {
		s.forward.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		later(w)
		return
	}
	var asked []json.RawMessage
	if err := json.Unmarshal(body, &asked); err != nil {
		log.Printf("highlights: a check for changes that isn't a list, %d bytes", len(body))
		s.passOn(w, r, body)
		return
	}
	left := []json.RawMessage{}
	for _, one := range asked {
		var entry struct {
			ContentID string `json:"ContentId"`
		}
		if err := json.Unmarshal(one, &entry); err == nil {
			if _, ok, err := s.book(r.Context(), strings.ToLower(entry.ContentID)); ok || err != nil {
				continue
			}
		}
		left = append(left, one)
	}
	switch len(left) {
	case len(asked):
		s.passOn(w, r, body)
	case 0:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		io.WriteString(w, "[]")
	default:
		body, err := json.Marshal(left)
		if err != nil {
			later(w)
			return
		}
		s.passOn(w, r, body)
	}
}

// passOn forwards a request whose body was already read.
func (s *Server) passOn(w http.ResponseWriter, r *http.Request, body []byte) {
	out := r.Clone(r.Context())
	out.Body, out.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	s.forward.ServeHTTP(w, out)
}

// Unavailable refuses reading services requests when this couldn't start. Left to
// next, CWA would answer that every book has no highlights, and Kobos would
// delete theirs.
func Unavailable(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isOurs(r.URL.Path) {
			later(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isOurs(path string) bool {
	path = strings.ToLower(path) + "/"
	return slices.ContainsFunc(ours, func(p string) bool { return strings.HasPrefix(path, p) })
}
