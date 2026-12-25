// Package place converts a reader's place in a book between a phone and a Kobo.
//
// A phone reads CWA's epub and gives its place as KOReader does, an XPointer
// into the page's elements. A Kobo reads the kepub CWA made from that epub,
// which is the same text with numbered koboSpan elements around each sentence,
// and gives a span's number. The elements differ but the text doesn't, so the
// two meet at a Point: a chapter, and how many characters come before the spot.
package place

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// maxFile bounds one file inside a book, so a bad one can't use up memory.
const maxFile = 24 << 20

// Point is a spot in a book's text. Chars leaves out white space, which the
// kepub conversion doesn't keep exactly.
type Point struct {
	Spine int // which item of the spine, from 0
	Chars int // characters before the spot in that item's body
}

func (p Point) Before(q Point) bool {
	return p.Spine < q.Spine || (p.Spine == q.Spine && p.Chars < q.Chars)
}

// Span is a Kobo place: a file inside the kepub and a koboSpan's id in it.
type Span struct {
	Source string
	ID     string
}

type Book struct {
	files map[string]*zip.File
	spine []string // paths inside the zip, in reading order
}

// Open reads a book's spine. The reader must stay open while the Book is used.
func Open(r io.ReaderAt, size int64) (*Book, error) {
	z, err := zip.NewReader(r, size)
	if err != nil {
		return nil, fmt.Errorf("place: %w", err)
	}
	b := &Book{files: map[string]*zip.File{}}
	for _, f := range z.File {
		b.files[f.Name] = f
	}
	var container struct {
		Roots []struct {
			Path string `xml:"full-path,attr"`
		} `xml:"rootfiles>rootfile"`
	}
	if err := b.decode("META-INF/container.xml", &container); err != nil {
		return nil, err
	}
	if len(container.Roots) == 0 {
		return nil, errors.New("place: no package file")
	}
	opf := container.Roots[0].Path
	var pkg struct {
		Items []struct {
			ID   string `xml:"id,attr"`
			Href string `xml:"href,attr"`
		} `xml:"manifest>item"`
		Refs []struct {
			ID string `xml:"idref,attr"`
		} `xml:"spine>itemref"`
	}
	if err := b.decode(opf, &pkg); err != nil {
		return nil, err
	}
	href := map[string]string{}
	for _, item := range pkg.Items {
		href[item.ID] = item.Href
	}
	for _, ref := range pkg.Refs {
		// A missing item keeps its slot, since places count spine items.
		b.spine = append(b.spine, path.Join(path.Dir(opf), unescape(href[ref.ID])))
	}
	return b, nil
}

func unescape(href string) string {
	if u, err := url.PathUnescape(href); err == nil {
		return u
	}
	return href
}

func (b *Book) read(name string) ([]byte, error) {
	f := b.files[name]
	if f == nil {
		return nil, fmt.Errorf("place: no file %q in the book", name)
	}
	r, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("place: %w", err)
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, maxFile+1))
	if err != nil {
		return nil, fmt.Errorf("place: %w", err)
	}
	if len(data) > maxFile {
		return nil, fmt.Errorf("place: %q is too big", name)
	}
	return data, nil
}

func (b *Book) decode(name string, into any) error {
	data, err := b.read(name)
	if err != nil {
		return err
	}
	return decoder(data).Decode(into)
}

func decoder(data []byte) *xml.Decoder {
	d := xml.NewDecoder(strings.NewReader(string(data)))
	d.Strict = false
	d.Entity = xml.HTMLEntity
	return d
}

func (b *Book) page(spine int) (*page, error) {
	if spine < 0 || spine >= len(b.spine) {
		return nil, fmt.Errorf("place: no spine item %d", spine)
	}
	data, err := b.read(b.spine[spine])
	if err != nil {
		return nil, err
	}
	return parse(data)
}

// FromXPointer reads a phone's place, in the epub.
func (b *Book) FromXPointer(pointer string) (Point, error) {
	m := fragment.FindStringSubmatch(pointer)
	if m == nil {
		return Point{}, errors.New("place: not an epub XPointer")
	}
	spine := 0
	if m[1] != "" {
		n, err := strconv.Atoi(m[1])
		if err != nil || n < 1 {
			return Point{}, errors.New("place: bad XPointer chapter")
		}
		spine = n - 1
	}
	p, err := b.page(spine)
	if err != nil {
		return Point{}, err
	}
	chars, err := p.resolve(m[2])
	return Point{Spine: spine, Chars: chars}, err
}

// XPointer gives the epub place of a point, for a phone.
func (b *Book) XPointer(at Point) (string, error) {
	p, err := b.page(at.Spine)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("/body/DocFragment[%d]/body%s", at.Spine+1, p.pointer(at.Chars)), nil
}

