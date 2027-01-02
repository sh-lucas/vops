package proxy

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// CloudflareToken is the api token (Zone:Read and DNS:Edit) that turns dns-01 on, 0600 on the host and never in git.
func CloudflareToken(vopsHome string) string { return filepath.Join(vopsHome, "cloudflare-token") }

const (
	zonesEvery = time.Hour
	dnsRetry   = time.Hour // after a failed issuance: Let's Encrypt allows 5 failures per name an hour
	dnsAccount = "dns_account+key"
	passEvery  = 5 * time.Second
)

// cloudflareAPI is a variable for the tests.
var cloudflareAPI = "https://api.cloudflare.com/client/v4"

// dnsCerts gets certificates by dns-01 for the hosts in the token's zones, so no port has to be open to Let's
// Encrypt. They are asked for when a host gets a route, not at its first visit: Cloudflare gives up on a slow
// handshake. Other hosts (and all of them without a token) stay with autocert.
type dnsCerts struct {
	home, email, directory string
	api                    string            // Cloudflare's, tests replace it
	domain                 func() string     // its direct children share one wildcard
	hosts                  func() []string   // what we serve
	cache                  autocert.DirCache // autocert's: turning this on reuses its certificates
	propagated             func(zone, string, string) bool
	wake                   chan struct{}

	mu    sync.Mutex
	on    bool      // there is a token
	zones []zone    // nil: not known yet
	asked time.Time // when zones was
	certs map[string]*tls.Certificate
	retry map[string]time.Time
}

type zone struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	NameServers []string `json:"name_servers"`
}

func newDNSCerts(home, email, directory string, domain func() string, hosts func() []string) *dnsCerts {
	_, err := os.Stat(CloudflareToken(home))
	return &dnsCerts{
		on:   err == nil,
		home: home, email: email, directory: directory, api: cloudflareAPI, domain: domain, hosts: hosts,
		cache: autocert.DirCache(filepath.Join(home, "certs")), propagated: txtVisible, wake: make(chan struct{}, 1),
		certs: map[string]*tls.Certificate{}, retry: map[string]time.Time{},
	}
}

// certName is the name of the certificate that covers a host in zone z. d.mu is held.
func (d *dnsCerts) certName(host string, z zone) string {
	if _, parent, ok := strings.Cut(host, "."); ok && parent == d.domain() && d.zoneOf(parent).ID == z.ID {
		return "*." + parent
	}
	return host
}

// zoneOf is the most specific of the token's zones that holds a host, or none. d.mu is held.
func (d *dnsCerts) zoneOf(host string) (best zone) {
	for _, z := range d.zones {
		if (host == z.Name || strings.HasSuffix(host, "."+z.Name)) && len(z.Name) > len(best.Name) {
			best = z
		}
	}
	return best
}

// get is the certificate to serve for a host we serve; nil means autocert answers.
func (d *dnsCerts) get(ctx context.Context, host string) (*tls.Certificate, error) {
	d.mu.Lock()
	mine := d.on && (d.zones == nil || d.zoneOf(host).ID != "")
	d.mu.Unlock()
	if !mine {
		return nil, nil
	}
	_, parent, _ := strings.Cut(host, ".")
	names := []string{host, "*." + parent}
	if parent == d.domain() { // the wildcard, then one autocert got before this was on
		slices.Reverse(names)
	}
	for _, name := range names {
		if c := d.load(ctx, name); c != nil {
			return c, nil
		}
	}
	d.kick()
	return nil, fmt.Errorf("vops: the certificate of %s is not issued yet", host)
}

// wanted are the certificates missing or near their end, with the zone that proves each.
func (d *dnsCerts) wanted(ctx context.Context) map[string]zone {
	names := map[string]zone{}
	d.mu.Lock()
	for _, h := range d.hosts() {
		if z := d.zoneOf(h); z.ID != "" {
			names[d.certName(h, z)] = z
		}
	}
	for n := range names {
		if time.Now().Before(d.retry[n]) {
			delete(names, n)
		}
	}
	d.mu.Unlock()
	for n := range names {
		if c := d.load(ctx, n); c != nil && !aging(c) {
			delete(names, n)
		}
	}
	return names
}

// aging: in the last third of its life (30 days of Let's Encrypt's 90), time to renew.
func aging(c *tls.Certificate) bool {
	return time.Until(c.Leaf.NotAfter) < c.Leaf.NotAfter.Sub(c.Leaf.NotBefore)/3
}

