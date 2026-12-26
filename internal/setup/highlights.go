package setup

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

// Highlights is what readers' Kobos sent, and each reader's switch for it.
type Highlights interface {
	HighlightsOn(ctx context.Context, user string) (bool, error)
	SetHighlightsOn(ctx context.Context, user string, on bool) error
	Highlights(ctx context.Context, user, book string) ([]store.Highlight, error)
}

// WithHighlights adds the section and page of the reader's highlights.
func (p *Page) WithHighlights(h Highlights) *Page {
	p.saved = h
	return p
}

type highlight struct {
	Text, Note, Chapter, Date string
	Dogear, Drawn             bool

	file     string
	progress float64
}

type highlightedBook struct {
	Title, Authors string
	Items          []highlight
}

// byBook puts highlights in the order they're in the book, as near as the Kobo
// says: by chapter file, whose names nearly always sort in reading order.
func byBook(saved []store.Highlight) []highlightedBook {
	var out []highlightedBook
	last := ""
	for _, h := range saved {
		var a struct {
			Type     string `json:"type"`
			Text     string `json:"highlightedText"`
			Note     string `json:"noteText"`
			Changed  string `json:"clientLastModifiedUtc"`
			Location struct {
				Span struct {
					File     string  `json:"chapterFilename"`
					Title    string  `json:"chapterTitle"`
					Progress float64 `json:"chapterProgress"`
				} `json:"span"`
			} `json:"location"`
		}
		// A field of an unexpected kind leaves the rest readable.
		if err := json.Unmarshal(h.Raw, &a); err != nil {
			log.Printf("setup: a saved highlight reads oddly: %T", err)
		}
		if len(out) == 0 || h.EntitlementID != last {
			title := h.Title
			if title == "" {
				title = "A book no longer in the library"
			}
			out, last = append(out, highlightedBook{Title: title, Authors: strings.Join(h.Authors, ", ")}), h.EntitlementID
		}
		item := highlight{Text: strings.TrimSpace(a.Text), Note: strings.TrimSpace(a.Note), Chapter: a.Location.Span.Title,
			Dogear: a.Type == "dogear", file: a.Location.Span.File, progress: a.Location.Span.Progress}
		item.Drawn = !item.Dogear && item.Text == "" && item.Note == ""
		if when, err := time.Parse(time.RFC3339, a.Changed); err == nil {
			item.Date = when.Format("2 January 2006")
		}
		b := &out[len(out)-1]
		b.Items = append(b.Items, item)
	}
	for _, b := range out {
		slices.SortStableFunc(b.Items, func(x, y highlight) int {
			return cmp.Or(cmp.Compare(x.file, y.file), cmp.Compare(x.progress, y.progress))
		})
	}
	return out
}

func markdown(books []highlightedBook) string {
	var out strings.Builder
	line := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	out.WriteString("# My highlights\n")
	for _, b := range books {
		fmt.Fprintf(&out, "\n## %s\n", line(b.Title))
		if b.Authors != "" {
			fmt.Fprintf(&out, "\n%s\n", line(b.Authors))
		}
		for _, h := range b.Items {
			var about []string
			for _, s := range []string{h.Chapter, h.Date} {
				if s != "" {
					about = append(about, line(s))
				}
			}
			switch {
			case h.Text != "":
				out.WriteString("\n> " + strings.ReplaceAll(h.Text, "\n", "\n> ") + "\n")
			case h.Dogear:
				out.WriteString("\nBookmark\n")
			case h.Drawn:
				out.WriteString("\nHandwriting, which can't be shown\n")
			}
			if h.Note != "" {
				out.WriteString("\n**Note:** " + h.Note + "\n")
			}
			if len(about) > 0 {
				fmt.Fprintf(&out, "\n*%s*\n", strings.Join(about, ", "))
			}
		}
	}
	return out.String()
}