// FromSpan reads a Kobo's place, in the kepub.
func (b *Book) FromSpan(s Span) (Point, error) {
	source, _, _ := strings.Cut(s.Source, "#")
	spine := -1
	for i, name := range b.spine {
		if name == source || name == unescape(source) {
			spine = i
			break
		}
	}
	if spine < 0 {
		return Point{}, errors.New("place: the Kobo's chapter isn't in the book")
	}
	p, err := b.page(spine)
	if err != nil {
		return Point{}, err
	}
	for _, span := range p.spans {
		if span.id == s.ID {
			return Point{Spine: spine, Chars: span.start}, nil
		}
	}
	return Point{}, errors.New("place: the Kobo's span isn't in the chapter")
}

// Span gives the kepub place of a point, for a Kobo, and how far through the
// chapter it is, in percent.
func (b *Book) Span(at Point) (Span, float64, error) {
	p, err := b.page(at.Spine)
	if err != nil {
		return Span{}, 0, err
	}
	if len(p.spans) == 0 {
		return Span{}, 0, errors.New("place: the chapter has no koboSpans")
	}
	best := p.spans[0]
	for _, span := range p.spans {
		if span.start > at.Chars {
			break
		}
		best = span
	}
	percent := 0.0
	if p.total > 0 {
		percent = min(100, 100*float64(at.Chars)/float64(p.total))
	}
	return Span{Source: b.spine[at.Spine], ID: best.id}, percent, nil
}

// node is an element, a piece of text (tag "") or a comment (tag "!").
type node struct {
	tag      string
	id       string
	span     bool
	text     string
	start    int // characters before it in the body
	parent   *node
	children []*node
}

type page struct {
	body  *node
	spans []*node // koboSpans, in order
	texts []*node
	total int
}

func parse(data []byte) (*page, error) {
	d := decoder(data)
	root := &node{tag: "#"}
	at := root
	for {
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("place: %w", err)
		}
		switch t := token.(type) {
		case xml.StartElement:
			n := &node{tag: strings.ToLower(t.Name.Local), parent: at}
			for _, a := range t.Attr {
				switch a.Name.Local {
				case "id":
					n.id = a.Value
				case "class":
					n.span = a.Value == "koboSpan"
				}
			}
			at.children = append(at.children, n)
			at = n
		case xml.EndElement:
			if at.parent != nil {
				at = at.parent
			}
		case xml.CharData:
			if last := len(at.children) - 1; last >= 0 && at.children[last].tag == "" {
				at.children[last].text += string(t)
			} else {
				at.children = append(at.children, &node{text: string(t), parent: at})
			}
		case xml.Comment:
			at.children = append(at.children, &node{tag: "!", parent: at})
		}
	}
	p := &page{}
	for _, top := range root.children {
		if top.tag != "html" {
			continue
		}
		if found := nth(top, "body", 1); found != nil {
			p.body = found
		}
	}
	if p.body == nil {
		return nil, errors.New("place: a chapter with no body")
	}
	p.index(p.body)
	return p, nil
}

func (p *page) index(n *node) {
	n.start = p.total
	if n.tag == "" {
		p.texts = append(p.texts, n)
		p.total += visible(n.text)
	}
	if n.span {
		p.spans = append(p.spans, n)
	}
	for _, c := range n.children {
		p.index(c)
	}
}

