package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/dryrun"
	"github.com/fabianvf/kobo-progress-shim/internal/hardcover"
	"github.com/fabianvf/kobo-progress-shim/internal/highlights"
	"github.com/fabianvf/kobo-progress-shim/internal/phone"
	"github.com/fabianvf/kobo-progress-shim/internal/setup"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
	"github.com/fabianvf/kobo-progress-shim/internal/wanted"
)

// loadAccounts reads the configured accounts and any made through setup, which
// needs ACCOUNTS_KEY to open. A bad key leaves only the configured ones.
func loadAccounts(books *store.Store) *accounts.Registry {
	ctx := context.Background()
	fixed, err := accounts.Load()
	if err != nil {
		log.Printf("no configured accounts: %v", err)
	}
	registry, err := accounts.NewRegistry(ctx, fixed, books, os.Getenv("ACCOUNTS_KEY"))
	if err != nil {
		log.Printf("setup accounts unavailable: %v", err)
		registry, _ = accounts.NewRegistry(ctx, fixed, books, "")
	}
	if all := registry.All(); len(all) == 1 && all[0].Key() != accounts.Any {
		if err := books.AdoptUnowned(ctx, all[0].Key()); err != nil {
			log.Printf("adopting saved books: %v", err)
		}
	}
	withKobo := 0
	for _, a := range registry.All() {
		if a.KoboToken != "" {
			withKobo++
		}
	}
	log.Printf("accounts: %d, %d with a Kobo token, setup %v", len(registry.All()), withKobo, registry.SetupEnabled())
	return registry
}

// clients keeps one Hardcover client per token, so each keeps its own spacing.
type clients struct {
	mu sync.Mutex
	by map[string]*hardcover.Client
}

func newClients() *clients { return &clients{by: map[string]*hardcover.Client{}} }

func (c *clients) get(token string) *hardcover.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if client, ok := c.by[token]; ok {
		return client
	}
	client := hardcover.New(token)
	c.by[token] = client
	return client
}

