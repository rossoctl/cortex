package contentexport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// THE LABELS. A line is labelled when its call went to a host outside the approved gateways, or
// its content holds a confidentiality marking or a client's name; when an import wrote it (a
// transcript read from disk, not traffic Cortex saw: imported); or when its session is longer
// than the export reads, so its oldest calls are not in the export (truncated). A label says which
// check matched and never what it matched, and nothing is left out because of one: whoever builds
// a dataset from the export decides what a label means. A session is labelled when any of its
// lines is (Stats.LabelledSessions).
//
// Three lists, in the Cortex directory beside the redact lists and read at each export, one entry
// per line, "#" to the line's end a comment, in the same encodings (namelists.go):
//   - export-gateways.txt: the approved gateways' hosts ("gateway.example.com", or a domain whose
//     every host is approved). With no entry the check is off: no line is labelled for its
//     host, and Stats.GatewayCheck is false;
//   - export-markers.txt: confidentiality markings, as phrases ("Example Confidential");
//   - export-clients.txt: client and customer names.
//
// As with the redact lists, no environment variable adds to them: Cortex reads them, not the
// export command.
//
// No list has a default: which gateways are approved and which markings matter is the
// deployment's choice, not this code's.
//
// THE CHECKS READ THE CONTENT AS RECORDED, before any redaction, so a name that the terms list
// also redacts still labels its line; and a raw export is labelled as a redacted one is.
//
// A phrase matches in any case, with its words separated by any run of white space, including a
// line break written as a JSON escape ("Example\nConfidential"), and only as whole words.

// The lists' file names in the Cortex directory.
const (
	gatewaysFile = "export-gateways.txt"
	markersFile  = "export-markers.txt"
	clientsFile  = "export-clients.txt"
)

// The labels a line can carry, in cortex.labels.
const (
	LabelOutsideGateway = "outside-gateway"
	LabelMarker         = "confidential-marker"
	LabelClient         = "client-name"
	LabelImported       = "imported"
	LabelTruncated      = "truncated"
)

// LabelConfig adds entries to the label lists, beside the files'.
type LabelConfig struct {
	Gateways, Markers, Clients []string
}

// labeler holds one export's label checks.
type labeler struct {
	gateways         []string // the approved hosts and domains; nil turns the gateway check off
	markers, clients *phraseMatcher
}

// newLabeler reads the label lists from dir (none when dir is "") and adds c's. A list that
// exists but cannot be read is an error: the export stops rather than go out unlabelled.
func newLabeler(dir string, c LabelConfig) (*labeler, error) {
	read := func(file string) ([]string, error) {
		if dir == "" {
			return nil, nil
		}
		return listed(filepath.Join(dir, file))
	}
	gws, err := read(gatewaysFile)
	if err != nil {
		return nil, err
	}
	markers, err := read(markersFile)
	if err != nil {
		return nil, err
	}
	clients, err := read(clientsFile)
	if err != nil {
		return nil, err
	}
	l := &labeler{}
	for _, g := range append(slices.Clone(c.Gateways), gws...) {
		e := hostEntry(g)
		if ip := net.ParseIP(strings.Trim(strings.TrimSpace(g), "[]")); ip != nil {
			e = ip.String() // an address is matched whole, never as a suffix (gatewayEntry)
		}
		// A single label ("com", "*.com") would approve every host under a top-level domain.
		if e == "" || !strings.Contains(e, ".") && !strings.Contains(e, ":") {
			slog.Warn(fmt.Sprintf("contentexport: export-gateways entry %q is not a host name with a dot; it is ignored", g))
			continue
		}
		l.gateways = append(l.gateways, e)
	}
	l.markers = newPhraseMatcher(append(slices.Clone(c.Markers), markers...), "export-markers")
	l.clients = newPhraseMatcher(append(slices.Clone(c.Clients), clients...), "export-clients")
	return l, nil
}

