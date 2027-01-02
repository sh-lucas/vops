// Package proxy is the routing table and reverse proxy in front of every routed container.
package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Key struct{ Project, Service string }

type entry struct {
	domains  []string
	backends []string
	next     *atomic.Uint64
	canary   *Canary // a canary group (release modes), nil = none
	cnext    *atomic.Uint64
}

// Canary is a second group of backends taking Weight% of a service's clients, sticky by cookie (a release
// waiting for approval with x-vops.release: canary). ID is the release's.
type Canary struct {
	ID       int64    `json:"id"`
	Weight   int      `json:"weight"`
	Backends []string `json:"backends"`
}

// Table maps hosts to backends. Services own their domains; Set replaces a service atomically.
type Table struct {
	mu       sync.RWMutex
	services map[Key]entry
	hosts    map[string]Key
	limits   map[string]*Limits // per project; a preview without its own uses its project's
	limiter  *limiter
	groups   sync.Map // Key -> *groupStats: requests and 5xx per group while a canary runs

	// OnChange runs after every Set/Replace, synchronously (the daemon pushes the table to the proxy process with it).
	// Its error (the proxy did not confirm) is what Set and Replace return.
	OnChange func() error
}

func NewTable() *Table {
	return &Table{services: map[Key]entry{}, hosts: map[string]Key{}, limits: map[string]*Limits{}, limiter: newLimiter()}
}

func newEntry(domains, backends []string, c *Canary) entry {
	if c != nil && len(c.Backends) == 0 {
		c = nil
	}
	if c != nil {
		c = &Canary{c.ID, c.Weight, slices.Clone(c.Backends)}
	}
	return entry{slices.Clone(domains), slices.Clone(backends), new(atomic.Uint64), c, new(atomic.Uint64)}
}

// Set replaces the domains and backends ("127.0.0.1:port") of a service, keeping its canary. No backends removes it.
func (t *Table) Set(k Key, domains, backends []string) error {
	t.mu.Lock()
	if len(backends) == 0 || len(domains) == 0 {
		delete(t.services, k)
	} else {
		t.services[k] = newEntry(domains, backends, t.services[k].canary)
	}
	t.reindex()
	t.mu.Unlock()
	return t.changed()
}

// SetCanary sets (nil: removes) the canary group of a routed service.
func (t *Table) SetCanary(k Key, c *Canary) error {
	t.mu.Lock()
	if e, ok := t.services[k]; ok {
		t.services[k] = newEntry(e.domains, e.backends, c)
	}
	t.mu.Unlock()
	return t.changed()
}

// Replace swaps the whole table and the projects' limits (used when rebuilding from podman). The routes' own
// Limits are ignored: limits is per project.
func (t *Table) Replace(routes []Route, limits map[string]Limits) error {
	t.mu.Lock()
	t.limits = map[string]*Limits{}
	for p, l := range limits {
		if l.set() {
			t.limits[p] = &l
		}
	}
	t.services = map[Key]entry{}
	for _, r := range routes {
		if len(r.Domains) > 0 && len(r.Backends) > 0 {
			t.services[Key{r.Project, r.Service}] = newEntry(r.Domains, r.Backends, r.Canary)
		}
	}
	t.reindex()
	t.mu.Unlock()
	return t.changed()
}

// SetRoutes swaps the whole table for a list of routes (what the proxy process receives).
func (t *Table) SetRoutes(routes []Route) {
	limits := map[string]Limits{}
	for _, r := range routes {
		if r.Limits != nil {
			limits[r.Project] = *r.Limits
		}
	}
	t.Replace(routes, limits) // the proxy process has no OnChange
}

// limitsOf is a project's limits; previews (project@name) inherit their project's.
func (t *Table) limitsOf(project string) *Limits {
	if l := t.limits[project]; l != nil {
		return l
	}
	base, _, _ := strings.Cut(project, "@")
	return t.limits[base]
}

// Limited is what the limits refused so far, per project.
func (t *Table) Limited() map[string]Counters { return t.limiter.snapshot() }

func (t *Table) changed() error {
	if t.OnChange != nil {
		return t.OnChange()
	}
	return nil
}

