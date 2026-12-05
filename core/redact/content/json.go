package content

import (
	"encoding/base64"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// THE JSON LAYER (#1921, part A1b). A body that is JSON is not decoded and re-encoded: a Go map
// loses the key order, and Marshal re-escapes "<", ">" and "&", rewrites numbers and drops the
// whitespace. Instead a scanner walks the raw bytes and finds each string literal. Each string
// value is decoded on its own and given to Find, with the key it is the value of as context;
// only a string with a secret in it is encoded again. Every other byte (whitespace, numbers, key
// order, the strings left as they were, with their own escapes) is copied as it is. So an
// unchanged body comes back byte for byte, and a changed one differs only inside the strings
// that held a secret.
//
//   - Keys are not redacted: the secret rules run on values only. A number under a secret name
//     ("password": 12345678) is checked as text would be, and becomes a string when redacted.
//   - JSON in JSON (tool arguments and tool results hold JSON in a string): a decoded string
//     that is itself a JSON object or array is scanned the same way, up to maxJSONDepth, with
//     the string's key for its top-level values, and the outer string is encoded again when the
//     inner document changed.
//   - An array of short strings and nothing else is also read as one command line, its elements
//     joined by spaces (array): an argv splits a flag ("-p", "--password") from its value. Bytes,
//     which reads the raw body, still sees them apart.
//   - A "value" string whose object names it in a sibling ({"name":"DB_PASSWORD","value":...}, a
//     Kubernetes env entry or a HAR header; {"type":"password",...}; AWS's "Key"/"Value") takes
//     each such name in turn as its key (pairKeys), when the name is short (4 words, 64 bytes). A number
//     "value" is still read under "value" alone.
//   - Images, audio and documents are not read. A string is skipped when it sits where binary
//     data does (skipBinary, a binary data URI) or is 64 KiB or more, AND it is all base64 of a
//     known binary format (isBinaryBase64): where a string sits never skips text. The skips are
//     counted, so an export can say what was not looked at. A secret inside an attached PDF or a
//     screenshot is not found.
//   - A body that is not valid JSON (an HTML error page, text, a truncated body) is redacted as
//     text, as Bytes does.

// maxJSONDepth is how many levels of JSON in a JSON string are scanned as JSON. A deeper one is
// redacted as text.
const maxJSONDepth = 4

// minBinaryGuard is the length from which a string that is all base64 of a known binary format
// (an image, audio, a PDF) is skipped wherever it sits.
const minBinaryGuard = 64 << 10

// JSONStats is what JSON found: the redactions by category, the binary strings it skipped
// unread (a count and their bytes), and whether the body was not JSON and was redacted as text.
type JSONStats struct {
	Redacted                          Stats
	SkippedBinary, SkippedBinaryBytes int
	Text                              bool
}

// JSON returns the JSON document b with every secret in its string values replaced, and what
// was replaced and skipped. When nothing changed it returns b itself. A body that is not valid
// JSON is redacted as text (Bytes).
func (r *Redactor) JSON(b []byte) ([]byte, JSONStats) {
	st := JSONStats{Redacted: Stats{}}
	if !json.Valid(b) {
		out, s := r.Bytes(b)
		st.Redacted, st.Text = s, true
		return out, st
	}
	j := jsonScan{r: r, st: &st}
	out, changed := j.document(string(b), 0, nil)
	if !changed {
		return b, st
	}
	return []byte(out), st
}

// MapJSONStrings returns the JSON document b with each string value replaced by what fn returns
// for it, walked as JSON does: fn gets the value decoded, and the key it is the value of; JSON in
// a JSON string is walked too, up to maxJSONDepth; binary strings are skipped unread; numbers are
// left as they are. Object keys go through fn too, with "" for their key (a key names a path or
// a module as often as a value does: ~/.claude.json's projects, a lock file's packages); the key
// a value gets is always the key as written, before fn. Keys stay unique (mapKey). Only a
// changed string is encoded again, so an unchanged body comes back byte for byte. ok is false,
// and b is returned as it is, when b is not valid JSON.
//
// It lets rules that are not secret rules (an export's identity rules) read each value as the
// text it is, rather than through one or more levels of JSON escaping.
func MapJSONStrings(b []byte, fn func(text, key string) string) (out []byte, ok bool) {
	if !json.Valid(b) {
		return b, false
	}
	j := jsonScan{st: &JSONStats{Redacted: Stats{}}, mapFn: fn}
	doc, changed := j.document(string(b), 0, nil)
	if !changed {
		return b, true
	}
	return []byte(doc), true
}

// jsonScan holds what one JSON call shares across the documents it scans (JSON in JSON).
type jsonScan struct {
	r  *Redactor
	st *JSONStats
	// mapFn, when set, replaces the secret rules: each decoded string value is replaced by what
	// it returns (MapJSONStrings), and numbers are not looked at.
	mapFn func(text, key string) string
	// keys caches what each key means for its values. A body repeats a few keys ("role",
	// "content", "type") thousands of times, and the name rule is not free.
	keys map[string]keyInfo
}

// keyInfo is what a key means for its values: whether Find uses it as context (a secret or
// cookie name), and the shortest number under it that can be a secret (0: none can).
type keyInfo struct {
	named  bool
	minNum int
}

// key returns what key means for its values.
func (j *jsonScan) key(key string) keyInfo {
	if key == "" {
		return keyInfo{}
	}
	k, ok := j.keys[key]
	if !ok {
		switch t := nameTier(key); {
		case isCookieName(key):
			k = keyInfo{named: true}
		case t == tierPassword:
			k = keyInfo{named: true, minNum: 6}
		case t != tierNone:
			k = keyInfo{named: true, minNum: 16}
		case namedKey(key):
			// A session cookie, a seed phrase or a TOTP seed: a number of 4 digits or more under
			// one reaches namedSecret's value check, which decides.
			k = keyInfo{named: true, minNum: 4}
		}
		if j.keys == nil {
			j.keys = map[string]keyInfo{}
		}
		if len(j.keys) < 4096 { // a body with endless distinct keys is not cached whole
			j.keys[key] = k
		}
	}
	return k
}

// context is the Context for a value under key: the key, when it is one Find uses, else none,
// which Find treats the same.
func (j *jsonScan) context(key string) Context {
	if !j.key(key).named {
		return Context{}
	}
	return Context{Key: key}
}

// replacement is a string literal of a document, doc[start:end] (quotes included), to be
// replaced by text (an encoded string, quotes included).
type replacement struct {
	start, end int
	text       string
}

// container is an object or array the scanner is inside.
type container struct {
	obj bool
	// key is the object key this container is the value of. An array's elements take it as
	// theirs: in "tokens": ["...", "..."] each value is a token.
	key string
	// keys are an array's keys when it takes a document's outer keys (literal.keys).
	keys []string
	// typ is the object's "type" value, when it is a short string.
	typ string
	// deferred are the string values whose skip depends on typ, which may come after them:
	// they are looked at when the object closes.
	deferred []literal
	// strs are an array's string elements, read when it closes (argv); mixed is set when the
	// array also holds something else.
	strs  []literal
	mixed bool
	// labels are the object's short "name", "key" and "type" string values, and values its
	// "value" strings, read when it closes with each label that names a secret as their key in
	// turn (pairKeys).
	labels []string
	values []literal
	// names are the object's keys as written out, in MapJSONStrings, each with whether it is a
	// key mapKey changed: they stay unique.
	names map[string]bool
	// next is, for each base a changed key collided on, the counter to try next.
	next map[string]int
}

// pairLabels are the keys whose value names a sibling "value": {"name":"DB_PASSWORD","value":...}
// (a Kubernetes env entry, a HAR or Postman header), {"type":"password","value":...} (Keycloak's
// credentials).
// AWS writes its tags capitalized: {"Key":"DB_PASSWORD","Value":...}.
var pairLabels = map[string]bool{"name": true, "key": true, "type": true, "Name": true, "Key": true, "Type": true}

// pairValues are the keys of the value a label names.
var pairValues = map[string]bool{"value": true, "Value": true}

// isPairLabel reports whether s is short enough to be a name: at most 64 bytes and 4 words.
// Prose under "name" ("How to reset your password") names no secret.
func isPairLabel(s string) bool {
	return len(s) <= 64 && len(strings.Fields(s)) <= 4
}

// pairKeys are the labels that name a secret, the one whose rule takes the most first, whatever
// the labels' order: a cookie's name (its value is a list of pairs), then a password's (the widest
// rule), then another secret word's (token, key), then one only namedSecret checks (a seed
// phrase, a TOTP seed). Of equal ones, the first. A value is read under each in turn until one
// finds a secret in it: a single cookie's value is one bare value, not pairs, and its sibling
// names it ({"name":"auth_token","type":"cookie","value":...}), and a seed phrase under a "token"
// sibling still gets the seed-phrase check. So the result does not depend on the labels' order.
//
// Only the first label of each kind is kept. A kind is everything a value's reading branches on:
// a cookie's rule (it does not look at the name), or the tier, with namedSecret's check for the
// name (namedSecretKind) and whether it names an application's own secret (ownedSecretName), which
// keyedValue falls back to when the tier's own check fails. So "token" and "secret_recovery_phrase"
// are two kinds, and two labels of one kind read a value the same way. Duplicate keys are valid
// JSON, so without this an object of n labels and n values would cost n×n (from the bot review).
// A scalar value is read at most 33 times: the cookie's kind, and 4 tiers × 4 checks × 2. A value
// that is a JSON document is parsed once, with every key: only its values that take the outer key
// (its top-level scalars and array elements) try each, so nesting adds to the cost, never
// multiplies it.
func (j *jsonScan) pairKeys(labels []string) []string {
	type ranked struct {
		label string
		rank  int
	}
	var out []ranked
	seen := map[int]bool{}
	for _, l := range labels {
		if !j.key(l).named {
			continue
		}
		r, kind := 0, 0
		switch t := nameTier(l); {
		case isCookieName(l):
			r, kind = 3, -1 // one kind: a cookie's rule does not look at the name
		default:
			switch t {
			case tierPassword:
				r = 2
			case tierSecret, tierKey:
				r = 1
			}
			kind = int(t)*8 + namedSecretKind(l)*2
			if ownedSecretName(l) {
				kind++
			}
		}
		if seen[kind] {
			continue
		}
		seen[kind] = true
		out = append(out, ranked{l, r})
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].rank > out[b].rank })
	keys := make([]string, len(out))
	for i, r := range out {
		keys[i] = r.label
	}
	return keys
}

