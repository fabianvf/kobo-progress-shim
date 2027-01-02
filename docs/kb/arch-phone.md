---
id: arch-phone
covers:
  - internal/phone/**
  - internal/place/**
see_also:
  - arch-cwa-sync
  - arch-kobo-traffic
  - arch-matching
---
# Reading on a phone or a Kindle

A reader can use Readest on their phone alongside the Kobo. The shim serves an
OPDS feed of their Hardcover shelves and a KOReader sync server, on `PHONE_ADDR`
under `/phone`, off when that's unset. Progress goes to Hardcover through the
same worker as a Kobo's, and the place in the book goes both ways between phone
and Kobo.

A jailbroken Kindle uses the same feed, sync and login through KOReader, with a
plugin of ours (internal/phone/library.koplugin). The setup page gives the plugin as
a zip with the reader's login inside. "Phone" below covers a Kindle too.

## INVARIANT

The phone path skips Cloudflare Access, since an app can't sign in there, so this
login is all that guards it. Every route but `users/create`, which only refuses,
and `auth/login`, which only checks a login, goes through signedIn. The token
`auth/login` gives is the login itself, so replacing the login stops it too. A login opens the reader's own shelves and places and
nothing else: never CWA, setup, a Hardcover key or another reader's books. It's
random, sealed with ACCOUNTS_KEY, one per reader, and replaced or removed on the
setup page.

The Kobo's place only moves forward, and only to an exact place. A percent alone
isn't sent, since it could land the reader somewhere wrong. A book finished in CWA
isn't reopened. The place goes through CWA's own state API and the Kobo takes it
on its next sync, so the Kobo's traffic is still never changed.

A phone and a Kobo meet at a place.Point: a spine item and the count of characters
before the spot, leaving out white space. The phone reads the epub and the Kobo
the kepub CWA made from it, whose elements differ but whose text doesn't. Don't
map between them by element path or by percent.

The phone names a book by its file's checksum, so the checksum of the exact bytes
sent is saved before they're sent (phone_files). A book listed through library.go goes
by the hash it was listed with instead, saved the same way. A book from anywhere else is
accepted and ignored.

The place the shim last sent to the Kobo is saved (PushedValue, PushedSource). CWA
dates it later than the phone's report, so without that the phone would be told
its own place is the Kobo's newer one.

If CWA can't be asked for the Kobo's place, the phone gets an error, not the
shim's older place, because Readest would then upload over a newer one.

The plugin never deletes a book and never fetches one twice, so a book the reader
deletes stays deleted. What it has fetched is in settings/library.lua on the Kindle.

A reader whose device is Kindle (store/device.go) has no Kobo to keep in step, so
CWA isn't asked for its place or sent one, which would also make a kepub of every book
they open. "Both" does everything.

CWA is only asked for the state of a book with reported progress, because asking
makes an unread state that then goes to the Kobo (arch-cwa-sync).

## GOTCHA

Readest reports about every 5 seconds while reading. The Kobo's place follows
within 10 seconds, but Hardcover hears only after 2 quiet minutes, every 10
minutes of reading on, or at once at 99%, which counts as finished as it does in
CWA. What's waiting is in the store, so a restart loses nothing.

Readest downloads new books by itself only from the feed linked as
`http://opds-spec.org/sort/new`. That's Reading Now: Currently Reading and
Next Up. Without that link it would crawl every shelf and download every book ever
read. It follows `next` links too, so a page limit doesn't limit downloads.

Don't put the shelf in the feed's Atom category. v0.8.1 did: Readest saves it as the
book's subject, over the genres in the file. As of v0.12.26 nothing in a feed or a
file sets Readest's Groups or read status. Only the reader does, or its file sync
(WebDAV and the like), which needs a paid plan.

library.go answers the few BookOrbit calls Readest makes, under `/phone/api/v1`, so
Readest can list the whole library without downloading it. The server URL to enter is
`/phone` itself. Readest has this on its main branch since 2026-12-17 but not in
v0.12.26, so the setup page doesn't mention it yet. When a release has it, the page
should offer it in place of the catalog and KOReader Sync, which it covers.

- Each shelf is a library, which a reader can leave out, and a tag, for "Group by... >
  Tags". The collection of everything is neither. Readest adds the tags to the book's
  subjects as well, after the genres.
- Readest replaces the book's series and subjects with what it's sent. Genres come from
  CWA's feed, where only 33 of 143 books had any (2026-12-25). It has no series, so
  those are lost.
- It keeps the first status and progress it gets, so only "read" and a percent are sent,
  never "unread" or "reading", which would then stick. The tags do keep up.
- Its book id is the file's hash, which it never checks against the file. The hash is
  the first in phone_files, or one made from the book's id, and mustn't change once
  sent: Readest would take it for a new file.
- A book already there from an OPDS catalog never gets tags, because Readest counts it
  as edited by hand. It has to be deleted from the phone first.
- Nothing downloads by itself. A tap does it.
- A book missing from an answer is taken off the phone unless it's downloaded, so an
  error must stay an error and never become a short list.
- Highlights, statistics and hand-set statuses aren't kept. The highlight answer names
  the book in neither list, so Readest doesn't mark them synced.

Readest tries KOReader's headers first, X-Auth-Key being the password's MD5, then
basic auth. After a 401 it tries to register, and shows a 402 there as "Invalid
credentials".

KOReader's own catalog sync isn't enough for a Kindle. It reads a feed from the top
until the last book it fetched, and our feed is in CWA's order, so an older book moved
to Currently Reading would never arrive. v2026.07.1 also can't run it by itself. So the
plugin fetches `/books/kindle`, the Reading Now books as JSON, and keeps its own list.

The plugin writes into KOReader's settings, which a running plugin holds in memory and
writes back. A first start opens KOReader's guide, so Progress sync is already running
then and has to be changed in place, not in its file. Progress sync has had its own
file, settings/kosync.lua, only since 2026.07, so an older KOReader is told to update.
It also turns its automatic sync off unless wifi_enable_action is turn_on.

The plugin names files as KOReader's catalog does, "Author - Title.epub", with the
authors joined by ", " and "Unknown Author" for none, so a book fetched one way isn't
fetched again the other.

KOReader ignores a place whose percent is the one it's already at.

CWA runs a metadata export on each download, which is slow, so files are kept in
PHONE_CACHE, up to 256 MB. It's on the capture emptyDir (1 GiB, with the recorder
capped at 512 MiB): raising either cap past the volume's limit evicts the pod.

Asking for a kepub CWA doesn't have makes CWA convert and keep one. The Kobo's own
download does the same.

## DECISION

An existing app over a website, 2026-12-25. A site would need its own reader and
offline storage.

The shim serves the feed and sync itself rather than exposing CWA's, 2026-12-25.
CWA v4.0.8 has both, but they need a CWA password, which readers don't have, and
its progress would skip the shim's matching. CWA's own kosync also gives the Kobo
a percent with no location.

Only Currently Reading and Next Up download by themselves, 2026-12-25. Want to Read
and lists can pass 1,000 books, so those are picked by hand from the catalog.

Forward only for the Kobo, 2026-12-25: a phone left open on an old page must not
move the Kobo back. The cost is that going back on purpose doesn't carry over.

Jailbreak and KOReader for Kindles, 2027-01-01. Amazon's own reader can't report
progress anywhere we can read it, and Send to Kindle has the same gap. CWA 5.0's
KOReader plugin sends progress to CWA, past the shim's matching. The setup page links
to KindleModding's jailbreak finder and doesn't copy any steps, since the right
jailbreak depends on the model and firmware and changes every few months.

## VERIFY

    go test -race ./internal/phone/ ./internal/place/
    KOREADER=<unpacked koreader>/lib/koreader xvfb-run go test -run RealKOReader -v ./internal/phone   # Linux
    PLACE_BOOKS="<path without extension> ..." go test -run RealBooks -v ./internal/place

On 2026-12-25 all 32,601 koboSpans of Ancillary Mercy and A Court of Wings and
Ruin came back unchanged through the epub, and the feed, a download and a cover
worked against the real CWA. A real state PUT that day held Type KoboSpan, Value
kobo.41.1 and Source OEBPS/chapter059.xhtml, the form sent here.

On 2026-12-25 Readest's own sync code, main at 25d01ab bundled with its app parts
stubbed, ran against library.go with test books: it signed in, listed, downloaded, sent
and fetched a place, and followed a book to another shelf.

On 2027-01-01 RealKOReader passed on KOReader v2026.07.1 for Linux arm64: the plugin
set itself up, fetched the book, sent its place, went to a newer place from the Kobo,
took a replaced login, and left a deleted book deleted.

Not yet seen live: any of this on a real Kindle, including Wi-Fi coming and going, and
copying the plugin over from a Mac. Also the Readest app using library.go, and a Kobo moving to a place
the shim sent.

## SEE ALSO

- [arch-cwa-sync.md](arch-cwa-sync.md) - the collections the feed lists, and
  CWA's state API.
- [arch-matching.md](arch-matching.md) - the worker that gets the reports.
- [arch-kobo-traffic.md](arch-kobo-traffic.md) - what the Kobo itself sends.
