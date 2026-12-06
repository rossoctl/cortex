package vmcontrol

import "testing"

func mustAllow(t *testing.T, raw string) *AllowList {
	t.Helper()
	l, all, err := ParseAllow(raw)
	if err != nil || all || l == nil {
		t.Fatalf("ParseAllow(%q) = %v, %v, %v; want a list", raw, l, all, err)
	}
	return l
}

func checkAllows(t *testing.T, l *AllowList, cases []struct {
	dest, scheme string
	want         bool
}) {
	t.Helper()
	for _, c := range cases {
		if got := l.Allows(c.dest, c.scheme); got != c.want {
			t.Errorf("Allows(%q, %q) = %v, want %v", c.dest, c.scheme, got, c.want)
		}
	}
}

func TestParseAllowStar(t *testing.T) {
	l, all, err := ParseAllow(" * ")
	if err != nil || !all || l != nil {
		t.Fatalf(`ParseAllow("*") = %v, %v, %v; want nil, true, nil`, l, all, err)
	}
	for _, raw := range []string{"*,example.com", "example.com,*"} {
		if _, _, err := ParseAllow(raw); err == nil {
			t.Errorf("ParseAllow(%q) = nil error, want an error", raw)
		}
	}
}

func TestAllowPortless(t *testing.T) {
	checkAllows(t, mustAllow(t, "example.com"), []struct {
		dest, scheme string
		want         bool
	}{
		{"example.com:443", "tcp", true},
		{"example.com:80", "tcp", false},
		{"example.com:80", "http", true},
		{"example.com:443", "http", false},
		{"example.com", "http", true},
		{"example.com:443", "https", true},
		{"other.com:443", "tcp", false},
		{"]:443", "tcp", false},
		{"example.com:x", "tcp", false},
	})
}

func TestAllowWildcardSuffix(t *testing.T) {
	checkAllows(t, mustAllow(t, "*.example.com:8443"), []struct {
		dest, scheme string
		want         bool
	}{
		{"a.example.com:8443", "tcp", true},
		{"a.b.example.com:8443", "tcp", true},
		{"example.com:8443", "tcp", false},
		{"badexample.com:8443", "tcp", false},
		{"a.example.com:443", "tcp", false},
	})
}

func TestAllowNormalizes(t *testing.T) {
	checkAllows(t, mustAllow(t, "API.Example.com.:443"), []struct {
		dest, scheme string
		want         bool
	}{
		{"api.example.com:443", "tcp", true},
		{"API.EXAMPLE.COM.:443", "tcp", true},
	})
	checkAllows(t, mustAllow(t, "[::1]:443, [::ffff:10.0.0.1]"), []struct {
		dest, scheme string
		want         bool
	}{
		{"[::1]:443", "tcp", true},
		{"[0:0::1]:443", "tcp", true},
		{"[::1]:80", "tcp", false},
		// A mapped literal is its own host, moca's rule: the entry above
		// allows the mapped form and not the plain v4 one.
		{"10.0.0.1:443", "tcp", false},
		{"[::ffff:10.0.0.1]", "https", true},
	})
}

func TestParseAllowRejects(t *testing.T) {
	for _, raw := range []string{
		"https://a.test", "a.test/x", "u@a.test", "a*.test", "*.10.0.0.1", "*.[::1]",
		"a.test:0", "a.test:70000", ",,", "", "a.tést", "[::1",
	} {
		if _, _, err := ParseAllow(raw); err == nil {
			t.Errorf("ParseAllow(%q) = nil error, want an error", raw)
		}
	}
}
