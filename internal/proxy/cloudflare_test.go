package proxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sh-lucas/vops/internal/config"
)

// CF-Connecting-IP names the client only when the tcp peer is Cloudflare; from anyone else it is dropped.
func TestRealClient(t *testing.T) {
	for _, c := range []struct {
		peer   string
		header []string
		client string // what limits and X-Forwarded-For see
		passed string // the header the app gets
	}{
		{"104.16.0.1:443", []string{"203.0.113.7"}, "203.0.113.7", "203.0.113.7"},
		{"[2606:4700::1]:443", []string{"2001:db8::9"}, "2001:db8::/64", "2001:db8::9"},
		{"[::ffff:104.16.0.1]:443", []string{"203.0.113.7"}, "203.0.113.7", "203.0.113.7"},
		{"198.51.100.1:443", []string{"203.0.113.7"}, "198.51.100.1", ""},
		{"104.15.255.255:443", []string{"203.0.113.7"}, "104.15.255.255", ""},
		{"104.16.0.1:443", nil, "104.16.0.1", ""},
		{"104.16.0.1:443", []string{"evil"}, "104.16.0.1", "evil"},
		{"104.16.0.1:443", []string{"203.0.113.7", "203.0.113.8"}, "104.16.0.1", "203.0.113.7"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.peer
		for _, h := range c.header {
			r.Header.Add("CF-Connecting-IP", h)
		}
		var client, passed string
		realClient(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			client, passed = clientKey(r.RemoteAddr), r.Header.Get("CF-Connecting-IP")
		})).ServeHTTP(httptest.NewRecorder(), r)
		if client != c.client || passed != c.passed {
			t.Errorf("%s %v: client %q header %q, want %q %q", c.peer, c.header, client, passed, c.client, c.passed)
		}
	}
}

// An edge carries many visitors: only the total caps it, and only with `cloudflare: true`.
func TestConnectionCapOfCloudflare(t *testing.T) {
	old := MaxConnsPerIP
	MaxConnsPerIP = 1
	t.Cleanup(func() { MaxConnsPerIP = old })
	accepted := func(cloudflare bool) (out []string) {
		conns := make(chan net.Conn, 5)
		for _, ip := range []string{"104.16.0.1", "104.16.0.1", "198.51.100.1", "198.51.100.1", "203.0.113.1"} {
			c, _ := net.Pipe()
			conns <- addrConn{c, &net.TCPAddr{IP: net.ParseIP(ip), Port: 1}}
		}
		ll := limitListener{chanListener{conns: conns}, &connLimiter{perIP: map[string]int{}, cloudflare: cloudflare}}
		for {
			c, err := ll.Accept()
			if err != nil {
				t.Fatal(err)
			}
			ip := c.RemoteAddr().(*net.TCPAddr).IP.String()
			if out = append(out, ip); ip == "203.0.113.1" {
				return out
			}
		}
	}
	if got := accepted(true); !slices.Equal(got, []string{"104.16.0.1", "104.16.0.1", "198.51.100.1", "203.0.113.1"}) {
		t.Errorf("on: %v", got)
	}
	if got := accepted(false); !slices.Equal(got, []string{"104.16.0.1", "198.51.100.1", "203.0.113.1"}) {
		t.Errorf("off: %v", got)
	}
}

// world is a Cloudflare api and an ACME CA that checks the TXT records the api holds.
type world struct {
	*httptest.Server
	mu      sync.Mutex
	txt     map[string][]string // record name -> contents
	ids     map[string]string   // record id -> name
	seen    []string            // records ever added
	orders  []string            // names asked for
	ok, bad map[string]bool     // orders proven, and refused
	certs   map[string][]byte
	key     *ecdsa.PrivateKey
	ca      *x509.Certificate
	thumb   string
	refuse  bool // the api answers 403
	expires time.Duration
	age     time.Duration // of the certificates it hands out
	zones   []zone
}

func newWorld(t *testing.T) *world {
	w := &world{txt: map[string][]string{}, ids: map[string]string{}, ok: map[string]bool{}, bad: map[string]bool{}, certs: map[string][]byte{}, expires: 90 * 24 * time.Hour,
		zones: []zone{{"z0", "test", nil}, {"z1", "x.test", nil}}}
	w.key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	w.ca = &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour * 9999), KeyUsage: x509.KeyUsageCertSign}
	w.Server = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(w.Close)
	return w
}

