package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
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
	// Now is the clock, nil for time.Now. The report reads it once, and every relative time it
	// prints is relative to that instant, which an events report's first line names.
	Now func() time.Time

	// metadata replaces the metadata file, for tests.
	metadata map[string]SessionMetadata
}

// SessionsReport is `agentop report sessions`.
type SessionsReport struct {
	ReportOptions
	// Agent narrows the list as the viewer's agent scope does: one agent's sessions, or Other's.
	Agent string
	// Columns names the columns to print, in order. Nil prints the ones the pane shows.
	Columns []string
	// Sort is "", for the pane's order, or COLUMN, COLUMN:asc or COLUMN:desc.
	Sort string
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
	// SkipSummary prints the table alone, without the line that names the session.
	SkipSummary bool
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
		noTitleScroll: true,
	}
	if o.Harvest != nil {
		// The error is the viewer's to drop too (harvestCmd): a harvest that failed costs titles.
		got, _ := o.Harvest()
		m.mergeHarvest(got)
	}
	return m, read
}

// reportReadAt is how the first line of an events report names the instant it read its data.
func reportReadAt(t time.Time) string {
	return "as of " + t.Format("2006-01-02 15:04:05 MST")
}

// CheckSessionsReport returns the ReportUsageError WriteSessionsReport would for r's columns and
// sort, without a request, so a caller can refuse them before it looks for a proxy.
func CheckSessionsReport(r SessionsReport) error {
	if _, err := reportSessionsColumns(r.Columns); err != nil {
		return err
	}
	_, _, err := reportSessionsSort(r.Sort)
	return err
}

// WriteSessionsReport writes the sessions pane to w: the table, with no line above it.
func WriteSessionsReport(ctx context.Context, w io.Writer, r SessionsReport) error {
	picked, err := reportSessionsColumns(r.Columns)
	if err != nil {
		return err
	}
	sortBy, desc, err := reportSessionsSort(r.Sort)
	if err != nil {
		return err
	}
	m, _ := newReportModel(r.ReportOptions)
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
	// --agent narrows the list here, not through the viewer's scope. That scope narrows nothing
	// when no session names an agent (sessionsScope), so the viewer's list never goes empty. A
	// report asked for one agent's sessions prints only those, or says there are none.
	if r.Agent != "" {
		scopes := reportAgentScopes(m.sessions, r.Agent)
		m.sessions = slices.DeleteFunc(m.sessions, func(s session.SessionSummary) bool {
			return !slices.ContainsFunc(scopes, func(scope string) bool { return m.sessionListed(s, scope, "") })
		})
	}
	// Every column, so --columns and --sort can name one the pane leaves out for this list.
	built := m.buildSessionsRows(sessionsLayout{whole: true, every: true})
	if r.Agent != "" && len(built.ids) == 0 {
		_, err := fmt.Fprintf(w, "No session belongs to %s.\n", sanitizeLabel(r.Agent))
		return err
	}
	if picked == nil {
		picked = m.paneSessionsColumns()
	}
	return writeSessionsTable(w, built, picked, sortBy, desc)
}

// reportAgentScopes is the agent scopes that --agent flag names among list's sessions, each
// spelled the way sessionListed compares it.
//
// A picker hands the viewer an agent spelled as the list spells it. A flag is typed, so it is
// matched the way a person means it:
//
//   - "other", in any case, is Other.
//   - Any other name folds as every read of an agent folds it (pipeline.AgentName), so a retired
//     spelling such as bob-shell names bob, and a versioned label names its agent. The flag is
//     lowercased first, because the fold's names are lowercase.
//   - The folded name then matches each agent the list holds whose name it equals, ignoring
//     case.
//
// None when no listed session belongs to that agent.
func reportAgentScopes(list []session.SessionSummary, flag string) []string {
	flag = strings.TrimSpace(flag)
	if strings.EqualFold(flag, otherAgents) {
		return []string{otherAgents}
	}
	want := pipeline.AgentName(strings.ToLower(flag))
	var scopes []string
	for _, s := range list {
		if a := sessionAgent(s); a != "" && strings.EqualFold(a, want) && !slices.Contains(scopes, a) {
			scopes = append(scopes, a)
		}
	}
	return scopes
}

