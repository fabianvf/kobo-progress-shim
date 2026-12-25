package place

import (
	"archive/zip"
	"bytes"
	"os"
	"strings"
	"testing"
)

const opf = `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf"><manifest>
<item id="a" href="text/one%20a.xhtml"/><item id="b" href="text/two.xhtml"/></manifest>
<spine><itemref idref="a"/><itemref idref="b"/></spine></package>`

func book(t *testing.T, one, two string) *Book {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"META-INF/container.xml": `<container><rootfiles><rootfile full-path="OEBPS/content.opf"/></rootfiles></container>`,
		"OEBPS/content.opf":      opf,
		"OEBPS/text/one a.xhtml": one,
		"OEBPS/text/two.xhtml":   two,
	} {
		w, _ := z.Create(name)
		w.Write([]byte(body))
	}
	z.Close()
	b, err := Open(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const head = `<!DOCTYPE html><html xmlns="http://www.w3.org/1999/xhtml"><head><title>Not counted</title></head><body>`

func pair(t *testing.T) (epub, kepub *Book) {
	epub = book(t, head+`<p>One</p></body></html>`, head+`
<div><a id="x"/><p>First&nbsp;line,
   it  has space. Second <em>part</em> tail.</p><p>Last — word.</p></div></body></html>`)
	kepub = book(t, head+`<div><p><span class="koboSpan" id="kobo.1.1">One</span></p></div></body></html>`, head+`<div id="book-columns"><div id="book-inner">
<div><a id="x"></a><p><span class="koboSpan" id="kobo.1.1">First&nbsp;line,
   it  has space. </span><span class="koboSpan" id="kobo.1.2">Second </span><em><span class="koboSpan" id="kobo.2.1">part</span></em><span class="koboSpan" id="kobo.3.1"> tail.</span></p><p><span class="koboSpan" id="kobo.4.1">Last — word.</span></p></div></div></div></body></html>`)
	return epub, kepub
}

func TestPhoneToKobo(t *testing.T) {
	epub, kepub := pair(t)
	for pointer, want := range map[string]string{
		"/body/DocFragment[2]/body/div/p[1]/text()[1].0":  "kobo.1.1",
		"/body/DocFragment[2]/body/div/p[1]/text()[1].30": "kobo.1.2", // white space counts once
		"/body/DocFragment[2]/body/div/p[1]/em/text().2":  "kobo.2.1",
		"/body/DocFragment[2]/body/div/p[1]/text()[2].3":  "kobo.3.1",
		"/body/DocFragment[2]/body/div/p[2]":              "kobo.4.1",
		"/body[1]/DocFragment[2]/body[1]/div[1]/p[2].4":   "kobo.4.1",
		"/body/DocFragment[2].0":                          "kobo.1.1",
		"/body/DocFragment[2]/body/div/p[2]/text().9999":  "kobo.4.1",
	} {
		at, err := epub.FromXPointer(pointer)
		if err != nil {
			t.Errorf("%s: %v", pointer, err)
			continue
		}
		span, _, err := kepub.Span(at)
		if err != nil || span.ID != want || span.Source != "OEBPS/text/two.xhtml" {
			t.Errorf("%s: %+v, want %s, err %v", pointer, span, want, err)
		}
	}
	for _, bad := range []string{"", "12", "/body/DocFragment[9]/body/p", "/body/DocFragment[2]/body/div/p[7]", "epubcfi(/6/4!/4)", "/body/DocFragment[2]/body/div/p[2]/text()[5].0"} {
		if at, err := epub.FromXPointer(bad); err == nil {
			t.Errorf("%q gave %+v", bad, at)
		}
	}
}

func TestKoboToPhone(t *testing.T) {
	epub, kepub := pair(t)
	for id, want := range map[string]string{
		"kobo.1.1": "/body/DocFragment[2]/body/div/p[1]/text()[1].0",
		"kobo.1.2": "/body/DocFragment[2]/body/div/p[1]/text()[1].26",
		"kobo.2.1": "/body/DocFragment[2]/body/div/p[1]/em/text().0",
		"kobo.4.1": "/body/DocFragment[2]/body/div/p[2]/text().0",
	} {
		at, err := kepub.FromSpan(Span{Source: "OEBPS/text/two.xhtml#x", ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := epub.XPointer(at); err != nil || got != want {
			t.Errorf("%s: %s, want %s, err %v", id, got, want, err)
		}
	}
	if _, err := kepub.FromSpan(Span{Source: "OEBPS/text/one%20a.xhtml", ID: "kobo.1.1"}); err != nil {
		t.Errorf("escaped source: %v", err)
	}
	if _, err := kepub.FromSpan(Span{Source: "OEBPS/other.xhtml", ID: "kobo.1.1"}); err == nil {
		t.Error("a chapter that isn't there was found")
	}
}

// TestRealBooks sends every koboSpan of real books to the phone and back. Set
// PLACE_BOOKS to paths without their extension, each with an .epub and .kepub.
func TestRealBooks(t *testing.T) {
	if os.Getenv("PLACE_BOOKS") == "" {
		t.Skip("PLACE_BOOKS isn't set")
	}
	for base := range strings.FieldsSeq(os.Getenv("PLACE_BOOKS")) {
		var both [2]*Book
		for i, ext := range []string{".epub", ".kepub"} {
			data, err := os.ReadFile(base + ext)
			if err != nil {
				t.Fatal(err)
			}
			if both[i], err = Open(bytes.NewReader(data), int64(len(data))); err != nil {
				t.Fatal(err)
			}
		}
		epub, kepub := both[0], both[1]
		spans, off := 0, 0
		for i := range kepub.spine {
			k, err := kepub.page(i)
			if err != nil {
				t.Errorf("%s chapter %d: %v", base, i, err)
				continue
			}
			e, err := epub.page(i)
			if err != nil || e.total != k.total {
				t.Errorf("%s chapter %d: %d characters in the epub, %d in the kepub, err %v", base, i, e.total, k.total, err)
				continue
			}
			for _, s := range k.spans {
				var text strings.Builder
				gather(s, &text)
				if visible(text.String()) == 0 {
					continue // a picture, which has no text to find it by
				}
				spans++
				back, err := e.resolve(e.pointer(s.start))
				if err != nil || back != s.start {
					off++
					if off < 5 {
						t.Errorf("%s chapter %d %s: %s came back as %d, not %d, err %v", base, i, s.id, e.pointer(s.start), back, s.start, err)
					}
				}
			}
		}
		t.Logf("%s: %d spans, %d off", base, spans, off)
	}
}