// literal is a string value in a document: doc[start:end], quotes included, and its key. keys,
// when set, are the keys it is read under in turn, until one redacts it (a sibling label's
// candidates, or the outer keys of the document it sits in); key is then the first.
type literal struct {
	start, end int
	key        string
	keys       []string
}

// keysOf returns the keys l is read under.
func (l literal) keysOf() []string {
	if len(l.keys) > 0 {
		return l.keys
	}
	return []string{l.key}
}

// document scans one valid JSON document and returns it with its secrets replaced, and whether
// anything changed. outerKeys are the keys the document sits under, for JSON in a JSON string
// ({"password":"[\"...\"]"}): its top-level values take them, as an array's elements take
// theirs. More than one when a sibling label names the value: each is tried in turn.
func (j *jsonScan) document(doc string, depth int, outerKeys []string) (string, bool) {
	repl := j.replacements(doc, depth, outerKeys)
	if len(repl) == 0 {
		return doc, false
	}
	var b strings.Builder
	b.Grow(len(doc))
	last := 0
	for _, r := range repl {
		b.WriteString(doc[last:r.start])
		b.WriteString(r.text)
		last = r.end
	}
	b.WriteString(doc[last:])
	return b.String(), true
}

// replacements scans one valid JSON document and returns what document replaces in it, sorted by
// start and not overlapping: each a string literal (or a number) and its encoded replacement.
// The SSE layer maps them back onto the deltas a streamed tool call's JSON came in.
func (j *jsonScan) replacements(doc string, depth int, outerKeys []string) []replacement {
	var (
		repl      []replacement
		stack     []*container
		key       string // the key of the value that comes next, in an object
		expectKey bool
	)
	// valueKeys returns the keys the value that comes next is read under: none but valueKey's
	// in an object, the outer keys at the top level and in the arrays that take them.
	valueKeys := func() []string {
		if len(stack) == 0 {
			return outerKeys
		}
		if top := stack[len(stack)-1]; !top.obj {
			return top.keys
		}
		return nil
	}
	valueKey := func() string {
		if len(stack) == 0 {
			if len(outerKeys) == 0 {
				return ""
			}
			return outerKeys[0]
		}
		if top := stack[len(stack)-1]; top.obj {
			return key
		}
		return stack[len(stack)-1].key
	}
	for i := 0; i < len(doc); {
		switch c := doc[i]; c {
		case ' ', '\t', '\n', '\r', ':':
			i++
		case ',':
			if len(stack) > 0 && stack[len(stack)-1].obj {
				expectKey = true
			}
			i++
		case '{', '[':
			if len(stack) > 0 {
				stack[len(stack)-1].mixed = true
			}
			stack = append(stack, &container{obj: c == '{', key: valueKey(), keys: valueKeys()})
			expectKey = c == '{'
			i++
		case '}', ']':
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, l := range top.deferred {
				if top.typ == "base64" && isBinaryBase64(doc[l.start+1:l.end-1]) {
					j.skipped(l.end - l.start - 2)
					continue
				}
				repl = j.value(doc, l, depth, repl)
			}
			if !top.obj {
				repl = j.array(doc, top, depth, repl)
			}
			if len(top.values) > 0 {
				keys := j.pairKeys(top.labels)
				for _, l := range top.values {
					if len(keys) > 0 {
						l.key, l.keys = keys[0], keys // the names its siblings give it
					}
					repl = j.value(doc, l, depth, repl)
				}
			}
			expectKey = false
			i++
		case '"':
			end := stringEnd(doc, i)
			if expectKey {
				key = decodeJSONString(doc[i+1 : end-1])
				if j.mapFn != nil && len(stack) > 0 {
					repl = j.mapKey(i, end, key, stack[len(stack)-1], repl)
				}
				expectKey = false
				i = end
				continue
			}
			l := literal{start: i, end: end, key: valueKey(), keys: valueKeys()}
			i = end
			if len(stack) == 0 {
				repl = j.value(doc, l, depth, repl)
				continue
			}
			top := stack[len(stack)-1]
			if !top.obj {
				top.strs = append(top.strs, l)
				continue
			}
			if l.key == "type" && l.end-l.start < 64 {
				top.typ = decodeJSONString(doc[l.start+1 : l.end-1])
			}
			if pairLabels[l.key] && l.end-l.start < 130 {
				if s := decodeJSONString(doc[l.start+1 : l.end-1]); isPairLabel(s) {
					top.labels = append(top.labels, s)
				}
			}
			if pairValues[l.key] {
				top.values = append(top.values, l)
				continue
			}
			switch skipBinary(top, l.key) {
			case skipNow:
				if isBinaryBase64(doc[l.start+1 : l.end-1]) {
					j.skipped(l.end - l.start - 2)
				} else {
					repl = j.value(doc, l, depth, repl)
				}
			case skipIfBase64:
				top.deferred = append(top.deferred, l)
			default:
				repl = j.value(doc, l, depth, repl)
			}
		default: // a number, true, false or null
			start := i
			for i < len(doc) && strings.IndexByte(",}] \t\n\r", doc[i]) < 0 {
				i++
			}
			if len(stack) > 0 {
				stack[len(stack)-1].mixed = true
			}
			if c == '-' || c >= '0' && c <= '9' {
				// A number under a secret-named key ("password": 12345678) is checked as text would
				// be. A redacted one becomes a string: the marker is not a number.
				keys := valueKeys()
				if len(keys) == 0 {
					keys = []string{valueKey()}
				}
				repl = j.number(doc[start:i], start, keys, repl)
			}
		}
	}
	sort.Slice(repl, func(a, b int) bool { return repl[a].start < repl[b].start })
	return repl
}

