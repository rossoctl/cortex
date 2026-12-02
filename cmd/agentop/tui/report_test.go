package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/tui/table"
	"github.com/rossoctl/cortex/core/cost/event"
	coremodel "github.com/rossoctl/cortex/core/model"
	"github.com/rossoctl/cortex/core/observe/claude"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/timeline"
)

// reportLongTitle is the longest title there is, claude.MaxTitleLen runes: every source of a title
// caps it there, the viewer included (sessionTitleFor). The pane cuts it at every width.
var reportLongTitle = func() string {
	t := "/Users/someone/src/" + strings.Repeat("deep/", 20)
	return t[:claude.MaxTitleLen-len("tail")] + "tail"
}()

// reportSessionsFixture is a session list with one of every kind of row the sessions pane draws:
// a titled session with figures, an imported one, a child, one not recorded, one with usage-limit
// units, a pending bucket, and a bucket folded into the first session.
func reportSessionsFixture() []session.SessionSummary {
	main := "f3617c19-7424-4008-8224-7f90dfbc34d1"
	return []session.SessionSummary{
		{ID: main, Title: reportLongTitle, Agent: "claude-code", UpdatedAt: tlAt(-2 * 3600), EventCount: 1366,
			TotalTokens: 41_200_000, CostMicros: 32_150_000, AvoidedMicros: 1_250_000,
			PromptContext: &pipeline.PromptContext{Tokens: 120_000}},
		{ID: "0a1b2c3d-imported", Source: coremodel.ImportedSourcePrefix + "claude-code", Title: "an imported session",
			Agent: "codex", UpdatedAt: tlAt(-90), EventCount: 12, TotalTokens: 9_000, CostMicros: 120_000},
		{ID: "11111111-child", ParentSession: coremodel.LenientString(main), Agent: "claude-code", UpdatedAt: tlAt(-30), EventCount: 4},
		{ID: "22222222-norecord", NoRecord: true, Title: "kept quiet", Agent: "claude-code", UpdatedAt: tlAt(-3 * 86400)},
		{ID: "33333333-units", Title: "on a subscription", Agent: "claude-code", UpdatedAt: tlAt(-5),
			AvoidedUnits: 963_200, AvoidedAPIEquivalentMicros: 4_000_000, CostMicros: 7_000_000},
		{ID: "pending:claude-code@4242.1700000000", UpdatedAt: tlAt(-1), EventCount: 3},
		{ID: "pending:claude-code@77.1700000001", LinkedAll: true, CostMicros: 10_000, TotalTokens: 100,
			LinkedTo: []session.PendingLink{{Session: main, First: tlAt(-7200), Last: tlAt(-7100)}}},
	}
}

// reportSessionsModel is a model holding the fixture list at tlAt(0), with one cached-only
// session: events agentop holds for a session the list no longer has.
func reportSessionsModel() *model {
	m := &model{
		now:          func() time.Time { return tlAt(0) },
		endpoint:     "http://127.0.0.1:47601",
		sessions:     reportSessionsFixture(),
		events:       map[string][]pipeline.SessionEvent{"44444444-cached": trExchange(1, -400, "")},
		sessionsData: map[string]SessionMetadata{},
		eventColumns: defaultColumnSelection(),
	}
	return m
}

// paneFullCells is the pane's whole value of each cell: the search's full text where the pane
// cut the cell, else the cell as drawn, without the padding that aligns it.
func paneFullCells(rows []table.Row, full []table.SearchRow) [][]string {
	out := make([][]string, len(rows))
	for r, row := range rows {
		cells := make([]string, len(row))
		for i, c := range row {
			if r < len(full) && i < len(full[r].Cells) && full[r].Cells[i] != "" {
				cells[i] = full[r].Cells[i]
			} else {
				cells[i] = strings.TrimLeft(c, " ")
			}
		}
		out[r] = cells
	}
	return out
}

func rowsAsStrings(rows []table.Row) [][]string {
	out := make([][]string, len(rows))
	for i, r := range rows {
		out[i] = []string(r)
	}
	return out
}