// load returns a name's unexpired certificate, from memory or disk.
func (d *dnsCerts) load(ctx context.Context, name string) *tls.Certificate {
	d.mu.Lock()
	c := d.certs[name]
	d.mu.Unlock()
	if c == nil || aging(c) { // autocert may have renewed it on disk
		if b, err := d.cache.Get(ctx, name); err == nil {
			fresh, err := parseCert(b, name)
			if err != nil {
				log.Printf("certificate of %s: %v", name, err)
			} else {
				c = fresh
				d.mu.Lock()
				d.certs[name] = c
				d.mu.Unlock()
			}
		}
	}
	if c == nil {
		return nil
	}
	if time.Now().After(c.Leaf.NotAfter) {
		return nil
	}
	return c
}

// parseCert reads autocert's cache format: the key, then the chain.
func parseCert(b []byte, name string) (*tls.Certificate, error) {
	c, err := tls.X509KeyPair(b, b)
	if err != nil {
		return nil, err
	}
	if c.Leaf == nil {
		if c.Leaf, err = x509.ParseCertificate(c.Certificate[0]); err != nil {
			return nil, err
		}
	}
	return &c, c.Leaf.VerifyHostname(strings.Replace(name, "*", "any", 1))
}

func (d *dnsCerts) kick() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// run issues and renews until ctx is done: on a new table (kick) and every 10 minutes.
func (d *dnsCerts) run(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		d.pass(ctx)
		select { // handshakes wake it too: a broken api isn't asked at their pace
		case <-ctx.Done():
			return
		case <-time.After(passEvery):
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.wake:
		}
	}
}

// pass gives every host in a zone a certificate, and a new one when it ages.
func (d *dnsCerts) pass(ctx context.Context) {
	token, err := os.ReadFile(CloudflareToken(d.home))
	if errors.Is(err, fs.ErrNotExist) {
		d.mu.Lock()
		d.on, d.zones = false, nil
		d.mu.Unlock()
		return
	}
	d.mu.Lock()
	d.on = true
	known := d.zones != nil
	stale := time.Since(d.asked) > zonesEvery
	d.mu.Unlock()
	cf := &cloudflare{api: d.api, token: strings.TrimSpace(string(token))}
	if !known || stale || len(d.wanted(ctx)) > 0 {
		var zones []zone
		if err == nil {
			zones, err = cf.zones(ctx)
		}
		if err != nil { // keep the zones we knew: their hosts can't go to autocert meanwhile
			log.Printf("cloudflare: %v", err)
			return
		}
		d.mu.Lock()
		d.zones, d.asked = zones, time.Now()
		d.mu.Unlock()
	}
	for n, z := range d.wanted(ctx) {
		if ctx.Err() != nil {
			return
		}
		err := d.issue(ctx, cf, z, n)
		d.mu.Lock()
		if err != nil {
			d.retry[n] = time.Now().Add(dnsRetry)
		} else {
			delete(d.retry, n)
		}
		d.mu.Unlock()
		if err != nil {
			log.Printf("certificate of %s (dns-01): %v; trying again in %s", n, err, dnsRetry)
		} else {
			log.Printf("certificate of %s issued (dns-01)", n)
		}
	}
}

// account returns the acme client, registering its key the first time.
func (d *dnsCerts) account(ctx context.Context) (*acme.Client, error) {
	var key crypto.Signer
	b, err := d.cache.Get(ctx, dnsAccount)
	switch {
	case err == nil:
		block, _ := pem.Decode(b)
		if block == nil {
			return nil, fmt.Errorf("%s: not a key", dnsAccount)
		}
		if key, err = x509.ParseECPrivateKey(block.Bytes); err != nil {
			return nil, fmt.Errorf("%s: %w", dnsAccount, err)
		}
	case errors.Is(err, autocert.ErrCacheMiss):
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		b, err := keyPEM(k)
		if err != nil {
			return nil, err
		}
		if err := d.cache.Put(ctx, dnsAccount, b); err != nil {
			return nil, err
		}
		key = k
	default:
		return nil, err
	}
	c := &acme.Client{Key: key, DirectoryURL: d.directory, UserAgent: "vops"}
	acct := &acme.Account{}
	if d.email != "" {
		acct.Contact = []string{"mailto:" + d.email}
	}
	if _, err := c.Register(ctx, acct, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, fmt.Errorf("acme account: %w", err)
	}
	return c, nil
}

func keyPEM(k *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), err
}