// mapKey maps one object key, doc[start:end], through mapFn (MapJSONStrings), adding its
// replacement to repl when it changed. The object's keys stay unique: a changed key that meets a
// key already there (two paths that map to one pseudonym) takes a counter, "name#2". A key the
// body itself repeats, unchanged, is left as it was.
func (j *jsonScan) mapKey(start, end int, name string, top *container, repl []replacement) []replacement {
	out := j.mapFn(name, "")
	if top.names == nil {
		top.names = map[string]bool{}
	}
	if changedBefore, seen := top.names[out]; seen && (out != name || changedBefore) {
		// The counter goes on from where this base's last one stopped: thousands of keys that map
		// to one marker ("[REDACTED:email]") would otherwise each count up from 2, quadratic.
		base := out
		if top.next == nil {
			top.next = map[string]int{}
		}
		n := max(top.next[base], 2)
		for out = base + "#" + strconv.Itoa(n); hasKey(top.names, out); out = base + "#" + strconv.Itoa(n) {
			n++
		}
		top.next[base] = n + 1
	}
	top.names[out] = top.names[out] || out != name
	if out != name {
		repl = append(repl, replacement{start, end, encodeJSONString(out)})
	}
	return repl
}

func hasKey(m map[string]bool, k string) bool { _, ok := m[k]; return ok }