var highlightsPage = template.Must(template.New("highlights").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>My highlights</title>
<style>
:root{--bg:#f6f3ee;--card:#fff;--ink:#23201c;--muted:#6b645b;--line:#e4ddd2;--accent:#2f6f5e;--accent-ink:#fff}
@media (prefers-color-scheme:dark){:root{--bg:#17161a;--card:#211f24;--ink:#ece7df;--muted:#a59e94;--line:#34313a;--accent:#6fbf9f;--accent-ink:#10251e}}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--ink);font:17px/1.6 ui-sans-serif,system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:40rem;margin:0 auto;padding:2rem 1rem 4rem}
h1{font-size:1.9rem;line-height:1.2;margin:0 0 .3rem}h2{font-size:1.2rem;margin:0}
a{color:var(--accent)}
.button{display:inline-block;background:var(--accent);color:var(--accent-ink);text-decoration:none;font-weight:600;border-radius:9px;padding:.65rem 1.1rem}
.card{background:var(--card);border:1px solid var(--line);border-radius:14px;padding:1.3rem 1.4rem;margin:1rem 0}
.item{border-top:1px solid var(--line);padding:.8rem 0;overflow-wrap:anywhere}.item p{margin:.3rem 0;white-space:pre-line}
blockquote{margin:0;padding-left:.8rem;border-left:3px solid var(--accent);white-space:pre-line}
.muted{color:var(--muted);font-size:.9rem}
</style></head><body><main>
<p><a href="./">Back to setup</a></p>
<h1>My highlights</h1>
{{if .}}<p><a class="button" href="highlights.md">Download as Markdown</a></p>
{{range .}}<section class="card"><h2>{{.Title}}</h2>{{if .Authors}}<p class="muted">{{.Authors}}</p>{{end}}
{{range .Items}}<div class="item">{{if .Text}}<blockquote>{{.Text}}</blockquote>{{else if .Dogear}}<p>Bookmark</p>{{else if .Drawn}}<p>Handwriting, which can't be shown</p>{{end}}
{{if .Note}}<p><b>Note:</b> {{.Note}}</p>{{end}}
{{if or .Chapter .Date}}<p class="muted">{{.Chapter}}{{if and .Chapter .Date}}, {{end}}{{.Date}}</p>{{end}}</div>
{{end}}</section>
{{end}}{{else}}<p class="card">Nothing saved yet. Highlight something in a library book, then sync your Kobo.</p>{{end}}
</main></body></html>`))

// showHighlights is the page and the Markdown download, only ever the reader's own.
func (p *Page) showHighlights(w http.ResponseWriter, r *http.Request) {
	email, err := p.identity.Email(r)
	if err != nil {
		p.notSignedIn(w, err)
		return
	}
	a, _, ok := p.registry.ByEmail(email)
	if !ok {
		http.Redirect(w, r, "./", http.StatusSeeOther)
		return
	}
	saved, err := p.saved.Highlights(r.Context(), a.Key(), "")
	if err != nil {
		log.Printf("setup %s: %v", accounts.Key(email), err)
		http.Error(w, "Your highlights couldn't be read. Try again soon.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if strings.HasSuffix(r.URL.Path, ".md") {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="highlights.md"`)
		fmt.Fprint(w, markdown(byBook(saved)))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := highlightsPage.Execute(w, byBook(saved)); err != nil {
		log.Printf("setup: %v", err)
	}
}

func (p *Page) setHighlights(w http.ResponseWriter, r *http.Request) {
	email, err := p.identity.Email(r)
	if err != nil {
		p.notSignedIn(w, err)
		return
	}
	a, _, ok := p.registry.ByEmail(email)
	if !ok {
		p.render(w, r, email, "Connect Hardcover first.")
		return
	}
	what := r.FormValue("do")
	if what != "on" && what != "off" {
		http.Error(w, "unknown choice", http.StatusBadRequest)
		return
	}
	if err := p.saved.SetHighlightsOn(r.Context(), a.Key(), what == "on"); err != nil {
		log.Printf("setup %s: %v", accounts.Key(email), err)
		p.render(w, r, email, "Saving that failed. Ask Fabian to look at the shim's log.")
		return
	}
	log.Printf("setup: account %s highlights %s", a.Key(), what)
	http.Redirect(w, r, "./#highlights", http.StatusSeeOther)
}