// issue gets one certificate, proving the name with a TXT record that is removed afterwards.
func (d *dnsCerts) issue(ctx context.Context, cf *cloudflare, z zone, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	c, err := d.account(ctx)
	if err != nil {
		return err
	}
	order, err := c.AuthorizeOrder(ctx, acme.DomainIDs(name))
	if err != nil {
		return err
	}
	for _, u := range order.AuthzURLs {
		if err := d.authorize(ctx, c, cf, z, strings.TrimPrefix(name, "*."), u); err != nil {
			return err
		}
	}
	if order, err = c.WaitOrder(ctx, order.URI); err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: []string{name}}, key)
	if err != nil {
		return err
	}
	chain, _, err := c.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		return err
	}
	b, err := keyPEM(key)
	if err != nil {
		return err
	}
	buf := bytes.NewBuffer(b)
	for _, der := range chain {
		pem.Encode(buf, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	cert, err := parseCert(buf.Bytes(), name)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.certs[name] = cert
	d.mu.Unlock()
	return d.cache.Put(ctx, name, buf.Bytes())
}

func (d *dnsCerts) authorize(ctx context.Context, c *acme.Client, cf *cloudflare, z zone, host, authz string) error {
	a, err := c.GetAuthorization(ctx, authz)
	if err != nil || a.Status == acme.StatusValid {
		return err
	}
	i := slices.IndexFunc(a.Challenges, func(ch *acme.Challenge) bool { return ch.Type == "dns-01" })
	if i < 0 {
		return errors.New("no dns-01 challenge offered")
	}
	value, err := c.DNS01ChallengeRecord(a.Challenges[i].Token)
	if err != nil {
		return err
	}
	record := "_acme-challenge." + host
	id, err := cf.addTXT(ctx, z, record, value)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := cf.remove(ctx, z, id); err != nil {
			log.Printf("cloudflare: removing the TXT record %s: %v", record, err)
		}
	}()
	// a CA that asks too early fails the order; a host that can't reach the name servers still tries after a minute
	for end := time.Now().Add(time.Minute); !d.propagated(z, record, value) && time.Now().Before(end); {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	if _, err := c.Accept(ctx, a.Challenges[i]); err != nil {
		return err
	}
	_, err = c.WaitAuthorization(ctx, a.URI)
	return err
}

// txtVisible asks every name server of the zone, skipping the resolvers' caches.
func txtVisible(z zone, record, value string) bool {
	for _, ns := range z.NameServers {
		r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, net.JoinHostPort(ns, "53"))
		}}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		got, _ := r.LookupTXT(ctx, record+".")
		cancel()
		if !slices.Contains(got, value) {
			return false
		}
	}
	return len(z.NameServers) > 0
}

// cloudflare is the little of Cloudflare's api dns-01 needs.
type cloudflare struct{ api, token string }

func (c *cloudflare) do(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, body)
	if err != nil {
		return errors.New("the token has invalid characters or the url is wrong") // err could carry the token
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var r struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
		Result jsontext.Value `json:"result"`
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 4<<20), &r); err != nil {
		return fmt.Errorf("%s %s: %s", method, path, resp.Status)
	}
	if !r.Success {
		msg := resp.Status
		for _, e := range r.Errors {
			msg += fmt.Sprintf(": %s (%d)", e.Message, e.Code)
		}
		return fmt.Errorf("%s %s: %s", method, path, msg)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(r.Result, out)
}

// zones lists the active zones (Cloudflare answers for their dns) the token can read (never nil without an error).
func (c *cloudflare) zones(ctx context.Context) ([]zone, error) {
	all := []zone{}
	for page := 1; ; page++ {
		var zs []zone
		if err := c.do(ctx, "GET", fmt.Sprintf("/zones?status=active&per_page=50&page=%d", page), nil, &zs); err != nil {
			return nil, err
		}
		if all = append(all, zs...); len(zs) < 50 {
			return all, nil
		}
	}
}

func (c *cloudflare) addTXT(ctx context.Context, z zone, name, value string) (id string, err error) {
	var out struct {
		ID string `json:"id"`
	}
	err = c.do(ctx, "POST", "/zones/"+url.PathEscape(z.ID)+"/dns_records",
		map[string]any{"type": "TXT", "name": name, "content": `"` + value + `"`, "ttl": 60, "comment": "vops: Let's Encrypt, removed by itself"}, &out)
	return out.ID, err
}

func (c *cloudflare) remove(ctx context.Context, z zone, id string) error {
	return c.do(ctx, "DELETE", "/zones/"+url.PathEscape(z.ID)+"/dns_records/"+url.PathEscape(id), nil, nil)
}
