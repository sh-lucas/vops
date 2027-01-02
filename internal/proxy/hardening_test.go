package proxy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// route serves a table with one route of project "a" (limits l) to app.
func route(t *testing.T, app http.Handler, l *Limits) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(app)
	t.Cleanup(up.Close)
	tb := NewTable()
	tb.SetRoutes([]Route{{Project: "a", Service: "web", Domains: []string{"a.test"}, Backends: []string{strings.TrimPrefix(up.URL, "http://")}, Limits: l}})
	srv := httptest.NewServer(idleBodies(Handler(tb)))
	t.Cleanup(srv.Close)
	return srv
}

func do(t *testing.T, srv *httptest.Server, req *http.Request) (int, string) {
	t.Helper()
	req.Host = "a.test"
	resp, err := srv.Client().Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The upstream timeout covers the wait for response headers only: a slow app is a 504, a long stream is not cut.
func TestUpstreamHeaderTimeout(t *testing.T) {
	srv := route(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(3 * time.Second)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range 4 {
			fmt.Fprintf(w, "data: %d\n\n", i)
			w.(http.Flusher).Flush()
			time.Sleep(500 * time.Millisecond)
		}
	}), &Limits{Timeout: 1})
	req, _ := http.NewRequest("GET", srv.URL+"/slow", nil)
	start := time.Now()
	if code, _ := do(t, srv, req); code != 504 || time.Since(start) > 2500*time.Millisecond {
		t.Fatalf("slow upstream: %d after %s", code, time.Since(start))
	}
	req, _ = http.NewRequest("GET", srv.URL+"/events", nil)
	if code, body := do(t, srv, req); code != 200 || !strings.Contains(body, "data: 3") {
		t.Fatalf("a stream longer than the timeout was cut: %d %q", code, body)
	}
}

// The header timeout starts once the request is written: an upload slower than it is not a 504.
func TestUpstreamTimeoutAfterUpload(t *testing.T) {
	srv := route(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, n)
	}), &Limits{Timeout: 1})
	pr, pw := io.Pipe()
	go func() {
		for range 5 {
			pw.Write([]byte("x"))
			time.Sleep(400 * time.Millisecond)
		}
		pw.Close()
	}()
	req, _ := http.NewRequest("POST", srv.URL+"/upload", pr)
	if code, body := do(t, srv, req); code != 200 || body != "5" {
		t.Fatalf("slow upload: %d %q", code, body)
	}
}

// X-Forwarded-For is the tcp peer, never what the client sent (the daemon trusts it for login events).
func TestForwardedForIsOverwritten(t *testing.T) {
	srv := route(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Header.Get("X-Forwarded-For"))
	}), nil)
	req, _ := http.NewRequest("GET", srv.URL, nil)
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	if code, body := do(t, srv, req); code != 200 || body != "127.0.0.1" {
		t.Fatalf("X-Forwarded-For: %d %q", code, body)
	}
}

// A request body that stalls is dropped; one that keeps moving, however slowly overall, is not.
func TestBodyIdleTimeout(t *testing.T) {
	old := BodyIdle
	BodyIdle = 300 * time.Millisecond
	t.Cleanup(func() { BodyIdle = old })
	srv := route(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, n)
	}), nil)
	pr, pw := io.Pipe()
	go func() {
		for range 6 { // 1.2s in total, never 300ms without a byte
			pw.Write([]byte("x"))
			time.Sleep(200 * time.Millisecond)
		}
		pw.Close()
	}()
	req, _ := http.NewRequest("POST", srv.URL, pr)
	if code, body := do(t, srv, req); code != 200 || body != "6" {
		t.Fatalf("slow but moving body: %d %q", code, body)
	}

	c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: a.test\r\nContent-Length: 10\r\n\r\nab")
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("stalled body: no answer: %v", err)
	}
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled body: %d", resp.StatusCode)
	}
}

