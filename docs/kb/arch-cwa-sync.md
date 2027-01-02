---
id: arch-cwa-sync
covers:
  - internal/accounts/**
  - internal/cwasync/**
  - internal/setup/**
  - internal/wanted/**
see_also:
  - arch-matching
  - arch-kobo-traffic
  - arch-phone
  - arch-highlights
---
# Accounts, setup and the Hardcover to CWA sync

Hardcover is the source of truth. A reader sets up their Kobo and Hardcover and
never deals with CWA: the shim makes their CWA account, their Kobo collections
follow their Hardcover shelves and lists, Want to Read is downloaded, and read
status follows Hardcover. The Kobo reports to Hardcover through the worker. CWA
never writes to Hardcover.

## INVARIANT

A user is the CWA sync token in the Kobo's request path. The store, logs and
events only ever see accounts.Key, a hash of it. The token itself lives in the
accounts file and in memory, and the CWA client's errors never carry a URL,
because the token is a path segment.

Books are keyed by user and entitlement id. CWA's books have the same id for
every user, so keying by id alone would merge two people's progress and matches.

A Kobo no account claims is saved but never matched or written, so a second
person's device can't write to the first person's Hardcover. The Any account,
with no Kobo token, takes every device. It only exists alone, for a single-user
setup whose token isn't configured yet, and it can't run this sync.

The sync only sets Finished when Hardcover has the book as read, and only undoes
a Finished it set itself. A book finished on the Kobo or in CWA's web page is
never unmarked, and a book the Kobo is partway through is left alone, because
that's a re-read. Progress is never copied to CWA, because Hardcover's is behind
the device's, and sending it back could move the reader's place.

Only resolved matches are synced. The sync matches CWA books the same way the
worker does, and its review decisions appear on the activity page. A book that
doesn't match is also checked against the shim's own Want to Read requests: exactly
one request with an agreeing author and a fitting title, after dropping a series
marker like "SS 04:", decides. Imports arrive with release-style titles, and only
requested books qualify, which is what makes the looser title safe.

The CWA sync state is its own table rather than fields on store.Book, because the
worker saves whole books across slow network calls and would overwrite it.

Collections only change what the sync added. A book added on the Kobo stays, and
one the sync added and the Kobo removed comes back only if it changes on Hardcover.
"Hardcover" holds every book on any shelf or list, which for a shelf-only account
is everything on the device. A collection deleted on the Kobo is made again: each
run renames every collection to its own name, the only way to ask CWA whether a
shelf still exists, and a gone one is recreated. A run that removes a book from
a collection then renames it away and back, because CWA only resends a shelf the
Kobo already has when the shelf changed (see GOTCHA). The first run after each
start does the same to every collection, so a removal the Kobo never heard of,
from before that existed or a crash in between, is sent then. v0.7.7 started
after v0.7.6 had already dropped Royal Gambit untold, and had nothing to remove.

A book the Kobo reports reading or read changes the collections at once
(Syncer.Moved), while the proxy holds that reader's library sync (arch-capture's
Gate), so it moves in the sync that reported it. Moved works from the last full
run plus the Kobo's word, never asking Hardcover, which is what keeps it inside
the hold: it recomputes Next Up from the cached series and only changes
collections that already exist and whose books differ, without the rename probe.
A re-read of a read book stays read, as on Hardcover. It does nothing in dry run,
before the first run, or while a run holds the lock, since a run can take minutes
and the hold is 4 seconds. Then, once the worker's Hardcover write moves the book,
a full run follows 10 seconds later (Syncer.Soon) to put right whatever Moved
couldn't, like putting the next book on Want to Read. Asks while one waits are
one run.

When Hardcover refuses a reader's key, the run stops before anything else and
gives their Kobo an empty collection named "Hardcover key expired, see <setup
page>", the only way to tell them on the device, since the shim never fails or
changes a Kobo sync. Their other collections are left alone, so a shelf-only Kobo
keeps its books. With a working key the notice isn't desired any more and is
removed like a deleted list. CWA sends an empty shelf as a tag with no items
(cps/kobo.py:906-926).

Next up is a reader's switch on the setup page, off by default, and it's the only
thing in the shim that writes a shelf to Hardcover. When on, each run finds the
next book in every series with a book read or being read, puts any that's on no
shelf on Want to Read, and keeps a Next Up collection of them. The download is the
ordinary Want to Read one, so nothing else had to learn about series. Each book is
added once, by the next_up_added table, so one the reader takes off Want to Read
isn't put back an hour later. Turning it off removes the collection and leaves Want
to Read alone. The switch is in the store, not the account, because a configured
account can't be changed from setup but should still be able to turn it on. Dry run
logs what it would add and writes nothing.

The library list is a private Hardcover list, "Check out from the library", of
books to borrow from a public library because the downloads can't find them. A
Want to Read book goes on once LazyLibrarian has had it Wanted for two weeks with
nothing snatched (wanted.Stalled, timed from the request's Updated, which a
request that stays queued never rewrites). Only a book a library could lend goes on:
released, with a date, at least 100 pages (or no page count), and not an omnibus.
Hardcover's compilation flag also marks story collections like Side Jobs, which a
library does lend, so an omnibus is a compilation whose title says so ("Books
0.1-7", box set, omnibus). One that stops passing, as Hardcover's data changes,
comes off. It stays while it's on Want to Read,
Currently Reading or Next Up, so a library loan moving it to reading doesn't
take it off, and neither does it reaching CWA some other way, which may be a
fake. It comes off when it's in none of those, or when LazyLibrarian finds it
(Snatched, Processed, Have or Open). Like the collections, only what the sync
added comes off, each book is added once so one the reader removes stays off,
and a list deleted on Hardcover is made again when a book next stalls. A list
found public is made private again. It needs write:lists, so a key without it
logs "library list:" each run and the rest of the sync goes on. It runs only
with downloads on, and before the collections, whose Kobo copy of the list it
keeps in step.

Progress goes to CWA only for a copy the Kobo has never opened, with no bookmark
location. After that the Kobo owns its place in the book, except that the reader's
own phone can move it forward to an exact place (arch-phone).

Want to Read downloads one book at a time, never an author, and never queues a
book LazyLibrarian already has Open, Have, Wanted, Snatched or Processed. Only
books the library doesn't hold, by the shim's own CWA matches, are considered, so
what LazyLibrarian remembers can't cause a re-download, and its database can be
wiped. A book asked for before is asked again only if LazyLibrarian no longer holds
it. With LL_SOURCE=HardCover the Hardcover id is tried first, since LazyLibrarian's
main source is then Hardcover too; OpenLibrary is the fallback, and its work must
agree on title and author. One book's failure is logged and the rest go on. A book
that fails three runs in a row is saved as not found, so it's tried weekly rather
than hourly. The failure count reloads the request, so it has to keep
TriedHardcover set, or the saved not found looks like the Hardcover id was never
tried and is retried every run. Green-Eyed Vipers and Hope's End were, 2026-11-04
to 11-09.

Setup is served at /setup/ on the library's public address. The tunnel sends that
path to the setup port, so it's behind the same Access app, and the /kobo bypass
doesn't cover it. Setup trusts only Cloudflare Access's signed token, checked against the team's
keys with the application's AUD, issuer and expiry. On the LAN the setup port can
be reached without passing Access, so a bare email header proves nothing. Each
email gets one account and can only see or change its own. A configured account
with an email (ACCOUNT_EMAIL, or email in ACCOUNTS_FILE) is shown on the page but
not changed there, and setup won't make that email a second account. The page also
asks what the reader reads on, a Kobo, a Kindle or both, and shows the steps for it. A
Kindle reader still gets a CWA account with a Kobo token, since their shelves are kept
as that account's collections. It makes, replaces and removes the login their phone and
Kindle share (arch-phone), and turns on,
shows and downloads their highlights (arch-highlights), for configured accounts too. Accounts made there
are sealed with ACCOUNTS_KEY, which the store never holds, and can't claim a Kobo
a configured account already has. The page tells the reader to browse CWA with its
"Home account" button, and warns when Hardcover refuses their saved key, which is
how an expired key shows. Hardcover being down isn't shown.

Readers sign in to CWA with authentik (generic OAuth since 2026-12-07), which links
a sign-in to the CWA user with the same username or email and otherwise makes
one. So setup adopts the CWA user with the reader's Access email, which is their
authentik email, if there is one, rather than making a second that their sign-in
would never reach. Otherwise it makes one with that email, named after their
Hardcover username, with a number added if CWA already has that name. Either way
the shim sets a password only it knows and never shows: it needs one to log in as
the reader and mark their shelves to sync, which only a shelf's owner can do. A
local password works alongside OAuth. Their CWA user has no password-change role
for the same reason.

## GOTCHA

CWA's Kobo tag removal (HandleTagRemoveItem, cps/kobo.py v4.0.8) deletes the
book's shelf link without changing the shelf row, so shelf.last_modified stays
put, and the Kobo sync only resends a shelf whose last_modified or a link's
date_added is newer than the device's token. A run that only removes never
reaches the Kobo. Arm of the Sphinx stayed in Fabian's Next Up for days after
the shelf dropped it (seen 2026-12-18, shelf last modified 2026-11-11). A rename
to the same name doesn't help either: SQLAlchemy writes nothing for an unchanged
value, which is why touch renames to the name plus a space and back.

The shim needs CWA 5.0 or later. Its web session (web.go) uses CWA's JSON API,
/api/v1, because 5.0 removed the 4.x pages and their forms, POST /login included.
CWA and the shim must be upgraded, and rolled back, together: this shim can't log
in to 4.x, and one before it can't log in to 5.0. The Kobo API and OPDS calls are
the same in both.

CWA changes only the user fields and roles a PATCH names, so AdoptUser must send
nothing it doesn't mean to set, or it overwrites the reader's own choice.

CWA 5.0 gives a Kobo token only to its own user, so sign-up logs in as the reader
for it, which also proves the password works. A new user whose token can't be had
is deleted again, or the next try would fail on a taken name; an adopted one is
never deleted.

CWA allows one username 3 logins a minute and 40 a day. Collections are marked to
sync one at a time, so the shelves in cmd/kobo-capture keep each reader's session.
Logging in for each would stop a new reader's first run at the third.

A Hardcover list's public field reads true even with privacy_setting_id 3,
Private (2026-12-17). The setting is what counts; don't check public. Logged
out, a private list's page still shows its name, but not its books (Fabian
checked, 2026-12-17), so the name mustn't say anything the books would.

LazyLibrarian logs a book search that found nothing below INFO, so a Wanted book
the indexer lacks looks the same as one still being searched: "found 0 books"
every 6 hours. It searches author and title together, so a release named without
the author, like NZBgeek's "A.Desolation.Called.Peace", is never returned.
Fabian grabs those by hand on purpose, since they're more likely fakes.

Read status in CWA is per user, and its Kobo sync reads only that user's status.
An admin can't set it for someone else: the web toggle and "mark selected" write
for whoever is logged in (cps/helper.py:356, v4.0.8). A Calibre read column can
be set by an admin, but the Kobo sync ignores it (cps/kobo.py:1071). So the sync
uses CWA's Kobo state endpoint with that user's token, as their device would.

CWA's state PUT handler needs a CurrentBookmark with ProgressPercent and
ContentSourceProgressPercent and a Statistics key, or it answers 400 or 500
(cps/kobo.py:948-1010). SetStatus sends back the bookmark it read.

A state GET creates an unread state for a book that had none, which the Kobo then
receives on its next sync. If the device had unsent progress for that book, the
newer server state might win, so the sync only reads books it may change: those
read on Hardcover, and those it marked itself. Dry run reads nothing.

A state request for a book CWA doesn't hold is redirected to Kobo's store. The
client doesn't follow redirects, so a token never leaves for Kobo. A collection
request for a tag CWA doesn't know is proxied to Kobo's store by CWA itself, which
answered 403, and on 2026-11-04, after a store outage, 401. So 401, 403 and 404
all mean the collection is gone. A bad token also gets a 401 from CWA, but the
sync's state calls use the token before the collections do, and would fail first.
The first run after Fabian deleted his collections stopped on that 401 and remade
nothing.

Only a shelf's owner can mark it to sync to the Kobo, and the Kobo API creates
shelves unmarked, so a shelf-only account's collections would never reach its
device. For accounts setup made, the shim knows the CWA password and creates the
shelf through the web session first; the Kobo API's create then returns it by name.
A configured account syncs the whole library, where unmarked shelves still arrive
as collections, unless it's given its CWA login (ACCOUNT_CWA_USER and
ACCOUNT_CWA_PASSWORD). Then the shim marks its existing collections to sync too,
finding each shelf's id by name in the page's sidebar, which must happen before
that account is switched to shelf-only sync or its Kobo empties.

A Kobo only hears a collection was deleted when it syncs with the account that
owned it. Moving a Kobo to another CWA account leaves the old account's
collections on the device, which the reader deletes by hand.

CWA marks its session cookie Secure when it enforces HTTPS or OAuth is on, and the
shim reaches it over plain HTTP in the pod, so sessions use a jar that sends the
cookies back anyway. A standard jar would drop them and logins would quietly fail.

The Kobo API's create returns the user's existing shelf of the same name, so the
sync makes names unique, and a person's own shelf with the same name is adopted.

LazyLibrarian's addBook with source HardCover keeps the Hardcover id as its BookID
(seen 2026-11-03). For an author it doesn't have, the first call adds only the
author and answers with an HTML page, and the second adds the book, so the add is
tried twice and the id checked before queueing.

OpenLibrary answers 500 to a search with an empty author, which a Hardcover book
with no author on record sent, so the author is left out then. Those two books
have no author or ISBN on Hardcover, and LazyLibrarian didn't add them from their
Hardcover ids either.

Hardcover's series lists are noisy. One position can hold translations, omnibuses,
merged duplicates, splits like "Elantris (2 of 2)" and books not out yet, and
novellas sit at fractional positions. So the next book is the first whole-number
position past the furthest one read, compilations, merged books and splits are
dropped, a translation into a language the reader hasn't read the series in is
skipped (the Iron Druid's #9 is a German-only book), and the most-read edition at
that place wins. A next book with no release date or one in the future ends the
series rather than skipping ahead. One whose book is paused or did not finish ends
it too. A book in several series, like the Cosmere's, is counted once.

The OPDS feed has no identifiers, so CWA books match on title and author only.

The library list uses the claude-robot CWA account over OPDS basic auth. It can't
read anyone's status, which is why the Kobo token is needed as well.

Access's signing keys are fetched on the first sign-in after a start. That fetch
must outlive the request that began it, and a failed one mustn't start the
once-a-minute limit. A browser drops a request it began while the address was being
typed, and that refused every sign-in for the next minute, which is the likely
cause of Fabian's phone being refused just after v0.8.0 started (2026-12-25). A
remembered Access session skips the login page, so no login prompt doesn't mean
Access was skipped.

## DECISION

Next Up stays the shim's after CWA 5.0, 2026-12-29. CWA's own "Next in your series"
only lists volumes after everything already released (next_books in
cps/services/series_match.py), and Next Up only wants ones that are out, so CWA
would never suggest book 4 of a finished series. Its Add also downloads through
CWA's download sources, not LazyLibrarian.

CWA's Kobo state endpoint rather than writing app.db, 2026-11-03. It runs CWA's
own code, which updates the timestamp the Kobo sync checks (cps/ub.py:735).
Writing app.db from the sidecar would depend on CWA's schema and skip that hook.

Accounts keyed by the CWA token in the path, 2026-11-03, because every Kobo
request already carries it.

Cloudflare Access as the only login for setup, 2026-11-03. Access's policy is the
guest list, and the page acts only on the signed-in email. A second password would
add nothing against the one remaining risk, a stolen Access session.

All of a user's Want to Read is downloaded with no approval, 2026-11-03, Fabian's
call: ebooks are small and storage isn't a concern.

Setup adopts the reader's authentik-made CWA user, and stops showing the
password, 2026-12-17, Fabian's call. CWA logs readers in with authentik, so a
separate shim-made user was a second account. Header login for the shim was
turned down: there are no NetworkPolicies, so any pod could reach CWA on 8083
and send the header to be anyone.

The library list is a private Hardcover list, 2026-12-17, Fabian's call, which
put write:lists in the setup page's key link. Readers with older keys keep
working without it.

Next up marks Want to Read rather than keeping its own Hardcover list, 2026-11-11,
Fabian's call. A list would need the write:lists scope and so a new key for
everyone, and the Want to Read route gets the download for free. A Kobo collection
is the only place the next-up set itself is kept.

## VERIFY

    go test -race ./internal/accounts/ ./internal/cwasync/ ./internal/setup/ ./internal/wanted/
    CWA_LIVE_URL=... go test -run LiveCWA -v ./cmd/kobo-capture   # a throwaway CWA only

LiveCWA signs up, adopts, and makes collections, statuses and places against a real
CWA. On 2026-12-29 it passed on a new v5.0.0, and on a copy upgraded from 4.0.8 with
one book, split book files and OAuth login on. Readers signed up on 4.0.8 by v0.10.0
kept their Kobo token, collections and place, and 4.0.8 started again on the data
5.0 had migrated. Not tried: a real Kobo on 5.0, or signing in through authentik.

Live on 2026-11-03: the first run marked 8 books Finished with no errors. A probe
on throwaway CWA users created a collection, added, renamed, removed and deleted
it, and made a user, their Kobo token, a synced shelf and a collection in it, then
deleted the user.

A read-only run of the next-up selection on Fabian's Hardcover, 2026-11-11, found
36 series and 24 next books, 13 already on Want to Read, all plausible once splits
were dropped. Nothing was written.

On 2026-12-17 a throwaway CWA user was made, found by its email in another case,
adopted, logged into with the new password (the old one refused), given a Kobo
token and deleted, on v4.0.8.

On 2026-12-17 insert_list with privacy 3, insert_list_book, delete_list_book and
update_list were run by hand on a throwaway private list on Fabian's Hardcover,
with the result shapes lists.go reads. Fabian's first setup key lacked
write:lists (403 insufficient_scope) and he replaced it. With the new key on
v0.7.5, 2026-12-18, the first run put 64 books on the list, every book
LazyLibrarian had found nothing for: short stories, unreleased books and an
omnibus among them, which is what the borrowable filter is for. A read-only run
of the filter over that list kept 26 while it dropped every compilation, which
lost Side Jobs, Besieged and Blood Lite III; that's why only omnibuses go.

Not yet seen live: next up adding to Want to Read, the Kobo applying a Finished or
a collection on its next sync, whether it reports a Finished back, whether a Kobo deletes a downloaded book when
it leaves every synced collection, and LazyLibrarian's Hardcover source.

## SEE ALSO

- [arch-matching.md](arch-matching.md) - how the matches this relies on are made,
  and the writes the worker sends.
- [arch-kobo-traffic.md](arch-kobo-traffic.md) - what reaches CWA from the Kobo.
- [arch-phone.md](arch-phone.md) - reading the same shelves on a phone.
