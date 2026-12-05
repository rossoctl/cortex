package vmcontrol

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// AllowList is MOCA_EGRESS_ALLOW parsed with moca's own grammar
// (remote-worker/internal/egress/allow.go at scripts/moca-conformance/MOCA_COMMIT).
// Only the moca build links it. listener.egress_allow_hosts keeps the strict
// egressallow grammar, which refuses "*" and portless entries.
type AllowList struct {
	entries []allowEntry
}

// allowEntry is one destination. Port 0 means the scheme's default port.
type allowEntry struct {
	host     string
	wildcard bool // host is a suffix: matches strict subdomains only
	port     uint16
}

// ParseAllow parses MOCA_EGRESS_ALLOW. A lone "*" is moca's allow-all mode
// and returns allowAll true with no list. Otherwise items are comma
// separated hosts or IP literals with an optional :port, or *.suffix.
// Empty items are ignored, but a list with no entries is an error.
func ParseAllow(raw string) (list *AllowList, allowAll bool, err error) {
	if strings.TrimSpace(raw) == "*" {
		return nil, true, nil
	}
	l := &AllowList{}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		e, err := parseAllowEntry(item)
		if err != nil {
			return nil, false, fmt.Errorf("allow entry %q: %w", item, err)
		}
		l.entries = append(l.entries, e)
	}
	if len(l.entries) == 0 {
		return nil, false, errors.New("allowlist is empty")
	}
	return l, false, nil
}

func parseAllowEntry(item string) (allowEntry, error) {
	var e allowEntry
	if strings.Contains(item, "://") || strings.ContainsAny(item, "/@?#") {
		return e, errors.New("scheme, path and userinfo are not allowed")
	}
	host := item
	if strings.HasPrefix(item, "[") {
		if !strings.HasSuffix(item, "]") {
			h, p, err := net.SplitHostPort(item)
			if err != nil {
				return e, err
			}
			if e.port, err = parseAllowPort(p); err != nil {
				return e, err
			}
			host = "[" + h + "]"
		}
	} else if i := strings.LastIndexByte(item, ':'); i >= 0 && strings.Count(item, ":") == 1 {
		host = item[:i]
		var err error
		if e.port, err = parseAllowPort(item[i+1:]); err != nil {
			return e, err
		}
	}
	if rest, ok := strings.CutPrefix(host, "*."); ok {
		e.wildcard = true
		host = rest
	} else if strings.Contains(host, "*") {
		return e, errors.New("wildcard must be a leading *.")
	}
	h, err := normalizeAllowHost(host)
	if err != nil {
		return e, err
	}
	if e.wildcard && strings.Contains(h, ":") {
		return e, errors.New("wildcard over an IP literal")
	}
	if e.wildcard {
		if _, err := netip.ParseAddr(h); err == nil {
			return e, errors.New("wildcard over an IP literal")
		}
	}
	e.host = h
	return e, nil
}

func parseAllowPort(p string) (uint16, error) {
	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("invalid port %q", p)
	}
	return uint16(n), nil
}

// normalizeAllowHost is moca's NormalizeHost: brackets off, one trailing dot
// off, ASCII only, then lower case. An IP literal is re-spelled through
// netip's canonical form ("0:0::1" becomes "::1") but NOT unmapped, matching
// moca: a mapped "::ffff:10.0.0.1" and a plain "10.0.0.1" are two hosts, and
// a list entry for one does not allow the other (#2384 review).
func normalizeAllowHost(h string) (string, error) {
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return "", errors.New("empty host")
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if c >= 0x80 || c <= 0x20 || c == 0x7f || strings.IndexByte("/@\\?#%*", c) >= 0 {
			return "", fmt.Errorf("invalid host %q", h)
		}
	}
	// Lower case only after the ASCII check, so U+212A cannot fold to "k".
	h = strings.ToLower(h)
	if a, err := netip.ParseAddr(h); err == nil {
		h = a.String()
	}
	return h, nil
}

// Len is the entry count, for the start-up log.
func (l *AllowList) Len() int { return len(l.entries) }

// Allows reports whether dest ("host:port", or a bare host) is on the list.
// A missing port, in dest or in an entry, is 80 for scheme "http" and 443
// for anything else ("tcp" for CONNECT, "https" after a redirect). An
// unparseable dest is refused.
func (l *AllowList) Allows(dest, scheme string) bool {
	host, p := dest, ""
	bareV6 := strings.HasPrefix(dest, "[") && strings.HasSuffix(dest, "]")
	if !bareV6 && strings.Contains(dest, ":") {
		var err error
		if host, p, err = net.SplitHostPort(dest); err != nil {
			return false
		}
	}
	h, err := normalizeAllowHost(host)
	if err != nil {
		return false
	}
	def := uint16(443)
	if scheme == "http" {
		def = 80
	}
	port := def
	if p != "" {
		if port, err = parseAllowPort(p); err != nil {
			return false
		}
	}
	for _, e := range l.entries {
		want := e.port
		if want == 0 {
			want = def
		}
		if want != port {
			continue
		}
		if e.wildcard {
			if strings.HasSuffix(h, "."+e.host) {
				return true
			}
		} else if h == e.host {
			return true
		}
	}
	return false
}