func (j *jsonScan) skipped(n int) {
	j.st.SkippedBinary++
	j.st.SkippedBinaryBytes += n
}

// value redacts one string value, adding its replacement to repl when it changed. A scalar is
// read under each of its keys in turn until one's rule redacts it (findUnder). A JSON document is parsed once, with
// all of them as its outer keys (from the review: read under the first only, an array in a string
// lost the sibling labels' other kinds).
func (j *jsonScan) value(doc string, l literal, depth int, repl []replacement) []replacement {
	raw := doc[l.start+1 : l.end-1]
	if isBinaryDataURI(raw) || len(raw) >= minBinaryGuard && isBinaryBase64(raw) {
		j.skipped(len(raw))
		return repl
	}
	text := decodeJSONString(raw)
	if depth < maxJSONDepth && looksLikeJSONContainer(text) && json.Valid([]byte(text)) {
		inner, changed := j.document(text, depth+1, l.keysOf())
		if changed {
			repl = append(repl, replacement{l.start, l.end, encodeJSONString(inner)})
		}
		return repl
	}
	if j.mapFn != nil {
		if out := j.mapFn(text, l.key); out != text {
			repl = append(repl, replacement{l.start, l.end, encodeJSONString(out)})
		}
		return repl
	}
	edits := j.findUnder(text, j.contexts(l.keysOf()))
	if len(edits) == 0 {
		return repl
	}
	for _, e := range edits {
		j.st.Redacted[e.Cat]++
	}
	return append(repl, replacement{l.start, l.end, encodeJSONString(Apply(text, edits))})
}