// Connections past the per-ip cap are closed at accept; a slot frees when one closes.
func TestConnectionCaps(t *testing.T) {
	old := MaxConnsPerIP
	MaxConnsPerIP = 2
	t.Cleanup(func() { MaxConnsPerIP = old })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })}
	go srv.Serve(limitListener{l, &connLimiter{perIP: map[string]int{}}})
	t.Cleanup(func() { srv.Close() })
	get := func(c net.Conn) error {
		fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	var conns []net.Conn
	for range 3 {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	for i, c := range conns[:2] {
		if err := get(c); err != nil {
			t.Fatalf("connection %d under the cap: %v", i, err)
		}
	}
	if err := get(conns[2]); err == nil {
		t.Fatal("a third connection from the same ip was served")
	}
	conns[0].Close()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) { // the server sees the close a moment later
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		err = get(c)
		c.Close()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after one closed: %v", err)
		}
	}
}

// A failed write never replaces the table on disk, and is retried on the next save.
func TestSaveFailureKeepsTheOldFile(t *testing.T) {
	s := &Server{Home: t.TempDir(), table: NewTable()}
	s.table.SetRoutes([]Route{{Project: "a", Service: "web", Domains: []string{"a.test"}, Backends: []string{"127.0.0.1:1"}}})
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(TablePath(s.Home))
	writeTable = func(f *os.File, b []byte) error { f.Write(b[:len(b)/2]); return errors.New("disk full") }
	t.Cleanup(func() {
		writeTable = func(f *os.File, b []byte) error {
			if _, err := f.Write(b); err != nil {
				return err
			}
			return f.Sync()
		}
	})
	s.table.SetRoutes([]Route{{Project: "b", Service: "web", Domains: []string{"b.test"}, Backends: []string{"127.0.0.1:2"}}})
	if err := s.save(); err == nil {
		t.Fatal("save ignored a write error")
	}
	if after, _ := os.ReadFile(TablePath(s.Home)); string(after) != string(before) {
		t.Fatalf("a failed save changed the file: %s", after)
	}
	if entries, _ := os.ReadDir(s.Home); len(entries) != 1 {
		t.Fatalf("temp files left: %d entries", len(entries))
	}
}

// Upgrades (websockets) pass through, and the header timeout doesn't cut them.
func TestUpgrade(t *testing.T) {
	srv := route(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
		line, _ := rw.ReadString('\n')
		time.Sleep(1500 * time.Millisecond) // longer than the timeout
		rw.WriteString("echo " + line)
		rw.Flush()
	}), &Limits{Timeout: 1})
	c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "GET / HTTP/1.1\r\nHost: a.test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	fmt.Fprint(c, "hi\n")
	if line, err := br.ReadString('\n'); err != nil || line != "echo hi\n" {
		t.Fatalf("upgraded connection: %q %v", line, err)
	}
}

// A replica that refuses connections costs a retry on the next one, not a 502: every request is answered, bodies (sized or chunked) arrive whole, max_body still answers 413.
func TestFailoverToTheNextReplica(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "%s %s %s", r.Method, r.Host, b)
	}))
	t.Cleanup(up.Close)
	tb := NewTable()
	tb.SetRoutes([]Route{{Project: "a", Service: "web", Domains: []string{"a.test"}, Backends: []string{freeAddr(t), strings.TrimPrefix(up.URL, "http://")}, Limits: &Limits{MaxBody: 1 << 10}}})
	h := Handler(tb)
	srv := httptest.NewServer(idleBodies(h))
	t.Cleanup(srv.Close)
	for i := range 4 { // round-robin: half of them start at the dead replica
		var body io.Reader = strings.NewReader(fmt.Sprint("body ", i))
		if i >= 2 {
			body = io.MultiReader(body) // unknown length: chunked
		}
		req, _ := http.NewRequest("POST", srv.URL, body)
		if code, got := do(t, srv, req); code != 200 || got != fmt.Sprint("POST a.test body ", i) {
			t.Fatalf("request %d: %d %q", i, code, got)
		}
	}
	for range 2 {
		if w := serve(h, "10.0.0.1", "POST", io.LimitReader(zeros{}, 1<<20), -1); w.Code != 413 {
			t.Fatalf("chunked over max_body: %d %s", w.Code, w.Body)
		}
	}
}

