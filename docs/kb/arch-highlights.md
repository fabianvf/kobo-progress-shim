---
id: arch-highlights
covers:
  - internal/highlights/**
see_also:
  - arch-capture
  - arch-kobo-traffic
  - arch-cwa-sync
---
# Highlights and notes from the Kobo

The shim saves the highlights readers make in the library's books and gives them
back when the Kobo asks. A reader turns it on, reads them and downloads them as
Markdown on the setup page. Off unless `HIGHLIGHTS=on`.

## INVARIANT

A Kobo replaces a book's highlights with whatever its GET answers, and an empty
list, a 401, a 404 or a 304 all empty the book. So in a library book the GET gives
everything saved plus anything only Kobo has, and whatever can't be settled gets
503, never an empty list: CWA down, the store failing, a Kobo not recognized. The
reports disagree on whether a 503 keeps the highlights, but it's the best known.

Nothing is accepted unsaved. The Kobo sends again what wasn't accepted. A 401 from
Kobo on a PATCH is passed on after saving, or the Kobo never renews its login.

These paths never reach CWA, in any spelling, once this is on. CWA v4.0.8 answers
them all with an empty list before its own handlers run
(_kobo_reading_services_stub, cps/kobo.py:1369), store books included. If this can't
start, Unavailable refuses them. Case is ignored because Access's bypass ignores it.

Books from Kobo and readers who didn't turn this on are passed to Kobo unchanged,
without CWA's cookie or the tunnel's headers.

A highlight is kept and returned exactly as the Kobo sent it, unknown fields too. A
deleted one keeps its id with no data, or Kobo's older copy would bring it back.

The requests carry no CWA token. Whose Kobo it is comes from CWA's session cookie,
Kobo's userkey or its bearer token, learned from the same Kobo's /kobo/<token>
requests. Only hashes are saved, for 30 days. One seen for two readers is nobody's,
because CWA can give every Kobo the same placeholder. The device id isn't used: it
isn't a secret, and this is all that guards a public path.

A highlight's text is private. It's never logged, by learn.go either, and these requests skip the
capture file. The page shows a reader only their own.

## GOTCHA

Turning it on takes three things together: `HIGHLIGHTS=on`, CWA's
config_hardcover_annotations_sync, which makes CWA name the library's address as the
reading services host, and an Access bypass for /api/v3, /api/UserStorage and
/api/v1/overdrive (Libby's pages, which use the same host). CWA's setting is for
every Kobo at once. Its own Hardcover push never runs, since the requests don't
reach it. The setting before the other two would break highlights on every Kobo.

The bypass lets anyone relay requests to Kobo's reading services through here, with
their own Kobo login. It gives them nothing they can't do directly.

Highlights made before this was on may be lost: the Kobo only sends changes, so ones
it already sent are known only if Kobo's servers kept them. That's no worse than
without the shim, when Kobo's answer alone decides.

Handwriting and notebooks aren't handled. Nobody here has seen what a stylus sends,
so every request here logs a "learn:" line (learn.go) with the shape of what was sent
and answered: names, types, sizes and formats, never words, ids or logins. The saved
highlight has the exact original, attachments included. On the device a drawing is
.kobo/markups/<bookmark id>.svg over a .jpg of the page, which an upload could read.
Notebooks go straight to storeapi.kobo.com and never pass here.

Other /api/ paths go to CWA and are logged too, in case a Kobo expects more of its
reading services host. /api/v1 isn't, because CWA 5.0's own pages call it.

The saved highlights are in the shim's own database. The cluster's nightly job has
backed it up since 2026-12-18 (home-cluster-manifests, arch-books.md).

## DECISION

Fabian accepted that existing highlights might be lost, 2026-12-26, to get automatic
capture rather than uploading the Kobo's database by hand.

CWA's own setting names the host rather than the shim changing the Kobo's
initialization answer, 2026-12-26, because the shim never rewrites a response from
CWA. The cost is that it can't be tried on one Kobo alone. The per-reader switch
limits what's saved and answered, not the route.

Kobo still gets each change, 2026-12-26, so turning this off leaves Kobo with what it
would have had.

## VERIFY

    go test -race ./internal/highlights/ ./internal/setup/

The formats and what empties a book come from Calibre-Web-NextGen's code and its
issues 2958 and 3035, measured by others on Kobo Claras, read on 2026-12-26.

Not yet seen: any of this with a real Kobo.

## SEE ALSO

- [arch-capture.md](arch-capture.md) - the proxy this wraps.
- [arch-kobo-traffic.md](arch-kobo-traffic.md) - what else the Kobo calls.
- [arch-cwa-sync.md](arch-cwa-sync.md) - the setup page and accounts.
