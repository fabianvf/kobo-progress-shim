package phone

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

// unpack puts the plugin where a reader would, in KOReader's plugins folder.
func unpack(t *testing.T, data []byte, dir string) {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range z.File {
		r, _ := f.Open()
		body, _ := io.ReadAll(r)
		to := filepath.Join(dir, f.Name)
		os.MkdirAll(filepath.Dir(to), 0o755)
		if err := os.WriteFile(to, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// readable is a book long enough for KOReader to have pages to turn.
func readable(span bool) []byte {
	var text strings.Builder
	for i := 1; i <= 400; i++ {
		line := fmt.Sprintf("Paragraph %d says a little more than the one before it did, and then stops.", i)
		if span {
			line = fmt.Sprintf(`<span class="koboSpan" id="kobo.%d.1">%s</span>`, i, line)
		}
		fmt.Fprintf(&text, "<p>%s</p>", line)
	}
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, f := range [][2]string{
		{"mimetype", "application/epub+zip"},
		{"META-INF/container.xml", `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="OEBPS/p.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`},
		{"OEBPS/p.opf", `<?xml version="1.0"?><package version="2.0" xmlns="http://www.idpf.org/2007/opf"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>A</dc:title></metadata><manifest><item id="c" href="c.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="c"/></spine></package>`},
		{chapter, `<?xml version="1.0"?><html xmlns="http://www.w3.org/1999/xhtml"><head><title>A</title></head><body>` + text.String() + `</body></html>`},
	} {
		w, _ := z.CreateHeader(&zip.FileHeader{Name: f[0], Method: zip.Store})
		w.Write([]byte(f[1]))
	}
	z.Close()
	return buf.Bytes()
}

// driver is a second plugin that uses KOReader as a reader would: it waits for the
// book, opens it, turns to a page if asked, closes it and quits.
const driver = `
local Event = require("ui/event")
local UIManager = require("ui/uimanager")
local W = require("ui/widget/container/widgetcontainer")
local lfs = require("libs/libkoreader-lfs")
local Driver = W:extend{ name = "zdriver" }
local started = false
local function log(...) local f = io.open(os.getenv("DRIVER_LOG"), "a"); f:write(table.concat({...}, " "), "\n"); f:close() end
function Driver:init()
    if started then return end
    started = true
    local co
    local function wait(s) UIManager:scheduleIn(s, function() local ok, e = coroutine.resume(co); if not ok then log("error", e); UIManager:quit() end end); coroutine.yield() end
    co = coroutine.create(function()
        local book = os.getenv("DRIVER_BOOK")
        for _ = 1, 30 do if lfs.attributes(book) then break end; wait(1) end
        log("book", tostring(lfs.attributes(book, "size")))
        wait(3)
        require("apps/reader/readerui"):showReader(book)
        wait(6)
        local ui = require("apps/reader/readerui").instance
        log("opened", ui.rolling:getLastProgress())
        local to = tonumber(os.getenv("DRIVER_GOTO"))
        if to then ui:handleEvent(Event:new("GotoPercent", to)); wait(2) end
        log("left", ui.rolling:getLastProgress())
        ui:onClose()
        wait(3)
        UIManager:quit()
    end)
    UIManager:scheduleIn(1, function() local ok, e = coroutine.resume(co); if not ok then log("error", e) end end)
end
return Driver
`

// TestRealKOReader runs KOReader itself against the server, with the plugin as the
// setup page gives it. It needs Linux and a display:
//
//	KOREADER=<unpacked koreader>/lib/koreader xvfb-run go test -run RealKOReader -v ./internal/phone
func TestRealKOReader(t *testing.T) {
	app := os.Getenv("KOREADER")
	if app == "" {
		t.Skip("KOREADER isn't set")
	}
	r := start(t)
	ctx := context.Background()
	r.s.now = time.Now
	r.cwa.epub, r.cwa.kepub = readable(false), readable(true)
	home := t.TempDir()
	data := filepath.Join(home, ".config", "koreader")
	var z bytes.Buffer
	if err := r.s.Plugin(ctx, r.user, r.http.URL+"/phone", &z); err != nil {
		t.Fatal(err)
	}
	unpack(t, z.Bytes(), filepath.Join(data, "plugins"))
	os.MkdirAll(filepath.Join(data, "plugins/zdriver.koplugin"), 0o755)
	os.WriteFile(filepath.Join(data, "plugins/zdriver.koplugin/main.lua"), []byte(driver), 0o644)
	os.WriteFile(filepath.Join(data, "plugins/zdriver.koplugin/_meta.lua"), []byte("return {}"), 0o644)
	book := filepath.Join(home, "Library", "Ann - A & B.epub")
	run := func(goTo string) string {
		t.Helper()
		logged := filepath.Join(home, "driver.log")
		os.Remove(logged)
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, "./luajit", "reader.lua", "-d")
		c.Dir = app
		c.Env = append(os.Environ(), "HOME="+home, "KO_MULTIUSER=1", "XDG_DOCUMENTS_DIR="+home, "DRIVER_LOG="+logged, "DRIVER_BOOK="+book, "DRIVER_GOTO="+goTo)
		out, err := c.CombinedOutput()
		did, _ := os.ReadFile(logged)
		if err != nil || !strings.Contains(string(did), "left") || os.Getenv("KOREADER_LOG") != "" {
			t.Logf("KOReader: %v\n%s", err, out)
		}
		return string(did)
	}

	did := run("50")
	p, ok, _ := r.store.PhonePlace(ctx, r.user, "u-want")
	if !ok || p.Percent < 40 || p.Percent > 60 || !strings.Contains(did, "left "+p.Pointer) {
		t.Fatalf("the first start set up nothing, or the place didn't arrive: %+v\n%s", p, did)
	}
	if r.cwa.downloads != 1 {
		t.Errorf("%d downloads", r.cwa.downloads)
	}
	r.s.passOn(ctx)
	if len(r.cwa.placed) != 1 || r.cwa.placed[0].Source != chapter {
		t.Errorf("KOReader's place didn't reach the Kobo: %+v", r.cwa.placed)
	}

	// Reading on the Kobo moves KOReader, and a deleted book stays deleted until asked for.
	percent := 75.0
	r.store.Put(ctx, store.Book{User: r.user, EntitlementID: "u-want", Status: "Reading"})
	r.cwa.state = cwasync.State{Status: "Reading", Percent: &percent, Located: true, Modified: time.Now().Add(time.Minute),
		Location: cwasync.Location{Value: "kobo.300.1", Type: koboSpan, Source: chapter}}
	if did = run(""); !strings.Contains(did, "opened /body/DocFragment/body/p[300]/") && !strings.Contains(did, "opened /body/DocFragment[1]/body/p[300]/") {
		t.Errorf("KOReader didn't go to the Kobo's place:\n%s", did)
	}

	// A new login reaches KOReader's own settings from the plugin alone, this time
	// with no book open.
	if err := r.s.NewLogin(ctx, r.user); err != nil {
		t.Fatal(err)
	}
	z.Reset()
	r.s.Plugin(ctx, r.user, r.http.URL+"/phone", &z)
	unpack(t, z.Bytes(), filepath.Join(data, "plugins"))
	percent = 88 // KOReader takes the same percent for the same place
	r.cwa.state.Location.Value, r.cwa.state.Modified = "kobo.350.1", time.Now().Add(2*time.Minute)
	if did = run(""); !strings.Contains(did, "/p[350]/") {
		t.Errorf("the new login doesn't sync:\n%s", did)
	}
	if r.cwa.downloads != 2 { // the epub, and the kepub to work out the Kobo's place
		t.Errorf("%d downloads", r.cwa.downloads)
	}
	os.Remove(book)
	if did = run(""); !strings.Contains(did, "book nil") {
		t.Errorf("a deleted book came back:\n%s", did)
	}
}
