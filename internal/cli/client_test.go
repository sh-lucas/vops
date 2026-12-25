package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientErrors(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":"unknown key \"foo\"\nline 2"}`: "unknown key \"foo\"\nline 2",
		`{"error":"a <b> \\o/"}`:                  `a <b> \o/`,
		"404 page not found\n":                    "404 page not found",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			w.Write([]byte(body))
		}))
		c := &client{&http.Client{Transport: rewrite(srv.URL)}}
		if _, err := c.do("GET", "/api/x", nil); err == nil || err.Error() != want {
			t.Errorf("%s:\n got %v\nwant %s", body, err, want)
		}
		srv.Close()
	}
}

// rewrite sends every request to a test server.
type rewrite string

func (u rewrite) RoundTrip(r *http.Request) (*http.Response, error) {
	r.URL.Host = strings.TrimPrefix(string(u), "http://")
	return http.DefaultTransport.RoundTrip(r)
}
