package capture

import (
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// releasing hands each report to a goroutine that releases it after delay, or
// never with a negative delay, as a slow or lost report would.
type releasing struct {
	delay time.Duration
	mu    sync.Mutex
	order []string
}

func (o *releasing) Progress(p Progress) {
	if p.Release == nil || o.delay < 0 {
		return
	}
	go func() {
		time.Sleep(o.delay)
		o.log("released")
		p.Release()
	}()
}
func (o *releasing) Rating(Rating)         {}
func (o *releasing) SyncedBook(SyncedBook) {}
func (o *releasing) log(s string) {
	o.mu.Lock()
	o.order = append(o.order, s)
	o.mu.Unlock()
}

func gated(t *testing.T, delay, limit time.Duration) (string, *releasing) {
	t.Helper()
	obs := &releasing{delay: delay}
	front, recorder := startProxy(t, filepath.Join(t.TempDir(), "c.jsonl"), func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sync") {
			obs.log("sync " + strings.Split(r.URL.Path, "/")[2])
		}
		w.WriteHeader(http.StatusOK)
	})
	recorder.Observer = obs
	recorder.Gate = NewGate(limit)
	return front.URL, obs
}

func put(t *testing.T, base string) {
	t.Helper()
	req, _ := http.NewRequest("PUT", base+stateURI, strings.NewReader(stateBody))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func get(t *testing.T, url string) time.Duration {
	t.Helper()
	start := time.Now()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return time.Since(start)
}

func TestLibrarySyncWaitsForTheReport(t *testing.T) {
	base, obs := gated(t, 200*time.Millisecond, 4*time.Second)
	put(t, base)
	took := get(t, base+"/kobo/tok/v1/library/sync")
	if took < 150*time.Millisecond || took > 2*time.Second {
		t.Fatalf("sync took %s", took)
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if got := strings.Join(obs.order, ", "); got != "released, sync tok" {
		t.Fatalf("order = %s", got)
	}
}

func TestHoldNeverOutlastsItsLimit(t *testing.T) {
	base, _ := gated(t, -1, 300*time.Millisecond)
	put(t, base)
	if took := get(t, base+"/kobo/tok/v1/library/sync"); took > 2*time.Second {
		t.Fatalf("sync took %s", took)
	}
	// The lost report holds nothing after its limit.
	if took := get(t, base+"/kobo/tok/v1/library/sync"); took > 100*time.Millisecond {
		t.Fatalf("second sync took %s", took)
	}
}

func TestOnlyTheReportersLibrarySyncWaits(t *testing.T) {
	base, _ := gated(t, -1, 2*time.Second)
	put(t, base)
	if took := get(t, base+"/kobo/other/v1/library/sync"); took > 500*time.Millisecond {
		t.Fatalf("another reader's sync took %s", took)
	}
	if took := get(t, base+"/kobo/tok/v1/initialization"); took > 500*time.Millisecond {
		t.Fatalf("a request that isn't the sync took %s", took)
	}
}

func TestFailedPutHoldsNothing(t *testing.T) {
	obs := &releasing{delay: -1}
	front, recorder := startProxy(t, filepath.Join(t.TempDir(), "c.jsonl"), func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	recorder.Observer = obs
	recorder.Gate = NewGate(2 * time.Second)
	put(t, front.URL)
	time.Sleep(50 * time.Millisecond) // the recorder releases after the response
	if took := get(t, front.URL+"/kobo/tok/v1/library/sync"); took > 500*time.Millisecond {
		t.Fatalf("sync after a failed PUT took %s", took)
	}
}