func (w *world) serve(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p, ok := strings.CutPrefix(r.URL.Path, "/cf"); ok {
		w.cloudflare(rw, r, p)
		return
	}
	rw.Header().Set("Replay-Nonce", "n")
	if r.Method != "POST" {
		json.MarshalWrite(rw, map[string]string{"newNonce": w.URL + "/nonce", "newAccount": w.URL + "/account", "newOrder": w.URL + "/order"})
		return
	}
	var jws struct {
		Protected string `json:"protected"`
		Payload   string `json:"payload"`
	}
	json.UnmarshalRead(r.Body, &jws)
	head, _ := base64.RawURLEncoding.DecodeString(jws.Protected)
	body, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
	parts := strings.Split(r.URL.Path, "/") // /what/order
	id := parts[len(parts)-1]
	order := func(code int) {
		status := "pending"
		out := map[string]any{"authorizations": []string{w.URL + "/authz/" + id}, "finalize": w.URL + "/finalize/" + id}
		if w.ok[id] {
			status = "ready"
		}
		if w.certs[id] != nil {
			status, out["certificate"] = "valid", w.URL+"/cert/"+id
		}
		out["status"] = status
		rw.Header().Set("Location", w.URL+"/orders/"+id)
		rw.WriteHeader(code)
		json.MarshalWrite(rw, out)
	}
	switch parts[1] {
	case "account":
		var h struct {
			JWK struct {
				Crv string `json:"crv"`
				Kty string `json:"kty"`
				X   string `json:"x"`
				Y   string `json:"y"`
			} `json:"jwk"`
		}
		json.Unmarshal(head, &h)
		sum := sha256.Sum256(fmt.Appendf(nil, `{"crv":"%s","kty":"%s","x":"%s","y":"%s"}`, h.JWK.Crv, h.JWK.Kty, h.JWK.X, h.JWK.Y))
		code := 201
		if thumb := base64.RawURLEncoding.EncodeToString(sum[:]); w.thumb == thumb {
			code = 200 // the account exists
		} else {
			w.thumb = thumb
		}
		rw.Header().Set("Location", w.URL+"/acct/1")
		rw.WriteHeader(code)
		io.WriteString(rw, `{"status":"valid"}`)
	case "order":
		var o struct {
			Identifiers []struct {
				Value string `json:"value"`
			} `json:"identifiers"`
		}
		json.Unmarshal(body, &o)
		w.orders = append(w.orders, o.Identifiers[0].Value)
		id = fmt.Sprint(len(w.orders) - 1)
		order(201)
	case "orders":
		order(200)
	case "authz", "challenge":
		var n int
		fmt.Sscan(id, &n)
		name := strings.TrimPrefix(w.orders[n], "*.")
		status := "pending"
		if parts[1] == "challenge" {
			sum := sha256.Sum256([]byte("tok" + id + "." + w.thumb))
			if slices.Contains(w.txt["_acme-challenge."+name], `"`+base64.RawURLEncoding.EncodeToString(sum[:])+`"`) {
				w.ok[id] = true
			} else {
				w.bad[id] = true
			}
		}
		if w.ok[id] {
			status = "valid"
		} else if w.bad[id] {
			status = "invalid"
		}
		ch := map[string]string{"type": "dns-01", "url": w.URL + "/challenge/" + id, "token": "tok" + id, "status": status}
		if parts[1] == "challenge" {
			json.MarshalWrite(rw, ch)
			return
		}
		json.MarshalWrite(rw, map[string]any{"status": status, "identifier": map[string]string{"type": "dns", "value": name}, "challenges": []any{ch}})
	case "finalize":
		var f struct {
			CSR string `json:"csr"`
		}
		json.Unmarshal(body, &f)
		der, _ := base64.RawURLEncoding.DecodeString(f.CSR)
		csr, err := x509.ParseCertificateRequest(der)
		if err != nil || !w.ok[id] {
			rw.WriteHeader(403)
			return
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: csr.DNSNames, NotBefore: time.Now().Add(-w.age), NotAfter: time.Now().Add(w.expires)}
		w.certs[id], _ = x509.CreateCertificate(rand.Reader, leaf, w.ca, csr.PublicKey, w.key)
		order(200)
	case "cert":
		rw.Header().Set("Content-Type", "application/pem-certificate-chain")
		pem.Encode(rw, &pem.Block{Type: "CERTIFICATE", Bytes: w.certs[id]})
	}
}

func (w *world) cloudflare(rw http.ResponseWriter, r *http.Request, path string) {
	if w.refuse || r.Header.Get("Authorization") != "Bearer secret" {
		rw.WriteHeader(403)
		io.WriteString(rw, `{"success":false,"errors":[{"code":9109,"message":"Invalid access token"}],"result":null}`)
		return
	}
	var result any
	switch {
	case path == "/zones":
		zs := slices.Clone(w.zones)
		if r.URL.Query().Get("status") != "active" {
			zs = append(zs, zone{"z9", "shop.com", nil}) // never delegated to Cloudflare
		}
		result = zs
	case r.Method == "POST" && strings.HasSuffix(path, "/dns_records"):
		var rec struct {
			Name    string `json:"name"`
			Content string `json:"content"`
		}
		json.UnmarshalRead(r.Body, &rec)
		id := fmt.Sprintf("r%d", len(w.seen))
		w.seen, w.ids[id], w.txt[rec.Name] = append(w.seen, rec.Name), rec.Name, append(w.txt[rec.Name], rec.Content)
		result = map[string]string{"id": id}
	case r.Method == "DELETE":
		delete(w.txt, w.ids[filepath.Base(path)])
	default:
		rw.WriteHeader(404)
	}
	json.MarshalWrite(rw, map[string]any{"success": true, "errors": []any{}, "result": result})
}

