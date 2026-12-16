package headerlist

import (
	"net/http"
	"slices"
	"testing"
)

func TestElements(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  []string
	}{
		"absent":                            {nil, nil},
		"one element":                       {[]string{"websocket"}, []string{"websocket"}},
		"a list on one line":                {[]string{"h2c, websocket"}, []string{"h2c", "websocket"}},
		"repeated lines":                    {[]string{"h2c", "websocket"}, []string{"h2c", "websocket"}},
		"a list, then a line":               {[]string{"HTTP/2.0, h2c", "websocket"}, []string{"HTTP/2.0", "h2c", "websocket"}},
		"spaces and tabs are trimmed":       {[]string{"  h2c ,\twebsocket\t"}, []string{"h2c", "websocket"}},
		"empty elements are dropped":        {[]string{"", " , ", "h2c,,websocket,"}, []string{"h2c", "websocket"}},
		"an empty first line hides nothing": {[]string{"", "websocket"}, []string{"websocket"}},
	} {
		h := http.Header{}
		for _, l := range tc.lines {
			h.Add("Upgrade", l)
		}
		if got := Elements(h, "Upgrade"); !slices.Equal(got, tc.want) {
			t.Errorf("%s: Elements = %q, want %q", name, got, tc.want)
		}
	}
}

// h.Values canonicalises the name, so the caller's spelling does not matter.
func TestElements_NameIsCaseInsensitive(t *testing.T) {
	h := http.Header{}
	h.Add("Connection", "keep-alive, Upgrade")
	if got := Elements(h, "connection"); !slices.Equal(got, []string{"keep-alive", "Upgrade"}) {
		t.Errorf("Elements = %q, want both elements", got)
	}
}

func TestContains(t *testing.T) {
	for name, tc := range map[string]struct {
		lines []string
		want  bool
	}{
		"absent":              {nil, false},
		"alone":               {[]string{"upgrade"}, true},
		"any case":            {[]string{"Upgrade"}, true},
		"in a list":           {[]string{"keep-alive, Upgrade"}, true},
		"on a repeated line":  {[]string{"keep-alive", "upgrade"}, true},
		"after an empty line": {[]string{"", "upgrade"}, true},
		"a longer token":      {[]string{"upgrades"}, false},
		"only as a substring": {[]string{"keep-alive-upgrade"}, false},
		"another token only":  {[]string{"keep-alive"}, false},
	} {
		h := http.Header{}
		for _, l := range tc.lines {
			h.Add("Connection", l)
		}
		if got := Contains(h, "Connection", "upgrade"); got != tc.want {
			t.Errorf("%s: Contains = %v, want %v", name, got, tc.want)
		}
	}
}
