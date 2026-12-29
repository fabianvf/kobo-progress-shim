package cwasync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Session is a signed-in CWA web session, using its JSON API (/api/v1, CWA 5.0
// and later). The Kobo API and OPDS cover everything else, so this is only for
// what needs a login: marking a shelf to sync, which only its owner can do, a
// reader's Kobo token, which only they can ask for, and the admin steps that set
// up a user. Its errors never carry what was sent.
type Session struct {
	base *url.URL
	http *http.Client
}

// apiError is a request CWA refused. The message is CWA's own text.
type apiError struct {
	op            string
	status        int
	code, message string
}

func (e *apiError) Error() string {
	if e.code == "" {
		return fmt.Sprintf("cwa: %s: status %d", e.op, e.status)
	}
	return fmt.Sprintf("cwa: %s: %s (%s)", e.op, e.message, e.code)
}

// Login starts a session. CWA allows 3 a minute and 40 a day for one username.
func Login(ctx context.Context, base *url.URL, user, password string) (*Session, error) {
	s := &Session{base: base, http: &http.Client{
		Jar:           &oneHostJar{cookies: map[string]*http.Cookie{}},
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	body := map[string]any{"username": user, "password": password}
	if err := s.call(ctx, "login", http.MethodPost, "auth/login", body, nil); err != nil {
		return nil, err
	}
	return s, nil
}

// CreateSyncedShelf makes a private shelf marked to sync to the Kobo, or marks
// the user's own shelf of that name. Its uuid comes from the Kobo API
// afterwards, which returns an existing shelf by name.
func (s *Session) CreateSyncedShelf(ctx context.Context, name string) error {
	err := s.call(ctx, "creating shelf", http.MethodPost, "shelves", map[string]any{"name": name, "kobo_sync": true}, nil)
	var refused *apiError
	if errors.As(err, &refused) && refused.code == "duplicate_name" {
		return s.MarkShelfSynced(ctx, name)
	}
	return err
}

// MarkShelfSynced turns on "sync to Kobo" for the session user's shelf of this
// name, for a shelf the Kobo API made, which starts without it.
func (s *Session) MarkShelfSynced(ctx context.Context, name string) error {
	id, err := s.shelfID(ctx, name)
	if err != nil {
		return err
	}
	return s.call(ctx, "marking shelf to sync", http.MethodPatch, "shelves/"+strconv.Itoa(id), map[string]any{"kobo_sync": true}, nil)
}

// shelfID finds the user's own private shelf. The list has other people's
// public shelves too, which can have the same name.
func (s *Session) shelfID(ctx context.Context, name string) (int, error) {
	var out struct {
		Items []struct {
			ID     int    `json:"id"`
			Name   string `json:"name"`
			Owner  bool   `json:"is_owner"`
			Public bool   `json:"is_public"`
		} `json:"items"`
	}
	if err := s.call(ctx, "reading shelves", http.MethodGet, "shelves", nil, &out); err != nil {
		return 0, err
	}
	for _, sh := range out.Items {
		if sh.Owner && !sh.Public && sh.Name == name {
			return sh.ID, nil
		}
	}
	return 0, fmt.Errorf("cwa: no shelf named %q", name)
}

// NewUser is what the robot needs to set up someone's CWA account.
type NewUser struct {
	Name     string
	Email    string
	Password string
}

// readerRoles are what the shim needs a reader to have: downloading their books
// and editing their own shelves.
var readerRoles = map[string]bool{"download": true, "viewer": true, "edit_shelfs": true}

// CreateUser makes a CWA user who can download and edit their own shelves, with
// only shelves syncing to their Kobo, and returns their id.
func (s *Session) CreateUser(ctx context.Context, u NewUser) (int, error) {
	var out struct {
		ID int `json:"id"`
	}
	err := s.call(ctx, "creating user", http.MethodPost, "admin/users", map[string]any{
		"name": u.Name, "email": u.Email, "password": u.Password, "roles": readerRoles,
		"kobo_only_shelves_sync": true, "default_language": "all", "locale": "en",
	}, &out)
	if err == nil && out.ID == 0 {
		err = errors.New("cwa: creating user: unexpected response")
	}
	return out.ID, err
}

// UserByEmail finds a CWA user by email, as a reader's own authentik sign-in
// makes them before they ever reach setup. CWA links an OAuth sign-in to a user
// with the same username or email.
func (s *Session) UserByEmail(ctx context.Context, email string) (int, string, bool, error) {
	var out struct {
		Items []struct {
			ID    int    `json:"id"`
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"items"`
	}
	if err := s.call(ctx, "listing users", http.MethodGet, "admin/users?per_page=200&q="+url.QueryEscape(email), nil, &out); err != nil {
		return 0, "", false, err
	}
	for _, u := range out.Items {
		if u.Email != "" && strings.EqualFold(u.Email, email) {
			return u.ID, u.Name, true, nil
		}
	}
	return 0, "", false, nil
}

// AdoptUser readies an existing CWA user for the shim, as CreateUser makes a new
// one: a password only the shim knows, so it can mark the reader's shelves to
// sync, the roles that needs, and only shelves syncing to their Kobo. The reader
// keeps signing in with authentik. CWA changes only the fields and roles sent.
func (s *Session) AdoptUser(ctx context.Context, id int, password string) error {
	return s.call(ctx, "saving user", http.MethodPatch, "admin/users/"+strconv.Itoa(id), map[string]any{
		"password": password, "roles": readerRoles, "kobo_only_shelves_sync": true,
	}, nil)
}

// DeleteUser removes a CWA user with their shelves and read status, for undoing
// a setup. CWA refuses to delete the last admin.
func (s *Session) DeleteUser(ctx context.Context, id int) error {
	return s.call(ctx, "deleting user", http.MethodDelete, "admin/users/"+strconv.Itoa(id), nil, nil)
}

var koboToken = regexp.MustCompile(`^[0-9a-f]{32}$`)

// KoboToken returns the session user's own Kobo sync token, making one if they
// have none. An admin can't ask for someone else's.
func (s *Session) KoboToken(ctx context.Context) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	if err := s.call(ctx, "reading Kobo token", http.MethodPost, "auth/me/kobo-token", nil, &out); err != nil {
		return "", err
	}
	if !koboToken.MatchString(out.Token) {
		return "", errors.New("cwa: reading Kobo token: unexpected response")
	}
	return out.Token, nil
}

// call makes one API request, with a CSRF token first if it changes something.
func (s *Session) call(ctx context.Context, op, method, path string, body, out any) error {
	csrf := ""
	if method != http.MethodGet {
		var token struct {
			CSRF string `json:"csrf_token"`
		}
		if err := s.send(ctx, op, http.MethodGet, "auth/csrf", "", nil, &token); err != nil {
			return err
		}
		csrf = token.CSRF
	}
	return s.send(ctx, op, method, path, csrf, body, out)
}

func (s *Session) send(ctx context.Context, op, method, path, csrf string, body, out any) error {
	target, err := s.base.Parse("api/v1/" + path)
	if err != nil {
		return fmt.Errorf("cwa: %s: bad request", op)
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("cwa: %s: bad request", op)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target.String(), reader)
	if err != nil {
		return fmt.Errorf("cwa: %s: bad request", op)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrf != "" {
		req.Header.Set("X-CSRFToken", csrf)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("cwa: %s: %w", op, unwrapURL(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("cwa: %s: reading response", op)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var refused struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &refused) // not JSON from an older CWA, or a proxy
		return &apiError{op: op, status: resp.StatusCode, code: refused.Error.Code, message: refused.Error.Message}
	}
	if out != nil && json.Unmarshal(data, out) != nil {
		return fmt.Errorf("cwa: %s: unexpected response", op)
	}
	return nil
}

func unwrapURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// oneHostJar keeps a session's cookies for the one CWA it talks to, and sends them
// back even when CWA marks them Secure. CWA does that when it enforces HTTPS or
// OAuth is on, while the shim reaches it over plain HTTP inside the pod, where a
// standard jar would drop them and every login would quietly fail.
type oneHostJar struct {
	mu      sync.Mutex
	cookies map[string]*http.Cookie
}

func (j *oneHostJar) SetCookies(_ *url.URL, cookies []*http.Cookie) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range cookies {
		if c.MaxAge < 0 {
			delete(j.cookies, c.Name)
			continue
		}
		j.cookies[c.Name] = &http.Cookie{Name: c.Name, Value: c.Value}
	}
}

func (j *oneHostJar) Cookies(*url.URL) []*http.Cookie {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []*http.Cookie
	for _, c := range j.cookies {
		out = append(out, c)
	}
	return out
}
