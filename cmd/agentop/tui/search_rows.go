package tui

import "github.com/rossoctl/cortex/cmd/agentop/tui/table"

// noLimit is the width a cell function is handed for its full value: wider than anything
// agentop draws, and named so a call site says "no limit" rather than a width someone chose.
// Only for functions that cut to a width; never for one that pads to it.
const noLimit = 1 << 16

// rowBuilder builds one table row's cells and, while a search is set, their full values in
// step with them, so no cell can be added to a row without the search knowing what it holds.
// full is lazy: without a search no full value is computed.
//
// A whole builder (newWholeRowBuilder) builds the row `agentop report` prints instead: each cut
// cell is its full value, the one the search reads, and no cell is padded.
type rowBuilder struct {
	row   table.Row
	full  *table.SearchRow
	whole bool
}

func newRowBuilder(searching bool) rowBuilder {
	if searching {
		return rowBuilder{full: &table.SearchRow{}}
	}
	return rowBuilder{}
}

// newWholeRowBuilder is a builder of whole values, for a report: it has no width to cut a cell
// to, and it aligns its own columns.
func newWholeRowBuilder() rowBuilder {
	return rowBuilder{whole: true}
}

// cell adds a cell drawn whole.
func (b *rowBuilder) cell(shown string) {
	b.row = append(b.row, shown)
	if b.full != nil {
		b.full.Cells = append(b.full.Cells, "")
	}
}

// right adds a cell drawn whole, right-aligned in w columns. A whole row leaves it unpadded.
func (b *rowBuilder) right(shown string, w int) {
	if b.whole {
		b.cell(shown)
		return
	}
	b.cell(padLeft(shown, w))
}

// cut adds a cell the pane cut to fit, drawn as shown, whose full value full returns. A whole
// row holds the full value.
func (b *rowBuilder) cut(shown string, full func() string) {
	if b.whole {
		b.row = append(b.row, full())
		return
	}
	b.row = append(b.row, shown)
	if b.full != nil {
		b.full.Cells = append(b.full.Cells, full())
	}
}

// dropped records the full value of a column the pane had no room to draw.
func (b *rowBuilder) dropped(full func() string) {
	if b.full != nil {
		b.full.Dropped = append(b.full.Dropped, full())
	}
}

func (b *rowBuilder) searchRow() table.SearchRow {
	if b.full == nil {
		return table.SearchRow{}
	}
	return *b.full
}
