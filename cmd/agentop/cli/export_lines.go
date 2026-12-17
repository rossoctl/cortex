package cli

import (
	"bytes"
	"io"
)

// wholeLines writes only whole lines to w: it holds back the bytes after the last newline until
// the line ends. Close writes a last line that has no newline, for a stream that ended cleanly;
// after a failure the caller does not call it, so the held part is dropped and w ends on a
// whole line. The proxy ends a failed walk between lines, but this command's own timeout, or a
// connection broken on the way, can cut the stream anywhere, and the file then ended in a part
// line.
//
// It holds at most one line, the one still arriving, so it can hold as much as the longest line:
// a raw content line with images can be tens of MB. No cap, because a capped line would end the
// file in a part line again.
type wholeLines struct {
	w    io.Writer
	held []byte
}

func (l *wholeLines) Write(p []byte) (int, error) {
	i := bytes.LastIndexByte(p, '\n')
	if i < 0 {
		l.held = append(l.held, p...)
		return len(p), nil
	}
	if len(l.held) > 0 {
		if _, err := l.w.Write(l.held); err != nil {
			return 0, err
		}
		l.held = l.held[:0]
	}
	if _, err := l.w.Write(p[:i+1]); err != nil {
		return 0, err
	}
	l.held = append(l.held, p[i+1:]...)
	return len(p), nil
}

// Close writes the held bytes, a last line without its newline. tail says whether there was one:
// lineCounter counts newlines, so the caller counts that line itself.
func (l *wholeLines) Close() (tail bool, err error) {
	if len(l.held) == 0 {
		return false, nil
	}
	_, err = l.w.Write(l.held)
	l.held = nil
	return true, err
}
