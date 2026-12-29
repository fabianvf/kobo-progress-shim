package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
)

// TestLiveCWA runs everything the shim asks of CWA against a real one: a sign-up,
// an adoption, collections, read status and a place. It makes and deletes users,
// so point it at a throwaway, with Kobo sync on and at least one book:
//
//	CWA_LIVE_URL=http://localhost:8083 CWA_LIVE_USER=admin CWA_LIVE_PASSWORD=... \
//		go test -run LiveCWA -v ./cmd/kobo-capture
//
// CWA allows one username 3 logins a minute, so a second run can have to wait.
func TestLiveCWA(t *testing.T) {
	if os.Getenv("CWA_LIVE_URL") == "" {
		t.Skip("no CWA_LIVE_URL")
	}
	base, err := url.Parse(os.Getenv("CWA_LIVE_URL") + "/")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	robot := robotAdmin{base, os.Getenv("CWA_LIVE_USER"), os.Getenv("CWA_LIVE_PASSWORD")}
	name := fmt.Sprintf("live%d", time.Now().Unix())
	email := name + "@example.com"

	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	made, token, err := robot.Account(ctx, name, email, "First-pass1!")
	must("sign up", err)
	admin, err := cwasync.Login(ctx, base, robot.user, robot.password)
	must("log in as the robot", err)
	t.Cleanup(func() {
		if id, _, ok, _ := admin.UserByEmail(ctx, email); ok {
			if err := admin.DeleteUser(ctx, id); err != nil {
				t.Errorf("delete user: %v", err)
			}
		}
	})
	again, token2, err := robot.Account(ctx, "ignored", email, "Second-pass2!")
	must("adopt", err)
	if made != name || again != name || token2 != token {
		t.Fatalf("adopting made another account: %s then %s", made, again)
	}

	cwa := cwasync.NewCWA(base, robot.user, robot.password)
	books, err := cwa.Books(ctx)
	must("list books", err)
	if len(books) == 0 || books[0].UUID == "" || books[0].ID == 0 || !books[0].Epub {
		t.Fatalf("books %+v", books)
	}
	uuid := books[0].UUID

	// Made by the Kobo API first, so CreateSyncedShelf has to adopt it.
	id, err := cwa.CreateTag(ctx, token, "Next Up", nil)
	must("create collection", err)
	// More of them than CWA allows logins a minute.
	mine := &shelves{base: base}
	for _, shelf := range []string{"Next Up", "Two", "Three", "Four", "Five"} {
		must("shelf "+shelf, mine.CreateSyncedShelf(ctx, name, "Second-pass2!", shelf))
	}
	same, err := cwa.CreateTag(ctx, token, "Next Up", []string{uuid})
	must("create collection again", err)
	if same != id {
		t.Errorf("a second collection of the same name: %s, %s", id, same)
	}
	must("rename", cwa.RenameTag(ctx, token, id, "Next Up "))
	must("rename back", cwa.RenameTag(ctx, token, id, "Next Up"))
	must("remove", cwa.RemoveFromTag(ctx, token, id, []string{uuid}))
	must("add", cwa.AddToTag(ctx, token, id, []string{uuid}))

	st, err := cwa.State(ctx, token, uuid)
	must("state", err)
	must("set status", cwa.SetStatus(ctx, token, uuid, st, "Finished"))
	st, err = cwa.State(ctx, token, uuid)
	must("state", err)
	if st.Status != "Finished" {
		t.Errorf("status %q", st.Status)
	}
	at := cwasync.Location{Value: "kobo.1.1", Type: "KoboSpan", Source: "OEBPS/x.xhtml"}
	must("set place", cwa.SetPlace(ctx, token, uuid, at, 40, 10, "Reading"))
	st, err = cwa.State(ctx, token, uuid)
	must("state", err)
	if !st.Located || st.Location != at || st.Percent == nil || *st.Percent != 40 {
		t.Errorf("place %+v", st)
	}

	must("delete collection", cwa.DeleteTag(ctx, token, id))
	if err := cwa.RenameTag(ctx, token, id, "Next Up"); !errors.Is(err, cwasync.ErrGone) {
		t.Errorf("renaming a deleted collection: %v", err)
	}
	if slices.ContainsFunc(books, func(b cwasync.Book) bool { return len(b.Authors) == 0 }) {
		t.Errorf("a book with no author: %+v", books)
	}
}
