package highlights

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

// keepLogins is how long a login unseen is remembered.
const keepLogins = 30 * 24 * time.Hour

var koboPath = regexp.MustCompile(`^/kobo/([^/]+)/`)

// logins learns whose Kobo is whose. Highlight requests carry no CWA token, but
// they do carry CWA's session cookie and Kobo's own login, and the same Kobo's
// ordinary requests carry those beside the token. Only hashes are kept.
type logins struct {
	store *store.Store
	mu    sync.Mutex
	by    map[string]store.KoboLogin
}

func hash(kind, value string) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + value))
	return hex.EncodeToString(sum[:])
}

// proofs are the hashes of what identifies the Kobo, the surest first. The
// device id isn't one, because it isn't a secret.
func proofs(cookies []*http.Cookie, h http.Header) []string {
	var out []string
	for _, c := range cookies {
		if len(c.Value) >= 16 {
			out = append(out, hash("cookie "+c.Name, c.Value))
		}
	}
	for _, name := range []string{"X-Kobo-Userkey", "Authorization"} {
		if v := h.Get(name); len(v) >= 16 {
			out = append(out, hash(name, v))
		}
	}
	return out
}

// learn saves that these belong to user. One already seen for someone else
// proves nothing, such as a placeholder CWA gives every Kobo, so it's kept as
// nobody's.
func (l *logins) learn(ctx context.Context, user string, hashes []string, now time.Time) {
	var changed []store.KoboLogin
	l.mu.Lock()
	for _, h := range hashes {
		was, ok := l.by[h]
		is := store.KoboLogin{Hash: h, User: user, Seen: now}
		if ok && was.User != user && now.Sub(was.Seen) < keepLogins {
			is.User = ""
		}
		if ok && was.User == is.User && now.Sub(was.Seen) < 24*time.Hour {
			continue
		}
		l.by[h] = is
		changed = append(changed, is)
	}
	for h, saved := range l.by {
		if len(changed) > 0 && now.Sub(saved.Seen) >= keepLogins {
			delete(l.by, h)
		}
	}
	l.mu.Unlock()
	for _, is := range changed {
		if err := l.store.PutKoboLogin(ctx, is); err != nil {
			log.Printf("highlights: saving a login: %v", err)
			return
		}
	}
}

func (l *logins) who(r *http.Request, now time.Time) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, h := range proofs(r.Cookies(), r.Header) {
		if saved, ok := l.by[h]; ok && saved.User != "" && now.Sub(saved.Seen) < keepLogins {
			return saved.User, true
		}
	}
	return "", false
}

// watch passes a request on and then learns from it. It only reads, after the
// Kobo has its answer.
func (s *Server) watch(w http.ResponseWriter, r *http.Request, next http.Handler) {
	seen := proofs(r.Cookies(), r.Header)
	path := koboPath.FindStringSubmatch(r.URL.Path)
	next.ServeHTTP(w, r)
	if path == nil {
		return
	}
	a, ok := s.accounts.ByKey(accounts.Key(path[1]))
	if !ok || a.Key() != accounts.Key(path[1]) {
		return // a made-up token, which must not claim anyone's login
	}
	given := (&http.Response{Header: w.Header()}).Cookies()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	s.logins.learn(ctx, a.Key(), append(seen, proofs(given, nil)...), s.now())
}