func (t *Table) reindex() {
	t.hosts = map[string]Key{}
	keys := make([]Key, 0, len(t.services))
	for k := range t.services {
		keys = append(keys, k)
	}
	// deterministic winner when two services claim a domain
	slices.SortFunc(keys, func(a, b Key) int { return strings.Compare(a.Project+"/"+a.Service, b.Project+"/"+b.Service) })
	for _, k := range keys {
		for _, d := range t.services[k].domains {
			if _, taken := t.hosts[d]; !taken {
				t.hosts[d] = k
			}
		}
	}
}

// Has reports whether host is routed (used by the TLS host policy).
func (t *Table) Has(host string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, ok := t.hosts[host]
	return ok
}

// Backends of a host, round-robin ordered starting at the next one (the stable group).
func (t *Table) Backends(host string) []string {
	tg := t.lookup(host)
	if tg == nil {
		return nil
	}
	return tg.stable()
}

// target is what a host routes to.
type target struct {
	key    Key
	e      entry
	limits *Limits
}

func roundRobin(backends []string, next *atomic.Uint64) []string {
	n := len(backends)
	start := int(next.Add(1) % uint64(n))
	out := make([]string, 0, n)
	for i := range n {
		out = append(out, backends[(start+i)%n])
	}
	return out
}

func (tg *target) stable() []string { return roundRobin(tg.e.backends, tg.e.next) }

func (tg *target) canary() []string { return roundRobin(tg.e.canary.Backends, tg.e.cnext) }

func (t *Table) lookup(host string) *target {
	t.mu.RLock()
	defer t.mu.RUnlock()
	k, ok := t.hosts[host]
	if !ok {
		return nil
	}
	return &target{k, t.services[k], t.limitsOf(k.Project)}
}

type Route struct {
	Project  string   `json:"project"`
	Service  string   `json:"service"`
	Domains  []string `json:"domains"`
	Backends []string `json:"backends"`
	Limits   *Limits  `json:"limits,omitempty"`
	Canary   *Canary  `json:"canary,omitempty"`
}

func (t *Table) Routes() []Route {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := []Route{}
	for k, e := range t.services {
		out = append(out, Route{k.Project, k.Service, e.domains, e.backends, t.limitsOf(k.Project), e.canary})
	}
	slices.SortFunc(out, func(a, b Route) int { return strings.Compare(a.Project+"/"+a.Service, b.Project+"/"+b.Service) })
	return out
}

// Hash identifies a table's content, so the daemon and the proxy can tell whether they agree.
func Hash(routes []Route) string {
	b, _ := json.Marshal(routes)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// Host normalizes a Host header: lowercase, no port.
func Host(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

type ctxKey struct{} // the request's backends in order: the first gets it, the rest of its group are the failover

type timeoutKey struct{}

// DefaultTimeout is how long the proxy waits for a container's response headers (x-vops.timeout overrides it).
const DefaultTimeout = 60 * time.Second

var errUpstreamTimeout = errors.New("upstream response header timeout")

// headerTimeout bounds the wait for the response headers only, counted once the request is written: a slow
// upload or a streamed body (SSE, downloads) is never cut. Per request, since the timeout is per project and
// the Transport is shared.
type headerTimeout struct{ rt http.RoundTripper }

func (h headerTimeout) RoundTrip(r *http.Request) (*http.Response, error) {
	d, _ := r.Context().Value(timeoutKey{}).(time.Duration)
	if d <= 0 {
		return h.rt.RoundTrip(r)
	}
	ctx, cancel := context.WithCancel(r.Context())
	var (
		mu    sync.Mutex
		timer *time.Timer
		round int // of the timer that counts: Stop can't take back one already firing
		done  bool
		fired bool
	)
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		mu.Lock()
		defer mu.Unlock()
		if timer != nil {
			timer.Stop() // the Transport wrote the request again: an idle connection was already closed
		}
		round++
		if !done && info.Err == nil {
			mine := round
			timer = time.AfterFunc(d, func() {
				mu.Lock()
				defer mu.Unlock()
				if !done && mine == round {
					fired = true
					cancel()
				}
			})
		}
	}}
	resp, err := h.rt.RoundTrip(r.WithContext(httptrace.WithClientTrace(ctx, trace)))
	mu.Lock()
	done = true
	if timer != nil {
		timer.Stop()
	}
	timedOut := fired
	mu.Unlock()
	if timedOut {
		if err == nil {
			resp.Body.Close()
		}
		cancel()
		return nil, errUpstreamTimeout
	}
	if err != nil {
		cancel()
		return nil, err
	}
	if rwc, ok := resp.Body.(io.ReadWriteCloser); ok && resp.StatusCode == http.StatusSwitchingProtocols {
		resp.Body = cancelConn{rwc, cancel} // websockets: ReverseProxy needs a writable body
		return resp, nil
	}
	resp.Body = cancelBody{resp.Body, cancel}
	return resp, nil
}

