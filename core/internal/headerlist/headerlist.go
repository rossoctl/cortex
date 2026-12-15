// Package headerlist reads HTTP header fields whose value is a comma-separated
// list of tokens, such as Connection and Upgrade.
package headerlist

import (
	"net/http"
	"strings"
)

// Elements returns the elements of the list-valued header name in h, in the
// order the client sent them.
//
// A list can arrive on one line, "Upgrade: h2c, websocket", or on repeated
// lines, one element per line. RFC 9110 §5.3 makes the two the same value, so
// every line is read. h.Get returns the first line only: the Upgrade marker
// read the header that way while the WebSocket check on the same request read
// every line, so the two disagreed about what the client asked for. Each
// element is trimmed, and empty elements are dropped, as RFC 9110 §5.6.1 asks
// of a recipient.
//
// For token lists only. Do not use it for a header whose value can hold a
// comma that is not a separator: a quoted string, a date, Set-Cookie.
func Elements(h http.Header, name string) []string {
	var out []string
	for _, line := range h.Values(name) {
		for _, e := range strings.Split(line, ",") {
			if e = strings.TrimSpace(e); e != "" {
				out = append(out, e)
			}
		}
	}
	return out
}

// Contains reports whether the list-valued header name in h has token as one of
// its elements, compared case-insensitively, as RFC 9110 compares tokens.
//
// httpguts.HeaderValuesContainsToken (golang.org/x/net) makes the same check.
// This one exists so that a check and a caller that needs the elements
// themselves read the header through one parse.
func Contains(h http.Header, name, token string) bool {
	for _, e := range Elements(h, name) {
		if strings.EqualFold(e, token) {
			return true
		}
	}
	return false
}