// listDir is the directory the lists are read from: c.ListDir, else ~/.cortex, else "" (none).
func listDir(c IdentityConfig) string {
	if c.ListDir != "" {
		return c.ListDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		slog.Warn("contentexport: no home folder, so the export lists are not read", "err", err)
		return ""
	}
	return filepath.Join(home, ".cortex")
}

// gatewayChecked reports whether the gateway check is on.
func (l *labeler) gatewayChecked() bool { return l != nil && len(l.gateways) > 0 }

// gateway checks the host a call went to. approved is the gateways-list entry the host matched
// (the entry, not the host: a host under a listed domain can name a project, and the redacted
// export must not carry it), and "" otherwise; outside is true when the check is on and the host
// is not approved. A call with no recorded host is outside: nothing shows it went to a gateway.
// An address entry matches that address only; a name entry matches itself and the hosts under it.
func (l *labeler) gateway(host string) (approved string, outside bool) {
	if !l.gatewayChecked() {
		return "", false
	}
	h := normalHost(host)
	if h == "" {
		return "", true
	}
	if ip := net.ParseIP(h); ip != nil {
		h = ip.String()
	}
	for _, e := range l.gateways {
		if h == e || net.ParseIP(e) == nil && net.ParseIP(h) == nil && strings.HasSuffix(h, "."+e) {
			return e, false
		}
	}
	return "", true
}

// normalHost is a host[:port] as a bare lower-case host: no port, no brackets, no trailing dot.
func normalHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.Trim(host, "[]"), ".")
}

// content adds to labels the labels body's content earns. Its JSON values are also checked
// decoded (decodedText). stream says body is an SSE stream: its text is also checked as the
// stream's deltas joined (streamTexts), since a model sends a phrase's words, and parts of a word,
// in separate events.
func (l *labeler) content(body []byte, stream bool, labels map[string]bool) {
	if l == nil || len(body) == 0 {
		return
	}
	if l.markers == nil && l.clients == nil {
		return
	}
	// The body as written, its JSON values decoded (so an escaped character is matched as the
	// character), and for a stream its deltas joined.
	texts := []string{foldText(string(body))}
	if d := decodedText(body, stream); d != "" {
		texts = append(texts, foldText(d))
	}
	if stream {
		joined := streamTexts(body)
		texts = append(texts, foldText(strings.Join(joined, textSep)))
		// A tool call's arguments, joined, are JSON: decoded too.
		for _, s := range joined {
			if d := decodedText([]byte(s), false); d != "" {
				texts = append(texts, foldText(d))
			}
		}
	}
	for _, s := range texts {
		if !labels[LabelMarker] && l.markers.has(s) {
			labels[LabelMarker] = true
		}
		if !labels[LabelClient] && l.clients.has(s) {
			labels[LabelClient] = true
		}
	}
}

// deltaKeys are the keys whose string values are a stream's text: text and thinking deltas, tool
// input (Anthropic's partial_json, OpenAI's arguments), and OpenAI's content, refusal and
// reasoning.
var deltaKeys = map[string]bool{"text": true, "thinking": true, "partial_json": true, "arguments": true,
	"content": true, "refusal": true, "reasoning": true, "reasoning_content": true, "delta": true}

// streamIndexKeys are the fields that say which of a response's streams an event belongs to: a
// content block (Anthropic's index), a choice and a tool call (OpenAI's index, at each level),
// and an output item and its part (the Responses API's).
var streamIndexKeys = []string{"index", "output_index", "content_index", "item_id"}

// textSep stands between texts that must not be read as one: it is no phrase separator
// (phraseSep) and no word character, so a phrase never spans it and a word ends at it.
const textSep = "\x00"

