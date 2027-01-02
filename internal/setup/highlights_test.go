package setup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

func TestHighlightsPage(t *testing.T) {
	books, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer books.Close()
	ctx := context.Background()
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	mine, theirs := accounts.Key("f"), accounts.Key("other")
	if err := books.SaveHighlights(ctx, mine, []store.Highlight{
		{EntitlementID: "b1", ID: "z", Title: "Matter", Authors: []string{"Iain M. Banks"}, Raw: raw(`{"id":"z","type":"highlight","highlightedText":"first <b>thing</b>","location":{"span":{"chapterFilename":"c01.xhtml","chapterTitle":"One","chapterProgress":0.1}}}`)},
		{EntitlementID: "b1", ID: "a", Title: "Matter", Raw: raw(`{"id":"a","type":"note","highlightedText":"later","noteText":"my thought","clientLastModifiedUtc":"2026-12-26T10:00:00Z","location":{"span":{"chapterFilename":"c02.xhtml","chapterProgress":0.1}}}`)},
		{EntitlementID: "b1", ID: "d", Title: "Matter", Raw: raw(`{"id":"d","type":"dogear","location":{"span":{"chapterFilename":"c03.xhtml"}}}`)},
	}, "b1", nil); err != nil {
		t.Fatal(err)
	}
	if err := books.SaveHighlights(ctx, theirs, []store.Highlight{{EntitlementID: "b1", ID: "q", Title: "Matter", Raw: raw(`{"id":"q","highlightedText":"private to another"}`)}}, "b1", nil); err != nil {
		t.Fatal(err)
	}
	start := func(email string) string {
		mux := http.NewServeMux()
		hc := func(context.Context, string) (string, error) { return "x", nil }
		seen := func(context.Context, string) (time.Time, error) { return time.Time{}, nil }
		New(fixedIdentity(email), registry(t), hc, &fakeCWA{}, seen, choices{nextUps{}, map[string]string{}}, "https://library.example").WithHighlights(books).Register(mux, "/setup")
		s := httptest.NewServer(mux)
		t.Cleanup(s.Close)
		return s.URL + "/setup/"
	}
	at := start("fabian@example.com")
	get := func(u string) string { return body(t, func() (*http.Response, error) { return http.Get(u) }) }
	post := func(u, do string) string {
		return body(t, func() (*http.Response, error) { return http.PostForm(u+"highlights", url.Values{"do": {do}}) })
	}
	if page := get(at); !strings.Contains(page, "Save my highlights") {
		t.Fatal("no way to turn it on")
	}
	if page := post(at, "on"); !strings.Contains(page, "are being saved") {
		t.Fatal("not on")
	}
	if on, _ := books.HighlightsOn(ctx, mine); !on {
		t.Fatal("not saved as on")
	}
	page, md := get(at+"highlights"), get(at+"highlights.md")
	for name, text := range map[string]string{"page": page, "markdown": md} {
		one, two := strings.Index(text, "first"), strings.Index(text, "later")
		if one < 0 || two < one || !strings.Contains(text, "my thought") || !strings.Contains(text, "Bookmark") || !strings.Contains(text, "Matter") || !strings.Contains(text, "26 December 2026") {
			t.Errorf("%s = %s", name, text)
		}
		if strings.Contains(text, "private to another") {
			t.Errorf("%s shows another reader's highlights", name)
		}
	}
	if strings.Contains(page, "<b>thing") {
		t.Error("a highlight's text isn't escaped on the page")
	}
	if page := post(at, "off"); !strings.Contains(page, "Save my highlights") {
		t.Fatal("not off")
	}
	if text := post(start("stranger@example.com"), "on"); !strings.Contains(text, "Connect Hardcover first") {
		t.Fatal("a stranger turned it on")
	}
	for _, path := range []string{"highlights", "highlights.md"} {
		if resp, err := http.Get(start("") + path); err != nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s without a sign-in: %v %v", path, resp, err)
		}
	}
}
