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
# Reading on a phone

A reader can use Readest on their phone alongside the Kobo. The shim serves an
OPDS feed of their Hardcover shelves and a KOReader sync server, on `PHONE_ADDR`
under `/phone`, off when that's unset. Progress goes to Hardcover through the
same worker as a Kobo's, and the place in the book goes both ways between phone
and Kobo.

## INVARIANT

The phone path skips Cloudflare Access, since an app can't sign in there, so this
login is all that guards it. Every route but `users/create`, which only refuses,
goes through signedIn. A login opens the reader's own shelves and places and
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
sent is saved before they're sent (phone_files). A book from anywhere else is
accepted and ignored.

The place the shim last sent to the Kobo is saved (PushedValue, PushedSource). CWA
dates it later than the phone's report, so without that the phone would be told
its own place is the Kobo's newer one.

If CWA can't be asked for the Kobo's place, the phone gets an error, not the
shim's older place, because Readest would then upload over a newer one.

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

Readest has its own bookshelf and knows nothing of Hardcover's, so each entry's one
Atom category is its shelf (cwasync.MainShelf: Currently Reading, Next Up, Want to
Read, Read, then a list). Readest saves that as the book's subject, replacing the
file's, and "Group by... > Subjects" makes folders of it. It only reads an entry
again when `updated` moves and the reader has "Download updated items again" on, so
phone_shelves saves when a book changed shelf and `updated` is the later of that and
CWA's date. Don't pass that date to files.open: the file hasn't changed. A finished
book leaves Reading Now, so Readest never hears and keeps its last folder.

Readest tries KOReader's headers first, X-Auth-Key being the password's MD5, then
basic auth. After a 401 it tries to register, and shows a 402 there as "Invalid
credentials".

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

## VERIFY

    go test -race ./internal/phone/ ./internal/place/
    PLACE_BOOKS="<path without extension> ..." go test -run RealBooks -v ./internal/place

On 2026-12-25 all 32,601 koboSpans of Ancillary Mercy and A Court of Wings and
Ruin came back unchanged through the epub, and the feed, a download and a cover
worked against the real CWA. A real state PUT that day held Type KoboSpan, Value
kobo.41.1 and Source OEBPS/chapter059.xhtml, the form sent here.

Not yet seen live: Readest itself against this server, and a Kobo moving to a place
the shim sent.

## SEE ALSO

- [arch-cwa-sync.md](arch-cwa-sync.md) - the collections the feed lists, and
  CWA's state API.
- [arch-matching.md](arch-matching.md) - the worker that gets the reports.
- [arch-kobo-traffic.md](arch-kobo-traffic.md) - what the Kobo itself sends.