// certs is a dnsCerts of vh against w, with a token.
func (w *world) dnsCerts(t *testing.T, vh string, hosts ...string) *dnsCerts {
	t.Helper()
	if err := os.WriteFile(CloudflareToken(vh), []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := newDNSCerts(vh, "a@x.test", w.URL, func() string { return "x.test" }, func() []string { return hosts })
	d.api, d.propagated = w.URL+"/cf", func(zone, string, string) bool { return true }
	return d
}

func served(t *testing.T, d *dnsCerts, host string) []string {
	t.Helper()
	c, err := d.get(context.Background(), host)
	if err != nil || c == nil {
		t.Fatalf("%s: %v %v", host, c, err)
	}
	return c.Leaf.DNSNames
}

// Hosts in the token's zones get certificates by dns-01 (one wildcard for the domain's children), the TXT records
// don't stay, a restart reuses what is on disk, and hosts elsewhere are left to autocert.
func TestDNSCertificates(t *testing.T) {
	w, vh, ctx := newWorld(t), t.TempDir(), context.Background()
	d := w.dnsCerts(t, vh, "vops.x.test", "a.x.test", "web.b.x.test", "shop.com")
	if c, err := d.get(ctx, "a.x.test"); c != nil || err == nil {
		t.Fatalf("before the first pass autocert must not be asked: %v %v", c, err)
	}
	d.pass(ctx)
	slices.Sort(w.orders)
	if want := []string{"*.x.test", "web.b.x.test"}; !slices.Equal(w.orders, want) {
		t.Fatalf("orders: %v, want %v", w.orders, want)
	}
	if got := served(t, d, "a.x.test"); !slices.Equal(got, []string{"*.x.test"}) {
		t.Fatalf("a.x.test: %v", got)
	}
	if got := served(t, d, "web.b.x.test"); !slices.Equal(got, []string{"web.b.x.test"}) {
		t.Fatalf("web.b.x.test: %v", got)
	}
	if c, err := d.get(ctx, "shop.com"); c != nil || err != nil {
		t.Fatalf("shop.com isn't in a zone, autocert's: %v %v", c, err)
	}
	if len(w.seen) != 2 || len(w.txt) != 0 {
		t.Fatalf("TXT records: %d added, %v left", len(w.seen), w.txt)
	}

	w.refuse = true // a restart with the api down
	d = w.dnsCerts(t, vh, "vops.x.test", "a.x.test", "web.b.x.test")
	d.pass(ctx)
	served(t, d, "a.x.test")
	w.refuse = false
	d.pass(ctx)
	if len(w.orders) != 2 {
		t.Fatalf("issued again after a restart: %v", w.orders)
	}

	os.Remove(CloudflareToken(vh))
	d.pass(ctx)
	if c, err := d.get(ctx, "a.x.test"); c != nil || err != nil {
		t.Fatalf("without a token everything is autocert's: %v %v", c, err)
	}
}

// A certificate near its end is renewed and served meanwhile; a failure waits before asking the CA again.
func TestDNSCertificateRenewalAndBackoff(t *testing.T) {
	w, vh, ctx := newWorld(t), t.TempDir(), context.Background()
	w.age, w.expires = 61*24*time.Hour, 29*24*time.Hour
	d := w.dnsCerts(t, vh, "a.x.test")
	d.pass(ctx)
	first, _ := d.get(ctx, "a.x.test")
	w.age, w.expires = 0, 6*24*time.Hour // short-lived ones aren't renewed in a loop
	d.pass(ctx)
	second, _ := d.get(ctx, "a.x.test")
	if len(w.orders) != 2 || first == nil || second == nil || second == first {
		t.Fatalf("not renewed: %v", w.orders)
	}
	d.pass(ctx)
	if len(w.orders) != 2 {
		t.Fatalf("renewed a good certificate: %v", w.orders)
	}

	w = newWorld(t)
	d = w.dnsCerts(t, t.TempDir(), "a.x.test")
	d.propagated = func(z zone, record, _ string) bool { // someone wipes the record: the CA can't see it
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.txt, record)
		return true
	}
	d.pass(ctx)
	d.pass(ctx)
	if len(w.orders) != 1 {
		t.Fatalf("%d orders right after a failure", len(w.orders))
	}
	if _, err := d.get(ctx, "a.x.test"); err == nil {
		t.Fatal("no certificate and no error")
	}
}