type cancelConn struct {
	io.ReadWriteCloser
	cancel context.CancelFunc
}

func (c cancelConn) Close() error {
	err := c.ReadWriteCloser.Close()
	c.cancel()
	return err
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// failover tries the next backend of the request's group when a dial fails: nothing was sent, so a dead replica costs a retry, not a 502.
// Never once the request went out (a timeout or reset may have run it), nor once a byte of its body was read.
type failover struct{ rt http.RoundTripper }

func (f failover) RoundTrip(r *http.Request) (*http.Response, error) {
	backends, _ := r.Context().Value(ctxKey{}).([]string)
	if len(backends) < 2 {
		return f.rt.RoundTrip(r)
	}
	var body *replayBody
	if r.Body != nil && r.Body != http.NoBody {
		body = &replayBody{ReadCloser: r.Body}
	}
	for i := 0; ; i++ {
		out, u := *r, *r.URL
		u.Host = backends[i]
		out.URL = &u
		if body != nil {
			out.Body = body
		}
		resp, err := f.rt.RoundTrip(&out)
		var op *net.OpError
		if err == nil || i == len(backends)-1 || !errors.As(err, &op) || op.Op != "dial" || r.Context().Err() != nil || body != nil && body.read.Load() {
			return resp, err
		}
	}
}

// replayBody survives a failed dial: the Transport closes the body on any error, ReverseProxy closes the real one.
type replayBody struct {
	io.ReadCloser
	read atomic.Bool
}

func (b *replayBody) Read(p []byte) (int, error) {
	b.read.Store(true)
	return b.ReadCloser.Read(p)
}

func (b *replayBody) Close() error { return nil }

// Handler proxies to the table, round-robin over replicas.
func Handler(t *Table) http.Handler {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext:         dialer.DialContext,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}
	rp := &httputil.ReverseProxy{
		// SetXForwarded overwrites X-Forwarded-*: ReverseProxy drops the client's before Rewrite
		Rewrite: func(r *httputil.ProxyRequest) {
			backend := r.In.Context().Value(ctxKey{}).([]string)[0]
			r.Out.URL.Scheme = "http"
			r.Out.URL.Host = backend
			r.Out.Host = r.In.Host
			r.SetXForwarded()
		},
		Transport: headerTimeout{failover{transport}},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			switch mbe := (*http.MaxBytesError)(nil); {
			case errors.As(err, &mbe):
				http.Error(w, "vops: request body too large", http.StatusRequestEntityTooLarge)
			case errors.Is(err, errUpstreamTimeout):
				http.Error(w, "vops: upstream timed out", http.StatusGatewayTimeout)
			case bodyTimedOut(r):
				w.Header().Set("Connection", "close")
				http.Error(w, "vops: request body timed out", http.StatusRequestTimeout)
			default:
				http.Error(w, "vops: upstream unavailable", http.StatusBadGateway)
			}
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tg := t.lookup(Host(r.Host))
		if tg == nil || len(tg.e.backends) == 0 {
			http.Error(w, "vops: no such site", http.StatusNotFound)
			return
		}
		if !t.limiter.limit(w, r, tg.key.Project, tg.limits) {
			return
		}
		timeout := DefaultTimeout
		if tg.limits != nil && tg.limits.Timeout > 0 {
			timeout = time.Duration(tg.limits.Timeout) * time.Second
		}
		if tg.e.canary == nil {
			ctx := context.WithValue(context.WithValue(r.Context(), ctxKey{}, tg.stable()), timeoutKey{}, timeout)
			rp.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		on, done := canaryGroup(w, r, tg.e.canary)
		if done {
			return
		}
		backends := tg.stable()
		if on {
			backends = tg.canary()
		}
		sw := &statusWriter{ResponseWriter: w}
		defer func() { t.count(tg.key, tg.e.canary, on, sw.code) }() // also when the client left mid-stream (ErrAbortHandler)
		ctx := context.WithValue(context.WithValue(r.Context(), ctxKey{}, backends), timeoutKey{}, timeout)
		rp.ServeHTTP(sw, r.WithContext(ctx))
	})
}
