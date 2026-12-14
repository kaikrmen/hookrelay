// Package netguard keeps outbound webhooks away from internal networks.
package netguard

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

// ErrBlocked marks a destination that policy forbids. Retrying cannot help.
var ErrBlocked = errors.New("destination address is not allowed")

// Ranges that netip has no predicate for.
var reserved = prefixes(
	"0.0.0.0/8",       // this network
	"100.64.0.0/10",   // carrier grade NAT, also used by cloud internals
	"192.0.0.0/24",    // protocol assignments
	"192.0.2.0/24",    // documentation
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation
	"203.0.113.0/24",  // documentation
	"240.0.0.0/4",     // reserved and broadcast
	"2001::/32",       // Teredo, embeds IPv4 addresses
	"2001:db8::/32",   // documentation
	"2002::/16",       // 6to4, embeds IPv4 addresses
	"3fff::/20",       // documentation
)

// Every public IPv6 address is in this block. Unique local, link-local and
// NAT64 addresses are outside of it.
var globalIPv6 = netip.MustParsePrefix("2000::/3")

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// Guard decides where webhooks may go. AllowLocal is for development: it adds
// loopback addresses and plain http, and nothing else.
type Guard struct{ AllowLocal bool }

// CheckURL rejects bad URLs when a destination is created. It gives early
// feedback only; the dial-time check is what enforces the policy.
func (g Guard) CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return errors.New("url is not valid")
	}
	if u.Scheme != "https" && (!g.AllowLocal || u.Scheme != "http") {
		return errors.New("url must use https")
	}
	if u.User != nil {
		return errors.New("url must not contain credentials")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		return g.checkIP(ip)
	}
	return nil
}

// Client returns an HTTP client whose connections all pass through the guard.
func (g Guard) Client(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: timeout, Control: g.control}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			// Proxy stays nil: a proxy from the environment would open the final
			// connection itself, out of reach of the guard.
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: timeout,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// control runs after DNS resolution and before connect, on the exact address
// about to be used. A name that changes its answer between a check and the
// connection (DNS rebinding) gains nothing.
func (g Guard) control(_, address string, _ syscall.RawConn) error {
	target, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrBlocked, address)
	}
	return g.checkIP(target.Addr())
}

func (g Guard) checkIP(ip netip.Addr) error {
	ip = ip.Unmap().WithZone("")
	if g.AllowLocal && ip.IsLoopback() {
		return nil
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return ErrBlocked
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return ErrBlocked
		}
	}
	return nil
}