// array redacts the string elements of an array that has closed. Each is a value of its own, as
// everywhere. An array of short strings and nothing else is ALSO read as one command line, its
// elements joined by spaces: an argv (["mysql","-u","root","-p","S3cret"], ["--password","x"])
// splits a flag from its value, and only the joined line pairs them. An edit there that lies in
// one element is mapped back to it and merged with the element's own. One that crosses from an
// element into the next is dropped: an argv element is a whole argument, so a quote one opens
// and the next closes (["mysql -p'abcd", "efgh'"]) is no quoted password.
func (j *jsonScan) array(doc string, top *container, depth int, repl []replacement) []replacement {
	if j.mapFn != nil {
		return j.mapArray(doc, top, depth, repl)
	}
	texts := argvTexts(doc, top)
	if texts == nil {
		for _, l := range top.strs {
			repl = j.value(doc, l, depth, repl)
		}
		return repl
	}
	// An element with whitespace in it is one argument, so it is quoted on the line as a shell
	// shows it, after an attached flag (argvQuote): "--password 'Tr0ub4dor 3xyz!'", "-p'a b'".
	// The text rules then take it whole.
	var line strings.Builder
	segs := make([]argvSeg, len(texts))
	for i, t := range texts {
		if i > 0 {
			line.WriteByte(' ')
		}
		pre, q := argvQuote(t)
		segs[i] = argvSeg{start: line.Len(), pre: pre, q: len(q)}
		line.WriteString(t[:pre])
		line.WriteString(q)
		if q != "" {
			// Inside the quote, the line writes what the quoted-value rules refuse as bytes they
			// take, one byte for one, so the quote closes where the argument ends and every
			// offset maps back as it is: the value's own `"` (both quote kinds) as "'", a "\" as
			// "_", a line break or tab as a space. The line is only read, never output.
			r := argvQuotedSingle
			if q == `"` {
				r = argvQuotedDouble
			}
			line.WriteString(r.Replace(t[pre:]))
		} else {
			line.WriteString(t[pre:])
		}
		line.WriteString(q)
		segs[i].end = line.Len()
	}
	// No key: the array's key, when it names a secret, already makes each element a candidate.
	joined := j.r.Find(line.String(), Context{})
	for i, l := range top.strs {
		edits := j.findUnder(texts[i], j.contexts(l.keysOf()))
		sg := segs[i]
		for _, e := range joined {
			// An edit may take the element's quotes with it: they are the line's, not its own.
			if e.Start >= sg.start && e.End <= sg.end {
				if s, t := sg.elem(e.Start, len(texts[i])), sg.elem(e.End, len(texts[i])); s < t {
					edits = append(edits, Edit{Start: s, End: t, Cat: e.Cat, Quote: e.Quote})
				}
			}
		}
		if len(edits) == 0 {
			continue
		}
		edits = merge(edits)
		for _, e := range edits {
			j.st.Redacted[e.Cat]++
		}
		repl = append(repl, replacement{l.start, l.end, encodeJSONString(Apply(texts[i], edits))})
	}
	return repl
}

