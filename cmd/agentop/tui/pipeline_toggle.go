package tui

import (
	"bytes"
	"context"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
	"github.com/rossoctl/cortex/cmd/agentop/edit"
)

// noEditTarget is why e and O do nothing, and how to give them a pipeline to change.
const noEditTarget = "no pipeline to edit here — run `cortex observe --kubernetes` to pick a pod, " +
	"or point cortex at a Cortex running on this machine"

// toggledMsg is a plugin turned on or off in a fetched pipeline, for the edit's diff.
type toggledMsg struct {
	gen     int
	name    string
	on      bool
	fetched *edit.FetchedPipeline
	subtree []byte // the pipeline after the change; nil when it changes nothing
	err     error
}

// togglePlugin turns the highlighted plugin off when it runs and on when it does not, through
// the same diff and y as e.
func (m *model) togglePlugin() tea.Cmd {
	p := m.selectedPlugin()
	if p == nil {
		return nil
	}
	store, statusURL := m.pipelineStore()
	if store == nil {
		m.refuse(noEditTarget)
		return nil
	}
	if m.editState.phase != editPhaseDone {
		return nil
	}
	gen := m.editState.generation + 1
	m.editState = editState{phase: editPhaseFetching, generation: gen, store: store, statusURL: statusURL, toggle: true}
	return toggleCmd(m.ctx, gen, store, p.Name, p.Direction == "", catalogPlugins(m.catalog))
}

// toggleCmd fetches the pipeline from store and turns name on or off in it.
func toggleCmd(ctx context.Context, gen int, store edit.Store, name string, on bool, catalog []apiclient.PluginCatalogEntry) tea.Cmd {
	return func() tea.Msg {
		msg := toggledMsg{gen: gen, name: name, on: on}
		fp, err := store.Fetch(ctx)
		if err != nil {
			msg.err = err
			return msg
		}
		toggle := edit.DisablePlugin
		if on {
			toggle = edit.EnablePlugin
		}
		out, err := toggle(fp.InnerYAML, name, catalog)
		if err == nil && !bytes.Equal(out, fp.InnerYAML) {
			var start, end int
			if start, end, err = edit.FindPipelineRange(out); err == nil {
				msg.subtree = out[start:end]
			}
		}
		msg.fetched, msg.err = fp, err
		return msg
	}
}

// showToggle puts a toggledMsg up for review, as reviewEdit does an edit from $EDITOR.
func (m *model) showToggle(msg toggledMsg) {
	if msg.gen != m.editState.generation || m.editState.phase != editPhaseFetching {
		return
	}
	switch {
	case msg.err != nil:
		m.editState.phase = editPhaseError
		m.editState.err = msg.err.Error()
	case msg.subtree == nil:
		state := "off"
		if msg.on {
			state = "on"
		}
		m.setFlash(msg.name + " is already " + state)
		m.editState = editState{phase: editPhaseDone, generation: m.editState.generation}
	default:
		m.editState.fetched = msg.fetched
		m.reviewEdit(msg.subtree)
	}
}