// The whole server with `cloudflare: true`: a certificate on disk serves while the api can't be reached, and a
// peer that isn't Cloudflare can't choose its address.
func TestServerBehindCloudflare(t *testing.T) {
	w, vh := newWorld(t), t.TempDir()
	d := w.dnsCerts(t, vh, "a.x.test")
	d.pass(context.Background())
	addr := freeAddr(t)
	cfg := config.Config{Domain: "x.test", HTTP: "off", HTTPS: addr, UI: "off", Cloudflare: true, ACMEDirectory: w.URL}.Defaults()
	if err := config.WriteLockFile(config.LockPath(vh), cfg); err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s|%s", r.Header.Get("X-Forwarded-For"), r.Header.Get("CF-Connecting-IP"))
	}))
	defer app.Close()
	old := cloudflareAPI
	cloudflareAPI = "http://127.0.0.1:1" // refused
	t.Cleanup(func() { cloudflareAPI = old })
	start(t, vh)
	if _, err := NewClient(vh).Push(context.Background(), []Route{{Project: "a", Service: "web", Domains: []string{"a.x.test"}, Backends: []string{strings.TrimPrefix(app.URL, "http://")}}}); err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "a.x.test"}}}
	req, _ := http.NewRequest("GET", "https://"+addr+"/", nil)
	req.Host = "a.x.test"
	req.Header.Set("CF-Connecting-IP", "203.0.113.7")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "127.0.0.1|" || resp.TLS.PeerCertificates[0].DNSNames[0] != "*.x.test" {
		t.Fatalf("%q with %v", body, resp.TLS.PeerCertificates[0].DNSNames)
	}
}

// A child of the domain in a zone of its own gets its own certificate: the domain's zone may not be the token's.
func TestDNSCertificateOfADelegatedChild(t *testing.T) {
	w := newWorld(t)
	w.zones = []zone{{"z2", "app.x.test", nil}}
	d := w.dnsCerts(t, t.TempDir(), "app.x.test", "a.x.test")
	d.pass(context.Background())
	if got := served(t, d, "app.x.test"); !slices.Equal(got, []string{"app.x.test"}) || len(w.orders) != 1 {
		t.Fatalf("app.x.test: %v, orders %v", got, w.orders)
	}
	if c, err := d.get(context.Background(), "a.x.test"); c != nil || err != nil {
		t.Fatalf("a.x.test isn't in a zone, autocert's: %v %v", c, err)
	}
}

// What autocert renews on disk replaces the copy in memory.
func TestDNSCertificatesSeeAutocertRenewals(t *testing.T) {
	w, vh, ctx := newWorld(t), t.TempDir(), context.Background()
	w.age, w.expires = 89*24*time.Hour, 24*time.Hour
	w.dnsCerts(t, vh, "web.b.x.test").pass(ctx)
	d := w.dnsCerts(t, vh, "web.b.x.test")
	old := d.load(ctx, "web.b.x.test")
	w.age, w.expires = 0, 90*24*time.Hour
	w.dnsCerts(t, vh, "web.b.x.test").pass(ctx) // another one writes the file
	if c := d.load(ctx, "web.b.x.test"); old == nil || c == nil || !c.Leaf.NotAfter.After(old.Leaf.NotAfter) {
		t.Fatal("still serving the old one")
	}
}

// Only a real tls-alpn-01 handshake goes around our certificates: any other would make autocert order one.
func TestALPNDoesNotReachAutocert(t *testing.T) {
	w := newWorld(t)
	d := w.dnsCerts(t, t.TempDir(), "a.x.test")
	d.pass(context.Background())
	s := &Server{table: NewTable()}
	s.cfg.Store(&config.Config{Domain: "x.test"})
	s.table.SetRoutes([]Route{{Project: "a", Service: "web", Domains: []string{"a.x.test"}, Backends: []string{"127.0.0.1:1"}}})
	asked := 0
	get := s.certificate(d, func(*tls.ClientHelloInfo) (*tls.Certificate, error) { asked++; return nil, nil })
	for _, c := range []struct {
		protos []string
		asked  int
	}{{[]string{"acme-tls/1", "http/1.1"}, 0}, {[]string{"h2"}, 0}, {[]string{"acme-tls/1"}, 1}} {
		if get(&tls.ClientHelloInfo{ServerName: "a.x.test", SupportedProtos: c.protos}); asked != c.asked {
			t.Fatalf("%v: autocert asked %d times, want %d", c.protos, asked, c.asked)
		}
	}
}