// R25: every cell a sessions report prints is the pane's full cell for that row and column.
func TestReportSessions_EachCellIsThePanesFullCell(t *testing.T) {
	pane := reportSessionsModel()
	pane.search = map[paneID]string{paneSessions: "a query that matches nothing"}
	paneBuilt := pane.buildSessionsRows(sessionsLayout{})
	report := reportSessionsModel().buildSessionsRows(sessionsLayout{whole: true})

	if !slices.EqualFunc(paneBuilt.cols, report.cols, func(a, b table.Column) bool { return a.Title == b.Title }) {
		t.Fatalf("columns differ:\npane   %v\nreport %v", paneBuilt.cols, report.cols)
	}
	if !slices.Equal(paneBuilt.ids, report.ids) {
		t.Fatalf("rows differ:\npane   %v\nreport %v", paneBuilt.ids, report.ids)
	}
	want, got := paneFullCells(paneBuilt.rows, paneBuilt.full), rowsAsStrings(report.rows)
	for r := range want {
		if !slices.Equal(want[r], got[r]) {
			t.Errorf("row %s:\npane   %q\nreport %q", report.ids[r], want[r], got[r])
		}
	}
	// The fixture exercises what the report exists for: the whole id and the whole title.
	main := slices.Index(report.ids, "f3617c19-7424-4008-8224-7f90dfbc34d1")
	if main < 0 {
		t.Fatal("the titled session has no row")
	}
	if got := report.rows[main][0]; got != report.ids[main] {
		t.Errorf("SESSION = %q, want the full id", got)
	}
	if got := report.rows[main][1]; got != reportLongTitle {
		t.Errorf("TITLE = %q, want the whole title", got)
	}
	if !slices.Contains(report.ids, "44444444-cached") {
		t.Error("the cached-only session has no row")
	}
}

// fakeSessionAPI serves the session API calls a report makes, from fixtures. Events are held
// oldest first and paged as the proxy pages them: the newest limit events before a seq.
type fakeSessionAPI struct {
	sessions  []session.SessionSummary
	events    map[string][]pipeline.SessionEvent
	timeline  *timeline.Timeline
	timelines atomic.Int32
	pages     atomic.Int32
}

