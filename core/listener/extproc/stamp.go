package extproc

// validStamp is the shape rule for a value that a client or an earlier hop
// claims: a stamped session id, a chain session id, or a requester subject.
// It is 1 to 128 bytes, and each byte is in [A-Za-z0-9._:@-]. A byte loop, not
// a regexp, because it runs on every request.
func validStamp(v string) bool {
	if len(v) == 0 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '.', c == '_', c == ':', c == '@', c == '-':
		default:
			return false
		}
	}
	return true
}
