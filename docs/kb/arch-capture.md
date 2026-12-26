---
id: arch-capture
covers:
  - cmd/kobo-capture/**
  - internal/capture/**
see_also:
  - arch-kobo-traffic
  - arch-cwa-sync
  - arch-phone
  - arch-highlights
---
# Capture proxy

Phase 0 of the Kobo to Hardcover sync. It sits in front of CWA and records what
the Kobo sends, so the spec can be written from real traffic.

## INVARIANT

Capture never changes Kobo traffic, and delays it only through the Gate below. A
broken response fails a sync on a device with no useful error, and the only
recovery is editing its config over USB. Hence the non-blocking queue, the writer
that never errors, and a recorder that starts even when its file can't be opened.

The Gate holds one request: a reader's GET /v1/library/sync, while a state PUT
they just sent is being handled, so a book finished on the Kobo moves between
collections in that same sync. The hold opens when the PUT arrives, before it's
passed on, because the Kobo starts its sync 150 ms after the PUT (seen
2026-12-18). It ends when the worker has updated the collections, and never later
than 4 seconds from the PUT, whatever happens to the report: a failed PUT, a full
queue, an observer with no Observer or a panic all release it or run out. Only the
reporting reader's sync waits, and only with a live CWA sync, never in dry run.
Every release path has to stay, or each sync pays the full limit.

Host, the raw query and X-Forwarded-* reach CWA as received. CWA builds absolute
download and cover URLs from them, so losing them sends the Kobo to the wrong host.

The transport must not add Accept-Encoding. It would change what upstream
returns, and Go would then transparently decode it, hiding the real response.

Secrets stay out of the capture file. Headers use an allowlist so an auth header
nobody has seen yet is redacted by default. A JSON body that fails to parse is
dropped, because it can't be redacted. CWA's token is a path segment that also
appears inside returned download URLs, so it is scrubbed from every string, not
only the request line.

The CWA token in the path is turned into accounts.Key before anything leaves
capture, and only the key travels with Progress, Rating and SyncedBook.

The CWA sync main starts changes what the Kobo receives on its next sync, by
design, through CWA's own state API. It never touches a request in flight, and it
runs on its own goroutine, so it can't delay one. The setup page listens on its
own port, never the Kobo's, and so does phone reading (arch-phone), which
startSync's second result starts once the worker exists. startSync returns the sync to the worker, nil when
it's off, which also leaves the Gate off. See arch-cwa-sync.

The Observer runs on the recorder's goroutine, after the Kobo already has its
response, so its methods must not block. It reads the unredacted exchange, because
a store lookup needs the Kobo's auth. See arch-matching for how that stays out of
logs.

With `HIGHLIGHTS=on`, main wraps the proxy so the Kobo's reading services requests are
answered by arch-highlights and never reach the proxy, CWA or the capture file. Every
other request passes through it untouched, and it learns whose Kobo it is only after
the answer is sent.

The file's size cap must stay under the volume's sizeLimit. Breaching sizeLimit
evicts the pod, which takes down the Kobo's path along with the capture.

## DECISION

Hold the Kobo's library sync for a report in flight, 2026-12-18, Fabian's call,
which replaced "never delay Kobo traffic". He wanted a finished book to leave Next
Up in the sync that reported it. The PUT comes 150 ms before the sync, too soon
for any work, and holding the PUT instead would hold the report itself. The 4
second limit keeps the worst case one slow sync. Rewriting a response is still
out (2026-11-03).

Go rather than Python, 2026-11-01: a static binary on a distroless image is
simpler to build and deploy, and nothing here needs a Python library.

Standalone sidecar rather than a CWA PR, 2026-11-01. CWA calls Hardcover inline
during the Kobo's PUT with no timeout (CWA cps/services/hardcover.py, v4.0.8),
which breaks the invariant above, and fixing that means adding a durable queue and
review UI to a project with 146 open PRs. A sidecar also works unchanged with the
Calibre-Web-NextGen fork.

## VERIFY

    go test -race ./...

## SEE ALSO

- [arch-kobo-traffic.md](arch-kobo-traffic.md) - owns the claims about which
  requests pass through CWA, which decide what capture can and can't see.
