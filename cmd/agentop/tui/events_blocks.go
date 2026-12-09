package tui

import (
	"fmt"

	"github.com/rossoctl/cortex/cmd/agentop/money"
	"github.com/rossoctl/cortex/core/cost/event"
	"github.com/rossoctl/cortex/core/cost/pricing"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/pipeline"
)

// subagentBlock is one subagent's share of the events pane (#1047): the rows its
// requests produced, grouped under a collapsible header anchored at the first of
// them, so an agent's fan-out can be read as one line — or opened, when the
// question is which of two subagents is the slow or costly one.
//
// Membership is STRICT: a row belongs to the block its `subagent` field names, and
// a row naming no agent is the main conversation's and stays top-level. Rows the
// header can't attribute — an opaque CONNECT, whose CONNECT carries no agent-id
// header — stay top-level too, because folding unattributed rows in by
// time-contiguity would misfile the main conversation's rows that interleave with
// a subagent's.
type subagentBlock struct {
	id string
	// rows indexes cellContexts, in arrival order — the same population the row loop
	// renders, so the header's rollup counts what expanding would show.
	rows []int
	// tokens and cost are the block's rollup, from the same readings the TOKENS
	// and COST cells sort by (rowTokens / rowCostUSD). A request whose response
	// has not landed contributes nothing yet, like its cells.
	tokens int
	cost   float64
	// aside is the block's cost that is not money (exchangeAside), by basis: beside cost, never
	// in it.
	aside usage.Counts
	// msgs is the block's exchange count — the unit the # column numbers member
	// rows in, so the header's rollup and the last row's number agree.
	msgs int
	// anchored is set when the header has been emitted for this rebuild, so the
	// header lands at the block's FIRST surviving row and never before it.
	anchored bool
	// subtask is set when a member row is a Bob subtask; bob when a member row
	// carries any subagentKind, which only a Bob child does (#1803).
	subtask, bob bool
	// members is cc.row of each member, in rows order.
	members []eventRow
	// open is what this build shows for the block. Set where the header is emitted.
	open bool
	// extra is the search matches this build's header holds beyond its one stop.
	extra int
}

// headerText is the block's collapsible line: the rollup the issue asked for —
// how many messages, how many tokens, what cost — behind the label. The caller
// wraps it in a one-cell table.Row (rendered as a section row spanning every
// column) and hands the SAME string to the search, so what the header displays
// is what the search matches — the label alone would hide the rollup figures
// from it. The count is in the # column's unit (exchanges, numbered from 1
// inside the block), so the rollup and the rows it summarizes cannot disagree.
// matches is the number of search matches in the hidden rows of a closed block;
// when it is over 0, the text ends with " · 1 match" or " · N matches" (#2450).
func (b *subagentBlock) headerText(label string, open bool, matches int) string {
	glyph := "▸"
	if open {
		glyph = "▾"
	}
	unit := "msgs"
	if b.msgs == 1 {
		unit = "msg"
	}
	// As the sessions COST: a block with no money shows its aside alone.
	cost := formatUSDTotal(b.cost)
	if aside := money.CostAside(b.aside, pricing.CurrencyUSD); aside != "" {
		if b.cost == 0 {
			cost = aside
		} else {
			cost += " + " + aside
		}
	}
	text := fmt.Sprintf("%s─ %s · %d %s · %s tok · %s",
		glyph, label, b.msgs, unit, humanizeCount(int64(b.tokens)), cost)
	switch {
	case matches == 1:
		text += " · 1 match"
	case matches > 1:
		text += fmt.Sprintf(" · %d matches", matches)
	}
	return text
}

// subagentLabel names a block. The wire carries only the 16-hex id, so a label a
// human can act on comes from the harvested meta.json for this session
// (SessionMetadata.Subagents), falling back to the raw id for everything the
// harvest cannot name — a teammate, a non-Claude-Code agent, a stale harvest.
// Description first: it is the one Claude Code shows in its own tree, and the
// type alone ("general-purpose") answers less than the id does about WHICH
// general-purpose agent this was. A Bob child has no harvest, so its kind names
// it ("subtask <id>" or "subagent <id>"). A Claude Code block keeps the raw id.
func (m *model) subagentLabel(id string, subtask, bob bool) string {
	if info, ok := m.sessionsData[m.selectedSess].Subagents[id]; ok {
		if info.Description != "" {
			return sanitizeLabel(info.Description)
		}
		if info.AgentType != "" {
			return sanitizeLabel(info.AgentType)
		}
	}
	switch {
	case subtask:
		return "subtask " + id
	case bob:
		return "subagent " + id
	}
	return id
}

// blockOpen reports whether a block's rows are shown. Collapsed is the default —
// the issue's motivating case is an agent whose subagents drown the conversation,
// so the pane opens quiet and Enter buys the detail. A Bob subtask opens by
// default: it is a section of the main conversation, not a side agent (#1803).
// subagentOpen holds the operator's choice and overrides either default. A search
// does not change it (#2450): a closed block's header shows its match count.
func (m *model) blockOpen(id string, subtask bool) bool {
	if v, ok := m.subagentOpen[id]; ok {
		return v
	}
	return subtask
}

// rowQuiet reports whether row j is background traffic: no plugin acted on it or on its
// partner. An unbridged CONNECT has no invocations, so it is quiet unless a gate denied it.
func rowQuiet(ctxs []cellContext, partner map[int]int, j int) bool {
	return eventInactive(ctxs[j].invs) && !partnerActive(ctxs, partner, j)
}

// collectSubagentBlocks groups the rows by their `subagent` field. Nil when no row
// names one, which is every session without Claude Code or Bob subagents — those
// rebuild exactly as before.
func (m *model) collectSubagentBlocks(ctxs []cellContext) map[string]*subagentBlock {
	var blocks map[string]*subagentBlock
	for j, cc := range ctxs {
		id := cc.row.event.Subagent
		if id == "" {
			continue
		}
		if blocks == nil {
			blocks = make(map[string]*subagentBlock)
		}
		b := blocks[id]
		if b == nil {
			b = &subagentBlock{id: id}
			blocks[id] = b
		}
		b.rows = append(b.rows, j)
		b.members = append(b.members, cc.row)
		b.tokens += rowTokens(cc)
		// By the record's basis, as exchangeAside labels it.
		ev, _ := event.Record(exchangeResp(cc.row))
		switch micros := pricing.MicrosOrZero(rowCostUSD(cc)); {
		case ev.IsMoney():
			b.cost += rowCostUSD(cc)
		case ev.Basis == event.BasisSubscriptionEquivalent:
			b.aside.CostAPIEquivalentMicros += micros
		default:
			b.aside.CostUnknownMicros += micros
		}
		if k := cc.row.event.SubagentKind; k != "" {
			b.bob = true
			b.subtask = b.subtask || k == pipeline.SubagentKindSubtask
		}
	}
	return blocks
}

// toggleSubagentBlock flips the block under the events cursor, if the cursor is
// on a header row. Reports whether it acted, so the caller can skip the
// detail-pane open that Enter otherwise means on this pane.
func (m *model) toggleSubagentBlock() bool {
	b, ok := m.headerRows[m.eventsTbl.Cursor()]
	if !ok {
		return false
	}
	if m.subagentOpen == nil {
		m.subagentOpen = make(map[string]bool)
	}
	m.subagentOpen[b.id] = !m.blockOpen(b.id, b.subtask)
	m.rebuildEventsTable()
	return true
}
