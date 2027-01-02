package setup

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/hardcover"
	"github.com/fabianvf/kobo-progress-shim/internal/phone"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

type fixedIdentity string

func (f fixedIdentity) Email(*http.Request) (string, error) {
	if f == "" {
		return "", errNoIdentity
	}
	return string(f), nil
}

type memStore map[string][]byte

func (m memStore) SealedAccounts(context.Context) (map[string][]byte, error) { return m, nil }
func (m memStore) PutSealedAccount(_ context.Context, email string, sealed []byte) error {
	m[email] = sealed
	return nil
}

type nextUps map[string]bool

func (n nextUps) NextUp(_ context.Context, user string) (bool, error) { return n[user], nil }
func (n nextUps) SetNextUp(_ context.Context, user string, on bool) error {
	n[user] = on
	return nil
}

type choices struct {
	nextUps
	devices map[string]string
}

func (c choices) Device(_ context.Context, user string) (string, error) {
	if d := c.devices[user]; d != "" {
		return d, nil
	}
	return store.Kobo, nil
}

func (c choices) SetDevice(_ context.Context, user, device string) error {
	c.devices[user] = device
	return nil
}

type phones map[string]phone.Login

func (p phones) Login(_ context.Context, user string) (phone.Login, bool, error) {
	l, ok := p[user]
	return l, ok, nil
}

func (p phones) NewLogin(_ context.Context, user string) error {
	p[user] = phone.Login{Username: "reader-1", Password: "pw<" + user}
	return nil
}

func (p phones) RemoveLogin(_ context.Context, user string) error {
	delete(p, user)
	return nil
}

func (p phones) Plugin(_ context.Context, user, library string, w io.Writer) error {
	l, ok := p[user]
	if !ok {
		return errors.New("no login")
	}
	_, err := io.WriteString(w, library+" "+l.Password)
	return err
}

type fakeCWA struct {
	created  []string
	adopted  []string
	taken    map[string]bool
	existing map[string]string // email to the CWA user an authentik sign-in made
}

func (f *fakeCWA) Account(_ context.Context, name, email, password string) (string, string, error) {
	if len(password) < 20 {
		return "", "", errors.New("weak password")
	}
	if user, ok := f.existing[email]; ok {
		f.adopted = append(f.adopted, user)
		return user, "fedcba9876543210fedcba9876543210", nil
	}
	if f.taken[name] {
		return "", "", errors.New("cwa: creating user refused: This username is already taken")
	}
	f.created = append(f.created, name+"/"+email)
	return name, "0123456789abcdef0123456789abcdef", nil
}