// Failover stays in the request's group: a canary client never lands on stable, even with every canary replica down, and the groups count what their clients got.
func TestFailoverStaysInItsGroup(t *testing.T) {
	answer := func(name string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, name) }))
		t.Cleanup(s.Close)
		return strings.TrimPrefix(s.URL, "http://")
	}
	stable, canary, dead := answer("stable"), answer("canary"), freeAddr(t)
	tb := NewTable()
	tb.SetRoutes([]Route{{Project: "a", Service: "web", Domains: []string{"a.test"}, Backends: []string{dead, stable}, Canary: &Canary{ID: 1, Weight: 50, Backends: []string{dead, canary}}}})
	srv := httptest.NewServer(Handler(tb))
	t.Cleanup(srv.Close)
	get := func(group string) (int, string) {
		req, _ := http.NewRequest("GET", srv.URL, nil)
		req.Header.Set("Cookie", CanaryCookie+"=1."+group)
		return do(t, srv, req)
	}
	for range 2 { // each group's round-robin starts once at the dead replica
		for group, want := range map[string]string{"on": "canary", "off": "stable"} {
			if code, body := get(group); code != 200 || body != want {
				t.Fatalf("%s: %d %q", group, code, body)
			}
		}
	}
	tb.SetCanary(Key{"a", "web"}, &Canary{ID: 1, Weight: 50, Backends: []string{dead}})
	if code, body := get("on"); code != 502 {
		t.Fatalf("canary group down: %d %q, want a 502, not stable", code, body)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st := tb.Canaries()["a/web"]
		if st.Canary == (Counts{3, 1}) && st.Stable == (Counts{2, 0}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stats: %+v", st)
		}
	}
}

// A replica that took the request and then dropped the connection is not retried: the request may have run.
func TestNoFailoverOnceWritten(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			http.ReadRequest(bufio.NewReader(c))
			c.Close()
		}
	}()
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	t.Cleanup(up.Close)
	tb := NewTable()
	tb.SetRoutes([]Route{{Project: "a", Service: "web", Domains: []string{"a.test"}, Backends: []string{l.Addr().String(), strings.TrimPrefix(up.URL, "http://")}}})
	srv := httptest.NewServer(Handler(tb))
	t.Cleanup(srv.Close)
	codes := map[int]int{}
	for range 2 { // no body: only the written request stops the retry
		req, _ := http.NewRequest("POST", srv.URL, nil)
		code, _ := do(t, srv, req)
		codes[code]++
	}
	if codes[200] != 1 || codes[502] != 1 || hits.Load() != 1 {
		t.Fatalf("codes %v, live replica hit %d times", codes, hits.Load())
	}
}

// A replica that drops an idle connection makes the Transport write the request again on a new one. The timer of the first write must not cut the answer to the second.
func TestStreamAfterStaleConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	retried := make(chan struct{})
	go func() {
		stale, err := l.Accept()
		if err != nil {
			return
		}
		br := bufio.NewReader(stale)
		http.ReadRequest(br)
		io.WriteString(stale, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		http.ReadRequest(br) // the second request reuses the connection and gets no answer
		stale.Close()
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		http.ReadRequest(bufio.NewReader(c))
		close(retried)
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nfirst")
		time.Sleep(1500 * time.Millisecond) // longer than the timeout
		io.WriteString(c, " last")
	}()
	tb := NewTable()
	tb.SetRoutes([]Route{{Project: "a", Service: "web", Domains: []string{"a.test"}, Backends: []string{l.Addr().String()}, Limits: &Limits{Timeout: 1}}})
	srv := httptest.NewServer(Handler(tb))
	t.Cleanup(srv.Close)
	srv.Client().Transport.(*http.Transport).DisableKeepAlives = true // or this client retries too, and hides a cut answer
	for _, want := range []string{"ok", "first last"} {
		req, _ := http.NewRequest("GET", srv.URL, nil)
		if code, body := do(t, srv, req); code != 200 || body != want {
			t.Fatalf("%d %q, want %q", code, body, want)
		}
	}
	select {
	case <-retried:
	default:
		t.Fatal("the request was not written twice: this test checks nothing")
	}
}
