package highlights

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestWrapPassesCWAsOwnAPI(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var got []string
	h := (&Server{}).Wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = append(got, r.URL.Path) }))
	for _, path := range []string{"/api/v1/books", "/api/v2/other"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	if strings.Join(got, " ") != "/api/v1/books /api/v2/other" {
		t.Errorf("CWA got %q", got)
	}
	if s := logged.String(); strings.Contains(s, "/api/v1/") || !strings.Contains(s, "/api/v2/other") {
		t.Errorf("logged %q", s)
	}
}
