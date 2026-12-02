package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/tui/table"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
)

// `agentop report` prints the sessions pane and a session's events pane as plain text, from the
// session API calls the viewer makes, with no terminal. It fills a model the way the viewer's
// messages would and starts no program. The rows come from buildSessionsRows and
// buildEventsRows, which the panes call too, in their whole form: each cell the pane cuts to its
// column holds the full value the pane's search reads. writeReportTable lays them out.

// ReportOptions is what every report needs.
type ReportOptions struct {
	// Client is the session API to read.
	Client *apiclient.Client
	// Harvest names sessions from a coding agent's transcripts, as `agentop observe` does. The
	// report waits for it. Nil reads only ~/.cortex/session-metadata.json and the titles the
	// proxy serves.
	Harvest HarvestFunc
	// Version names this build on the first line, as on the viewer's title bar.
	Version string
	// Now is the clock, nil for time.Now. The report reads it once, and every relative time it
	// prints is relative to that instant, which its first line names.
	Now func() time.Time

	// metadata replaces the metadata file, for tests.
	metadata map[string]SessionMetadata
}

// SessionsReport is `agentop report sessions`.
type SessionsReport struct {
	ReportOptions
	// Agent narrows the list as the viewer's agent scope does: one agent's sessions, or Other's.
	Agent string
}

// EventsReport is `agentop report events`.
type EventsReport struct {
	ReportOptions
	// Session is a full session id, or the unique end of one.
	Session string
	// Columns names the columns to print, in order. Nil prints the default set.
	Columns []string
	// Sort is "", for arrival order, or COLUMN, COLUMN:asc or COLUMN:desc.
	Sort string
	// NoTools prints no tool rows, and asks for no timeline.
	NoTools bool
	// Warn is where the report says it printed no tool rows because the timeline failed.
	Warn io.Writer
}

// ReportUsageError is a report request that is wrong on its face: an unknown column, a sort the
// table cannot do, a session suffix that names more than one session. A caller exits 2 for it.
type ReportUsageError struct{ msg string }

func (e *ReportUsageError) Error() string { return e.msg }

func usageErrorf(format string, args ...any) error {
	return &ReportUsageError{msg: fmt.Sprintf(format, args...)}
}

// ErrReportNoSession is a session the proxy does not hold.
var ErrReportNoSession = errors.New("no such session")

// newReportModel is the model a report fills: the viewer's, with nothing on a terminal, the
// clock stopped at one instant, the default event columns, and the session titles loaded and
// harvested.
func newReportModel(o ReportOptions) (*model, time.Time) {
	clock := o.Now
	if clock == nil {
		clock = time.Now
	}
	read := clock()
	meta := o.metadata
	if meta == nil {
		meta = loadSessionMetadataForModel()
	}
	m := &model{
		now:           func() time.Time { return read },
		endpoint:      o.Client.Endpoint(),
		client:        o.Client,
		events:        make(map[string][]pipeline.SessionEvent),
		eventColumns:  defaultColumnSelection(),
		sessionsData:  meta,
		version:       o.Version,
		noTitleScroll: true,
	}
	if o.Harvest != nil {
		// The error is the viewer's to drop too (harvestCmd): a harvest that failed costs titles.
		got, _ := o.Harvest()
		m.mergeHarvest(got)
	}
	return m, read
}

// reportReadAt is how the first line of a report names the instant it read its data.
func reportReadAt(t time.Time) string {
	return "as of " + t.Format("2006-01-02 15:04:05 MST")
}

// WriteSessionsReport writes the sessions pane to w.
func WriteSessionsReport(ctx context.Context, w io.Writer, r SessionsReport) error {
	m, read := newReportModel(r.ReportOptions)
	list, err := m.client.ListSessionsArchived(ctx)
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	m.sessions = list.Sessions
	// The SERVER column follows the router the proxy runs. A failed fetch leaves it out, as it
	// does in the viewer.
	if pv, err := m.client.GetPipeline(ctx); err == nil {
		m.pipeline = pv
	}
	m.agentScope = r.Agent
	built := m.buildSessionsRows(0, true)
	title := fmt.Sprintf("%s · %s · sessions", m.appName(), m.endpoint) +
		m.scopeSuffix(m.agentScope, m.projectScope) + " · " + reportReadAt(read)
	if _, err := fmt.Fprintf(w, "%s\n\n", title); err != nil {
		return err
	}
	if sentence := m.sessionsEmptySentence(len(built.ids)); sentence != "" {
		_, err := fmt.Fprintln(w, sentence)
		return err
	}
	cols := make([]reportColumn, len(built.cols))
	for i, c := range built.cols {
		cols[i] = reportColumn{title: strings.TrimSpace(c.Title), right: sessionsRightAligned[headerTitle(c)]}
	}
	return writeReportTable(w, cols, built.rows)
}

