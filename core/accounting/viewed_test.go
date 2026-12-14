package accounting

import "testing"

func TestViewed(t *testing.T) {
	in := []byte("client")
	cases := []struct {
		name string
		view func([]byte) []byte
		want string
	}{
		{"no view", nil, "client"},
		{"view applies", func([]byte) []byte { return []byte("less") }, "less"},
		{"empty result keeps the client", func([]byte) []byte { return nil }, "client"},
		{"panic keeps the client", func([]byte) []byte { panic("x") }, "client"},
	}
	for _, c := range cases {
		if got := string(viewed(c.view, in)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
