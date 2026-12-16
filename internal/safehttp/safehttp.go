package safehttp

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"github.com/rendoarsandi/chrome-control/internal/errs"
)

const (
	// DefaultMaxRedirects is the default upper bound on HTTP redirect hops.
	DefaultMaxRedirects = 5

	// ErrCodeTargetBlocked is returned when a target resolves to a blocked IP address.
	ErrCodeTargetBlocked = "HTTP_TARGET_BLOCKED"
	// ErrCodeRedirectBlocked is returned when a redirect points to an unsupported scheme or empty host.
	ErrCodeRedirectBlocked = "HTTP_REDIRECT_BLOCKED"
	// ErrCodeRedirectLimit is returned when a request exceeds the maximum redirect hop count.
	ErrCodeRedirectLimit = "HTTP_REDIRECT_LIMIT"
)

var (
	blockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this network" / unspecified
		netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 CGNAT / shared address space
		netip.MustParsePrefix("255.255.255.255/32"), // Limited broadcast
	}
	nat64WellKnownPrefix = netip.MustParsePrefix("64:ff9b::/96")
)

// Options configures an SSRF-safe HTTP client.
type Options struct {
	// AllowLocal disables destination IP filtering when true (for explicit local dev or unit tests).
	// Redirect scheme and hop-count limits remain enforced.
	AllowLocal bool
	// MaxRedirects caps the number of followed redirects. Defaults to DefaultMaxRedirects when <= 0.
	MaxRedirects int
	// Timeout optionally sets http.Client.Timeout.
	Timeout time.Duration
}

// IsBlockedAddr reports whether addr belongs to a loopback, link-local, private,
// CGNAT, unspecified, multicast, broadcast, or IPv4-mapped/NAT64-embedded blocked range.
func IsBlockedAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap().WithZone("")
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	if addr.Is6() && nat64WellKnownPrefix.Contains(addr) {
		b := addr.As16()
		embedded := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		return IsBlockedAddr(embedded)
	}
	return false
}

// CheckAddr validates addr against the SSRF blocklist and returns a structured ControlError if blocked.
func CheckAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return errs.New(
			ErrCodeTargetBlocked,
			"Blocked outbound HTTP request to an invalid network address.",
			"Use a valid public http or https URL.",
			nil,
		)
	}
	if IsBlockedAddr(addr) {
		normalized := addr.Unmap().WithZone("").String()
		return errs.New(
			ErrCodeTargetBlocked,
			fmt.Sprintf("Blocked outbound HTTP request to private or local network address (%s).", normalized),
			"Use a public http or https target, or set CHROME_ALLOW_LOCAL_HTTP=1 if local network access is explicitly intended.",
			map[string]any{"ip": normalized},
		)
	}
	return nil
}

func dialControl(_ string, address string, _ syscall.RawConn) error {
	var addr netip.Addr
	if ap, err := netip.ParseAddrPort(address); err == nil {
		addr = ap.Addr()
	} else if host, _, splitErr := net.SplitHostPort(address); splitErr == nil {
		if parsed, parseErr := netip.ParseAddr(host); parseErr == nil {
			addr = parsed
		}
	} else if parsed, parseErr := netip.ParseAddr(address); parseErr == nil {
		addr = parsed
	}
	return CheckAddr(addr)
}

// ExtractControlError unwraps a structured *errs.ControlError from an HTTP client error if present.
func ExtractControlError(err error) (*errs.ControlError, bool) {
	if err == nil {
		return nil, false
	}
	var ce *errs.ControlError
	if errors.As(err, &ce) {
		return ce, true
	}
	return nil, false
}

// NewClient constructs an *http.Client that validates destination IPs at socket dial time
// (via net.Dialer.Control) and enforces redirect scheme and hop-count limits.
func NewClient(opts Options) *http.Client {
	maxRedirects := opts.MaxRedirects
	if maxRedirects <= 0 {
		maxRedirects = DefaultMaxRedirects
	}

	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if !opts.AllowLocal {
		dialer.Control = dialControl
	}

	transport := &http.Transport{
		Proxy:                 nil, // Direct dial ensures Dialer.Control always sees the real destination IP.
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	return &http.Client{
		Transport: transport,
		Timeout:   opts.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errs.New(
					ErrCodeRedirectLimit,
					fmt.Sprintf("Outbound HTTP request exceeded the maximum of %d redirects.", maxRedirects),
					"Use the final target URL directly.",
					map[string]any{"max_redirects": maxRedirects},
				)
			}
			scheme := strings.ToLower(req.URL.Scheme)
			if (scheme != "http" && scheme != "https") || req.URL.Host == "" {
				return errs.New(
					ErrCodeRedirectBlocked,
					fmt.Sprintf("Blocked HTTP redirect to unsupported URL scheme %q.", req.URL.Scheme),
					"Only http and https redirect targets are permitted.",
					map[string]any{"scheme": req.URL.Scheme},
				)
			}
			return nil
		},
	}
}