func (f *fakeSessionAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/v1/sessions":
		writeJSON(w, apiclient.SessionList{Sessions: f.sessions})
	case strings.HasSuffix(r.URL.Path, "/timeline"):
		f.timelines.Add(1)
		if f.timeline == nil {
			http.Error(w, "no timeline", http.StatusInternalServerError)
			return
		}
		writeJSON(w, f.timeline)
	case strings.HasPrefix(r.URL.Path, "/v1/sessions/"):
		f.pages.Add(1)
		held, ok := f.events[strings.TrimPrefix(r.URL.Path, "/v1/sessions/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		before, _ := strconv.ParseUint(r.URL.Query().Get("before"), 10, 64)
		end := len(held)
		if before > 0 {
			end = slices.IndexFunc(held, func(e pipeline.SessionEvent) bool { return e.Seq >= before })
			if end < 0 {
				end = len(held)
			}
		}
		start := max(end-limit, 0)
		view := pipeline.SessionView{Events: held[start:end], View: apiclient.SummaryView}
		if start > 0 || end < len(held) {
			view.TotalEvents = len(held)
		}
		if start > 0 {
			view.OldestSeq = held[0].Seq
		}
		writeJSON(w, view)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// reportOptions is a report against api, at tlAt(0), with no title file and no harvest.
func reportOptions(t *testing.T, api *fakeSessionAPI) ReportOptions {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return ReportOptions{
		Client: apiclient.New(srv.URL), Now: func() time.Time { return tlAt(0) },
		metadata: map[string]SessionMetadata{},
	}
}

// exchanges is n request/response pairs from 1, a second apart, each response priced at $0.01.
func exchanges(t *testing.T, n int) []pipeline.SessionEvent {
	t.Helper()
	var out []pipeline.SessionEvent
	for i := 1; i <= n; i++ {
		pair := trExchange(i, float64(i)-10_000, "")
		pair[0].RequestID, pair[1].RequestID = "r"+strconv.Itoa(i), "r"+strconv.Itoa(i)
		pair[1].Plugins = costRecord(t, event.Event{CostUSD: 0.01, Settled: true})
		out = append(out, pair...)
	}
	return out
}

// reportLines is the report's lines after the title and the blank line under it.
func reportLines(t *testing.T, out string) (title string, lines []string) {
	t.Helper()
	all := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(all) < 2 || all[1] != "" {
		t.Fatalf("no title line and blank line:\n%s", out)
	}
	return all[0], all[2:]
}

// sessionsLines is a sessions report's lines: the table, with no line above it.
func sessionsLines(out string) []string {
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}

// writeSessions is the sessions report of r against api.
func writeSessions(t *testing.T, api *fakeSessionAPI, r SessionsReport) []string {
	t.Helper()
	r.ReportOptions = reportOptions(t, api)
	var out bytes.Buffer
	if err := WriteSessionsReport(context.Background(), &out, r); err != nil {
		t.Fatal(err)
	}
	return sessionsLines(out.String())
}

func TestWriteSessionsReport_WholeCellsAndNoTitleLine(t *testing.T) {
	api := &fakeSessionAPI{sessions: reportSessionsFixture()}
	var out bytes.Buffer
	if err := WriteSessionsReport(context.Background(), &out, SessionsReport{ReportOptions: reportOptions(t, api)}); err != nil {
		t.Fatal(err)
	}
	if bytes.IndexByte(out.Bytes(), 0x1b) >= 0 {
		t.Fatalf("an ESC byte in the report:\n%q", out.String())
	}
	lines := sessionsLines(out.String())
	if !strings.HasPrefix(lines[0], "SESSION ") {
		t.Errorf("first line = %q, want the table's header", lines[0])
	}
	var main string
	for _, l := range lines {
		if strings.HasPrefix(l, "f3617c19-7424-4008-8224-7f90dfbc34d1 ") {
			main = l
		}
		if strings.HasSuffix(l, " ") {
			t.Errorf("a line ends in a space: %q", l)
		}
	}
	// UPDATED is the pane's relTime against the injected clock, not the wall clock.
	// $32.16: the session's $32.15 and the cent of the bucket folded into it.
	for _, want := range []string{reportLongTitle, "2h ago", "$32.16", "$1.25", "claude-code"} {
		if !strings.Contains(main, want) {
			t.Errorf("the session's row lacks %q:\n%s", want, main)
		}
	}
	if !strings.Contains(lines[0], "SAVED~") || !strings.Contains(lines[0], "CTX(1M)") {
		t.Errorf("header = %q", lines[0])
	}
}

// R6: an agent scope lists only its sessions, and says so when it has none.
func TestWriteSessionsReport_AgentScope(t *testing.T) {
	api := &fakeSessionAPI{sessions: reportSessionsFixture()}
	var out bytes.Buffer
	if err := WriteSessionsReport(context.Background(), &out,
		SessionsReport{ReportOptions: reportOptions(t, api), Agent: "codex"}); err != nil {
		t.Fatal(err)
	}
	lines := sessionsLines(out.String())
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "SESSION ") || !strings.HasPrefix(lines[1], "0a1b2c3d-imported ") {
		t.Errorf("report = %q, want the header and the codex session alone", lines)
	}

	out.Reset()
	if err := WriteSessionsReport(context.Background(), &out,
		SessionsReport{ReportOptions: reportOptions(t, api), Agent: "nobody"}); err != nil {
		t.Fatal(err)
	}
	if lines := sessionsLines(out.String()); !slices.Equal(lines, []string{"No session belongs to nobody."}) {
		t.Errorf("report = %q", lines)
	}
}

// reportEventsFixture is a session of three exchanges: the second asked for a tool, the third is a
// subagent's and went to a host the pane cuts.
func reportEventsFixture(t *testing.T) ([]pipeline.SessionEvent, *timeline.Timeline) {
	t.Helper()
	longHost := "an-inference-gateway." + strings.Repeat("region.", 8) + "example.com"
	events := slices.Concat(trExchange(1, 10, ""), trExchange(2, 30, ""), trExchange(3, 50, "sub-1"))
	for i := range events {
		events[i].SessionID = "sess-1"
		if events[i].Subagent != "" {
			events[i].Host = longHost
		}
		if events[i].Phase == pipeline.SessionResponse {
			events[i].Inference.InputTokens, events[i].Inference.OutputTokens = 70_600, 9
			events[i].Plugins = costRecord(t, event.Event{CostUSD: 0.2546, Settled: true})
		}
	}
	tl := &timeline.Timeline{Tools: []timeline.Tool{trTool(4, "t1", "Bash", 33, 37.5, "ls")}}
	return events, tl
}

// R25: every cell an events report prints is the pane's full cell for that row and column. The
// pane is searched, so its blocks are open, as the report's always are.
func TestReportEvents_EachCellIsThePanesFullCell(t *testing.T) {
	events, tl := reportEventsFixture(t)
	build := func(whole bool) eventsBuild {
		m := &model{
			now: func() time.Time { return tlAt(100) }, selectedSess: "sess-1",
			events:       map[string][]pipeline.SessionEvent{"sess-1": events},
			eventColumns: defaultColumnSelection(), sessionsData: map[string]SessionMetadata{},
			timeline: timelineState{session: "sess-1", tl: tl, tools: indexTools(tl)},
		}
		if whole {
			return m.buildEventsRows(events, eventsLayout{whole: true, cols: selectedColumns(defaultColumnSelection())})
		}
		m.search = map[paneID]string{paneEvents: "a query that matches nothing"}
		return m.buildEventsRows(events, eventsLayout{})
	}
	pane, report := build(false), build(true)
	if !slices.EqualFunc(pane.cols, report.cols, func(a, b eventColumn) bool { return a.id == b.id }) {
		t.Fatal("the report's default columns are not the pane's")
	}
	want, got := paneFullCells(pane.rows, pane.full), rowsAsStrings(report.rows)
	if len(want) != len(got) {
		t.Fatalf("rows: pane %d, report %d", len(want), len(got))
	}
	for r := range want {
		if !slices.Equal(want[r], got[r]) {
			t.Errorf("row %d:\npane   %q\nreport %q", r, want[r], got[r])
		}
	}
	// Four rows of the shapes the report has to print: three exchanges, a tool row, and the
	// subagent's header row.
	if len(got) != 5 {
		t.Fatalf("rows = %d, want 5: %q", len(got), got)
	}
	if !strings.HasPrefix(got[3][0], "▾") || len(got[3]) != 1 {
		t.Errorf("row 3 = %q, want the subagent's open header", got[3])
	}
	if host := got[4][len(got[4])-1]; !strings.HasSuffix(host, ".example.com") || strings.Contains(host, "…") {
		t.Errorf("HOST = %q, want the whole host", host)
	}
}

func TestWriteEventsReport_HeaderToolsAndCost(t *testing.T) {
	events, tl := reportEventsFixture(t)
	api := &fakeSessionAPI{
		sessions: []session.SessionSummary{{ID: "sess-1", Title: "a session", CostMicros: 32_160_000, EventCount: 6}},
		events:   map[string][]pipeline.SessionEvent{"sess-1": events}, timeline: tl,
	}
	var out bytes.Buffer
	if err := WriteEventsReport(context.Background(), &out, EventsReport{ReportOptions: reportOptions(t, api), Session: "ss-1"}); err != nil {
		t.Fatal(err)
	}
	title, lines := reportLines(t, out.String())
	// The pane's header, without the viewer's name and version.
	if want := "a session (sess-1) · SESSION $32.16 · " + reportReadAt(tlAt(0)); title != want {
		t.Errorf("title = %q, want %q", title, want)
	}
	if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "┗⚒") && strings.Contains(l, "Bash") }) {
		t.Errorf("no tool row:\n%s", out.String())
	}
	if api.timelines.Load() != 1 {
		t.Errorf("timeline requests = %d, want 1", api.timelines.Load())
	}
}

