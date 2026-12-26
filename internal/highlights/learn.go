package highlights

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"unicode"
)

const (
	learnBody = 1 << 20
	learnLine = 6000
)

// learn logs the shape of what a Kobo and Kobo's servers say here, because
// nobody has written it down, a stylus's drawings least of all. Names, types and
// sizes are logged, and never a reader's words, a login or an id in a query.
func learn(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, got := &firstBytes{}, &firstBytes{}
		if r.Body != nil {
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.TeeReader(r.Body, sent), r.Body}
		}
		out := &learnWriter{ResponseWriter: w, body: got}
		h.ServeHTTP(out, r)
		var query, cookies []string
		for name := range r.URL.Query() {
			query = append(query, name)
		}
		for _, c := range r.Cookies() {
			cookies = append(cookies, c.Name)
		}
		slices.Sort(query)
		line := fmt.Sprintf("learn: %s %s query=%q status=%d headers=%q cookies=%q sent=%s got=%s", r.Method, r.URL.EscapedPath(), query,
			out.status, headerNames(r.Header), cookies, describe(sent, r.Header), describe(got, w.Header()))
		if len(line) > learnLine {
			line = line[:learnLine] + "... cut"
		}
		log.Print(line)
	})
}

func headerNames(h http.Header) []string {
	var out []string
	for name := range h {
		if !strings.HasPrefix(name, "Cf-") && !strings.HasPrefix(name, "X-Forwarded-") {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func describe(b *firstBytes, h http.Header) string {
	if b.total == 0 {
		return "nothing"
	}
	kind, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	about := fmt.Sprintf("%d bytes of %q", b.total, kind)
	data := b.buf.Bytes()
	if strings.EqualFold(h.Get("Content-Encoding"), "gzip") {
		if z, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
			data, _ = io.ReadAll(io.LimitReader(z, learnBody))
		}
	}
	var v any
	if json.Unmarshal(data, &v) != nil {
		return about + " " + looksLike(string(data))
	}
	return about + " " + shape("", v, 0)
}

// said are the only fields whose words are logged, and only short ones: they
// name a kind of thing, never what a reader wrote.
var said = map[string]bool{"type": true, "highlightcolor": true, "contenttype": true, "mimetype": true, "format": true}

func shape(key string, v any, depth int) string {
	if depth > 12 {
		return "..."
	}
	switch v := v.(type) {
	case map[string]any:
		var parts []string
		var names []string
		for name := range v {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			label := name
			if !plain(name) { // an id used as a name, or worse
				label = fmt.Sprintf("<%d characters>", len(name))
			}
			parts = append(parts, label+":"+shape(name, v[name], depth+1))
		}
		return "{" + strings.Join(parts, " ") + "}"
	case []any:
		count := map[string]int{}
		var order []string
		for _, one := range v {
			s := shape(key, one, depth+1)
			if count[s] == 0 {
				order = append(order, s)
			}
			count[s]++
		}
		var parts []string
		for i, s := range order {
			if i == 5 {
				parts = append(parts, fmt.Sprintf("and %d other kinds", len(order)-i))
				break
			}
			parts = append(parts, fmt.Sprintf("%dx%s", count[s], s))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case string:
		if said[strings.ToLower(key)] && len(v) <= 40 {
			return fmt.Sprintf("%q", v)
		}
		return looksLike(v)
	case nil:
		return "null"
	case bool:
		return "bool"
	}
	return "number"
}

func plain(name string) bool {
	return len(name) <= 40 && !strings.ContainsFunc(name, func(c rune) bool { return c != '_' && c != '$' && !unicode.IsLetter(c) })
}

// looksLike names the format of a string without repeating any of it.
func looksLike(s string) string {
	head := strings.ToLower(strings.TrimSpace(s[:min(len(s), 200)]))
	kind := "text"
	switch {
	case strings.HasPrefix(head, "http://"), strings.HasPrefix(head, "https://"):
		kind = "address"
	case strings.Contains(head, "<svg"):
		kind = "svg"
	case strings.HasPrefix(head, "<"):
		kind = "xml or html"
	case strings.HasPrefix(head, "{"), strings.HasPrefix(head, "["):
		kind = "json"
	case strings.HasPrefix(s, "/9j/"), strings.HasPrefix(s, "\xff\xd8\xff"):
		kind = "jpeg"
	case strings.HasPrefix(s, "iVBOR"), strings.HasPrefix(s, "\x89PNG"):
		kind = "png"
	case strings.HasPrefix(s, "PK\x03\x04"), strings.HasPrefix(s, "UEsDB"):
		kind = "zip"
	case strings.HasPrefix(s, "H4sI"), strings.HasPrefix(s, "\x1f\x8b"):
		kind = "gzip"
	case len(s) > 60 && !strings.ContainsFunc(s, func(c rune) bool {
		return c > unicode.MaxASCII || !(unicode.IsLetter(c) || unicode.IsDigit(c) || strings.ContainsRune("+/=_-", c))
	}):
		kind = "base64"
	}
	return fmt.Sprintf("<%s, %d>", kind, len(s))
}

type firstBytes struct {
	buf   bytes.Buffer
	total int
}

func (b *firstBytes) Write(p []byte) (int, error) {
	b.total += len(p)
	b.buf.Write(p[:min(len(p), max(0, learnBody-b.buf.Len()))])
	return len(p), nil
}

type learnWriter struct {
	http.ResponseWriter
	status int
	body   *firstBytes
}

func (w *learnWriter) WriteHeader(status int) {
	if status >= 200 && w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *learnWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.body.Write(p[:n])
	return n, err
}

func (w *learnWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
