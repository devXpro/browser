package tools

import (
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// The browser does not open addresses inside the server (SR1 L9): loopback, link-local (the cloud metadata address
// 169.254.169.254 among them, and fe80::/10), the unspecified address, localhost and its subdomains, and main's own
// host and addresses. Private ranges (RFC 1918) stay open: the family's tunnel and its LAN policy, and the worker's
// firewall, decide those (a person may want their router's page through the home tunnel). This is defence in depth:
// the worker checks redirects itself, and its firewall is the boundary.

// SelfHosts are main's own host name and addresses, for the check (set once at start).
func SelfHosts() []string {
	var out []string
	if h, err := os.Hostname(); err == nil && h != "" {
		out = append(out, strings.ToLower(h))
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				out = append(out, ipn.IP.String())
			}
		}
	}
	return out
}

// internalURL reports whether u is an address inside the server.
func internalURL(u string, self []string) bool {
	p, err := url.Parse(u)
	if err != nil {
		return true
	}
	host := strings.TrimSuffix(strings.ToLower(p.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr := host
	if i := strings.IndexByte(addr, '%'); i >= 0 {
		addr = addr[:i] // an IPv6 zone: fe80::1%eth0
	}
	ip := net.ParseIP(addr)
	if ip == nil {
		ip = looseIPv4(host)
	}
	if ip != nil {
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() ||
			ip.IsInterfaceLocalMulticast() {
			return true
		}
		for _, s := range self {
			if sip := net.ParseIP(s); sip != nil && sip.Equal(ip) {
				return true
			}
		}
		return false
	}
	for _, s := range self {
		if host == s {
			return true
		}
	}
	return false
}

// looseIPv4 reads host as a browser reads an IPv4 address (WHATWG URL): one to four parts, each decimal, octal
// (leading 0) or hex (0x), the last one filling the bytes left, as in 2130706433, 0x7f.1 or 127.1. Nil when host is
// not one.
func looseIPv4(host string) net.IP {
	parts := strings.Split(host, ".")
	if len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1] // a trailing dot
	}
	if len(parts) == 0 || len(parts) > 4 {
		return nil
	}
	nums := make([]uint64, len(parts))
	for i, s := range parts {
		n, ok := ipv4Part(s)
		if !ok {
			return nil
		}
		nums[i] = n
	}
	var v uint64
	for i, n := range nums[:len(nums)-1] {
		if n > 255 {
			return nil
		}
		v |= n << (8 * (3 - i))
	}
	last := nums[len(nums)-1]
	if last >= 1<<(8*(5-len(nums))) {
		return nil
	}
	v |= last
	return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)) //nolint:gosec // G115: each is masked to a byte
}

func ipv4Part(s string) (uint64, bool) {
	base := 10
	switch {
	case strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X"):
		s, base = s[2:], 16
		if s == "" {
			return 0, true
		}
	case len(s) > 1 && s[0] == '0':
		s, base = s[1:], 8
	}
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(s, base, 32)
	return n, err == nil
}

// LiveAddress is the check of an address the person typed in the live view's address bar (session.Config.Address):
// the rules of browser_navigate, a bare host with https://, never an address inside the server.
func LiveAddress(self []string) func(raw string) (string, bool) {
	return func(raw string) (string, bool) {
		u, err := checkURL("url", raw)
		if err != nil || internalURL(u, self) {
			return "", false
		}
		return u, true
	}
}