// streamTexts is an SSE stream's text: the string values under deltaKeys of every data: event,
// joined in order with nothing between them, so a phrase sent across deltas reads whole. Each of
// the response's streams is joined on its own, by the streamIndexKeys on the way to a value and
// the value's key: choice 1's deltas between choice 0's, or a tool call's beside a text, are no
// part of its words. One string per stream, in the order each began. A byte-order mark before the
// first event is skipped.
func streamTexts(body []byte) []string {
	streams := map[string]*strings.Builder{}
	var order []string
	var walk func(v any, at string)
	walk = func(v any, at string) {
		switch t := v.(type) {
		case map[string]any:
			for _, k := range streamIndexKeys {
				if x, ok := t[k]; ok {
					at += fmt.Sprintf("/%s=%v", k, x)
				}
			}
			for _, k := range slices.Sorted(maps.Keys(t)) {
				if s, ok := t[k].(string); ok && deltaKeys[k] {
					key := at + "/" + k
					b := streams[key]
					if b == nil {
						b = &strings.Builder{}
						streams[key] = b
						order = append(order, key)
					}
					b.WriteString(s)
				} else {
					walk(t[k], at)
				}
			}
		case []any:
			for _, e := range t {
				walk(e, at)
			}
		}
	}
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	for _, line := range bytes.Split(body, []byte("\n")) {
		data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:"))
		if !ok {
			continue
		}
		var v any
		if json.Unmarshal(bytes.TrimSpace(data), &v) == nil {
			walk(v, "")
		}
	}
	out := make([]string, len(order))
	for i, k := range order {
		out[i] = streams[k].String()
	}
	return out
}

// decodedText is body's JSON string values, decoded, with textSep between them: an escape in the
// body as written (Confi\u200bdential, Zo\u00cb, AT\u0026T) is its character here, so folding
// and case see it. A string value that is itself JSON (a tool's arguments or result) is decoded
// too. For a stream, every data: event's values; "" when body holds no JSON.
func decodedText(body []byte, stream bool) string {
	var out []string
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		switch t := v.(type) {
		case string:
			if s := strings.TrimSpace(t); depth < 4 && (strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[")) {
				var inner any
				if json.Unmarshal([]byte(s), &inner) == nil {
					walk(inner, depth+1)
					return
				}
			}
			out = append(out, t)
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(t)) {
				out = append(out, k)
				walk(t[k], depth)
			}
		case []any:
			for _, e := range t {
				walk(e, depth)
			}
		}
	}
	read := func(b []byte) {
		var v any
		if json.Unmarshal(bytes.TrimSpace(b), &v) == nil {
			walk(v, 0)
		}
	}
	if !stream {
		read(body)
	} else {
		for _, line := range bytes.Split(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")), []byte("\n")) {
			if data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:")); ok {
				read(data)
			}
		}
	}
	return strings.Join(out, textSep)
}

// foldText is s as the phrases are matched against it: compatibility-folded (NFKC: a ligature as
// its letters, a full-width letter as the letter) with format characters (a zero-width space, a
// soft hyphen) removed. ASCII text is returned as it is.
func foldText(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, norm.NFKC.String(s))
}

// phraseSep is what may stand between a phrase's words: any white space or Unicode space, a
// hyphen and light markup ("**", "_", a short HTML tag, &nbsp;), and a line break, tab or Unicode
// space written as a JSON escape, once or more deeply escaped.
const phraseSep = `(?:[\s\p{Z}\v\f]|[-*_~]|\\+[nrtvf]|\\+u(?:00[aA]0|00[aA][dD]|20[0-2][0-9a-fA-F]|202[fF]|205[fF]|3000|[fF][eE][fF][fF])|&nbsp;|&#160;|<[a-zA-Z/][^<>]{0,30}>)+`

// phraseMatcher finds whole phrases: in any case, and those under 3 characters (a client named
// "HP" or "3M") only as written, since in any case they are ordinary text.
type phraseMatcher struct {
	anyCase, cased *regexp.Regexp
	// The same, anchored at both ends: is a shorter span at a match's start a phrase too?
	anyCaseWhole, casedWhole *regexp.Regexp
}