// argvQuotedSingle and argvQuotedDouble map the bytes of an argv element quoted in "'" or `"`
// that the quoted-value rules refuse to bytes they take, each one byte for one. In `"` the
// element's own `"` becomes "'" (it holds both kinds); in "'" it has no "'" to close it.
var (
	argvQuotedSingle = strings.NewReplacer(`\`, "_", "\n", " ", "\r", " ", "\t", " ")
	argvQuotedDouble = strings.NewReplacer(`"`, "'", `\`, "_", "\n", " ", "\r", " ", "\t", " ")
)

// argvSeg is an element's place on the joined line: line[start:end], with a quote of q bytes
// before its text from pre on, and after it.
type argvSeg struct{ start, end, pre, q int }

// elem maps a line offset in the segment to an offset in the element's n bytes; the quotes map
// to the edge of the text they stand by.
func (sg argvSeg) elem(p, n int) int {
	k := p - sg.start
	if k > sg.pre {
		k = max(sg.pre, k-sg.q)
	}
	return min(max(k, 0), n)
}

// argvQuote says how an argv element is shown on the joined line: quoted from pre on, with q,
// when it holds whitespace. The quote goes after an attached flag, as a shell shows one:
// "-p" in "-pa b", "--password=" in "--password=a b". q is "'", or `"` when the text holds a
// "'" (array writes the text's own `"` as "'" when it holds both), or "" with no whitespace.
func argvQuote(t string) (pre int, q string) {
	if !strings.ContainsAny(t, " \t\n\r") {
		return 0, ""
	}
	if strings.HasPrefix(t, "-") {
		ws := strings.IndexAny(t, " \t\n\r")
		if eq := strings.IndexByte(t[:ws], '='); eq > 0 {
			pre = eq + 1
		} else if len(t) > 2 && t[1] != '-' && isAlnumByte(t[1]) {
			pre = 2
		}
	}
	if !strings.Contains(t, "'") {
		return pre, "'"
	}
	return pre, `"`
}

func isAlnumByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// Bounds on what is read as a command line: an argv has a few short words.
const (
	maxArgvElems = 256
	maxArgvElem  = 4 << 10
)

// mapArray is array for MapJSONStrings: each element is mapped through mapFn on its own, in
// value. A command line's rules need the whole line ("gh repo clone <owner>/<repo>"), so an argv
// is also mapped joined by spaces; where that still splits into one piece per element, a piece it
// changed replaces its element. An element with a blank in it (a --title) stands on that line as
// one word, its blanks as "_", and an empty one as two single quotes; those are mapped on their
// own only.
func (j *jsonScan) mapArray(doc string, top *container, depth int, repl []replacement) []replacement {
	var parts []string
	if texts := argvTexts(doc, top); texts != nil {
		words := make([]string, len(texts))
		own := make([]bool, len(texts)) // mapped on its own only
		for i, t := range texts {
			switch {
			case t == "":
				words[i], own[i] = "''", true
			case strings.IndexFunc(t, unicode.IsSpace) >= 0:
				words[i] = strings.Map(func(r rune) rune {
					if unicode.IsSpace(r) {
						return '_'
					}
					return r
				}, t)
				own[i] = true
			default:
				words[i] = t
			}
		}
		line := strings.Join(words, " ")
		if out := j.mapFn(line, top.key); out != line {
			if p := strings.Split(out, " "); len(p) == len(texts) {
				for i := range p {
					if own[i] || p[i] == words[i] {
						p[i] = "" // mapped on its own below
					}
				}
				parts = p
			}
		}
	}
	for i, l := range top.strs {
		if parts != nil && parts[i] != "" {
			repl = append(repl, replacement{l.start, l.end, encodeJSONString(parts[i])})
			continue
		}
		repl = j.value(doc, l, depth, repl)
	}
	return repl
}

// argvTexts returns the decoded elements of an array that reads as a command line: 2 to
// maxArgvElems strings (or one that is a flag), each shorter than maxArgvElem, none of them
// JSON, and nothing else in the array. Otherwise nil.
func argvTexts(doc string, top *container) []string {
	if top.mixed || len(top.strs) == 0 || len(top.strs) > maxArgvElems {
		return nil
	}
	if len(top.strs) == 1 && !strings.HasPrefix(doc[top.strs[0].start+1:], "-") {
		return nil // one element is a command line only as a flag: ["--password=a b"]
	}
	texts := make([]string, len(top.strs))
	for i, l := range top.strs {
		if l.end-l.start-2 >= maxArgvElem {
			return nil
		}
		if texts[i] = decodeJSONString(doc[l.start+1 : l.end-1]); looksLikeJSONContainer(texts[i]) {
			return nil
		}
	}
	return texts
}

// number redacts a number literal num at doc[start:] under key, when the key names a secret.
// A number shorter than any secret under that key can be ("prompt_token_ids": [31337, ...]:
// "token" is a secret name, but a 5-digit number under it is not one) is not looked at.
func (j *jsonScan) number(num string, start int, keys []string, repl []replacement) []replacement {
	if j.mapFn != nil {
		return repl
	}
	var ctxs []Context
	for _, key := range keys {
		if k := j.key(key); k.minNum > 0 && len(num) >= k.minNum {
			ctxs = append(ctxs, Context{Key: key})
		}
	}
	edits := j.findUnder(num, ctxs)
	if len(edits) == 0 {
		return repl
	}
	for _, e := range edits {
		j.st.Redacted[e.Cat]++
	}
	return append(repl, replacement{start, start + len(num), encodeJSONString(Apply(num, edits))})
}

// contexts returns the Contexts of a value read under keys.
func (j *jsonScan) contexts(keys []string) []Context {
	ctxs := make([]Context, len(keys))
	for i, k := range keys {
		ctxs[i] = j.context(k)
	}
	return ctxs
}

// findUnder returns the edits of text read under the first of ctxs whose key adds to what a
// read without a key finds, or under the first when none does. So a pattern hit that needs no
// key (a token pasted after a password) does not end the search before the label whose rule
// takes the rest (from the review: a cookie label first kept a password a password label beside
// it redacts). One more read than there are keys, and only when there is more than one.
func (j *jsonScan) findUnder(text string, ctxs []Context) []Edit {
	switch len(ctxs) {
	case 0:
		return nil
	case 1:
		return j.r.Find(text, ctxs[0])
	}
	bare := j.r.Find(text, Context{})
	var first []Edit
	for i, c := range ctxs {
		e := j.r.Find(text, c)
		if addsTo(e, bare) {
			return e
		}
		if i == 0 {
			first = e
		}
	}
	return first
}

// addsTo reports whether edits holds one that bare does not. A set, not a scan: a value can hold
// thousands of edits.
func addsTo(edits, bare []Edit) bool {
	if len(edits) > len(bare) {
		return true
	}
	type span struct {
		start, end int
		cat        string
	}
	have := make(map[span]bool, len(bare))
	for _, b := range bare {
		have[span{b.Start, b.End, b.Cat}] = true
	}
	for _, e := range edits {
		if !have[span{e.Start, e.End, e.Cat}] {
			return true
		}
	}
	return false
}

// skipKind is what the scanner does with a string value because of where it sits.
type skipKind int

const (
	skipNo       skipKind = iota
	skipNow               // binary data: not read
	skipIfBase64          // binary data when its object's "type" is "base64"
)

// skipBinary says whether a string value under key, directly in container top, is an image,
// audio or a document by where it sits:
//   - Anthropic's {"type":"image"|"document","source":{"type":"base64","data":...}}: the
//     source's "data", when the source's type is "base64" (a "text" document source holds
//     plain text, which is read);
//   - OpenAI's {"input_audio":{"data":...}}.
//
// Data URIs (OpenAI's image_url.url, the Responses API's image_url and file_data) are skipped by
// their content instead, wherever they sit: isBinaryDataURI.
func skipBinary(top *container, key string) skipKind {
	if !top.obj || key != "data" {
		return skipNo
	}
	switch top.key {
	case "source":
		return skipIfBase64
	case "input_audio":
		return skipNow
	}
	return skipNo
}

// isBinaryDataURI reports whether the raw JSON string s is, whole, a base64 data URI of an image,
// audio, video, a PDF or other binary data: a binary media type, and after ";base64," nothing but
// base64 of a known binary format (isBinaryBase64). A text data URI ("data:text/plain;base64,"),
// or a string that only starts like one (a tool result: a data URI, then text), is read.
func isBinaryDataURI(s string) bool {
	if !strings.HasPrefix(s, "data:") {
		return false
	}
	head := s[5:min(len(s), 5+128)]
	semi := strings.Index(head, ";base64,")
	if semi < 0 {
		return false
	}
	mt := strings.ToLower(head[:semi])
	if strings.ContainsAny(mt, " \t\\") {
		return false
	}
	for _, p := range []string{"image/", "audio/", "video/", "application/pdf", "application/octet-stream"} {
		if strings.HasPrefix(mt, p) {
			return isBinaryBase64(s[5+semi+len(";base64,"):])
		}
	}
	return false
}

// binaryMagic are the first bytes of the binary formats the guard knows: PNG, JPEG, GIF, WebP and
// WAV (RIFF), PDF, MP3 (an ID3 tag or a frame sync).
var binaryMagic = []string{"\x89PNG", "\xff\xd8\xff", "GIF8", "RIFF", "%PDF", "ID3", "\xff\xfb", "\xff\xf3", "\xff\xf2"}

// isBinaryBase64 reports whether the raw JSON string s is all standard base64 (a "\n" escape
// between lines allowed) and decodes to a known binary format. Every skip checks this: where a
// string sits only says it should be binary, so text there ("source": {"type": "base64",
// "data": "my key is ..."} in a tool's arguments) is still read.
//
// Every line must be base64 ("=" only as a line's final padding), the whole string. Only a
// prefix is decoded, binaryPrefix bytes, and what follows the format's header there must not
// read as text (readsAsText): 10% or more control bytes, or else neither valid UTF-8 nor 90%
// printable ASCII. A real image is compressed data, which is neither; a header put in front of
// base64 text ("iVBORw0KGgo..." then a config
// file) is read. The prefix is enough: an image with text appended after it is already caught by
// its compressed head failing readsAsText, so the whole-string check only ever caught "header,
// then text", and the prefix catches that too, without decoding 30 MB for a 40 MB image. A
// string built to get past it (a header, then 64 KiB of non-text, then text) is skipped: that is
// no real image, and the cost of reading every image whole.
//
// A PNG whose text chunks fill the prefix (Stable Diffusion and ComfyUI write their workflow JSON
// in a tEXt chunk just after IHDR) reads as text, so it is not skipped: Find reads the base64
// string whole (one long line, a run too long for the encoded rule to decode), and
// SkippedBinary does not count it. A cost and a count, not a leak: the body comes back
// unchanged.
func isBinaryBase64(s string) bool {
	if len(s) < 16 {
		return false
	}
	var buf []byte
	for line := range strings.SplitSeq(strings.ReplaceAll(s, `\r`, `\n`), `\n`) {
		if line == "" {
			continue
		}
		if !base64Line(line) {
			return false
		}
		if len(buf) < binaryPrefix {
			// Only the prefix's share of the line: an image in JSON is one long line.
			b, err := base64.StdEncoding.DecodeString(line[:min(len(line), binaryPrefix/3*4)])
			if err != nil {
				return false
			}
			buf = append(buf, b...)
		}
	}
	buf = buf[:min(len(buf), binaryPrefix)]
	for _, m := range binaryMagic {
		if strings.HasPrefix(string(buf[:min(len(buf), len(m))]), m) {
			return !readsAsText(buf[len(m):])
		}
	}
	return false
}

// binaryPrefix is how much of a base64 string isBinaryBase64 decodes.
const binaryPrefix = 64 << 10

// base64Line reports whether line is standard base64 with its padding: a multiple of 4
// characters of the alphabet, "=" only as its last one or two. No decoding.
func base64Line(line string) bool {
	if len(line)%4 != 0 {
		return false
	}
	pad := len(line) - len(strings.TrimRight(line, "="))
	if pad > 2 {
		return false
	}
	for i := 0; i < len(line)-pad; i++ {
		c := line[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '+' || c == '/') {
			return false
		}
	}
	return true
}

// readsAsText reports whether b is text in any language, not compressed, random or zeroed data:
// under 10% control bytes, and valid UTF-8 or at least 90% printable ASCII and whitespace.
func readsAsText(b []byte) bool {
	printable, control := 0, 0
	for _, c := range b {
		switch {
		case c >= 0x20 && c < 0x7f || c == '\n' || c == '\r' || c == '\t':
			printable++
		case c < 0x20 || c == 0x7f:
			control++
		}
	}
	if control*10 >= len(b) {
		return false
	}
	return printable*10 >= len(b)*9 || utf8.Valid(b)
}

// looksLikeJSONContainer reports whether s, after leading whitespace, starts an object or array.
func looksLikeJSONContainer(s string) bool {
	s = strings.TrimLeft(s, " \t\r\n")
	return s != "" && (s[0] == '{' || s[0] == '[')
}

// stringEnd returns the index just after the closing quote of the JSON string that opens at
// doc[i]. The document is valid, so there is one.
func stringEnd(doc string, i int) int {
	for i++; i < len(doc); i++ {
		switch doc[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(doc)
}

// decodeJSONString decodes the content of a valid JSON string literal (without its quotes), as
// encoding/json does: a lone surrogate becomes U+FFFD.
func decodeJSONString(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if j := strings.IndexByte(s[i:], '\\'); j != 0 {
			if j < 0 {
				b.WriteString(s[i:])
				break
			}
			b.WriteString(s[i : i+j]) // the run up to the next escape, at once
			i += j
		}
		if i+1 >= len(s) {
			b.WriteByte('\\')
			break
		}
		i++
		switch s[i] {
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			r := hex4(s[i+1:])
			i += 4
			if utf16.IsSurrogate(r) {
				r2 := rune(-1)
				if i+6 < len(s) && s[i+1] == '\\' && s[i+2] == 'u' {
					r2 = hex4(s[i+3:])
				}
				if d := utf16.DecodeRune(r, r2); d != utf8.RuneError {
					b.WriteRune(d)
					i += 6
					continue
				}
				r = utf8.RuneError
			}
			b.WriteRune(r)
		default: // " \ /
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// hex4 is the value of the four hex digits at the start of s (valid JSON has them).
func hex4(s string) rune {
	var r rune
	for i := 0; i < 4 && i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			c = c - 'A' + 10
		}
		r = r<<4 | rune(c)
	}
	return r
}

// encodeJSONString encodes s as a JSON string literal, quotes included: a quote, a backslash and
// the control characters are escaped, and nothing else. "<", ">", "&" and non-ASCII stay as they
// are.
func encodeJSONString(s string) string {
	const hex = "0123456789abcdef"
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		j := i
		for j < len(s) && s[j] >= 0x20 && s[j] != '"' && s[j] != '\\' {
			j++
		}
		b.WriteString(s[i:j]) // the run that needs no escape, at once
		if i = j; i == len(s) {
			break
		}
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20:
			b.WriteString(`\u00`)
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0xf])
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}
