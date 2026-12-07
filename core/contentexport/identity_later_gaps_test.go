package contentexport

import (
	"strings"
	"testing"
)

func applyOne(t *testing.T, c IdentityConfig, in string) string {
	t.Helper()
	return string(identityFor(t, nil, c).apply([]byte(in), map[string]int{}))
}

// A display name stored with one apostrophe is found written with the other.
func TestIdentity_ANameWithEitherApostrophe(t *testing.T) {
	for _, c := range []struct{ stored, written string }{
		{"O'Neil", "O’Neil"}, {"O’Neil", "O'Neil"}, {"D'Arcy", "D’Arcy"},
	} {
		in := `{"t":"ask ` + c.written + ` today"}`
		if got := applyOne(t, IdentityConfig{Users: []string{"alicej"}, Names: []string{"Rose", c.stored}}, in); strings.Contains(got, c.written) {
			t.Errorf("stored %q: %s -> %s, the name stays", c.stored, in, got)
		}
	}
}

// A short word of a display name stored in capitals ("AMY LEE") is found as prose writes it.
func TestIdentity_AShortNameWordStoredInCapitals(t *testing.T) {
	for _, c := range []struct {
		names []string
		in    string
		word  string
	}{
		{[]string{"AMY", "LEE"}, `{"t":"Amy Lee wrote it"}`, "Amy"},
		{[]string{"AMY", "LEE"}, `{"t":"Lee, Amy wrote it"}`, "Lee"},
		{[]string{"AMY", "SMITH"}, `{"t":"Amy Smith wrote it"}`, "Amy"},
	} {
		if got := applyOne(t, IdentityConfig{Users: []string{"alicej"}, Names: c.names}, c.in); strings.Contains(got, c.word) {
			t.Errorf("%v: %s -> %s, %q stays", c.names, c.in, got, c.word)
		}
	}
	// Alone, a short word is still the word.
	in := `{"t":"Amy said yes"}`
	if got := applyOne(t, IdentityConfig{Users: []string{"alicej"}, Names: []string{"AMY", "LEE"}}, in); got != in {
		t.Errorf("%s -> %s, want it kept", in, got)
	}
}

// Windows drops the spaces from an account's short name: "Jane Doe" is JANEDO~1.
func TestIdentity_TheShortNameOfASpacedAccount(t *testing.T) {
	for _, in := range []string{`{"t":"see JANEDO~1 now"}`, `{"t":"see janedo~2 now"}`} {
		if got := applyOne(t, IdentityConfig{Users: []string{"Jane Doe"}}, in); strings.Contains(strings.ToLower(got), "janedo~") {
			t.Errorf("%s -> %s, the short name stays", in, got)
		}
	}
}

// An account named "done" leaves the SSE stream's end as it is.
func TestIdentity_AnAccountNamedDoneKeepsTheStreamsEnd(t *testing.T) {
	idn := identityFor(t, nil, IdentityConfig{Users: []string{"done"}})
	sse := "event: message\ndata: {\"t\":\"done\"}\n\ndata: [DONE]\n\n"
	got := string(idn.applyBody([]byte(sse), map[string]int{}))
	if !strings.Contains(got, "data: [DONE]\n") {
		t.Errorf("the stream's end is gone: %q", got)
	}
	if strings.Contains(got, `"t":"done"`) {
		t.Errorf("the account stays: %q", got)
	}
}

// A local host name of 8 or more characters is replaced inside a longer word, as a user name is;
// a shorter one only as a whole word.
func TestIdentity_ALongHostNameInsideAWord(t *testing.T) {
	in := `{"t":"prefixDESKTOP-K4F2TKRPsuffix"}`
	if got := applyOne(t, IdentityConfig{Users: []string{"alicej"}, Hosts: []string{"DESKTOP-K4F2TKRP"}}, in); strings.Contains(got, "K4F2TKRP") {
		t.Errorf("%s -> %s, the host stays", in, got)
	}
	in = `{"t":"the boxes ship"}`
	if got := applyOne(t, IdentityConfig{Users: []string{"alicej"}, Hosts: []string{"box"}}, in); got != in {
		t.Errorf("%s -> %s, want it kept", in, got)
	}
}

// An account named as an internal domain's label does not take the domain out of a host first.
func TestIdentity_AnAccountNamedAsTheDomainLeavesTheHost(t *testing.T) {
	in := `{"t":"ssh lab.corp.example"}`
	got := applyOne(t, IdentityConfig{Users: []string{"corp"}, HostSuffixes: []string{"corp.example"}}, in)
	if strings.Contains(got, "lab") {
		t.Errorf("%s -> %s, the host's name stays", in, got)
	}
}

// An account name beyond ASCII is matched in any case.
func TestIdentity_ANonASCIIAccountInAnyCase(t *testing.T) {
	for _, in := range []string{`{"t":"by éLODIE here"}`, `{"t":"by ÉLODIE here"}`, `{"t":"by élodie here"}`} {
		if got := applyOne(t, IdentityConfig{Users: []string{"Élodie"}}, in); strings.Contains(strings.ToLower(got), "lodie") {
			t.Errorf("%s -> %s, the account stays", in, got)
		}
	}
	in := `{"t":"by Élodies here"}`
	if got := applyOne(t, IdentityConfig{Users: []string{"Élodie"}}, in); got != in {
		t.Errorf("%s -> %s, want it kept (a longer word)", in, got)
	}
}
