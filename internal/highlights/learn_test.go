package highlights

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLearningNeverRepeatsWords(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(io.Discard)
	h := learn(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"secretly":"SECRET answer","n":1}`)
	}))
	body := `{"updatedAnnotations":[
		{"id":"SECRET-id","type":"markup","highlightedText":"SECRET words","attachments":{"strokes":"<svg SECRET>","SECRET name 1":{"data":"/9j/SECRET"}}},
		{"id":"SECRET-ie","type":"a SECRET too long to be the name of any kind of thing"}]}`
	r := httptest.NewRequest("PATCH", at(banks)+"?token=SECRET", strings.NewReader(body))
	r.Header.Set("Authorization", "SECRET")
	r.Header.Set("Cookie", "session=SECRET")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	got := out.String()
	if strings.Contains(got, "SECRET") {
		t.Errorf("logged a secret: %s", got)
	}
	for _, want := range []string{`type:"markup"`, "strokes:<svg, 12>", "<jpeg, 10>", `"Authorization"`, `cookies=["session"]`, `query=["token"]`, "status=200", "secretly:<text, 13>"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	if !strings.Contains(rec.Body.String(), "SECRET answer") {
		t.Error("the answer changed")
	}
	out.Reset()
	r = httptest.NewRequest("POST", "/api/UserStorage/x", strings.NewReader(strings.Repeat("SECRET", 400000)))
	h.ServeHTTP(httptest.NewRecorder(), r)
	if got := out.String(); strings.Contains(got, "SECRET") || !strings.Contains(got, "2400000 bytes") || len(got) > learnLine+100 {
		t.Errorf("logged %d: %.300s", len(got), got)
	}
}