// CheckEventsReport returns the ReportUsageError WriteEventsReport would for r's columns and
// sort, without a request, so a caller can refuse them before it looks for a proxy.
func CheckEventsReport(r EventsReport) error {
	if _, err := reportEventColumns(r.Columns); err != nil {
		return err
	}
	_, _, err := reportSort(r.Sort)
	return err
}

// WriteEventsReport writes one session's events pane to w: every event the proxy holds for it.
func WriteEventsReport(ctx context.Context, w io.Writer, r EventsReport) error {
	cols, err := reportEventColumns(r.Columns)
	if err != nil {
		return err
	}
	sortCol, desc, err := reportSort(r.Sort)
	if err != nil {
		return err
	}
	m, read := newReportModel(r.ReportOptions)
	list, err := m.client.ListSessionsArchived(ctx)
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	m.sessions = list.Sessions
	id, err := resolveReportSession(list.Sessions, r.Session)
	if err != nil {
		return err
	}
	events, err := fetchReportEvents(ctx, m.client, id, m.linkedInto(id))
	if err != nil {
		if errors.Is(err, apiclient.ErrNotFound) {
			return fmt.Errorf("%w %q on %s%s", ErrReportNoSession, id, m.endpoint, startsHint(list.Sessions, id))
		}
		return fmt.Errorf("read session %s: %w", id, err)
	}
	if !r.NoTools {
		tl, err := m.client.GetTimeline(ctx, id)
		if err != nil {
			if r.Warn != nil {
				fmt.Fprintf(r.Warn, "agentop report: printing no tool rows, the timeline did not load: %v\n", err)
			}
		} else {
			m.timeline = timelineState{session: id, tl: tl, tools: indexTools(tl)}
		}
	}
	m.selectedSess = id
	m.events[id] = events
	m.sortCol, m.sortDesc = sortCol, desc
	built := m.buildEventsRows(events, eventsLayout{whole: true, cols: cols})

	head, label, tail := m.sessionHeaderParts(id, "")
	title := head + label + tail + " · SESSION " + m.reportSessionCost(id) + " · " + reportReadAt(read)
	if _, err := fmt.Fprintf(w, "%s\n\n", title); err != nil {
		return err
	}
	heads := tableColumns(cols, sortCol, desc)
	rcols := make([]reportColumn, len(cols))
	for i, c := range cols {
		rcols[i] = reportColumn{title: strings.TrimSpace(heads[i].Title), right: c.rightAlign}
	}
	return writeReportTable(w, rcols, built.rows)
}

// reportSessionCost is the session's COST cell on the sessions pane: its lifetime cost, with the
// buckets folded into it. An em dash when the list does not show the session.
func (m *model) reportSessionCost(id string) string {
	built := m.buildSessionsRows(0, true)
	at := slices.Index(built.ids, id)
	col := slices.IndexFunc(built.cols, func(c table.Column) bool { return headerTitle(c) == "COST" })
	if at < 0 || col < 0 || col >= len(built.rows[at]) {
		return emptyCell
	}
	return built.rows[at][col]
}

// fetchReportEvents reads every event the proxy holds for session id, oldest first, a page at a
// time from the newest, with the calls of the buckets linked into it merged in by time.
//
// The viewer loads the newest page and pages back on demand. A report has no demand to wait for.
// Paging stops at the page that holds the session's oldest event (OldestSeq), at an empty page,
// and at a page that does not reach back past the last, so a proxy that ignores the cursor
// cannot loop it.
func fetchReportEvents(ctx context.Context, c *apiclient.Client, id string, buckets []linkedBucket) ([]pipeline.SessionEvent, error) {
	var pages [][]pipeline.SessionEvent
	var before uint64
	for {
		view, err := c.GetSessionPage(ctx, id, before, apiclient.SnapshotEventLimit)
		if err != nil {
			return nil, err
		}
		if len(view.Events) == 0 {
			break
		}
		pages = append(pages, view.Events)
		oldest := view.Events[0].Seq
		if view.TotalEvents == 0 || view.OldestSeq == 0 || oldest == 0 || oldest <= view.OldestSeq ||
			(before != 0 && oldest >= before) {
			break
		}
		before = oldest
	}
	var events []pipeline.SessionEvent
	for i := len(pages) - 1; i >= 0; i-- {
		events = append(events, pages[i]...)
	}
	return mergeLinked(events, fetchLinked(ctx, c, id, buckets)), nil
}

