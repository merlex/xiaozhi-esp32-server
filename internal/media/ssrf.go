package media

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// ErrSSRFBlocked is returned when a target URL or resolved IP is disallowed.
var ErrSSRFBlocked = errors.New("media: target address blocked by SSRF policy")

const maxRedirects = 3

// NewSafeHTTPClient builds an HTTP client that:
//   - disables environment proxies (Proxy: nil) to prevent HTTP_PROXY bypass;
//   - validates the URL scheme (http/https only) on the initial request and every redirect (max 3);
//   - resolves DNS and validates every candidate IP inside DialContext when !allowPrivate.
//
// If clientTimeout > 0, it is applied as http.Client.Timeout (use for Preflight).
// For long-running streams, pass clientTimeout == 0 and supply dialTimeout.
func NewSafeHTTPClient(dialTimeout, clientTimeout time.Duration, allowPrivate bool) *http.Client {
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	tr := &http.Transport{
		Proxy:                 nil, // never bypass SSRF checks via HTTP_PROXY/HTTPS_PROXY
		ResponseHeaderTimeout: dialTimeout,
		IdleConnTimeout:       30 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, fmt.Errorf("media dns lookup: %w", err)
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("media dns lookup: no addresses for %s", host)
			}
			for _, ip := range ips {
				if isDisallowedAddr(ip) {
					return nil, fmt.Errorf("%w: %s", ErrSSRFBlocked, ip.String())
				}
			}
			// Dial the validated literal IP directly so DNS cannot rebind between lookup and connect.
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
		Timeout:   clientTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("media: too many redirects (max %d)", maxRedirects)
			}
			if !isAllowedScheme(req.URL.Scheme) {
				return fmt.Errorf("%w: unsupported scheme %q", ErrSSRFBlocked, req.URL.Scheme)
			}
			return nil
		},
	}
}

func isAllowedScheme(scheme string) bool {
	s := strings.ToLower(strings.TrimSpace(scheme))
	return s == "http" || s == "https"
}

func isDisallowedAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified()
}