// startSync runs the CWA sync, Want to Read downloads and the setup page, each
// only when what it needs is configured. None of it is on the Kobo's path.
//
// The returned func starts phone reading once there's a worker to report to. It
// comes later because the worker needs the sync first.
func startSync(upstream *url.URL, books *store.Store, registry *accounts.Registry, hc *clients, dryRun bool) (dryrun.Collections, func(phone.Reporter)) {
	noPhone := func(phone.Reporter) {}
	robot, password := os.Getenv("CWA_USER"), os.Getenv("CWA_PASSWORD")
	if robot == "" || password == "" {
		log.Print("cwa sync off: no CWA_USER and CWA_PASSWORD")
		return nil, noPhone
	}
	base, err := url.Parse(strings.TrimSuffix(env("CWA_URL", upstream.String()), "/") + "/")
	interval, durErr := time.ParseDuration(env("CWA_SYNC_INTERVAL", "1h"))
	if err != nil || durErr != nil || interval < time.Minute {
		log.Print("cwa sync off: bad CWA_URL or CWA_SYNC_INTERVAL")
		return nil, noPhone
	}
	var downloads cwasync.Downloader
	if llURL, key := os.Getenv("LL_URL"), os.Getenv("LL_API_KEY"); llURL != "" && key != "" {
		if llBase, err := url.Parse(strings.TrimSuffix(llURL, "/") + "/"); err == nil {
			viaHardcover := os.Getenv("LL_SOURCE") == "HardCover"
			downloads = wanted.New(wanted.NewOpenLibrary(), wanted.NewLazyLibrarian(llBase, key), books, viaHardcover, dryRun)
			log.Printf("want to read downloads on, through %s", map[bool]string{true: "LazyLibrarian's Hardcover source", false: "OpenLibrary"}[viaHardcover])
		}
	}
	synced := func() []cwasync.Account {
		var out []cwasync.Account
		for _, a := range registry.All() {
			if a.KoboToken != "" {
				out = append(out, cwasync.Account{Key: a.Key(), KoboToken: a.KoboToken, Hardcover: hc.get(a.HardcoverToken), CWAUser: a.CWAUser, CWAPassword: a.CWAPassword})
			}
		}
		return out
	}
	log.Printf("cwa sync every %s", interval)
	team, aud, public := os.Getenv("ACCESS_TEAM"), os.Getenv("ACCESS_AUD"), os.Getenv("PUBLIC_URL")
	setupURL := ""
	if public != "" {
		setupURL = strings.TrimSuffix(public, "/") + "/" + strings.Trim(env("SETUP_PATH", "/setup/"), "/")
	}
	syncer := cwasync.New(cwasync.NewCWA(base, robot, password), &shelves{base: base}, downloads, books, synced, dryRun).WithSetup(setupURL)
	go syncer.Run(context.Background(), 2*time.Minute, interval)

	if !registry.SetupEnabled() || team == "" || aud == "" || public == "" {
		log.Print("setup page off: needs ACCOUNTS_KEY, ACCESS_TEAM, ACCESS_AUD and PUBLIC_URL")
		return syncer, noPhone
	}
	username := func(ctx context.Context, token string) (string, error) { return hardcover.New(token).Username(ctx) }
	mux := http.NewServeMux()
	page := setup.New(setup.NewAccess(team, aud), registry, username, robotAdmin{base, robot, password}, books.LastEvent, books, public)
	return syncer, func(worker phone.Reporter) {
		// Off unless PHONE_ADDR is set: its path has to skip Cloudflare Access,
		// since a reading app can't sign in there.
		if addr := os.Getenv("PHONE_ADDR"); addr != "" {
			path := env("PHONE_PATH", "/phone")
			phones := phone.New(cwasync.NewCWA(base, robot, password), registry, books, worker, path, env("PHONE_CACHE", "/data/phone"), 256<<20, dryRun)
			page.WithPhone(phones, path)
			server := &http.Server{Addr: addr, Handler: phones.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
			go phones.Run(context.Background())
			go func() { log.Print(server.ListenAndServe()) }()
			log.Print("phone reading on")
		}
		if os.Getenv("HIGHLIGHTS") == "on" {
			page.WithHighlights(books)
		}
		page.Register(mux, env("SETUP_PATH", "/setup/"))
		go func() { log.Print(http.ListenAndServe(env("SETUP_ADDR", ":8082"), mux)) }()
		log.Print("setup page on")
	}
}

// startHighlights needs CWA only to tell the library's books from Kobo's.
func startHighlights(upstream *url.URL, books *store.Store, registry *accounts.Registry) (*highlights.Server, error) {
	robot, password := os.Getenv("CWA_USER"), os.Getenv("CWA_PASSWORD")
	if robot == "" || password == "" {
		return nil, errors.New("no CWA_USER and CWA_PASSWORD")
	}
	base, err := url.Parse(strings.TrimSuffix(env("CWA_URL", upstream.String()), "/") + "/")
	if err != nil {
		return nil, errors.New("bad CWA_URL")
	}
	return highlights.New(context.Background(), cwasync.NewCWA(base, robot, password), registry, books, highlights.KoboURL)
}

// shelves makes shelves that sync, which only their owner can do. It keeps each
// user's session, because CWA allows one username 3 logins a minute and a new
// reader can have more collections than that.
type shelves struct {
	base     *url.URL
	mu       sync.Mutex
	sessions map[string]*cwasync.Session
}

func (s *shelves) CreateSyncedShelf(ctx context.Context, user, password, name string) error {
	return s.as(ctx, user, password, func(c *cwasync.Session) error { return c.CreateSyncedShelf(ctx, name) })
}

func (s *shelves) MarkShelfSynced(ctx context.Context, user, password, name string) error {
	return s.as(ctx, user, password, func(c *cwasync.Session) error { return c.MarkShelfSynced(ctx, name) })
}

// as runs do in the user's session. A kept one may have expired, so if it fails
// do runs again in a new one.
func (s *shelves) as(ctx context.Context, user, password string, do func(*cwasync.Session) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if kept := s.sessions[user]; kept != nil {
		if do(kept) == nil {
			return nil
		}
		delete(s.sessions, user)
	}
	session, err := cwasync.Login(ctx, s.base, user, password)
	if err != nil {
		return err
	}
	if err := do(session); err != nil {
		return err
	}
	if s.sessions == nil {
		s.sessions = map[string]*cwasync.Session{}
	}
	s.sessions[user] = session
	return nil
}

// robotAdmin sets up readers' CWA users as the robot account.
type robotAdmin struct {
	base           *url.URL
	user, password string
}

// Account adopts the CWA user with the reader's email, which their own
// authentik sign-in made, or makes one named name. It returns the CWA username
// and the reader's Kobo token.
func (r robotAdmin) Account(ctx context.Context, name, email, password string) (string, string, error) {
	session, err := cwasync.Login(ctx, r.base, r.user, r.password)
	if err != nil {
		return "", "", err
	}
	id, existing, found, err := session.UserByEmail(ctx, email)
	if err != nil {
		return "", "", err
	}
	made := !found
	if found {
		err = session.AdoptUser(ctx, id, password)
	} else {
		existing = name
		id, err = session.CreateUser(ctx, cwasync.NewUser{Name: name, Email: email, Password: password})
	}
	if err != nil {
		return "", "", err
	}
	// Only the reader can ask for their Kobo token. Logging in as them also
	// proves the password works, which the collections need later.
	token, err := readerToken(ctx, r.base, existing, password)
	if err != nil && made {
		// A user with no usable token is no account at all, and would make the
		// next try fail on a taken name, so it goes.
		if delErr := session.DeleteUser(ctx, id); delErr != nil {
			return "", "", fmt.Errorf("%w, and removing the half-made user failed: %v", err, delErr)
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("CWA user %d: %w", id, err)
	}
	return existing, token, nil
}

func readerToken(ctx context.Context, base *url.URL, user, password string) (string, error) {
	session, err := cwasync.Login(ctx, base, user, password)
	if err != nil {
		return "", err
	}
	return session.KoboToken(ctx)
}