// R9: --no-tools asks for no timeline and prints no tool row.
func TestWriteEventsReport_NoToolsAsksForNoTimeline(t *testing.T) {
	events, tl := reportEventsFixture(t)
	api := &fakeSessionAPI{
		sessions: []session.SessionSummary{{ID: "sess-1"}},
		events:   map[string][]pipeline.SessionEvent{"sess-1": events}, timeline: tl,
	}
	var out bytes.Buffer
	err := WriteEventsReport(context.Background(), &out,
		EventsReport{ReportOptions: reportOptions(t, api), Session: "sess-1", NoTools: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := api.timelines.Load(); n != 0 {
		t.Errorf("timeline requests = %d, want 0", n)
	}
	if strings.Contains(out.String(), "⚒") {
		t.Errorf("a tool row under --no-tools:\n%s", out.String())
	}
}

// R9: a timeline that fails costs the tool rows, says so on Warn, and still prints the events.
func TestWriteEventsReport_TimelineFailureWarns(t *testing.T) {
	events, _ := reportEventsFixture(t)
	api := &fakeSessionAPI{sessions: []session.SessionSummary{{ID: "sess-1"}},
		events: map[string][]pipeline.SessionEvent{"sess-1": events}}
	var out, warn bytes.Buffer
	err := WriteEventsReport(context.Background(), &out,
		EventsReport{ReportOptions: reportOptions(t, api), Session: "sess-1", Warn: &warn})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warn.String(), "printing no tool rows") || strings.Count(warn.String(), "\n") != 1 {
		t.Errorf("warn = %q, want one line", warn.String())
	}
	if _, lines := reportLines(t, out.String()); len(lines) != 5 {
		t.Errorf("lines = %d, want the header and four rows", len(lines))
	}
}

// R7: a session longer than one page prints every event, in order, with none repeated.
func TestWriteEventsReport_PagesThroughTheWholeSession(t *testing.T) {
	const n = 1600 // 3,200 events: two pages
	held := exchanges(t, n)
	for i := range held {
		held[i].Seq = uint64(i + 1)
	}
	api := &fakeSessionAPI{sessions: []session.SessionSummary{{ID: "sess-1"}},
		events: map[string][]pipeline.SessionEvent{"sess-1": held}}
	var out bytes.Buffer
	err := WriteEventsReport(context.Background(), &out, EventsReport{
		ReportOptions: reportOptions(t, api), Session: "sess-1", NoTools: true, Columns: []string{"#", "time"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := api.pages.Load(); got != 2 {
		t.Errorf("pages = %d, want 2", got)
	}
	_, lines := reportLines(t, out.String())
	rows := lines[1:]
	if len(rows) != n {
		t.Fatalf("rows = %d, want %d", len(rows), n)
	}
	// # numbers rows as they print, so it is the times that say the pages are in order.
	prev := ""
	for i, l := range rows {
		f := strings.Fields(l)
		if f[0] != strconv.Itoa(i+1) {
			t.Fatalf("row %d is exchange %s", i+1, f[0])
		}
		if f[1] <= prev {
			t.Fatalf("row %d at %s follows %s", i+1, f[1], prev)
		}
		prev = f[1]
	}
}

// R5: the harvest's titles name sessions the proxy serves no title for.
func TestWriteSessionsReport_UsesTheHarvest(t *testing.T) {
	api := &fakeSessionAPI{sessions: []session.SessionSummary{{ID: "55555555-untitled", Agent: "claude-code"}}}
	opts := reportOptions(t, api)
	opts.Harvest = func() (map[string]SessionMetadata, error) {
		return map[string]SessionMetadata{"55555555-untitled": {Title: "named by the harvest"}}, nil
	}
	var out bytes.Buffer
	if err := WriteSessionsReport(context.Background(), &out, SessionsReport{ReportOptions: opts}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "55555555-untitled  named by the harvest") {
		t.Errorf("no harvested title:\n%s", out.String())
	}
}

// A proxy that ignores the cursor answers the same page forever. The report stops after it.
func TestFetchReportEvents_StopsWhenAPageDoesNotReachBack(t *testing.T) {
	page := exchanges(t, 2)
	for i := range page {
		page[i].Seq = uint64(i + 10)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeJSON(w, pipeline.SessionView{Events: page, TotalEvents: 100, OldestSeq: 1})
	}))
	t.Cleanup(srv.Close)
	events, err := fetchReportEvents(context.Background(), apiclient.New(srv.URL), "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || len(events) != 8 {
		t.Errorf("calls = %d, events = %d; want 2 calls", calls.Load(), len(events))
	}
}

func TestWriteEventsReport_SortAndColumns(t *testing.T) {
	events := exchanges(t, 3)
	for i := range events {
		events[i].Seq = uint64(i + 1)
		if events[i].Phase == pipeline.SessionResponse {
			events[i].Duration = time.Duration(4-i/2) * 100 * time.Millisecond
		}
	}
	api := &fakeSessionAPI{sessions: []session.SessionSummary{{ID: "sess-1"}},
		events: map[string][]pipeline.SessionEvent{"sess-1": events}}
	var out bytes.Buffer
	err := WriteEventsReport(context.Background(), &out, EventsReport{
		ReportOptions: reportOptions(t, api), Session: "sess-1", NoTools: true,
		Columns: []string{"duration", "#"}, Sort: "DURATION:desc",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, lines := reportLines(t, out.String())
	want := []string{"DURATION▼  #", "    400ms  1", "    300ms  2", "    200ms  3"}
	if !slices.Equal(lines, want) {
		t.Errorf("report =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

func TestWriteEventsReport_RefusesAWrongRequest(t *testing.T) {
	api := &fakeSessionAPI{sessions: []session.SessionSummary{{ID: "aaaa-1234"}, {ID: "bbbb-1234"}},
		events: map[string][]pipeline.SessionEvent{}}
	for _, tc := range []struct {
		name  string
		r     EventsReport
		usage bool
		hint  bool
	}{
		{"unknown column", EventsReport{Session: "aaaa-1234", Columns: []string{"#", "nope"}}, true, false},
		{"a column twice", EventsReport{Session: "aaaa-1234", Columns: []string{"cost", "COST"}}, true, false},
		{"sort on #", EventsReport{Session: "aaaa-1234", Sort: "#"}, true, false},
		{"sort direction", EventsReport{Session: "aaaa-1234", Sort: "cost:up"}, true, false},
		{"an ambiguous end", EventsReport{Session: "1234"}, true, false},
		{"no such session", EventsReport{Session: "zzzz"}, false, false},
		{"the start of an id", EventsReport{Session: "aaaa-12"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.r.ReportOptions = reportOptions(t, api)
			err := WriteEventsReport(context.Background(), &bytes.Buffer{}, tc.r)
			var usage *ReportUsageError
			if got := errors.As(err, &usage); got != tc.usage || err == nil {
				t.Fatalf("err = %v, usage error %v, want %v", err, got, tc.usage)
			}
			if !tc.usage && !errors.Is(err, ErrReportNoSession) {
				t.Errorf("err = %v, want ErrReportNoSession", err)
			}
			if tc.hint != strings.Contains(fmt.Sprint(err), "starts with it") {
				t.Errorf("err = %v, want a hint %v", err, tc.hint)
			}
		})
	}
}

func TestWriteReportTable(t *testing.T) {
	cols := []reportColumn{{title: "NAME"}, {title: "N", right: true}, {title: "NOTE"}}
	rows := []table.Row{
		{"a", "1", "x"},
		{"bb↳", "100", ""},
		{"a section row wider than every column"},
		{"c", "a spanning cell"},
		{"esc\x1b[31m", "7", "y"},
	}
	var out bytes.Buffer
	if err := writeReportTable(&out, cols, rows); err != nil {
		t.Fatal(err)
	}
	// The section row and the spanning cell widen no column. The escape byte prints as U+FFFD.
	want := strings.Join([]string{
		"NAME        N  NOTE",
		"a           1  x",
		"bb↳       100",
		"a section row wider than every column",
		"c         a spanning cell",
		"esc\ufffd[31m    7  y",
		"",
	}, "\n")
	if out.String() != want {
		t.Errorf("table =\n%s\nwant\n%s", out.String(), want)
	}
}

// The sessions report's catalog is the pane's columns, in the pane's order. A pane column missing
// here could not be asked for, and would drop out of the default report.
func TestSessionsReportColumns_AreThePanes(t *testing.T) {
	built := reportSessionsModel().buildSessionsRows(sessionsLayout{whole: true, every: true})
	var pane, catalog []string
	for _, c := range built.cols {
		pane = append(pane, headerTitle(c))
	}
	for _, c := range sessionsReportColumns {
		catalog = append(catalog, c.title)
	}
	if !slices.Equal(pane, catalog) {
		t.Errorf("columns:\npane    %v\ncatalog %v", pane, catalog)
	}
}

// Without --columns the report is the pane's table: building every column to choose from changes
// no cell, and the columns the pane leaves out for this list (SERVER) stay out.
func TestWriteSessionsReport_DefaultIsThePanesTable(t *testing.T) {
	m := reportSessionsModel()
	def := m.buildSessionsRows(sessionsLayout{whole: true})
	cols := make([]reportColumn, len(def.cols))
	for i, c := range def.cols {
		cols[i] = reportColumn{title: strings.TrimSpace(c.Title), right: sessionsRightAligned[headerTitle(c)]}
	}
	var want, got bytes.Buffer
	if err := writeReportTable(&want, cols, def.rows); err != nil {
		t.Fatal(err)
	}
	every := m.buildSessionsRows(sessionsLayout{whole: true, every: true})
	if err := writeSessionsTable(&got, every, m.paneSessionsColumns(), nil, false); err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Errorf("report =\n%s\nwant the pane's table\n%s", got.String(), want.String())
	}
	if strings.Contains(sessionsLines(got.String())[0], "SERVER") {
		t.Errorf("header = %q, want no SERVER: the proxy routes between no servers", sessionsLines(got.String())[0])
	}
}

// --columns prints the columns named, in that order, one the pane leaves out included. --sort
// orders a figure as a number and UPDATED by time, whether or not the column prints, and ties keep
// the pane's order in either direction.
func TestWriteSessionsReport_ColumnsAndSort(t *testing.T) {
	api := &fakeSessionAPI{sessions: []session.SessionSummary{
		{ID: "aaaa", Agent: "claude-code", UpdatedAt: tlAt(-90), TotalTokens: 9_000, CostMicros: 120_000},
		{ID: "bbbb", Agent: "claude-code", UpdatedAt: tlAt(-7200), TotalTokens: 41_200_000, CostMicros: 32_150_000},
		{ID: "cccc", Agent: "claude-code", UpdatedAt: tlAt(-5), TotalTokens: 950_000, CostMicros: 7_000_000},
		{ID: "dddd", Agent: "claude-code", UpdatedAt: tlAt(-30), TotalTokens: 950_000, CostMicros: 7_000_000},
	}}
	for _, tc := range []struct {
		name    string
		columns []string
		sort    string
		// head is the header's names, nil for any; ids the rows' sessions, nil for the pane's order.
		head, ids []string
	}{
		{"the pane's columns and order", nil, "", nil, nil},
		// "$7.00" sorts above "$32.15" as text. cccc and dddd tie.
		{"cost, descending", []string{"session", "COST", "tokens"}, "cost:desc",
			[]string{"SESSION", "COST▼", "TOKENS"}, []string{"bbbb", "cccc", "dddd", "aaaa"}},
		// "41.2M" sorts below "9.0k" as text.
		{"tokens, which do not print", []string{"session"}, "tokens",
			[]string{"SESSION"}, []string{"aaaa", "cccc", "dddd", "bbbb"}},
		// "5s ago" sorts above "2h ago" as text, and so does "30s ago" above "1m ago".
		{"updated", []string{"session", "updated"}, "UPDATED:desc",
			[]string{"SESSION", "UPDATED▼"}, []string{"cccc", "dddd", "aaaa", "bbbb"}},
		// One agent, so the pane shows no AGENT.
		{"agent, which the pane leaves out", []string{"agent", "session"}, "",
			[]string{"AGENT", "SESSION"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := writeSessions(t, api, SessionsReport{Columns: tc.columns, Sort: tc.sort})
			head := strings.Fields(lines[0])
			if tc.head != nil && !slices.Equal(head, tc.head) {
				t.Errorf("header = %q, want %q", head, tc.head)
			}
			if tc.columns == nil && slices.Contains(head, "AGENT") {
				t.Errorf("header = %q: the pane shows AGENT only for two agents", head)
			}
			at := slices.IndexFunc(head, func(h string) bool { return strings.HasPrefix(h, "SESSION") })
			var ids []string
			for _, l := range lines[1:] {
				ids = append(ids, strings.Fields(l)[at])
			}
			want := tc.ids
			if want == nil {
				want = []string{"aaaa", "bbbb", "cccc", "dddd"}
			}
			if !slices.Equal(ids, want) {
				t.Errorf("rows = %q, want %q\n%s", ids, want, strings.Join(lines, "\n"))
			}
		})
	}
}

func TestCheckSessionsReport_RefusesAWrongRequest(t *testing.T) {
	for _, tc := range []struct {
		r  SessionsReport
		in string
	}{
		{SessionsReport{Columns: []string{"session", "nope"}}, `unknown column "nope"; the columns are SESSION, TITLE,`},
		{SessionsReport{Columns: []string{"cost", "COST"}}, "column COST is named twice"},
		{SessionsReport{Columns: []string{"saved", "SAVED~"}}, "column SAVED is named twice"},
		{SessionsReport{Sort: "cost:down"}, "the direction is asc or desc"},
		{SessionsReport{Sort: "nope:desc"}, `--sort: unknown column "nope"`},
	} {
		err := CheckSessionsReport(tc.r)
		var usage *ReportUsageError
		if !errors.As(err, &usage) || !strings.Contains(err.Error(), tc.in) {
			t.Errorf("%+v: err = %v, want a usage error saying %q", tc.r, err, tc.in)
		}
	}
	// The names a shell passes as typed: CTX for CTX(1M), and SAVED for SAVED~.
	for _, r := range []SessionsReport{
		{Columns: []string{"ctx", "saved"}, Sort: "Ctx:desc"},
		{Columns: []string{"CTX(1M)", "SAVED~"}, Sort: "saved~"},
	} {
		if err := CheckSessionsReport(r); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
}

// --skip-summary prints the table alone.
func TestWriteEventsReport_SkipSummary(t *testing.T) {
	api := &fakeSessionAPI{sessions: []session.SessionSummary{{ID: "sess-1"}},
		events: map[string][]pipeline.SessionEvent{"sess-1": exchanges(t, 2)}}
	var out bytes.Buffer
	err := WriteEventsReport(context.Background(), &out, EventsReport{ReportOptions: reportOptions(t, api),
		Session: "sess-1", NoTools: true, SkipSummary: true, Columns: []string{"#", "method"}})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "#  METHOD") {
		t.Errorf("report =\n%s\nwant the header and two rows", out.String())
	}
}

// A row's sort figures are the ones its cells show, the bucket folded into a session included,
// and every row has them: the pending buckets, which print last, too.
func TestBuildSessionsRows_KeysAreTheRowsFigures(t *testing.T) {
	built := reportSessionsModel().buildSessionsRows(sessionsLayout{whole: true, every: true})
	if len(built.keys) != len(built.rows) {
		t.Fatalf("%d keys for %d rows", len(built.keys), len(built.rows))
	}
	at := func(id string) sessionKeys {
		t.Helper()
		i := slices.Index(built.ids, id)
		if i < 0 {
			t.Fatalf("no row for %s", id)
		}
		return built.keys[i]
	}
	// $32.16 and 41.2M: the session's own, and the cent and 100 tokens of its folded bucket.
	main := at("f3617c19-7424-4008-8224-7f90dfbc34d1")
	if !main.updated.Equal(tlAt(-2*3600)) || main.events != 1366 || main.tokens != 41_200_100 ||
		main.cost != 32_160_000 || main.saved != 1_250_000 || main.prompt != 120_000 {
		t.Errorf("main = %+v", main)
	}
	if u := at("33333333-units").units; u != 963_200 {
		t.Errorf("units = %d, want 963,200", u)
	}
	if b := at("pending:claude-code@4242.1700000000"); b.events != 3 {
		t.Errorf("the pending bucket's events = %d, want 3", b.events)
	}
	if c := at("44444444-cached"); c.events != len(trExchange(1, -400, "")) || !c.updated.IsZero() {
		t.Errorf("the cached row = %+v, want its held events and no update time", c)
	}
}
