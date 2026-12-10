package exportpick

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// WriteList writes the groups as --list prints them: a header, then one session per line, tab
// separated: id, project, start (UTC, RFC 3339), duration, model calls, tokens, labels,
// subagent sessions, and the title. A session that cannot be exported says why in its labels
// column. Plain text, for a person who picks the ids by hand and for scripts.
func WriteList(w io.Writer, groups []Group) error {
	if _, err := fmt.Fprintln(w, "SESSION\tPROJECT\tSTART\tDURATION\tCALLS\tTOKENS\tLABELS\tSUBAGENTS\tTITLE"); err != nil {
		return err
	}
	for _, g := range groups {
		for _, s := range g.Sessions {
			labels := strings.Join(s.Labels, ",")
			if s.Blocked != "" {
				labels = "not exportable: " + s.Blocked
			}
			if labels == "" {
				labels = "-"
			}
			subs := Clean(strings.Join(s.Children, ","))
			if subs == "" {
				subs = "-"
			}
			proj := s.Project
			if proj == "" {
				proj = "-"
			}
			title := strings.ReplaceAll(s.Title, "\t", " ")
			// Every field printed safe for a terminal (Clean): an id is the client's choice. A
			// tab inside one would shift the columns, and Clean replaces it too.
			if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s\n", Clean(s.ID), proj, s.Start.UTC().Format(time.RFC3339),
				Duration(s.Duration), s.Calls, s.Tokens, labels, subs, title); err != nil {
				return err
			}
		}
	}
	return nil
}

// ChecksOff names the content label checks that were off, for the picker's header and the
// list's end; "" when both were on. The picker checks no gateway: that is left to whoever
// consumes the export.
func ChecksOff(marker, client bool) string { return ChecksOffIn(marker, client, "~/.cortex") }

// ChecksOffIn is ChecksOff naming folder as where the lists are read from: a portable Cortex
// reads them from its own directory (#2474).
func ChecksOffIn(marker, client bool, folder string) string {
	var off []string
	if !marker {
		off = append(off, "marking")
	}
	if !client {
		off = append(off, "client")
	}
	if len(off) == 0 {
		return ""
	}
	return "label checks off (no list in " + folder + "): " + strings.Join(off, ", ")
}
