package daemon

import (
	"net/http/httptest"
	"testing"
)

// The dashboard is about 30 files: a reload must only revalidate them, not download them again.
func TestStaticRevalidates(t *testing.T) {
	h := staticUI()
	for _, p := range []string{"/", "/style.css", "/js/main.js"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", p, nil))
		tag := w.Header().Get("ETag")
		if w.Code != 200 || w.Body.Len() == 0 || tag == "" || w.Header().Get("Cache-Control") != "no-cache" {
			t.Fatalf("%s: %d, %d bytes, ETag %q, %q", p, w.Code, w.Body.Len(), tag, w.Header().Get("Cache-Control"))
		}
		for sent, want := range map[string]int{tag: 304, `"older"`: 200} {
			r := httptest.NewRequest("GET", p, nil)
			r.Header.Set("If-None-Match", sent)
			w = httptest.NewRecorder()
			if h.ServeHTTP(w, r); w.Code != want {
				t.Errorf("%s with %s: %d, want %d", p, sent, w.Code, want)
			}
		}
	}
	w := httptest.NewRecorder()
	if h.ServeHTTP(w, httptest.NewRequest("GET", "/nope", nil)); w.Code != 404 {
		t.Errorf("/nope: %d", w.Code)
	}
}
