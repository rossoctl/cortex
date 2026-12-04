package tui

import (
	"bufio"
	"io"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/rossoctl/cortex/cmd/agentop/tui/table"
)

// reportColumn is one column of a plain-text report table: its heading, and whether its cells
// and its heading press against the column's right edge, as the pane's do.
type reportColumn struct {
	title string
	right bool
}

// reportColumnGap is what separates two columns of a report table.
const reportColumnGap = "  "

// writeReportTable writes rows under cols as plain text, for `agentop report`.
//
// Each column is as wide as its widest cell, measured in display columns (lipgloss.Width), so
// "↳" and "…" count as one. No cell is cut. Rows are the pane's shapes (table.Model.renderRow):
// a row of one cell under several columns is a section row, printed across the table, and the
// last cell of any other row shorter than the header spans the columns after it. A spanning cell
// does not widen the column it starts in.
//
// Every cell goes through sanitizeLabel, so a control rune or an escape sequence that reached a
// cell prints as U+FFFD rather than reaching the terminal or the file. No line ends in a space.
func writeReportTable(w io.Writer, cols []reportColumn, rows []table.Row) error {
	clean := make([][]string, len(rows))
	widths := make([]int, len(cols))
	for i, c := range cols {
		widths[i] = lipgloss.Width(c.title)
	}
	for r, row := range rows {
		cells := make([]string, min(len(row), len(cols)))
		for i := range cells {
			cells[i] = sanitizeLabel(row[i])
		}
		clean[r] = cells
		for i, cell := range cells {
			if spans(i, len(cells), len(cols)) {
				break
			}
			widths[i] = max(widths[i], lipgloss.Width(cell))
		}
	}
	bw := bufio.NewWriter(w)
	head := make([]string, len(cols))
	for i, c := range cols {
		head[i] = c.title
	}
	bw.WriteString(reportLine(head, cols, widths)) //nolint:errcheck // Flush reports it
	bw.WriteByte('\n')                             //nolint:errcheck // Flush reports it
	for _, cells := range clean {
		bw.WriteString(reportLine(cells, cols, widths)) //nolint:errcheck // Flush reports it
		bw.WriteByte('\n')                              //nolint:errcheck // Flush reports it
	}
	return bw.Flush()
}

// spans reports whether cell i of a row of n cells, under a header of cols columns, is the
// spanning last cell of a short row.
func spans(i, n, cols int) bool {
	return n < cols && i == n-1
}

// reportLine is one line of a report table: cells padded to widths, aligned the way cols says.
func reportLine(cells []string, cols []reportColumn, widths []int) string {
	var b strings.Builder
	for i, cell := range cells {
		if i > 0 {
			b.WriteString(reportColumnGap)
		}
		pad := strings.Repeat(" ", max(widths[i]-lipgloss.Width(cell), 0))
		switch {
		case spans(i, len(cells), len(cols)):
			b.WriteString(cell)
		case cols[i].right:
			b.WriteString(pad + cell)
		default:
			b.WriteString(cell + pad)
		}
	}
	return strings.TrimRight(b.String(), " ")
}
