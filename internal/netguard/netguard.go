// Package netguard provides a shared SSRF-hardened HTTP client builder with
// environment-proxy disabling, DNS-in-DialContext validation, redirect limits,
// per-host private endpoint allowlists, and cross-origin credential stripping.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// ErrBlocked is returned when a target URL, scheme, or resolved IP is disallowed by Policy.
var ErrBlocked = errors.New("target address blocked by network policy")

// Policy governs outbound HTTP connections.
type Policy struct {
	AllowPrivate                 bool
	AllowedPrivateHosts          []string // exact hostnames (case-insensitive), literal IPs, or CIDRs
	DialTimeout                  time.Duration
	ClientTimeout                time.Duration
	MaxRedirects                 int  // defaults to 3 when <= 0
	DisallowCrossOriginRedirects bool // when true, reject any cross-origin redirect even for GET/HEAD
}

type hostAllowlist struct {
	hosts    map[string]struct{}
	prefixes []netip.Prefix
	addrs    []netip.Addr
}

func compileAllowlist(entries []string) hostAllowlist {
	al := hostAllowlist{hosts: map[string]struct{}{}}
	for _, raw := range entries {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" {
			continue
		}
		if p, err := netip.ParsePrefix(e); err == nil {
			al.prefixes = append(al.prefixes, p)
			continue
		}
		if a, err := netip.ParseAddr(e); err == nil {
			al.addrs = append(al.addrs, a.Unmap())
			continue
		}
		al.hosts[strings.TrimSuffix(e, ".")] = struct{}{}
	}
	return al
}

func (al hostAllowlist) matchesHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	_, ok := al.hosts[h]
	return ok
}

func (al hostAllowlist) matchesIP(ip netip.Addr) bool {
	u := ip.Unmap()
	for _, a := range al.addrs {
		if a == u {
			return true
		}
	}
	for _, p := range al.prefixes {
		if p.Contains(u) {
			return true
		}
	}
	return false
}

// IsAllowedScheme reports whether scheme is http or https.
func IsAllowedScheme(scheme string) bool {
	s := strings.ToLower(strings.TrimSpace(scheme))
	return s == "http" || s == "https"
}

// ParseURL validates a configurable HTTP endpoint without echoing credentials
// in errors. Authentication must be supplied separately through secret headers.
func ParseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !IsAllowedScheme(u.Scheme) || u.Hostname() == "" {
		return nil, errors.New("must be a valid http or https URL")
	}
	if u.User != nil {
		return nil, errors.New("URL credentials are not allowed; use secret authentication headers")
	}
	return u, nil
}

// IsDisallowedAddr reports whether addr is non-public (loopback, private, link-local, multicast, unspecified, or invalid).
func IsDisallowedAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified()
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	sa, sb := strings.ToLower(a.Scheme), strings.ToLower(b.Scheme)
	if sa != sb {
		return false
	}
	ha, hb := strings.ToLower(a.Hostname()), strings.ToLower(b.Hostname())
	if ha != hb {
		return false
	}
	pa, pb := effectivePort(sa, a.Port()), effectivePort(sb, b.Port())
	return pa == pb
}

func effectivePort(scheme, port string) string {
	if port != "" {
		return port
	}
	if scheme == "https" {
		return "443"
	}
	return "80"
}

var sensitiveHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"x-api-key":           true,
	"api-key":             true,
}

func stripCrossOriginHeaders(req, orig *http.Request) {
	for k := range req.Header {
		lk := strings.ToLower(k)
		if sensitiveHeaders[lk] {
			req.Header.Del(k)
			continue
		}
		// Any non-standard header explicitly set on the original request is also stripped across origins.
		if orig != nil && orig.Header.Get(k) != "" &&
			lk != "accept" && lk != "accept-encoding" && lk != "user-agent" && lk != "content-type" {
			req.Header.Del(k)
		}
	}
}

// NewClient constructs an *http.Client enforcing p.
// If p.ClientTimeout == 0, no total request timeout is applied (suitable for long radio streams).
func NewClient(p Policy) *http.Client {
	dialTimeout := p.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	maxRedirects := p.MaxRedirects
	if maxRedirects <= 0 {
		maxRedirects = 3
	}
	allow := compileAllowlist(p.AllowedPrivateHosts)
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	tr := &http.Transport{
		Proxy:                 nil, // never bypass policy via HTTP_PROXY/HTTPS_PROXY
		ResponseHeaderTimeout: dialTimeout,
		IdleConnTimeout:       30 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if p.AllowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			hostAllowed := allow.matchesHost(host)
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, fmt.Errorf("dns lookup: %w", err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("dns lookup: no addresses for %s", host)
			}
			for _, ip := range ips {
				if IsDisallowedAddr(ip) && !hostAllowed && !allow.matchesIP(ip) {
					return nil, fmt.Errorf("%w: %s", ErrBlocked, ip.String())
				}
			}
			// Dial validated literal IPs directly so DNS cannot rebind between lookup and connect.
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Transport: tr,
		Timeout:   p.ClientTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("too many redirects (max %d)", maxRedirects)
			}
			if !IsAllowedScheme(req.URL.Scheme) {
				return fmt.Errorf("%w: unsupported scheme %q", ErrBlocked, req.URL.Scheme)
			}
			if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
				if p.DisallowCrossOriginRedirects ||
					(req.Body != nil && req.Body != http.NoBody) ||
					(req.Method != http.MethodGet && req.Method != http.MethodHead) {
					return fmt.Errorf("%w: cross-origin redirect not allowed", ErrBlocked)
				}
				stripCrossOriginHeaders(req, via[0])
			}
			return nil
		},
	}
}
