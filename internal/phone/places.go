package phone

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"time"

	"github.com/fabianvf/kobo-progress-shim/internal/accounts"
	"github.com/fabianvf/kobo-progress-shim/internal/capture"
	"github.com/fabianvf/kobo-progress-shim/internal/cwasync"
	"github.com/fabianvf/kobo-progress-shim/internal/place"
	"github.com/fabianvf/kobo-progress-shim/internal/store"
)

const (
	statusReading  = "Reading"
	statusFinished = "Finished"
	koboSpan       = "KoboSpan"

	// finishedAt is a phone's percent that counts as finished, as in CWA.
	finishedAt = 99

	// A phone reports every few seconds while reading. Hardcover hears once the
	// reader stops for settle, or every longest while they go on.
	settle   = 2 * time.Minute
	longest  = 10 * time.Minute
	maxTries = 5
)

var document = regexp.MustCompile(`^[0-9a-f]{32}$`)

// getPlace answers with the newer of the phone's own last place and the Kobo's.
func (s *Server) getPlace(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	doc := r.PathValue("document")
	uuid, ok, err := s.store.PhoneFile(r.Context(), doc)
	if err != nil {
		s.failed(w, a, err)
		return
	}
	if !ok {
		answer(w, http.StatusOK, map[string]any{}) // not one of the library's books
		return
	}
	p, saved, err := s.store.PhonePlace(r.Context(), a.Key(), uuid)
	if err != nil {
		s.failed(w, a, err)
		return
	}
	st, newer, err := s.koboPlace(r.Context(), a, uuid, p)
	if err != nil {
		// No answer beats an old one, which could move the phone back.
		s.failed(w, a, err)
		return
	}
	if newer {
		out := map[string]any{"document": doc, "percentage": min(1, *st.Percent/100), "device": "Kobo", "device_id": "kobo", "timestamp": st.Modified.Unix()}
		pointer, err := s.pointer(r.Context(), uuid, st.Location)
		if err != nil {
			log.Printf("phone %s %s: only a percent for the phone: %v", a.Key(), uuid, err)
		} else {
			out["progress"] = pointer
		}
		answer(w, http.StatusOK, out)
		return
	}
	if !saved {
		answer(w, http.StatusOK, map[string]any{})
		return
	}
	answer(w, http.StatusOK, map[string]any{"document": doc, "progress": p.Pointer, "percentage": p.Percent / 100, "device": p.Device, "device_id": p.DeviceID, "timestamp": p.At.Unix()})
}

// koboPlace returns the Kobo's place if it's newer than the phone's. CWA is only
// asked about a book with reported progress, because asking makes a state for a
// book that had none, which then goes to the Kobo.
func (s *Server) koboPlace(ctx context.Context, a accounts.Account, uuid string, p store.PhonePlace) (cwasync.State, bool, error) {
	if kobo, err := s.hasKobo(ctx, a.Key()); err != nil || !kobo {
		return cwasync.State{}, false, err
	}
	b, ok, err := s.store.Get(ctx, a.Key(), uuid)
	if err != nil || !ok || b.Status == "" {
		return cwasync.State{}, false, err
	}
	st, err := s.cwa.State(ctx, a.KoboToken, uuid)
	if err != nil {
		return cwasync.State{}, false, err
	}
	ours := st.Location.Value == p.PushedValue && st.Location.Source == p.PushedSource
	return st, st.Located && st.Percent != nil && !ours && st.Modified.After(p.At), nil
}

func (s *Server) pointer(ctx context.Context, uuid string, at cwasync.Location) (string, error) {
	epub, kepub, done, err := s.both(ctx, uuid)
	if err != nil {
		return "", err
	}
	defer done()
	spot, err := kepub.FromSpan(place.Span{Source: at.Source, ID: at.Value})
	if err != nil {
		return "", err
	}
	return epub.XPointer(spot)
}

// both opens the phone's file and the Kobo's.
func (s *Server) both(ctx context.Context, uuid string) (epub, kepub *place.Book, done func(), err error) {
	b, ok, err := s.byUUID(ctx, uuid)
	if err != nil {
		return nil, nil, nil, err
	}
	if !ok {
		return nil, nil, nil, errors.New("phone: the book left the library")
	}
	epub, closeEpub, err := s.files.book(ctx, b, "epub")
	if err != nil {
		return nil, nil, nil, err
	}
	kepub, closeKepub, err := s.files.book(ctx, b, "kepub")
	if err != nil {
		closeEpub.Close()
		return nil, nil, nil, err
	}
	return epub, kepub, func() { closeEpub.Close(); closeKepub.Close() }, nil
}

// putPlace saves the phone's place. Passing it on waits for Run, so the phone
// never waits on CWA or Hardcover.
func (s *Server) putPlace(w http.ResponseWriter, r *http.Request, a accounts.Account) {
	var in struct {
		Document   string   `json:"document"`
		Progress   string   `json:"progress"`
		Percentage *float64 `json:"percentage"`
		Device     string   `json:"device"`
		DeviceID   string   `json:"device_id"`
	}
	err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in)
	if err != nil || !document.MatchString(in.Document) || in.Percentage == nil || !(*in.Percentage >= 0 && *in.Percentage <= 1) || len(in.Progress) > 4096 {
		answer(w, http.StatusBadRequest, map[string]any{"message": "Invalid fields"})
		return
	}
	now := s.now()
	uuid, ok, err := s.store.PhoneFile(r.Context(), in.Document)
	if err == nil && ok {
		err = s.store.UpdatePhonePlace(r.Context(), a.Key(), uuid, func(p *store.PhonePlace) {
			percent := *in.Percentage * 100
			if p.Pointer != in.Progress || p.Percent != percent { // an app repeats itself when it's opened
				if !p.Report {
					p.Waiting = now
				}
				p.Kobo, p.Report, p.Tries = true, true, 0
			}
			p.Pointer, p.Percent, p.Device, p.DeviceID, p.At = in.Progress, percent, in.Device, in.DeviceID, now
		})
	}
	if err != nil {
		s.failed(w, a, err)
		return
	}
	// A book from somewhere else is accepted and forgotten, so the app doesn't
	// show an error on every page.
	answer(w, http.StatusOK, map[string]any{"document": in.Document, "timestamp": now.Unix()})
}

