package content

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// MapSSEBlocks is the SSE layer's reassembly for a mapping that is not the secret rules (the
// content export's identity rules): the deltas of each content block are joined, as SSE joins
// them, mapFn maps the joined text (json is true for a tool call's arguments, raw JSON text), and
// each change is put back into the delta where it starts, the rest of what it replaced removed
// from the later deltas. So a value cut across deltas ("github.com/" then "alice/secretproj", an
// email cut mid-word) is seen whole. Every other byte of the stream is kept.
//
// mapFn returns text, not edits, so the edits are recovered: every change it makes must be a
// token that tokens matches (a marker, a pseudonym), and the text between them must be the
// original's, in order. A block whose result cannot be read that way is left as it was, for the
// caller's per-line pass. mapFn also returns commit, called only for a block whose result is kept,
// so what it counted is not counted twice when the per-line pass maps that block again. When
// nothing changed it returns b itself.
func MapSSEBlocks(b []byte, mapFn func(text string, json bool) (string, func()), tokens *regexp.Regexp) []byte {
	body := string(b)
	pieces := ssePieces(body)
	if len(pieces) == 0 {
		return b
	}
	byBlock := map[string][]int{}
	var order []string
	for i, p := range pieces {
		if _, ok := byBlock[p.block]; !ok {
			order = append(order, p.block)
		}
		byBlock[p.block] = append(byBlock[p.block], i)
	}
	var splices []splice
	for _, name := range order {
		idx := byBlock[name]
		var jb strings.Builder
		offs := make([]int, len(idx)+1)
		for k, i := range idx {
			offs[k] = jb.Len()
			jb.WriteString(pieces[i].text)
		}
		offs[len(idx)] = jb.Len()
		joined := jb.String()
		mapped, commit := mapFn(joined, pieces[idx[0]].kind == kindJSON)
		if mapped == joined {
			continue
		}
		reps, ok := tokenEdits(joined, mapped, tokens)
		if !ok {
			continue
		}
		if commit != nil {
			commit()
		}
		ri := 0
		for k, i := range idx {
			for ri < len(reps) && reps[ri].end <= offs[k] {
				ri++
			}
			if text, changed := share(joined, offs[k], offs[k+1], reps[ri:]); changed {
				splices = append(splices, splice{pieces[i].start, pieces[i].end, encodeJSONString(text)})
			}
		}
	}
	if len(splices) == 0 {
		return b
	}
	sort.Slice(splices, func(i, j int) bool { return splices[i].start < splices[j].start })
	var out strings.Builder
	out.Grow(len(body))
	last := 0
	for _, s := range splices {
		out.WriteString(body[last:s.start])
		out.WriteString(s.text)
		last = s.end
	}
	out.WriteString(body[last:])
	return []byte(out.String())
}

// tokenSpan is how far past a token's start in the original its replaced text may reach: a
// user or host name, an email, an owner or a repo is shorter. It keeps tokenEdits linear.
const tokenSpan = 1024

// tokenEdits recovers the replacements that turned orig into mapped, where each change wrote a
// token tokens matches and everything between tokens is the original's text, in order. A token
// that was in orig already, unchanged, is no replacement. ok is false when mapped cannot be read
// that way, or the replacements do not give mapped back.
func tokenEdits(orig, mapped string, tokens *regexp.Regexp) ([]replacement, bool) {
	locs := tokens.FindAllStringIndex(mapped, -1)
	var reps []replacement
	pos, mpos := 0, 0
	for k, l := range locs {
		lit := mapped[mpos:l[0]]
		if !strings.HasPrefix(orig[pos:], lit) {
			return nil, false
		}
		pos += len(lit)
		tok := mapped[l[0]:l[1]]
		nextEnd := len(mapped)
		if k+1 < len(locs) {
			nextEnd = locs[k+1][0]
		}
		next := mapped[l[1]:nextEnd]
		if strings.HasPrefix(orig[pos:], tok) && strings.HasPrefix(orig[pos+len(tok):], next) {
			pos, mpos = pos+len(tok), l[1] // the token was there already
			continue
		}
		var end int
		switch {
		case k+1 == len(locs):
			if !strings.HasSuffix(orig[pos:], next) || len(orig)-len(next) <= pos {
				return nil, false
			}
			end = len(orig) - len(next)
		case next == "":
			return nil, false // two tokens side by side: where one ends is not known
		default:
			// The replaced text is short, the text after it need not be: the next literal must
			// START within the span, and is checked whole where it does.
			window := orig[pos+1 : min(len(orig), pos+tokenSpan+len(next))]
			lead := next[:min(len(next), 32)]
			end = -1
			for from := 0; from < len(window) && from < tokenSpan; {
				i := strings.Index(window[from:], lead)
				if i < 0 || from+i >= tokenSpan {
					break
				}
				if at := pos + 1 + from + i; strings.HasPrefix(orig[at:], next) {
					end = at
					break
				}
				from += i + 1
			}
			if end < 0 {
				return nil, false
			}
		}
		reps = append(reps, replacement{pos, end, tok})
		pos, mpos = end, l[1]
	}
	if orig[pos:] != mapped[mpos:] {
		return nil, false
	}
	var check strings.Builder
	last := 0
	for _, r := range reps {
		check.WriteString(orig[last:r.start])
		check.WriteString(r.text)
		last = r.end
	}
	check.WriteString(orig[last:])
	return reps, check.String() == mapped
}

// ssePieces returns the deltas of an event stream's content blocks, as SSE reads them: each
// data line's pieces (classify), scoped to their message and, for a chat choice, its generation.
func ssePieces(body string) []piece {
	var pieces []piece
	msg := 0
	choiceGen := map[int]int{}
	ls := 0
	if strings.HasPrefix(body, utf8BOM) {
		ls = len(utf8BOM)
	}
	for ls < len(body) {
		le, next := len(body), len(body)
		if j := strings.IndexAny(body[ls:], "\r\n"); j >= 0 {
			le, next = ls+j, ls+j+1
			if body[le] == '\r' && next < len(body) && body[next] == '\n' {
				next++
			}
		}
		if line := body[ls:le]; strings.HasPrefix(line, "data:") {
			ps := ls + len("data:")
			if ps < le && body[ps] == ' ' {
				ps++
			}
			payload := body[ps:le]
			switch {
			case payload == "[DONE]":
				msg++
			case json.Valid([]byte(payload)):
				ev := classify(payload)
				if ev.newMessage {
					msg++
				}
				for _, p := range ev.pieces {
					p.start, p.end, p.block = ps+p.start, ps+p.end, strconv.Itoa(msg)+"/"+p.block
					if p.choice >= 0 {
						p.block += "/" + strconv.Itoa(choiceGen[p.choice])
					}
					pieces = append(pieces, p)
				}
				for _, c := range ev.finished {
					choiceGen[c]++
				}
			}
		}
		ls = next
	}
	return pieces
}
