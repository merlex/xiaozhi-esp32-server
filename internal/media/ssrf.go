package media

import (
	"net/http"
	"net/netip"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/netguard"
)

// ErrSSRFBlocked is returned when a target URL or resolved IP is disallowed.
var ErrSSRFBlocked = netguard.ErrBlocked

// NewSafeHTTPClient builds an HTTP client that:
//   - disables environment proxies (Proxy: nil) to prevent HTTP_PROXY bypass;
//   - validates the URL scheme (http/https only) on the initial request and every redirect (max 3);
//   - resolves DNS and validates every candidate IP inside DialContext when !allowPrivate;
//   - strips credentials on cross-origin redirects.
//
// If clientTimeout > 0, it is applied as http.Client.Timeout (use for Preflight).
// For long-running streams, pass clientTimeout == 0 and supply dialTimeout.
func NewSafeHTTPClient(dialTimeout, clientTimeout time.Duration, allowPrivate bool) *http.Client {
	return netguard.NewClient(netguard.Policy{
		AllowPrivate:  allowPrivate,
		DialTimeout:   dialTimeout,
		ClientTimeout: clientTimeout,
		MaxRedirects:  3,
	})
}

func isAllowedScheme(scheme string) bool {
	return netguard.IsAllowedScheme(scheme)
}

func isDisallowedAddr(addr netip.Addr) bool {
	return netguard.IsDisallowedAddr(addr)
}