// newPhraseMatcher builds the matcher for phrases, or nil when there are none. A phrase of one
// character is left out with a warning that does not name it: the list may be confidential.
func newPhraseMatcher(phrases []string, list string) *phraseMatcher {
	seen := map[string]bool{}
	var anyCase, cased []string
	for _, p := range phrases {
		words := strings.Fields(norm.NFKC.String(p))
		n := utf8.RuneCountInString(strings.Join(words, " "))
		if n < 2 {
			slog.Warn(fmt.Sprintf("contentexport: an %s entry is a single character; it is ignored", list))
			continue
		}
		groups := make([]string, len(words))
		for i, w := range words {
			groups[i] = wordForms(w)
		}
		alt := strings.Join(groups, phraseSep)
		if seen[alt] {
			continue
		}
		seen[alt] = true
		if n < 3 {
			cased = append(cased, alt)
		} else {
			anyCase = append(anyCase, alt)
		}
	}
	m := &phraseMatcher{anyCase: alternationOf(anyCase, "(?i)"), cased: alternationOf(cased, "")}
	if m.anyCase == nil && m.cased == nil {
		return nil
	}
	anchored := func(re *regexp.Regexp) *regexp.Regexp {
		if re == nil {
			return nil
		}
		return regexp.MustCompile(`^(?:` + re.String() + `)$`)
	}
	m.anyCaseWhole, m.casedWhole = anchored(m.anyCase), anchored(m.cased)
	return m
}

func alternationOf(alts []string, flags string) *regexp.Regexp {
	if len(alts) == 0 {
		return nil
	}
	sort.Strings(alts)
	re := regexp.MustCompile(flags + `(?:` + strings.Join(alts, "|") + `)`)
	re.Longest()
	return re
}

// wordForms is a pattern for one word of a phrase: composed and decomposed, with its non-ASCII
// letters written as JSON escapes, and with "&", "<" and ">" written as Go's JSON writes them
// (htmlEscaped), once or more deeply escaped.
func wordForms(w string) string {
	seen := map[string]bool{}
	var forms []string
	add := func(f string) {
		q := strings.ReplaceAll(regexp.QuoteMeta(f), `\\u`, `\\+u`)
		if !seen[q] {
			seen[q] = true
			forms = append(forms, q)
		}
	}
	for _, f := range markForms(w) {
		add(f)
		if lower, upper := jsonEscaped(f); lower != f {
			add(lower)
			add(upper)
		}
		if lower, upper := htmlEscaped(f); lower != f {
			add(lower)
			add(upper)
		}
	}
	sort.Strings(forms)
	return "(?:" + strings.Join(forms, "|") + ")"
}

// has reports whether s holds one of the phrases as whole words.
func (m *phraseMatcher) has(s string) bool {
	if m == nil {
		return false
	}
	return wholeMatch(m.anyCase, m.anyCaseWhole, s) || wholeMatch(m.cased, m.casedWhole, s)
}

// wholeMatch reports whether re matches s somewhere as whole words. The longest match at a start
// that does not end at a word's end may hold a shorter phrase that does ("Acme Incorporated" with
// "Acme" and "Acme Inc" listed): whole, re anchored at both ends, says which spans are phrases.
func wholeMatch(re, whole *regexp.Regexp, s string) bool {
	if re == nil {
		return false
	}
	for off := 0; off < len(s); {
		loc := re.FindStringIndex(s[off:])
		if loc == nil {
			return false
		}
		i, j := off+loc[0], off+loc[1]
		for k := j; k > i; k-- {
			if (k == len(s) || utf8.RuneStart(s[k])) && (k == j || whole.MatchString(s[i:k])) &&
				nameBoundaryBefore(s, i, s[i:k]) && nameBoundaryAfter(s, k) {
				return true
			}
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		off = i + size
	}
	return false
}

// sortedLabels is a label set as cortex.labels writes it, or nil when it is empty.
func sortedLabels(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