// paneSessionsColumns is the columns the sessions pane shows for the list m holds, given room:
// AGENT, SERVER and UNITS only under the pane's conditions.
func (m *model) paneSessionsColumns() []sessionsReportColumn {
	var out []sessionsReportColumn
	for _, c := range m.buildSessionsRows(sessionsLayout{whole: true}).cols {
		if rc, ok := sessionsReportColumnNamed(headerTitle(c)); ok {
			out = append(out, rc)
		}
	}
	return out
}

// writeSessionsTable writes the picked columns of built, in the pane's row order or sorted on
// sortBy.
func writeSessionsTable(w io.Writer, built sessionsBuild, picked []sessionsReportColumn,
	sortBy *sessionsReportColumn, desc bool) error {
	at := make(map[string]int, len(built.cols))
	for i, c := range built.cols {
		at[headerTitle(c)] = i
	}
	from := make([]int, len(picked))
	cols := make([]reportColumn, len(picked))
	for i, p := range picked {
		j, ok := at[p.title]
		if !ok {
			return fmt.Errorf("the sessions table has no %s column", p.title)
		}
		from[i] = j
		// The pane's heading: SAVED~, not SAVED.
		title := strings.TrimSpace(built.cols[j].Title)
		if sortBy != nil && sortBy.title == p.title {
			title += sortGlyph(desc)
		}
		cols[i] = reportColumn{title: title, right: sessionsRightAligned[p.title]}
	}
	order := sessionsOrder(built, at, sortBy, desc)
	rows := make([]table.Row, len(order))
	for r, i := range order {
		row := make(table.Row, len(from))
		for c, j := range from {
			row[c] = rowCell(built.rows[i], j)
		}
		rows[r] = row
	}
	return writeReportTable(w, cols, rows)
}

// sessionsOrder is the order built's rows print in: the pane's, or sorted on by's key. Ties keep
// the pane's order, in either direction.
func sessionsOrder(built sessionsBuild, at map[string]int, by *sessionsReportColumn, desc bool) []int {
	order := make([]int, len(built.rows))
	for i := range order {
		order[i] = i
	}
	if by == nil || len(built.keys) != len(built.rows) {
		return order
	}
	keys := make([]sortValue, len(built.rows))
	for i, row := range built.rows {
		keys[i] = by.key(rowCell(row, at[by.title]), built.keys[i])
	}
	sort.SliceStable(order, func(a, b int) bool {
		ka, kb := keys[order[a]], keys[order[b]]
		if desc {
			return kb.less(ka)
		}
		return ka.less(kb)
	})
	return order
}

// rowCell is row's cell i, "" past its end.
func rowCell(row table.Row, i int) string {
	if i < 0 || i >= len(row) {
		return ""
	}
	return row[i]
}

