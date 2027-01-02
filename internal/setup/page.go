// Package setup is the page a new reader uses to join: they sign in through
// Cloudflare Access, paste their Hardcover API key, and get the one line to put
// on their Kobo, or the plugin for their Kindle. The shim makes their CWA account itself, so CWA is never theirs
// to deal with. It runs on its own port, never the Kobo's, at a path of the
// library's address.
package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/hardcover"
	"github.com/fabianvf/kobo-progress-shim/internal/phone"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

// Identity says who's asking. Access is the real one.
type Identity interface {
	Email(r *http.Request) (string, error)
}

// Hardcover checks a key and says whose it is.
type Hardcover func(ctx context.Context, token string) (string, error)

// CWA makes a user and returns their Kobo token.
type CWA interface {
	// Account readies the reader's CWA user: the one with their email, which
	// their authentik sign-in to CWA made, or a new one named name. It returns
	// the CWA username and their Kobo token.
	Account(ctx context.Context, name, email, password string) (string, string, error)
}

// Seen reports when a user's Kobo last produced anything.
type Seen func(ctx context.Context, user string) (time.Time, error)

// Choices are the reader's own settings. NextUp keeps the next book in each
// series they're reading on Want to Read and in a Next Up collection. Device is
// what they read on: store.Kobo, store.Kindle or store.Both.
type Choices interface {
	Device(ctx context.Context, user string) (string, error)
	SetDevice(ctx context.Context, user, device string) error
	NextUp(ctx context.Context, user string) (bool, error)
	SetNextUp(ctx context.Context, user string, on bool) error
}

// Phone is the reader's login for reading on their phone or Kindle. Plugin writes
// the Kindle's KOReader plugin, with the login in it.
type Phone interface {
	Login(ctx context.Context, user string) (phone.Login, bool, error)
	NewLogin(ctx context.Context, user string) error
	RemoveLogin(ctx context.Context, user string) error
	Plugin(ctx context.Context, user, library string, w io.Writer) error
}

type Page struct {
	identity  Identity
	registry  *accounts.Registry
	hardcover Hardcover
	cwa       CWA
	seen      Seen
	choices   Choices
	publicURL string // what the Kobo's api_endpoint starts with
	phone     Phone  // nil leaves the phone section off
	phoneURL  string
	saved     Highlights // nil leaves the highlights section off
}

// WithPhone adds the section about reading on a phone, whose addresses start
// with path on the library's own address.
func (p *Page) WithPhone(ph Phone, path string) *Page {
	p.phone, p.phoneURL = ph, p.publicURL+"/"+strings.Trim(path, "/")
	return p
}

func New(identity Identity, registry *accounts.Registry, hc Hardcover, cwa CWA, seen Seen, choices Choices, publicURL string) *Page {
	return &Page{identity: identity, registry: registry, hardcover: hc, cwa: cwa, seen: seen, choices: choices, publicURL: strings.TrimSuffix(publicURL, "/")}
}

// newKeyURL opens Hardcover's New API Key form with only the scopes the shim
// uses ticked: the profile name, the library and lists to read, the catalog to
// match against, the library to write progress to, and lists to write the
// private list of books to borrow from a public library.
const newKeyURL = "https://hardcover.app/account/api/keys/new?scope=read:me:content+read:library+read:lists+read:catalog+write:library+write:lists"

// copyLine is a labelled value with a button to copy it.
type copyLine struct{ Label, ID, Value string }

