package phone

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
)

// Login is what a reader types into the app on their phone. It opens only this
// package's feed, downloads and places, never CWA, Hardcover or setup.
type Login struct {
	Username string    `json:"username"`
	Password string    `json:"password"`
	Seen     time.Time `json:"-"`
}

// Login returns the reader's phone login, false if they have none.
func (s *Server) Login(ctx context.Context, user string) (Login, bool, error) {
	all, err := s.store.PhoneLogins(ctx)
	if err != nil {
		return Login{}, false, err
	}
	for _, saved := range all {
		if saved.User == user {
			l, err := s.unseal(saved.Sealed)
			l.Seen = saved.Seen
			return l, err == nil, err
		}
	}
	return Login{}, false, nil
}

var unsafeName = regexp.MustCompile(`[^a-z0-9]+`)

// NewLogin makes the reader a login, replacing any they had, which stops
// working at once.
func (s *Server) NewLogin(ctx context.Context, user string) error {
	a, ok := s.account(user)
	if !ok {
		return errors.New("phone: no such account")
	}
	name := a.CWAUser
	if name == "" {
		name = a.Name
	}
	name = strings.Trim(unsafeName.ReplaceAllString(strings.ToLower(name), "-"), "-")
	plain, err := json.Marshal(Login{
		Username: strings.TrimPrefix(name+"-"+user[:4], "-"),
		Password: strings.ToLower(rand.Text()), // 130 random bits, and typeable
	})
	if err != nil {
		return err
	}
	sealed, err := s.accounts.Seal(plain)
	if err != nil {
		return err
	}
	return s.store.PutPhoneLogin(ctx, user, sealed)
}

func (s *Server) RemoveLogin(ctx context.Context, user string) error {
	return s.store.PutPhoneLogin(ctx, user, nil)
}

func (s *Server) unseal(sealed []byte) (Login, error) {
	plain, err := s.accounts.Open(sealed)
	if err != nil {
		return Login{}, errors.New("phone: a saved login doesn't open with this key")
	}
	var l Login
	return l, json.Unmarshal(plain, &l)
}

// account finds the reader. Phones need a real one, with its own CWA token.
func (s *Server) account(user string) (accounts.Account, bool) {
	a, ok := s.accounts.ByKey(user)
	return a, ok && a.KoboToken != "" && a.Key() == user && len(user) >= 4
}

// authenticate accepts HTTP basic auth, for the feed, the token bearer gives, or
// KOReader's own headers, which carry the password's MD5.
func (s *Server) authenticate(r *http.Request) (accounts.Account, bool) {
	username, password, basic := r.BasicAuth()
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		plain, err := base64.StdEncoding.DecodeString(token)
		if err != nil {
			return accounts.Account{}, false
		}
		username, password, basic = strings.Cut(string(plain), ":")
	} else if !basic {
		username, password = r.Header.Get("X-Auth-User"), r.Header.Get("X-Auth-Key")
	}
	return s.check(r.Context(), username, password, !basic)
}

// check finds whose login it is. hashed means the password is its MD5.
func (s *Server) check(ctx context.Context, username, password string, hashed bool) (accounts.Account, bool) {
	if username == "" || password == "" {
		return accounts.Account{}, false
	}
	all, err := s.store.PhoneLogins(ctx)
	if err != nil {
		return accounts.Account{}, false
	}
	for _, saved := range all {
		l, err := s.unseal(saved.Sealed)
		if err != nil || l.Password == "" || !strings.EqualFold(l.Username, username) {
			continue
		}
		want := l.Password
		if hashed {
			sum := md5.Sum([]byte(want))
			want = hex.EncodeToString(sum[:])
		}
		if subtle.ConstantTimeCompare([]byte(want), []byte(password)) != 1 {
			return accounts.Account{}, false
		}
		if now := s.now(); now.Sub(saved.Seen) > time.Minute {
			s.store.SawPhone(ctx, saved.User, now)
		}
		return s.account(saved.User)
	}
	return accounts.Account{}, false
}