func registry(t *testing.T) *accounts.Registry {
	raw := make([]byte, 32)
	rand.Read(raw)
	r, err := accounts.NewRegistry(context.Background(), []accounts.Account{{Name: "fabian", KoboToken: "f", HardcoverToken: "h", Email: "fabian@example.com"}}, memStore{}, base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

type prefixed struct {
	*httptest.Server
	URL string
}

func server(t *testing.T, id Identity, reg *accounts.Registry, cwa CWA) *prefixed {
	hc := func(_ context.Context, token string) (string, error) {
		switch token {
		case "good-key":
			return "brother", nil
		case "expired-key":
			return "", hardcover.ErrRejected
		}
		return "", errors.New("hardcover: status 502")
	}
	seen := func(context.Context, string) (time.Time, error) { return time.Time{}, nil }
	mux := http.NewServeMux()
	New(id, reg, hc, cwa, seen, choices{nextUps{}, map[string]string{}}, "https://library.example").WithPhone(phones{}, "/phone").Register(mux, "/setup")
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return &prefixed{s, s.URL + "/setup/"}
}

func body(t *testing.T, call func() (*http.Response, error)) string {
	t.Helper()
	resp, err := call()
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return string(data)
}

func TestJoiningMakesOneAccount(t *testing.T) {
	reg, cwa := registry(t), &fakeCWA{}
	s := server(t, fixedIdentity("Brother@Example.com"), reg, cwa)
	if page := body(t, func() (*http.Response, error) { return http.Get(s.URL) }); !strings.Contains(page, "Connect Hardcover") || !strings.Contains(page, newKeyURL) {
		t.Fatalf("page = %s", page)
	}
	if page := body(t, func() (*http.Response, error) { return http.PostForm(s.URL, url.Values{"hardcover_key": {"bad"}}) }); !strings.Contains(page, "accept that key") || len(cwa.created) != 0 {
		t.Fatalf("bad key: created %v, page %s", cwa.created, page)
	}
	page := body(t, func() (*http.Response, error) {
		return http.PostForm(s.URL, url.Values{"hardcover_key": {"Bearer good-key"}})
	})
	if !strings.Contains(page, "api_endpoint=https://library.example/kobo/0123456789abcdef0123456789abcdef") || !strings.Contains(page, "as brother") {
		t.Fatalf("page = %s", page)
	}
	body(t, func() (*http.Response, error) { return http.PostForm(s.URL, url.Values{"hardcover_key": {"good-key"}}) })
	if len(cwa.created) != 1 || cwa.created[0] != "brother/Brother@Example.com" {
		t.Fatalf("created = %v", cwa.created)
	}
	a, _, ok := reg.ByEmail("Brother@Example.com")
	if !ok || a.HardcoverToken != "good-key" || a.CWAPassword == "" || a.CWAUser != "brother" {
		t.Fatalf("account = %+v", a)
	}
	// The password is the shim's alone: readers sign in with authentik.
	if page := body(t, func() (*http.Response, error) { return http.Get(s.URL) }); !strings.Contains(page, "<b>Home account</b>") || strings.Contains(page, a.CWAPassword) {
		t.Fatalf("sign-in not shown, or the password is: %s", page)
	}
}

func TestARefusedKeyIsShown(t *testing.T) {
	raw := make([]byte, 32)
	rand.Read(raw)
	reg, err := accounts.NewRegistry(context.Background(), []accounts.Account{{Name: "old", KoboToken: "f", HardcoverToken: "expired-key", Email: "old@example.com"}}, memStore{}, base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatal(err)
	}
	s := server(t, fixedIdentity("old@example.com"), reg, &fakeCWA{})
	if page := body(t, func() (*http.Response, error) { return http.Get(s.URL) }); !strings.Contains(page, "key stopped working") || strings.Contains(page, "Hardcover is connected") {
		t.Fatalf("page = %s", page)
	}
	// Hardcover being down isn't a refusal. The configured account's key "h" gets a 502.
	s = server(t, fixedIdentity("fabian@example.com"), registry(t), &fakeCWA{})
	if page := body(t, func() (*http.Response, error) { return http.Get(s.URL) }); strings.Contains(page, "key stopped working") {
		t.Fatalf("page = %s", page)
	}
}

func TestBarePathRedirects(t *testing.T) {
	s := server(t, fixedIdentity("a@example.com"), registry(t), &fakeCWA{})
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(strings.TrimSuffix(s.URL, "/"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "/setup/" {
		t.Fatalf("status %d, location %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestNoIdentityNoPage(t *testing.T) {
	s := server(t, fixedIdentity(""), registry(t), &fakeCWA{})
	resp, err := http.Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func signed(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	enc := func(v any) string {
		data, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(data)
	}
	head := enc(map[string]string{"alg": "RS256", "kid": "k1"}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(head))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return head + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestAccessChecksTheToken(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	certs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kid": "k1", "kty": "RSA",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	defer certs.Close()
	a := NewAccess(certs.URL, "aud-1")
	good := map[string]any{"aud": []string{"aud-1"}, "iss": certs.URL, "exp": time.Now().Add(time.Hour).Unix(), "email": "B@Example.com"}
	check := func(token string) (string, error) {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Cf-Access-Jwt-Assertion", token)
		return a.Email(r)
	}
	if email, err := check(signed(t, key, good)); err != nil || email != "b@example.com" {
		t.Fatalf("email %q, err %v", email, err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	bad := map[string]map[string]any{"other audience": {"aud": "aud-2"}, "expired": {"exp": time.Now().Add(-time.Minute).Unix()}, "other issuer": {"iss": "https://evil"}}
	for name, change := range bad {
		claims := map[string]any{}
		for k, v := range good {
			claims[k] = v
		}
		for k, v := range change {
			claims[k] = v
		}
		if _, err := check(signed(t, key, claims)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := check(signed(t, other, good)); err == nil {
		t.Error("a token signed by another key was accepted")
	}
	if _, err := check(""); err == nil {
		t.Error("no token accepted")
	}
}

func TestExistingCWAUserIsAdopted(t *testing.T) {
	reg, cwa := registry(t), &fakeCWA{existing: map[string]string{"brother@example.com": "bro"}}
	s := server(t, fixedIdentity("brother@example.com"), reg, cwa)
	page := body(t, func() (*http.Response, error) {
		return http.PostForm(s.URL, url.Values{"hardcover_key": {"good-key"}})
	})
	if !strings.Contains(page, "/kobo/fedcba9876543210fedcba9876543210") || len(cwa.created) != 0 || !slices.Equal(cwa.adopted, []string{"bro"}) {
		t.Fatalf("created %v, adopted %v, page %s", cwa.created, cwa.adopted, page)
	}
	if a, _, _ := reg.ByEmail("brother@example.com"); a.CWAUser != "bro" || a.CWAPassword == "" {
		t.Fatalf("account = %+v", a)
	}
}

func TestTakenNameGetsANumber(t *testing.T) {
	reg, cwa := registry(t), &fakeCWA{taken: map[string]bool{"brother": true}}
	s := server(t, fixedIdentity("brother@work.example"), reg, cwa)
	body(t, func() (*http.Response, error) { return http.PostForm(s.URL, url.Values{"hardcover_key": {"good-key"}}) })
	if a, _, ok := reg.ByEmail("brother@work.example"); !ok || a.CWAUser != "brother-2" {
		t.Fatalf("account = %+v, created %v", a, cwa.created)
	}
}

func TestConfiguredAccountIsShownNotDuplicated(t *testing.T) {
	reg, cwa := registry(t), &fakeCWA{}
	s := server(t, fixedIdentity("Fabian@Example.com"), reg, cwa)
	page := body(t, func() (*http.Response, error) { return http.Get(s.URL) })
	if !strings.Contains(page, "api_endpoint=https://library.example/kobo/f") || strings.Contains(page, `name="hardcover_key"`) {
		t.Fatalf("page = %s", page)
	}
	body(t, func() (*http.Response, error) { return http.PostForm(s.URL, url.Values{"hardcover_key": {"good-key"}}) })
	if len(cwa.created) != 0 || len(reg.All()) != 1 {
		t.Fatalf("created %v, accounts %d", cwa.created, len(reg.All()))
	}
}

func TestNextUpSwitch(t *testing.T) {
	reg := registry(t)
	s := server(t, fixedIdentity("fabian@example.com"), reg, &fakeCWA{})
	if page := body(t, func() (*http.Response, error) { return http.Get(s.URL) }); !strings.Contains(page, "Keep track of the next book") || strings.Contains(page, `value="1" checked`) {
		t.Fatalf("page = %s", page)
	}
	// A configured account can turn it on, since it's kept apart from the account.
	if page := body(t, func() (*http.Response, error) { return http.PostForm(s.URL+"next-up", url.Values{"on": {"1"}}) }); !strings.Contains(page, `value="1" checked`) {
		t.Fatalf("not on: %s", page)
	}
	if page := body(t, func() (*http.Response, error) { return http.PostForm(s.URL+"next-up", url.Values{}) }); strings.Contains(page, `value="1" checked`) {
		t.Fatalf("not off: %s", page)
	}
	// Someone with no account can't turn it on for anyone.
	s = server(t, fixedIdentity("stranger@example.com"), reg, &fakeCWA{})
	if page := body(t, func() (*http.Response, error) { return http.PostForm(s.URL+"next-up", url.Values{"on": {"1"}}) }); !strings.Contains(page, "Connect Hardcover first") {
		t.Fatalf("page = %s", page)
	}
}

func TestPhoneLogin(t *testing.T) {
	reg := registry(t)
	s := server(t, fixedIdentity("fabian@example.com"), reg, &fakeCWA{})
	post := func(do string) string {
		return body(t, func() (*http.Response, error) { return http.PostForm(s.URL+"phone", url.Values{"do": {do}}) })
	}
	if page := body(t, func() (*http.Response, error) { return http.Get(s.URL) }); !strings.Contains(page, "Set up my phone") || strings.Contains(page, "phone-password") {
		t.Fatalf("page = %s", page)
	}
	page := post("new")
	for _, want := range []string{"https://library.example/phone/books", "https://library.example/phone/sync", "reader-1", "pw&lt;" + accounts.Key("f"), "hasn't connected yet"} {
		if !strings.Contains(page, want) {
			t.Errorf("no %q on the page", want)
		}
	}
	if page := post("off"); !strings.Contains(page, "Set up my phone") {
		t.Fatalf("page = %s", page)
	}
	stranger := server(t, fixedIdentity("new@example.com"), reg, &fakeCWA{})
	if page := body(t, func() (*http.Response, error) {
		return http.PostForm(stranger.URL+"phone", url.Values{"do": {"new"}})
	}); !strings.Contains(page, "Connect Hardcover first") {
		t.Fatalf("page = %s", page)
	}
	nobody := server(t, fixedIdentity(""), reg, &fakeCWA{})
	if resp, err := http.PostForm(nobody.URL+"phone", url.Values{"do": {"new"}}); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("resp %v, err %v", resp, err)
	}
}

// A phone's browser starts loading a page as its address is typed, then drops
// that request for the real one.
func TestADroppedRequestDoesNotBlockSigningIn(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	asked := make(chan struct{}, 9)
	certs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		time.Sleep(50 * time.Millisecond)
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kid": "k1", "kty": "RSA",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}}})
	}))
	defer certs.Close()
	a := NewAccess(certs.URL, "aud-1")
	token := signed(t, key, map[string]any{"aud": "aud-1", "iss": certs.URL, "exp": time.Now().Add(time.Hour).Unix(), "email": "b@example.com"})
	ctx, drop := context.WithCancel(context.Background())
	go func() { <-asked; drop() }()
	first := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	first.Header.Set("Cf-Access-Jwt-Assertion", token)
	a.Email(first)
	second := httptest.NewRequest(http.MethodGet, "/", nil)
	second.Header.Set("Cf-Access-Jwt-Assertion", token)
	if email, err := a.Email(second); err != nil || email != "b@example.com" {
		t.Fatalf("email %q, err %v", email, err)
	}
}

func TestKindle(t *testing.T) {
	reg := registry(t)
	s := server(t, fixedIdentity("fabian@example.com"), reg, &fakeCWA{})
	get := func(path string) string {
		return body(t, func() (*http.Response, error) { return http.Get(s.URL + path) })
	}
	post := func(path, key, value string) string {
		return body(t, func() (*http.Response, error) { return http.PostForm(s.URL+path, url.Values{key: {value}}) })
	}
	if page := get(""); !strings.Contains(page, "Point your Kobo") || strings.Contains(page, "Connect your Kindle") {
		t.Fatalf("someone who joined before the choice doesn't see a Kobo: %s", page)
	}
	page := post("device", "device", "kindle")
	for _, no := range []string{"Point your Kobo", "api_endpoint", "your Kobo", "library.koplugin.zip"} {
		if strings.Contains(page, no) {
			t.Errorf("%q on a Kindle reader's page", no)
		}
	}
	if !strings.Contains(page, "jailbreak-wizard") || !strings.Contains(page, "Make my plugin") {
		t.Fatalf("page = %s", page)
	}
	if early := get("library.koplugin.zip"); !strings.Contains(early, "Make my plugin first") {
		t.Fatalf("a plugin with no login: %s", early)
	}
	if page = post("phone", "do", "kindle"); !strings.Contains(page, `href="library.koplugin.zip"`) {
		t.Fatalf("page = %s", page)
	}
	if got := get("library.koplugin.zip"); got != "https://library.example/phone pw<"+accounts.Key("f") {
		t.Fatalf("plugin = %s", got)
	}
	if page = post("device", "device", "both"); !strings.Contains(page, "Point your Kobo") || !strings.Contains(page, "Connect your Kindle") {
		t.Fatalf("both = %s", page)
	}
	for _, id := range []string{"", "stranger@example.com"} {
		other := server(t, fixedIdentity(id), reg, &fakeCWA{})
		if got := body(t, func() (*http.Response, error) { return http.Get(other.URL + "library.koplugin.zip") }); strings.Contains(got, "pw<") {
			t.Errorf("%q got a login", id)
		}
	}
}
