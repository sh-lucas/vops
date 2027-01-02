package proxy

import (
	"net"
	"net/http"
	"net/netip"
)

// cloudflareNets is https://www.cloudflare.com/ips (unchanged for years; a range they add only means its
// visitors count as Cloudflare until vops is updated, never that somebody else is trusted).
var cloudflareNets = prefixes(
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22", "141.101.64.0/18", "108.162.192.0/18",
	"190.93.240.0/20", "188.114.96.0/20", "197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32", "2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
)

func prefixes(ss ...string) (out []netip.Prefix) {
	for _, s := range ss {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// fromCloudflare reports whether a tcp peer ("ip:port") is Cloudflare's edge.
func fromCloudflare(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return false
	}
	ip := ap.Addr().Unmap()
	for _, p := range cloudflareNets {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// realClient makes the visitor Cloudflare names the request's RemoteAddr, which limits, X-Forwarded-For and the
// daemon's login limiter all start from. The header of any other peer is dropped: it is whatever the client wrote.
func realClient(h http.Handler) http.Handler {
	const header = "CF-Connecting-IP"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !fromCloudflare(r.RemoteAddr) {
			r.Header.Del(header)
		} else if v := r.Header.Values(header); len(v) == 1 {
			if ip, err := netip.ParseAddr(v[0]); err == nil && ip.Zone() == "" {
				r.RemoteAddr = net.JoinHostPort(ip.Unmap().String(), "0")
			}
		}
		h.ServeHTTP(w, r)
	})
}
