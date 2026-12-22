// Package hostpolicy parses the target of a TCP tunnel request
// (docs/tunnel-protocol.md) for the tunnel gateway.
//
// The grammar is the same as in Lua (chart/files/dh_pre.lua), and both
// implementations run the shared vectors in test/vectors/targets.json, so the
// gateway dials exactly the target the proxy checked. Which hosts may be
// reached is decided by the proxy (dh_pre) before a request reaches the
// gateway; this package checks syntax only.
package hostpolicy

import (
	"errors"
	"strconv"
	"strings"
)

// ErrMalformed is returned by ParseTunnelQuery for a query or target that
// doesn't follow the grammar; the gateway answers it 400.
var ErrMalformed = errors.New("malformed target")

const (
	// maxTarget is the longest target accepted, after percent-decoding.
	maxTarget = 255
	// maxLabel is the longest DNS label.
	maxLabel = 63
	// targetParam prefixes the raw query of a tunnel request.
	targetParam = "target="
)

// Target is a tunnel target that passed ParseTunnelQuery.
type Target struct {
	Host string // as requested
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
// (/v1/tcp?<rawQuery>).
//
// The query must be exactly target=<value>: one parameter, nothing else. The
// value is percent-decoded once ('+' stays '+', a malformed escape is
// refused), must be at most 255 characters, and must match
// <host>:<port> exactly, with nothing normalised: host is one or more labels
// of letters, digits and '-' (1-63 characters each) separated by '.', and
// port is 1 to 5 digits with no leading zero, 1-65535. Anything else is
// ErrMalformed.
func ParseTunnelQuery(rawQuery string) (Target, error) {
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