// resolveReportSession is the session arg names: the listed session with that id, else the one
// whose id ends with it. A suffix no listed session has is returned as given, for the proxy to
// answer for.
func resolveReportSession(list []session.SessionSummary, arg string) (string, error) {
	var ends []string
	for _, s := range list {
		if s.ID == arg {
			return arg, nil
		}
		if strings.HasSuffix(s.ID, arg) {
			ends = append(ends, s.ID)
		}
	}
	switch len(ends) {
	case 0:
		return arg, nil
	case 1:
		return ends[0], nil
	}
	slices.Sort(ends)
	return "", usageErrorf("--session %q is the end of %d sessions; give more of the id:\n  %s",
		arg, len(ends), strings.Join(ends, "\n  "))
}

// startsHint is what the error for an unknown session adds when arg is the START of a listed id:
// --session takes the end, the part the SESSION column shows.
func startsHint(list []session.SessionSummary, arg string) string {
	var starts []string
	for _, s := range list {
		if strings.HasPrefix(s.ID, arg) {
			starts = append(starts, s.ID)
		}
	}
	if len(starts) != 1 {
		return ""
	}
	return fmt.Sprintf("; --session takes the end of an id, and %s starts with it", starts[0])
}

// reportEventColumns is the columns names asks for, in its order, or the default set in the
// catalog's order when it is empty. Names are case-insensitive.
func reportEventColumns(names []string) ([]eventColumn, error) {
	if len(names) == 0 {
		return selectedColumns(defaultColumnSelection()), nil
	}
	out := make([]eventColumn, 0, len(names))
	for _, n := range names {
		c, ok := eventColumnNamed(n)
		if !ok {
			return nil, usageErrorf("unknown column %q; the columns are %s", n, reportColumnNames())
		}
		if slices.ContainsFunc(out, func(o eventColumn) bool { return o.id == c.id }) {
			return nil, usageErrorf("column %s is named twice", c.id)
		}
		out = append(out, c)
	}
	return out, nil
}

// reportSort parses COLUMN, COLUMN:asc or COLUMN:desc into the column the table sorts on.
func reportSort(spec string) (eventColumnID, bool, error) {
	if spec == "" {
		return "", false, nil
	}
	name, dir, _ := strings.Cut(spec, ":")
	desc := false
	switch strings.ToLower(dir) {
	case "", "asc":
	case "desc":
		desc = true
	default:
		return "", false, usageErrorf("--sort %q: the direction is asc or desc", spec)
	}
	c, ok := eventColumnNamed(name)
	if !ok {
		return "", false, usageErrorf("--sort: unknown column %q; the columns are %s", name, reportColumnNames())
	}
	if c.sortKey == nil {
		return "", false, usageErrorf("--sort: column %s is the arrival order, which is the order without --sort", c.id)
	}
	return c.id, desc, nil
}

// eventColumnNamed is the catalog column called name, ignoring case.
func eventColumnNamed(name string) (eventColumn, bool) {
	for _, c := range eventColumns {
		if strings.EqualFold(string(c.id), strings.TrimSpace(name)) {
			return c, true
		}
	}
	return eventColumn{}, false
}

// reportColumnNames is every column name, comma-separated, in catalog order.
func reportColumnNames() string {
	names := make([]string, len(eventColumns))
	for i, c := range eventColumns {
		names[i] = string(c.id)
	}
	return strings.Join(names, ", ")
}

// WriteEventColumns writes each events column's name and the description the viewer's column
// picker shows, for `agentop report events --columns list`.
func WriteEventColumns(w io.Writer) error {
	rows := make([]table.Row, len(eventColumns))
	for i, c := range eventColumns {
		rows[i] = table.Row{string(c.id), c.desc}
	}
	return writeReportTable(w, []reportColumn{{title: "COLUMN"}, {title: "DESCRIPTION"}}, rows)
}
