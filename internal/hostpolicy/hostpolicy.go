// Package hostpolicy holds the proxy's host filter in Go, and the parsing of a
// TCP tunnel target (docs/tunnel-protocol.md).
//
// The same rules exist in Lua (chart/files/dh_pre.lua). Both implementations
// run the shared vectors in test/vectors, so they accept and refuse the same
// hosts and targets: if they disagreed, one side could validate one target
// while the other dials another.
package hostpolicy

import (
	"errors"
	"strconv"
	"strings"
)

// Errors returned by ParseTunnelQuery. A malformed target is answered 400, a
// well-formed target the policy refuses 403.
var (
	ErrMalformed = errors.New("malformed target")
	ErrForbidden = errors.New("target not allowed")
)

const (
	// maxTarget is the longest target accepted, after percent-decoding.
	maxTarget = 255
	// maxLabel is the longest DNS label.
	maxLabel = 63
	// targetParam prefixes the raw query of a tunnel request.
	targetParam = "target="
)

// Policy is the host filter's configuration.
type Policy struct {
	// LocalDomain is the only suffix a host may carry: the namespace where
	// DigitalHub runs workloads.
	LocalDomain string
	// WhitelistedHosts are extra hosts allowed for HTTP (exact names, matched
	// after the suffix check). Tunnels ignore them.
	WhitelistedHosts []string
}

// Allowed reports whether host, as <base>[.<localDomain>][:<port>], passes the
// HTTP host filter. It mirrors DH.is_allowed_host in chart/files/dh_pre.lua:
// base is s-<name> (lowercase letters, digits and '-', at most 63 characters,
// not ending in '-') or an exact whitelisted name; the port, if any, is
// decimal and 1-65535.
func (p Policy) Allowed(host string) bool {
	hostname, port, hasPort := strings.Cut(host, ":")
	if hostname == "" || (hasPort && !validPort(port)) {
		return false
	}
	return p.allowedName(hostname, p.WhitelistedHosts)
}

// allowedName applies the host rules to a host without port.
func (p Policy) allowedName(hostname string, whitelist []string) bool {
	base := hostname
	// A suffix starts at the first '.', and both sides must be non-empty.
	if i := strings.IndexByte(hostname, '.'); i > 0 && i < len(hostname)-1 {
		base = hostname[:i]
		if hostname[i+1:] != p.LocalDomain {
			return false
		}
	}
	for _, w := range whitelist {
		if w == base {
			return true
		}
	}
	return serviceName(base)
}

// serviceName reports whether base is a DigitalHub service name: "s-"
// followed by at least one lowercase letter, digit or '-', at most 63
// characters in all, not ending in '-'.
func serviceName(base string) bool {
	if len(base) > maxLabel || len(base) < 3 || !strings.HasPrefix(base, "s-") || strings.HasSuffix(base, "-") {
		return false
	}
	for i := 2; i < len(base); i++ {
		c := base[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// validPort mirrors DH.valid_port: decimal digits only, 1-65535 (leading
// zeros allowed, as for HTTP today).
func validPort(p string) bool {
	if p == "" {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

// Target is a tunnel target that passed ParseTunnelQuery.
type Target struct {
	Host string // as requested: s-<name> or s-<name>.<localDomain>
	Port int
}

// String returns host:port as requested.
func (t Target) String() string {
	return t.Host + ":" + strconv.Itoa(t.Port)
}

// DialAddress returns the address to connect to. A bare host (no '.') is
// qualified with namespace when namespace is set; otherwise the host is left
// to the pod's DNS.
func (t Target) DialAddress(namespace string) string {
	host := t.Host
	if namespace != "" && !strings.Contains(host, ".") {
		host += "." + namespace
	}
	return host + ":" + strconv.Itoa(t.Port)
}

// ParseTunnelQuery parses the raw query string of a tunnel request
// (/v1/tcp?<rawQuery>) and checks the target against the tunnel policy.
//
// The query must be exactly target=<value>: one parameter, nothing else. The
// value is percent-decoded once ('+' stays '+', a malformed escape is
// refused), must be at most 255 characters, and must match
// <host>:<port> exactly, with nothing normalised: host is one or more labels
// of letters, digits and '-' (1-63 characters each) separated by '.', and
// port is 1 to 5 digits with no leading zero, 1-65535. Anything else is
// ErrMalformed.
//
// A well-formed host must then be a DigitalHub service, s-<name> optionally
// followed by .<LocalDomain>; whitelisted hosts are not reachable through
// tunnels. Otherwise ErrForbidden.
func (p Policy) ParseTunnelQuery(rawQuery string) (Target, error) {
	value, ok := strings.CutPrefix(rawQuery, targetParam)
	// Bound the work before decoding: each decoded byte takes at most 3.
	if !ok || value == "" || len(value) > 3*maxTarget {
		return Target{}, ErrMalformed
	}
	if strings.ContainsAny(value, "&;") {
		return Target{}, ErrMalformed
	}
	decoded, ok := percentDecode(value)
	if !ok || len(decoded) > maxTarget {
		return Target{}, ErrMalformed
	}
	host, port, ok := strings.Cut(decoded, ":")
	if !ok || !hostSyntax(host) {
		return Target{}, ErrMalformed
	}
	n, ok := strictPort(port)
	if !ok {
		return Target{}, ErrMalformed
	}
	if !p.allowedName(host, nil) {
		return Target{}, ErrForbidden
	}
	return Target{Host: host, Port: n}, nil
}

// percentDecode decodes %XX escapes once. '+' is kept as is. It reports false
// for a '%' not followed by two hex digits.
func percentDecode(s string) (string, bool) {
	if !strings.Contains(s, "%") {
		return s, true
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return "", false
		}
		hi, ok1 := unhex(s[i+1])
		lo, ok2 := unhex(s[i+2])
		if !ok1 || !ok2 {
			return "", false
		}
		b.WriteByte(hi<<4 | lo)
		i += 2
	}
	return b.String(), true
}

func unhex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// hostSyntax reports whether host is one or more labels of ASCII letters,
// digits and '-', each 1-63 characters, separated by single dots.
func hostSyntax(host string) bool {
	if host == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > maxLabel {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// strictPort parses a tunnel port: 1 to 5 digits, no leading zero, 1-65535.
func strictPort(p string) (int, bool) {
	if len(p) < 1 || len(p) > 5 || p[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(p)
	if err != nil || n > 65535 {
		return 0, false
	}
	return n, true
}