// sortGlyph is the mark a sorted column's heading carries, as on the events pane.
func sortGlyph(desc bool) string {
	if desc {
		return sortGlyphDesc
	}
	return sortGlyphAsc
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
	events, err := fetchReportEvents(ctx, m.client, id, m.linkedInto(id), r.Warn)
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

	if !r.SkipSummary {
		// The pane's header without the viewer's name and version, which it shares with the title
		// bar.
		_, label, tail := m.sessionHeaderParts(id, "")
		title := label + tail + " · SESSION " + m.reportSessionCost(id) + " · " + reportReadAt(read)
		if _, err := fmt.Fprintf(w, "%s\n\n", title); err != nil {
			return err
		}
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
	built := m.buildSessionsRows(sessionsLayout{whole: true})
	at := slices.Index(built.ids, id)
	col := slices.IndexFunc(built.cols, func(c table.Column) bool { return headerTitle(c) == "COST" })
	if at < 0 || col < 0 || col >= len(built.rows[at]) {
		return emptyCell
	}
	return built.rows[at][col]
}

// fetchReportEvents reads every event the proxy holds for session id, oldest first, a page at a
// time from the newest, with the calls of the buckets linked into it merged in by time. It says on
// warn, when warn is not nil, when it stopped short of the session's start.
//
// The viewer loads the newest page and pages back on demand. A report has no demand to wait for.
// Paging stops:
//
//   - at the page that holds the session's oldest event (OldestSeq), or at an empty page;
//   - at a page with no event older than the last page's, so a proxy that ignores the cursor
//     cannot loop the report or repeat a page in it. Events at or after the cursor are dropped
//     first;
//   - at a page newer than what is held: the session restarted while the report read it. Seq
//     restarts at 1 with the store entry, so the cursor from before the restart answers with the
//     new session's tail. Time is what stays comparable, as in the viewer (applyOlderPage);
//   - when the proxy gives no Seq or no OldestSeq to page by.
//
// The first page's TotalEvents is how many events the session held when the report started. When
// the pages hold fewer, the report says how many it left out.
func fetchReportEvents(ctx context.Context, c *apiclient.Client, id string, buckets []linkedBucket,
	warn io.Writer) ([]pipeline.SessionEvent, error) {
	var pages [][]pipeline.SessionEvent
	var before uint64
	held, total, restarted := 0, 0, false
	for {
		view, err := c.GetSessionPage(ctx, id, before, apiclient.SnapshotEventLimit)
		if err != nil {
			return nil, err
		}
		page := view.Events
		if before != 0 {
			page = slices.DeleteFunc(slices.Clone(page), func(e pipeline.SessionEvent) bool { return e.Seq >= before })
		}
		if len(page) == 0 {
			break
		}
		if len(pages) > 0 && page[len(page)-1].At.After(pages[len(pages)-1][0].At) {
			restarted = true
			break
		}
		if len(pages) == 0 {
			total = view.TotalEvents
		}
		pages = append(pages, page)
		held += len(page)
		oldest := page[0].Seq
		if view.TotalEvents == 0 || view.OldestSeq == 0 || oldest == 0 || oldest <= view.OldestSeq {
			break
		}
		before = oldest
	}
	if warn != nil {
		switch {
		case restarted:
			fmt.Fprintf(warn, "agentop report: the session restarted while the report read it; "+
				"printing the %d events read before the restart\n", held)
		case total > held:
			fmt.Fprintf(warn, "agentop report: the proxy gave no page older than the %d events read; "+
				"%d of the session's %d events are left out\n", held, total-held, total)
		}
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

// parseReportSort splits --sort's COLUMN, COLUMN:asc or COLUMN:desc. ok is false for "", which
// asks for no sort.
func parseReportSort(spec string) (name string, desc, ok bool, err error) {
	if spec == "" {
		return "", false, false, nil
	}
	name, dir, _ := strings.Cut(spec, ":")
	switch strings.ToLower(dir) {
	case "", "asc":
	case "desc":
		desc = true
	default:
		return "", false, false, usageErrorf("--sort %q: the direction is asc or desc", spec)
	}
	return name, desc, true, nil
}

// reportSort parses COLUMN, COLUMN:asc or COLUMN:desc into the column the events table sorts on.
func reportSort(spec string) (eventColumnID, bool, error) {
	name, desc, ok, err := parseReportSort(spec)
	if err != nil || !ok {
		return "", false, err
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

// sessionsReportColumn is a column `agentop report sessions` can print: the pane's heading (its
// headerTitle, so SAVED rather than SAVED~), what it shows, and what --sort orders it by. key
// reads the row's cell for a text column and the row's figures for a number.
type sessionsReportColumn struct {
	title string
	desc  string
	key   func(cell string, k sessionKeys) sortValue
}

// sessionsReportColumns is the sessions pane's columns, in its order. The pane has no column
// struct to carry a description or a sort key (see sessionsRightAligned), so they are here.
// TestSessionsReportColumns_AreThePanes holds the list to the pane's.
var sessionsReportColumns = []sessionsReportColumn{
	{title: "SESSION", desc: "the session's full id", key: textKey},
	{title: "TITLE", desc: "its title, after a mark: (not recorded), (*) for an imported session, ↳ for one another session started",
		key: textKey},
	{title: "AGENT", desc: "the agent it belongs to; the viewer shows it when the list holds two", key: textKey},
	{title: "SERVER", desc: "the inference server its calls last went to, or (host) for a host no server has; " +
		"the viewer shows it when the router routes between servers", key: textKey},
	{title: "UPDATED", desc: "how long ago it last changed, as of the report",
		key: func(_ string, k sessionKeys) sortValue {
			if k.updated.IsZero() {
				return numKey(0)
			}
			return numKey(k.updated.UnixMilli())
		}},
	{title: "EVENTS", desc: "the events the proxy recorded for it",
		key: func(_ string, k sessionKeys) sortValue { return numKey(k.events) }},
	{title: "TOKENS", desc: "its tokens over its lifetime",
		key: func(_ string, k sessionKeys) sortValue { return numKey(k.tokens) }},
	{title: "COST", desc: "its lifetime cost, the pending calls folded into it included",
		key: func(_ string, k sessionKeys) sortValue { return numKey(k.cost) }},
	{title: "SAVED", desc: "what the context operators saved, net of what they caused and of keeping caches warm; an estimate",
		key: func(_ string, k sessionKeys) sortValue { return numKey(k.saved) }},
	{title: unitsColumnTitle, desc: "the usage-limit units saved on a subscription, net, and their API-equivalent dollars; " +
		"the viewer shows it when a session has some",
		key: func(_ string, k sessionKeys) sortValue { return numKey(k.units) }},
	{title: contextColumnTitle, desc: "how full its context was on its latest turn, of a 1M-token window",
		key: func(_ string, k sessionKeys) sortValue { return numKey(k.prompt) }},
}

// textKey sorts a column on its cell.
func textKey(cell string, _ sessionKeys) sortValue { return strKey(cell) }

// sessionsReportColumnNamed is the sessions column called name, ignoring case. SAVED~ is SAVED,
// and CTX is CTX(1M), whose parentheses a shell reads as a pattern.
func sessionsReportColumnNamed(name string) (sessionsReportColumn, bool) {
	n := strings.TrimSuffix(strings.TrimSpace(name), inexactMarker)
	if strings.EqualFold(n, "CTX") {
		n = contextColumnTitle
	}
	for _, c := range sessionsReportColumns {
		if strings.EqualFold(c.title, n) {
			return c, true
		}
	}
	return sessionsReportColumn{}, false
}

// reportSessionsColumns is the sessions columns names asks for, in its order, or nil, for the
// pane's, when it is empty.
func reportSessionsColumns(names []string) ([]sessionsReportColumn, error) {
	if len(names) == 0 {
		return nil, nil
	}
	out := make([]sessionsReportColumn, 0, len(names))
	for _, n := range names {
		c, ok := sessionsReportColumnNamed(n)
		if !ok {
			return nil, usageErrorf("unknown column %q; the columns are %s", n, sessionsReportColumnNames())
		}
		if slices.ContainsFunc(out, func(o sessionsReportColumn) bool { return o.title == c.title }) {
			return nil, usageErrorf("column %s is named twice", c.title)
		}
		out = append(out, c)
	}
	return out, nil
}

// reportSessionsSort parses COLUMN, COLUMN:asc or COLUMN:desc into the sessions column to sort on,
// nil for "".
func reportSessionsSort(spec string) (*sessionsReportColumn, bool, error) {
	name, desc, ok, err := parseReportSort(spec)
	if err != nil || !ok {
		return nil, false, err
	}
	c, ok := sessionsReportColumnNamed(name)
	if !ok {
		return nil, false, usageErrorf("--sort: unknown column %q; the columns are %s", name, sessionsReportColumnNames())
	}
	return &c, desc, nil
}

// sessionsReportColumnNames is every sessions column name, comma-separated, in the pane's order.
func sessionsReportColumnNames() string {
	names := make([]string, len(sessionsReportColumns))
	for i, c := range sessionsReportColumns {
		names[i] = c.title
	}
	return strings.Join(names, ", ")
}

// WriteSessionColumns writes each sessions column's name and what it shows, for
// `agentop report sessions --columns list`.
func WriteSessionColumns(w io.Writer) error {
	rows := make([]table.Row, len(sessionsReportColumns))
	for i, c := range sessionsReportColumns {
		rows[i] = table.Row{c.title, c.desc}
	}
	return writeReportTable(w, []reportColumn{{title: "COLUMN"}, {title: "DESCRIPTION"}}, rows)
}