func visible(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

func nth(parent *node, tag string, n int) *node {
	for _, c := range parent.children {
		if c.tag == tag {
			if n--; n == 0 {
				return c
			}
		}
	}
	return nil
}

var (
	fragment    = regexp.MustCompile(`^/body(?:\[1\])?/DocFragment(?:\[(\d+)\])?(?:/body(?:\[1\])?)?((?:[/.].*)?)$`)
	textStep    = regexp.MustCompile(`^(.*)/text\(\)(?:\[(\d+)\])?(?:\.(\d+))?$`)
	elementStep = regexp.MustCompile(`^(.*)\.(\d+)$`)
	step        = regexp.MustCompile(`^([\w-]+)(?:\[(\d+)\])?$`)
)

// resolve counts the characters before the spot a pointer's steps name, below
// the body. The forms are KOReader's: text()[K].N is N characters into the
// element's Kth run of text, and a bare .N counts through the whole element.
func (p *page) resolve(steps string) (int, error) {
	if m := textStep.FindStringSubmatch(steps); m != nil {
		el, err := p.find(m[1])
		if err != nil {
			return 0, err
		}
		runs := textRuns(el)
		k := 1
		if m[2] != "" {
			k, _ = strconv.Atoi(m[2])
		}
		if len(runs) == 0 {
			return el.start, nil
		}
		if k < 1 || k > len(runs) {
			return 0, errors.New("place: no such text in the element")
		}
		offset, _ := strconv.Atoi(m[3])
		run := runs[k-1]
		return run[0].start + visibleIn(joined(run), offset, preserves(el)), nil
	}
	if m := elementStep.FindStringSubmatch(steps); m != nil {
		el, err := p.find(m[1])
		if err != nil {
			return 0, err
		}
		offset, _ := strconv.Atoi(m[2])
		var all strings.Builder
		gather(el, &all)
		return el.start + visibleIn(all.String(), offset, preserves(el)), nil
	}
	el, err := p.find(steps)
	if err != nil {
		return 0, err
	}
	return el.start, nil
}

func (p *page) find(steps string) (*node, error) {
	at := p.body
	for s := range strings.SplitSeq(strings.Trim(steps, "/"), "/") {
		if s == "" {
			continue
		}
		m := step.FindStringSubmatch(s)
		if m == nil {
			return nil, errors.New("place: unreadable XPointer step")
		}
		n := 1
		if m[2] != "" {
			n, _ = strconv.Atoi(m[2])
		}
		next := nth(at, strings.ToLower(m[1]), n)
		if next == nil {
			return nil, errors.New("place: the XPointer isn't in the chapter")
		}
		at = next
	}
	return at, nil
}

// pointer is the steps below the body to the character after chars others.
func (p *page) pointer(chars int) string {
	var hit *node
	for _, t := range p.texts {
		if visible(t.text) == 0 {
			continue
		}
		hit = t
		if t.start+visible(t.text) > chars {
			break
		}
	}
	if hit == nil {
		return ""
	}
	el := hit.parent
	runs := textRuns(el)
	for i, run := range runs {
		inRun := false
		for _, t := range run {
			inRun = inRun || t == hit
		}
		if !inRun {
			continue
		}
		offset := offsetOf(joined(run), max(0, chars-run[0].start), preserves(el))
		if len(runs) == 1 {
			return fmt.Sprintf("%s/text().%d", steps(el), offset)
		}
		return fmt.Sprintf("%s/text()[%d].%d", steps(el), i+1, offset)
	}
	return steps(el)
}

func steps(el *node) string {
	if el.tag == "body" || el.parent == nil {
		return ""
	}
	n, total := 0, 0
	for _, c := range el.parent.children {
		if c.tag == el.tag {
			total++
			if c == el {
				n = total
			}
		}
	}
	if total == 1 {
		return steps(el.parent) + "/" + el.tag
	}
	return fmt.Sprintf("%s/%s[%d]", steps(el.parent), el.tag, n)
}

var blocks = map[string]bool{}

func init() {
	for t := range strings.FieldsSeq(`body div p h1 h2 h3 h4 h5 h6 ul ol li dl dt dd blockquote pre section
		article aside header footer nav main figure figcaption table thead tbody tfoot tr td th caption
		address details summary form fieldset center`) {
		blocks[t] = true
	}
}

// textRuns is an element's own pieces of text as KOReader numbers them: split by
// elements and comments, without white space alone at the start of a block.
func textRuns(el *node) [][]*node {
	var runs [][]*node
	var run []*node
	leading, elements := false, false
	flush := func() {
		if run != nil {
			runs = append(runs, run)
		}
		run = nil
	}
	for _, c := range el.children {
		if c.tag != "" {
			flush()
			elements = elements || c.tag != "!"
			continue
		}
		if run == nil && len(runs) == 0 && !elements {
			leading = true
		}
		run = append(run, c)
	}
	flush()
	if leading && blocks[el.tag] && !preserves(el) && strings.Trim(joined(runs[0]), " \t\n\r\f") == "" {
		runs = runs[1:]
	}
	return runs
}

func joined(run []*node) string {
	var b strings.Builder
	for _, t := range run {
		b.WriteString(t.text)
	}
	return b.String()
}

func gather(n *node, into *strings.Builder) {
	into.WriteString(n.text)
	for _, c := range n.children {
		gather(c, into)
	}
}

// preserves reports whether KOReader keeps white space as written in el.
func preserves(el *node) bool {
	for ; el != nil; el = el.parent {
		switch el.tag {
		case "pre", "code", "listing", "plaintext", "xmp", "textarea":
			return true
		}
	}
	return false
}

func blank(r rune) bool { return strings.ContainsRune(" \t\n\r\f", r) }

// visibleIn counts the characters in the first offset of text, where offset
// counts each stretch of white space as one unless keep is set.
func visibleIn(text string, offset int, keep bool) int {
	seen, count, last := 0, 0, false
	for _, r := range text {
		if keep || !blank(r) || !last {
			if seen == offset {
				break
			}
			seen++
		}
		last = blank(r)
		if !unicode.IsSpace(r) {
			count++
		}
	}
	return count
}

// offsetOf is visibleIn the other way: the offset of the character after chars.
func offsetOf(text string, chars int, keep bool) int {
	seen, count, last := 0, 0, false
	for _, r := range text {
		if !unicode.IsSpace(r) {
			if count == chars {
				break
			}
			count++
		}
		if keep || !blank(r) || !last {
			seen++
		}
		last = blank(r)
	}
	return seen
}