// Run passes places on until ctx ends. What's waiting is in the store, so a
// restart loses nothing.
func (s *Server) Run(ctx context.Context) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.passOn(ctx)
		}
	}
}

func (s *Server) passOn(ctx context.Context) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("phone failed: %T", recovered)
		}
	}()
	waiting, err := s.store.WaitingPhonePlaces(ctx)
	if err != nil {
		log.Printf("phone: %v", err)
		return
	}
	for _, p := range waiting {
		a, ok := s.account(p.User)
		if !ok {
			continue
		}
		if p.Kobo {
			s.sendToKobo(ctx, a, p)
		}
		now := s.now()
		if p.Report && (p.Percent >= finishedAt || now.Sub(p.At) >= settle || now.Sub(p.Waiting) >= longest) {
			s.reporter.Progress(report(p))
			s.update(ctx, p, func(saved *store.PhonePlace) { saved.Report = false })
		}
	}
}

// update clears what was passed on, unless the phone has turned a page since.
func (s *Server) update(ctx context.Context, p store.PhonePlace, fn func(*store.PhonePlace)) {
	err := s.store.UpdatePhonePlace(ctx, p.User, p.EntitlementID, func(saved *store.PhonePlace) {
		if saved.At.Equal(p.At) {
			fn(saved)
		}
	})
	if err != nil {
		log.Printf("phone %s %s: %v", p.User, p.EntitlementID, err)
	}
}

func report(p store.PhonePlace) capture.Progress {
	status := statusReading
	if p.Percent >= finishedAt {
		status = statusFinished
	}
	return capture.Progress{User: p.User, EntitlementID: p.EntitlementID, Percent: int(p.Percent), Status: status,
		LastModified: p.At.UTC().Format(time.RFC3339), Library: true}
}

// hasKobo is false for a reader with only a Kindle, so CWA isn't made to convert
// every book they open for a Kobo that isn't there.
func (s *Server) hasKobo(ctx context.Context, user string) (bool, error) {
	device, err := s.store.Device(ctx, user)
	return device != store.Kindle, err
}

func (s *Server) sendToKobo(ctx context.Context, a accounts.Account, p store.PhonePlace) {
	kobo, err := s.hasKobo(ctx, p.User)
	if err != nil {
		log.Printf("phone %s: %v", p.User, err)
		return
	}
	if s.dryRun || !kobo {
		s.update(ctx, p, func(saved *store.PhonePlace) { saved.Kobo = false })
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	sent, err := s.toKobo(ctx, a, p)
	if err != nil {
		log.Printf("phone %s %s: place not sent to the Kobo: %v", p.User, p.EntitlementID, err)
		s.update(ctx, p, func(saved *store.PhonePlace) {
			saved.Tries++
			saved.Kobo = saved.Tries < maxTries
		})
		return
	}
	if sent != (cwasync.Location{}) {
		log.Printf("phone %s %s: place sent to the Kobo at %.0f%%", p.User, p.EntitlementID, p.Percent)
		// Kept even if the phone moved on, or its own place would look like the Kobo's.
		if err := s.store.UpdatePhonePlace(ctx, p.User, p.EntitlementID, func(saved *store.PhonePlace) {
			saved.PushedValue, saved.PushedSource = sent.Value, sent.Source
		}); err != nil {
			log.Printf("phone %s %s: %v", p.User, p.EntitlementID, err)
		}
	}
	s.update(ctx, p, func(saved *store.PhonePlace) { saved.Kobo = false })
}

// toKobo moves the Kobo's place forward to the phone's, and returns where to. It
// never moves it back, and never without an exact place: a percent alone could
// land the reader somewhere wrong.
func (s *Server) toKobo(ctx context.Context, a accounts.Account, p store.PhonePlace) (cwasync.Location, error) {
	none := cwasync.Location{}
	if p.Percent <= 1 { // just opened, which the worker doesn't count as reading either
		return none, nil
	}
	epub, kepub, done, err := s.both(ctx, p.EntitlementID)
	if err != nil {
		return none, err
	}
	defer done()
	spot, err := epub.FromXPointer(p.Pointer)
	if err != nil {
		return none, err
	}
	span, chapter, err := kepub.Span(spot)
	if err != nil {
		return none, err
	}
	st, err := s.cwa.State(ctx, a.KoboToken, p.EntitlementID)
	if err != nil {
		return none, err
	}
	if st.Status == statusFinished {
		return none, nil
	}
	if st.Located {
		kobo, err := kepub.FromSpan(place.Span{Source: st.Location.Source, ID: st.Location.Value})
		behind := err == nil && kobo.Before(spot)
		if err != nil {
			behind = st.Percent != nil && *st.Percent < p.Percent
		}
		if !behind && p.Percent < finishedAt {
			return none, nil
		}
	}
	status := statusReading
	if p.Percent >= finishedAt {
		status = statusFinished
	}
	to := cwasync.Location{Value: span.ID, Type: koboSpan, Source: span.Source}
	return to, s.cwa.SetPlace(ctx, a.KoboToken, p.EntitlementID, to, p.Percent, chapter, status)
}