var page = template.Must(template.Must(template.New("setup").Funcs(template.FuncMap{
	"line": func(label, id, value string) copyLine { return copyLine{label, id, value} },
}).Parse(`{{define "copy"}}<div class="field"><b>{{.Label}}</b><div class="line"><pre id="{{.ID}}">{{.Value}}</pre><button class="button" type="button" onclick="navigator.clipboard.writeText(document.getElementById('{{.ID}}').textContent).then(()=>{this.textContent='Copied'})">Copy</button></div></div>{{end}}`)).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Library setup</title>
<style>
:root{--bg:#f6f3ee;--card:#fff;--ink:#23201c;--muted:#6b645b;--line:#e4ddd2;--accent:#2f6f5e;--accent-ink:#fff;--code:#f1ece4;--ok:#2f6f5e;--err:#a33a2a}
@media (prefers-color-scheme:dark){:root{--bg:#17161a;--card:#211f24;--ink:#ece7df;--muted:#a59e94;--line:#34313a;--accent:#6fbf9f;--accent-ink:#10251e;--code:#2b2830;--ok:#8fd4b5;--err:#f08d7d}}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--ink);font:17px/1.6 ui-sans-serif,system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:40rem;margin:0 auto;padding:2rem 1rem 4rem}
h1{font-size:1.9rem;line-height:1.2;margin:0 0 .3rem}
h3{font-size:1rem;margin:1.2rem 0 .3rem}
.field{margin:.6rem 0}.field .line{margin:.2rem 0}
h2{font-size:1.2rem;margin:0 0 .8rem;display:flex;gap:.6rem;align-items:center}
.lede{color:var(--muted);margin:0 0 1.5rem}
.card{background:var(--card);border:1px solid var(--line);border-radius:14px;padding:1.3rem 1.4rem;margin:1rem 0}
.num{flex:none;width:1.8rem;height:1.8rem;border-radius:50%;background:var(--accent);color:var(--accent-ink);display:grid;place-items:center;font-size:.95rem;font-weight:700}
.done .num{background:var(--ok)}
ol,ul{padding-left:1.3rem;margin:.4rem 0}li{margin:.45rem 0}
a{color:var(--accent)}
.button{display:inline-block;background:var(--accent);color:var(--accent-ink);text-decoration:none;font-weight:600;border:0;border-radius:9px;padding:.65rem 1.1rem;font:inherit;font-weight:600;cursor:pointer}
input[type=password]{width:100%;padding:.7rem .8rem;font:inherit;border:1px solid var(--line);border-radius:9px;background:var(--bg);color:var(--ink)}
code,kbd{background:var(--code);padding:.08rem .35rem;border-radius:5px;font-size:.92em;overflow-wrap:anywhere}
.line{display:flex;gap:.5rem;align-items:stretch;margin:.6rem 0}
.line pre{flex:1;margin:0;background:var(--code);border-radius:9px;padding:.7rem .8rem;white-space:pre-wrap;overflow-wrap:anywhere;font-size:.9rem}
.muted{color:var(--muted)}.ok{color:var(--ok);font-weight:600}.error{color:var(--err);font-weight:600}
details{border-top:1px solid var(--line);padding:.6rem 0}details:first-of-type{border-top:0}summary{cursor:pointer;font-weight:600}
.status{padding:.7rem .9rem;border-radius:9px;background:var(--code)}
</style></head><body><main>
<h1>Welcome to the library</h1>
<p class="lede">Signed in as {{.Email}}. This connects your {{.Reader}} to the family library and to
<a href="https://hardcover.app">Hardcover</a>, a free site for tracking what you read. After this you only need two things:
Hardcover to pick books, and your {{.Reader}} to read them.</p>
{{if .Error}}<p class="card error">{{.Error}}</p>{{end}}

{{if .Endpoint}}
{{if .KeyRejected}}<section class="card"><h2><span class="num">!</span>Your Hardcover key stopped working</h2>
<p class="error">Hardcover isn't accepting your key any more, so your reading isn't syncing. It has probably expired.</p>
{{if .Configured}}<p>Your account is configured on the server, so ask Fabian to replace it.</p>
{{else}}<p><a class="button" href="` + newKeyURL + `" target="_blank" rel="noopener">Make a new Hardcover key</a></p>
<p>Choose <b>Never</b> for <b>Expiration</b> this time, then paste the new key at the bottom of this page and press Save.</p>{{end}}
</section>
{{else}}<section class="card done"><h2><span class="num">✓</span>Hardcover is connected</h2>
<p class="ok">Connected as {{.HardcoverUser}}.</p></section>{{end}}

{{if .Phone}}<section class="card" id="device"><h2>What do you read on?</h2>
<form method="post" action="device">
<p>{{range .Devices}}<label style="margin-right:1.2rem"><input type="radio" name="device" value="{{.Value}}"{{if .On}} checked{{end}} onchange="this.form.submit()"> {{.Label}}</label>{{end}}</p>
<noscript><p><button class="button">Save</button></p></noscript>
</form></section>{{end}}

{{if .Kobo}}<section class="card"><h2><span class="num">2</span>Point your Kobo at the library</h2>
<p>A one-time change to one line in a settings file on your Kobo. It takes about five minutes, and you can undo it any time.</p>
<ol>
<li>Plug your Kobo into a computer with its USB cable, and tap <b>Connect</b> on the Kobo when it asks.</li>
<li>Open the Kobo on your computer like a USB stick. It's called <b>KOBOeReader</b>. The folder you need is hidden, so show hidden files first:
<ul><li><b>Mac:</b> open KOBOeReader in Finder and press <kbd>⌘ Cmd</kbd> <kbd>⇧ Shift</kbd> <kbd>.</kbd></li>
<li><b>Windows 11:</b> in File Explorer choose <b>View</b> → <b>Show</b> → <b>Hidden items</b>. On Windows 10 it's the <b>View</b> tab → <b>Hidden items</b>.</li></ul></li>
<li>Open the <code>.kobo</code> folder, then the <code>Kobo</code> folder inside it.</li>
<li>Open <code>Kobo eReader.conf</code> in a plain text editor: right-click it and choose <b>Open With → TextEdit</b> on a Mac, or <b>Open with → Notepad</b> on Windows.</li>
<li>Find the line starting <code>api_endpoint=</code>. It's under the heading <code>[OneStoreServices]</code>. Replace the whole line with yours:
<div class="line"><pre id="endpoint">api_endpoint={{.Endpoint}}</pre><button class="button" type="button" onclick="navigator.clipboard.writeText(document.getElementById('endpoint').textContent).then(()=>{this.textContent='Copied'})">Copy</button></div>
If there's no <code>api_endpoint=</code> line, add yours on a new line just below <code>[OneStoreServices]</code>. Keep it private: it's how the library knows your Kobo is yours.</li>
<li>Save the file, eject the Kobo from your computer, and unplug it.</li>
<li>Sync the Kobo: tap the sync icon (two circling arrows) at the top of the home screen.</li>
</ol>
<p class="status">{{if .Seen}}✓ Your Kobo has synced with the library, most recently {{.Seen}}.{{else}}Your Kobo hasn't synced with the library yet. Reload this page after step 7 to check.{{end}}</p>
</section>{{end}}

{{if .Kindle}}<section class="card" id="kindle"><h2><span class="num">2</span>Connect your Kindle to the library</h2>
<p>Amazon's reader can't use this library, so you'll unlock the Kindle (people call it jailbreaking) and add <a href="https://koreader.rocks">KOReader</a>,
a free reading app. Amazon's reader and your Amazon books stay on the Kindle, and you can switch between the two. Allow an hour, and ask Fabian if you'd like help.</p>
<p><b>Before you start:</b> this isn't supported by Amazon. Problems are rare, but something could go wrong, and Amazon may not help if it does.</p>
<ol>
<li><b>Turn on airplane mode now</b>, and leave it on until the guide in step 3 says otherwise. A Kindle update can close the way in.</li>
<li><b>Look up your Kindle.</b> On the Kindle, open <b>Settings</b> → <b>Device options</b> → <b>Device info</b>, and note the serial number and the firmware version.</li>
<li><b>Unlock it.</b> Read <a href="https://kindlemodding.org/jailbreaking/">this introduction</a>, then answer the questions in the
<a href="https://kindlemodding.org/jailbreak-wizard.html">jailbreak finder</a>. It picks the right guide for your exact Kindle. Follow that guide to the end.
If it finds none, stop here and tell Fabian: there's no way in for that Kindle yet.</li>
<li><b>Install KOReader.</b> Restart the Kindle and turn Wi-Fi on. In the search bar on the home screen type <code>;kpm update</code> and press enter.
When the home screen is back, do the same with <code>;kpm install koreader</code>. A KOReader icon appears in your library after a minute or so. Don't open it yet.</li>
<li><b>Get your library plugin</b> on a computer.
{{if .PhoneUser}}<br><a class="button" href="library.koplugin.zip">Download the plugin</a><br>
Keep it private: your library login is inside. Unzip it, which gives you a folder called <code>library.koplugin</code>.
{{else}}<form method="post" action="phone"><p><button class="button" name="do" value="kindle">Make my plugin</button></p></form>{{end}}</li>
<li><b>Copy it to the Kindle.</b> Plug the Kindle into the computer, open it there, and put the whole <code>library.koplugin</code> folder into <code>koreader</code> → <code>plugins</code>.
If a Mac doesn't show the Kindle in Finder, use the free app <a href="https://openmtp.ganeshrvel.com">OpenMTP</a>. Then eject the Kindle and unplug it.</li>
<li><b>Open KOReader</b> with Wi-Fi on. It connects by itself, and the books you're reading arrive in a few minutes. Close the guide it opens with the first time to see them.</li>
</ol>
<p class="status">{{if .PhoneSeen}}✓ Your library login was last used {{.PhoneSeen}}.{{else}}Your Kindle hasn't connected yet. Reload this page after the last step to check.{{end}}</p>
<h3>Using it</h3>
<ul>
<li>Books in <b>Currently Reading</b> and <b>Next Up</b> arrive by themselves when KOReader is open with Wi-Fi on. Your progress goes to Hardcover, and reaching the end marks the book read.</li>
<li>For anything else, like <b>Want to Read</b>: tap the top of the screen on KOReader's list of books, and under the tools icon choose <b>Library</b> → <b>Find more books in the catalog</b> → <b>Library</b>.</li>
<li>Choose <b>Exit</b> in KOReader's menu to go back to Amazon's reader. Do that before plugging the Kindle into a computer too.</li>
<li>The library never deletes a book from your Kindle. Ones you delete stay deleted.</li>
</ul>
<details><summary>No books arrived</summary><p>Mark a book <b>Currently Reading</b> on Hardcover, give it an hour, then use <b>Library</b> → <b>Get new books now</b>. If there's no Library in the tools menu, check the folder is at
<code>koreader/plugins/library.koplugin</code> and has <code>main.lua</code> directly inside it, then restart KOReader.</p></details>
<details><summary>I can't copy files to the Kindle</summary><p>You can type the details in instead, though books then don't arrive by themselves. In KOReader's <b>OPDS catalog</b>, add a catalog with the first address. With a book open, go to <b>Progress sync</b>,
set the second as the custom sync server, and log in.
{{if .PhoneUser}}{{template "copy" (line "Catalog URL" "kindle-books" .PhoneBooks)}}{{template "copy" (line "Sync server" "kindle-sync" .PhoneSync)}}{{template "copy" (line "Username" "kindle-user" .PhoneUser)}}{{template "copy" (line "Password" "kindle-password" .PhonePassword)}}{{end}}</p></details>
<details><summary>It stopped working after a Kindle update</summary><p>Unlocking blocks Amazon's updates, but if one gets through, go back to the jailbreak finder. Don't factory reset the Kindle without asking first: it can remove the unlock for good.</p></details>
{{if .PhoneUser}}<details><summary>Lost your Kindle?</summary><p>A new login stops the old one working at once. Download the plugin again afterwards and replace the folder on your Kindle. If you read on your phone, put the new login in there too.</p>
<form method="post" action="phone"><p><button class="button" name="do" value="kindle">Make a new login</button></p></form></details>{{end}}
</section>{{end}}

{{if .Phone}}<section class="card" id="phone"><h2>Read on your phone (optional)</h2>
<p>Read the same books on an iPhone or Android phone with <a href="https://readest.com">Readest</a>, a free reading app.
Your shelves show up there, your progress goes to Hardcover, and you can move between your phone and your {{.Reader}}.</p>
{{if .PhoneUser}}
<p>Open this page on your phone, so you can copy each line and paste it into Readest.</p>
<ol>
<li>Install Readest from the <a href="https://apps.apple.com/app/id6738622779">App Store</a> or <a href="https://play.google.com/store/apps/details?id=com.bilingify.readest">Google Play</a>. You don't need a Readest account.</li>
<li><b>Get your books.</b> In Readest, open the settings menu → <b>Settings</b> → <b>Integrations</b> → <b>OPDS Catalogs</b> and add a catalog.
Call it <b>Library</b> and fill in:
{{template "copy" (line "OPDS URL" "phone-books" .PhoneBooks)}}
{{template "copy" (line "Username" "phone-user" .PhoneUser)}}
{{template "copy" (line "Password" "phone-password" .PhonePassword)}}
Set <b>New books</b> to <b>Download</b>. Books in Currently Reading and Next Up then download by themselves when Readest opens. The first time can take a few minutes, so keep Readest open until they're all there.</li>
<li><b>Get anything else.</b> Want to Read, Read and your lists don't download by themselves. To get a book from one, go to <b>Settings</b> → <b>Integrations</b> → <b>OPDS Catalogs</b>, open <b>Library</b>, pick a shelf and tap the book.</li>
<li><b>Sync your place.</b> Go to <b>Settings</b> → <b>Integrations</b>, open <b>KOReader Sync</b> and fill in this address, with the same username and password as above:
{{template "copy" (line "Server URL" "phone-sync" .PhoneSync)}}
Press <b>Connect</b>. Then set <b>Sync Strategy</b> to <b>Always use latest</b>, and leave <b>Checksum Method</b> on <b>File Content</b>.</li>
</ol>
<p class="status">{{if .PhoneSeen}}✓ Your phone has connected, most recently {{.PhoneSeen}}.{{else}}Your phone hasn't connected yet. Reload this page after step 2 to check.{{end}}</p>
<h3>Moving between your phone and your {{.Reader}}</h3>
<ul>
{{if .Kindle}}<li><b>Phone and Kindle:</b> stop reading for half a minute with Wi-Fi on, then open the book on the other one. It goes to the newest place.</li>
{{end}}{{if .Kobo}}<li><b>Phone to Kobo:</b> stop reading for half a minute with Readest still open, then sync the Kobo before you open the book. It only ever moves your Kobo forward, never back.</li>
<li><b>Kobo to phone:</b> sync the Kobo when you stop, then open the book in Readest.</li>
{{end}}<li>Hardcover hears from your phone a couple of minutes after you stop reading. Reaching the end marks the book read.</li>
<li>Only books downloaded from this catalog sync.{{if .Kobo}} Libby loans and books bought from Kobo stay on the Kobo.{{end}}</li>
</ul>
<details><summary>Some books are missing</summary><p>Downloads stop if Readest closes or goes to the background. Open it again and leave it open for a few minutes, and it carries on. A book also has to be in the library: one you've just added on Hardcover can take a day to arrive.</p></details>
<details><summary>My books aren't in folders, or all say unread</summary><p>Readest keeps its own bookshelf and can't take your Hardcover shelves or what you've read from the library yet. A book counts as unread there until you open it, and then it goes to your place. To make folders yourself, press and hold a book, pick any others, and tap <b>Group</b>.</p></details>
<details><summary>My place didn't move</summary><p>Check the phone was online when you stopped reading. If the book was already in Readest from somewhere else, delete it there and download it again from the Library catalog.{{if .Kobo}} If the Kobo had the book open while it synced, close the book, sync, and open it again.{{end}}</p></details>
<details><summary>Lost your phone, or want to turn this off?</summary><p>A new login stops the old one working at once, and you'll need to put the new one in Readest in both places{{if .Kindle}}, and the plugin on your Kindle again{{end}}. Turning it off leaves books already on the phone there{{if .Kindle}}, and disconnects your Kindle too{{end}}.</p>
<form method="post" action="phone"><p><button class="button" name="do" value="new">Make a new login</button> <button class="button" name="do" value="off">Turn off phone reading</button></p></form></details>
{{else}}<form method="post" action="phone"><p><button class="button" name="do" value="new">Set up my phone</button></p></form>{{end}}
</section>{{end}}

<section class="card"><h2>Next in your series</h2>
<form method="post" action="next-up">
<p><label><input type="checkbox" name="on" value="1"{{if .NextUp}} checked{{end}} onchange="this.form.submit()">
<b>Keep track of the next book in each series I'm reading</b></label></p>
<p class="muted">For every series where you've read or are reading a book, the library finds the next one that's out, and within the hour:</p>
<ul class="muted">
<li>marks it <b>Want to Read</b> on Hardcover if it isn't on one of your shelves yet, so it's fetched like any other book you want. Hardcover may show that on your profile's activity.</li>
<li>{{if .Kobo}}keeps a <b>Next Up</b> collection on your Kobo with just those books{{else}}puts it in <b>Next Up</b>, so it arrives on your Kindle by itself{{end}}.</li>
</ul>
<p class="muted">Each book is only added once, so if you take one off Want to Read it stays off. Series you paused or didn't finish are skipped.
Turning this off removes the Next Up collection, and leaves your Want to Read as it is.</p>
<noscript><p><button class="button">Save</button></p></noscript>
</form></section>

{{if and .Highlights .Kobo}}<section class="card" id="highlights"><h2>Your highlights and notes</h2>
{{if .HighlightsOn}}<p class="ok">Your Kobo's highlights are being saved.</p>
<p><a class="button" href="highlights">See my highlights</a></p>
<ul>
<li>Sync your Kobo after you highlight something, and it shows up there. Only you can see them.</li>
<li>Only books from this library are saved. Books bought from Kobo keep their highlights with Kobo.</li>
<li>Handwriting and notebooks aren't shown. To keep notebooks, use your Kobo's own export if it has one.</li>
</ul>
<form method="post" action="highlights"><p><button class="button" name="do" value="off">Stop saving</button></p></form>
<p class="muted">Stopping keeps what's already saved, but your Kobo may then lose its highlights in library books when it syncs.</p>
{{else}}<p>Save the highlights and notes you make in library books, and read them here or download them.</p>
<p><b>Already have highlights on your Kobo?</b> Back them up first, because this can't promise to keep ones made before you turn it on.
Plug the Kobo into a computer and copy its hidden <code>.kobo</code> folder somewhere safe. Step 2 above shows how to see it.</p>
<form method="post" action="highlights"><p><button class="button" name="do" value="on">Save my highlights</button></p></form>{{end}}
</section>{{end}}

<section class="card"><h2>What happens next</h2>
<ul>
{{if .Kobo}}<li>Your Kobo gets a collection called <b>Hardcover</b> with every book on your Hardcover shelves and lists, plus one for each shelf and list,
like <b>Want to Read</b> and <b>Read</b>. Find them under <b>My Books</b> → <b>Collections</b>.</li>
{{end}}<li>To get a new book, <a href="https://hardcover.app/search">find it on Hardcover</a> and mark it <b>Want to Read</b>. If the library doesn't have it yet,
it's fetched, usually within a day.{{if .Kobo}} It shows up after your next sync.{{end}}{{if .Kindle}} Mark it <b>Currently Reading</b> when you want it on your Kindle.{{end}}</li>
{{if .Kobo}}<li>Your progress goes to Hardcover whenever the Kobo syncs, and finishing a book marks it read. Books you mark read on Hardcover show as finished on your Kobo.</li>
<li>Books you've bought from Kobo, and Libby loans, keep working as before.</li>
{{end}}</ul></section>

{{if .CWAUser}}<section class="card"><h2>Browse the library on the web (optional)</h2>
<p>You never need this, but you can see the whole library and your collections at <a href="{{.LibraryURL}}">{{.LibraryURL}}</a>.
Sign in there with the <b>Home account</b> button, the same family sign-in as this page.</p>
</section>{{end}}

<section class="card"><h2>If something goes wrong</h2>
{{if .Kobo}}<details><summary>The Kobo says it can't sync</summary><p>Plug it back in and check the <code>api_endpoint=</code> line matches yours above exactly, with nothing else on the line.</p></details>
{{end}}<details><summary>It stopped working after a while</summary><p>If you didn't choose <b>Never</b> when making your Hardcover key, it has expired. Make a new one with the link below and paste it here.{{if .Kobo}}
If it stopped after a Kobo update or reset, check the <code>api_endpoint=</code> line is still there.{{end}}</p></details>
<details><summary>A book isn't showing up</summary><p>Make sure it's on one of your Hardcover shelves or lists, give it a day if the library had to fetch it, then sync. Still missing? Ask Fabian.</p></details>
{{if .Kobo}}<details><summary>Undo everything</summary><p>Change the line back to <code>api_endpoint=https://storeapi.kobo.com</code> and sync. Your Kobo goes back to syncing with Kobo only,
and books from the library may disappear from it.</p></details>
{{end}}</section>

<section class="card"><h2>{{if .Configured}}Your Hardcover key{{else}}Replace your Hardcover key{{end}}</h2>
<p class="muted">Only needed if your key expired or you made a new one. <a href="` + newKeyURL + `">Make a new key</a>, then paste it here.</p>
{{else}}
<section class="card"><h2><span class="num">1</span>Connect Hardcover</h2>
<ol>
<li>No Hardcover account yet? <a href="https://hardcover.app">Join Hardcover</a> first. It's free.</li>
<li>Put a few books on your <b>Want to Read</b> shelf: <a href="https://hardcover.app/search">search for a book</a>, open it, and choose <b>Want to Read</b>.
You can add more any time, and each one is fetched for the library.</li>
<li>Make a key for the library: <a class="button" href="` + newKeyURL + `" target="_blank" rel="noopener">Make a Hardcover key</a><br>
Hardcover's form opens with the right permissions already ticked. Name it <b>Library</b> and change <b>Expiration</b> to <b>Never</b>,
since the library stops syncing your reading when the key expires. Press <b>Create Key</b> and copy the key it shows you. It's only shown once.</li>
<li>Paste it here and press Save. It's stored encrypted and only used for your own account.</li>
</ol>
{{end}}
{{if .Configured}}<p class="muted">Your account is configured on the server, so its Hardcover key is changed there, not here.</p>
{{else}}<form method="post"><input type="password" name="hardcover_key" required autocomplete="off" aria-label="Hardcover API key" placeholder="Paste your Hardcover key">
<p><button class="button">Save</button></p></form>{{end}}
</section>
</main></body></html>`))

type pageData struct {
	Configured                                  bool // set up by Fabian, not through this page
	KeyRejected                                 bool // Hardcover refuses the saved key
	NextUp                                      bool
	Email, Error, Endpoint, HardcoverUser, Seen string
	LibraryURL, CWAUser                         string

	Phone                                                      bool
	PhoneUser, PhonePassword, PhoneBooks, PhoneSync, PhoneSeen string

	Highlights, HighlightsOn bool

	Kobo, Kindle bool
	Reader       string // what to call what they read on
	Devices      []deviceChoice
}

type deviceChoice struct {
	Value, Label string
	On           bool
}

func (d *pageData) readsOn(device string) {
	d.Kobo, d.Kindle = device != store.Kindle, device != store.Kobo
	d.Reader = map[string]string{store.Kobo: "Kobo", store.Kindle: "Kindle", store.Both: "Kobo and Kindle"}[device]
	for _, c := range []deviceChoice{{store.Kobo, "Kobo", false}, {store.Kindle, "Kindle", false}, {store.Both, "Both", false}} {
		c.On = c.Value == device
		d.Devices = append(d.Devices, c)
	}
}

// Register serves the page at prefix, such as "/setup/". The tunnel sends that
// path of the library's address here, so it sits behind the same Access login.
func (p *Page) Register(mux *http.ServeMux, prefix string) {
	prefix = "/" + strings.Trim(prefix, "/") + "/"
	if prefix == "//" {
		prefix = "/"
	}
	same := http.NewCrossOriginProtection()
	mux.HandleFunc("GET "+prefix+"{$}", p.show)
	mux.Handle("POST "+prefix+"{$}", same.Handler(http.HandlerFunc(p.save)))
	mux.Handle("POST "+prefix+"next-up", same.Handler(http.HandlerFunc(p.setNextUp)))
	if p.phone != nil {
		mux.Handle("POST "+prefix+"phone", same.Handler(http.HandlerFunc(p.setPhone)))
		mux.Handle("POST "+prefix+"device", same.Handler(http.HandlerFunc(p.setDevice)))
		mux.HandleFunc("GET "+prefix+"library.koplugin.zip", p.plugin)
	}
	if p.saved != nil {
		mux.Handle("POST "+prefix+"highlights", same.Handler(http.HandlerFunc(p.setHighlights)))
		mux.HandleFunc("GET "+prefix+"highlights", p.showHighlights)
		mux.HandleFunc("GET "+prefix+"highlights.md", p.showHighlights)
	}
	if prefix != "/" {
		mux.Handle("GET "+strings.TrimSuffix(prefix, "/"), http.RedirectHandler(prefix, http.StatusMovedPermanently))
	}
}

func (p *Page) show(w http.ResponseWriter, r *http.Request) {
	email, err := p.identity.Email(r)
	if err != nil {
		p.notSignedIn(w, err)
		return
	}
	p.render(w, r, email, "")
}

func (p *Page) render(w http.ResponseWriter, r *http.Request, email, problem string) {
	data := pageData{Email: email, Error: problem, Reader: "e-reader"}
	if a, configured, ok := p.registry.ByEmail(email); ok {
		data.Configured = configured
		data.Endpoint = p.publicURL + "/kobo/" + a.KoboToken
		data.HardcoverUser = a.Name
		data.LibraryURL, data.CWAUser = p.publicURL+"/", a.CWAUser
		device, err := p.choices.Device(r.Context(), a.Key())
		if err != nil || p.phone == nil { // a Kindle reads through the phone's login
			device = store.Kobo
		}
		data.readsOn(device)
		if on, err := p.choices.NextUp(r.Context(), a.Key()); err == nil {
			data.NextUp = on
		}
		if when, err := p.seen(r.Context(), a.Key()); err == nil && !when.IsZero() {
			data.Seen = when.UTC().Format("2006-01-02 15:04 UTC")
		}
		if p.phone != nil {
			data.Phone, data.PhoneBooks, data.PhoneSync = true, p.phoneURL+"/books", p.phoneURL+"/sync"
			if l, ok, err := p.phone.Login(r.Context(), a.Key()); err != nil {
				log.Printf("setup %s: %v", accounts.Key(email), err)
			} else if ok {
				data.PhoneUser, data.PhonePassword = l.Username, l.Password
				if !l.Seen.IsZero() {
					data.PhoneSeen = l.Seen.UTC().Format("2006-01-02 15:04 UTC")
				}
			}
		}
		if p.saved != nil {
			data.Highlights = true
			if on, err := p.saved.HighlightsOn(r.Context(), a.Key()); err == nil {
				data.HighlightsOn = on
			}
		}
		// Only a refusal counts. Hardcover being down isn't the reader's to fix.
		if _, err := p.hardcover(r.Context(), a.HardcoverToken); errors.Is(err, hardcover.ErrRejected) {
			data.KeyRejected = true
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store") // the page shows a token
	if err := page.Execute(w, data); err != nil {
		log.Printf("setup: %v", err)
	}
}

func (p *Page) save(w http.ResponseWriter, r *http.Request) {
	email, err := p.identity.Email(r)
	if err != nil {
		p.notSignedIn(w, err)
		return
	}
	key := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(r.FormValue("hardcover_key")), "Bearer "))
	user, err := p.hardcover(r.Context(), key)
	if err != nil {
		p.render(w, r, email, "Hardcover didn't accept that key. Copy it again from hardcover.app/account/api.")
		return
	}
	a, configured, ok := p.registry.ByEmail(email)
	if configured {
		p.render(w, r, email, "Your account is configured on the server, so its Hardcover key is changed there, not here.")
		return
	}
	if !ok {
		password, err := newPassword()
		if err == nil {
			a = accounts.Account{Email: email, CWAPassword: password}
			// Two emails can share the part before the @, so a taken name gets a number.
			for n := 1; n <= 5; n++ {
				name := cwaName(user, email)
				if n > 1 {
					name = fmt.Sprintf("%s-%d", name, n)
				}
				a.CWAUser, a.KoboToken, err = p.cwa.Account(r.Context(), name, email, password)
				if err == nil || !strings.Contains(err.Error(), "username is already taken") {
					break
				}
			}
		}
		if err != nil {
			log.Printf("setup %s: %v", accounts.Key(email), err)
			p.render(w, r, email, "Setting up your library account failed. Ask Fabian to look at the shim's log.")
			return
		}
	}
	a.Name, a.HardcoverToken = user, key
	if err := p.registry.Save(r.Context(), a); err != nil {
		log.Printf("setup %s: %v", accounts.Key(email), err)
		p.render(w, r, email, "Saving your account failed. Ask Fabian to look at the shim's log.")
		return
	}
	log.Printf("setup: account %s saved for Hardcover user %s", a.Key(), user)
	http.Redirect(w, r, "./", http.StatusSeeOther)
}

// setNextUp works for a configured account too, since it's kept in the store.
func (p *Page) setNextUp(w http.ResponseWriter, r *http.Request) {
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
	on := r.FormValue("on") != ""
	if err := p.choices.SetNextUp(r.Context(), a.Key(), on); err != nil {
		log.Printf("setup %s: %v", accounts.Key(email), err)
		p.render(w, r, email, "Saving that failed. Ask Fabian to look at the shim's log.")
		return
	}
	log.Printf("setup: account %s next up %v", a.Key(), on)
	http.Redirect(w, r, "./", http.StatusSeeOther)
}

func (p *Page) notSignedIn(w http.ResponseWriter, err error) {
	log.Printf("setup: refused a request: %v", err)
	http.Error(w, "Your sign-in couldn't be checked. Reload this page to try again.", http.StatusUnauthorized)
}

// setPhone makes, replaces or removes the reader's phone login. Like next up, it
// works for a configured account too.
func (p *Page) setPhone(w http.ResponseWriter, r *http.Request) {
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
	what, back := r.FormValue("do"), "phone"
	if what == "kindle" {
		back = "kindle"
	}
	switch what {
	case "new", "kindle":
		err = p.phone.NewLogin(r.Context(), a.Key())
	case "off":
		err = p.phone.RemoveLogin(r.Context(), a.Key())
	default:
		http.Error(w, "unknown choice", http.StatusBadRequest)
		return
	}
	if err != nil {
		log.Printf("setup %s: %v", accounts.Key(email), err)
		p.render(w, r, email, "Saving that failed. Ask Fabian to look at the shim's log.")
		return
	}
	log.Printf("setup: account %s phone login %s", a.Key(), what)
	http.Redirect(w, r, "./#"+back, http.StatusSeeOther)
}

func (p *Page) setDevice(w http.ResponseWriter, r *http.Request) {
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
	device := r.FormValue("device")
	if err := p.choices.SetDevice(r.Context(), a.Key(), device); err != nil {
		log.Printf("setup %s: %v", accounts.Key(email), err)
		p.render(w, r, email, "Saving that failed. Ask Fabian to look at the shim's log.")
		return
	}
	log.Printf("setup: account %s reads on %s", a.Key(), device)
	http.Redirect(w, r, "./#device", http.StatusSeeOther)
}

// plugin sends the Kindle's KOReader plugin, with the reader's login in it.
func (p *Page) plugin(w http.ResponseWriter, r *http.Request) {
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
	var file bytes.Buffer
	if err := p.phone.Plugin(r.Context(), a.Key(), p.phoneURL, &file); err != nil {
		log.Printf("setup %s: %v", accounts.Key(email), err)
		p.render(w, r, email, "Making the plugin failed. Press Make my plugin first, or ask Fabian to look at the shim's log.")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="library.koplugin.zip"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Write(file.Bytes())
}

var unsafeName = regexp.MustCompile(`[^a-z0-9._-]+`)

// cwaName is the reader's Hardcover username, which is unique on Hardcover and
// what they know themselves by. The email's first part stands in if it's empty.
func cwaName(hardcoverUser, email string) string {
	name := strings.Trim(unsafeName.ReplaceAllString(strings.ToLower(hardcoverUser), "-"), "-")
	if name == "" {
		local, _, _ := strings.Cut(strings.ToLower(email), "@")
		name = "reader-" + unsafeName.ReplaceAllString(local, "-")
	}
	return name
}

// newPassword is random, plus one of each character class in case CWA's
// password policy is on.
func newPassword() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw) + "aA1!", nil
}
