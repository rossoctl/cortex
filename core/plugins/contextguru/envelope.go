package contextguru

import (
	"github.com/rossoctl/accountant"
	"github.com/rossoctl/accountant/host/wire"
	"github.com/rossoctl/context-guru/expand"
)

// The envelope is the part of a request the engine's own operation list does not describe: the
// tools array and the system section. apply changes it in several places — toolschema and
// toolfilter rewrite or drop declarations, headttl relabels a mark to 1h — and reports none of
// them in apply.Result.Trace.Ops. The library's sum check then fails on the tools or system
// section and the request is recorded with no saving.
//
// envelopeOps reports each change from the two bodies instead: the body this plugin was handed
// and the body it returns. It calls accountant/host/wire.EnvelopeOps (accountant#150, PR #169),
// with the same operator prefix (context-guru.<component>) and the same ChangeID namespace
// (cg:) this plugin always used, so the two hosts attribute and replay the same change alike —
// the context-guru proxy reads this plugin's ops exactly as it reads its own
// (proxy/accountant_envelope.go).
//
// Tool deferral's edits are reported by deferOps (tooldefer.go): its names list as a message op,
// and its tools change read against the billed body, with the proxy's re-attribution
// (accrec.EnvelopeOpsFor) ported as deferEnvelopeOps.
//
// EnvelopeOps also books the top-level cache_control relabel to 1h (automatic caching), which this
// plugin's own hand-written reporter never covered (rossoctl/cortex#2278) — switching to it closes
// that gap. It also keys a system block's in-place rewrite and relabel ChangeID by the block's own
// index, not only by its text hash, so two blocks with the same text keep two ChangeIDs — a fix
// this plugin's hand-written reporter never had (found during context-guru#1622's review).
const (
	envelopeOperatorPrefix = "context-guru."
	envelopeChangeNS       = "cg:"
)

// adjudicateToolName is context-guru's internal/adjudicate.ToolName, which an outside module
// cannot import.
const adjudicateToolName = "context_guru_adjudicate"

// envelopeOwner names the operator of an ADDED tools declaration. expand and adjudicate inject a
// declaration under a name only they use; every other tools change is wire.EnvelopeOps' default
// attribution (toolschema for a rewrite, toolfilter for a removal).
func envelopeOwner(name string) (string, bool) {
	switch name {
	case expand.ToolName:
		return "expand", true
	case adjudicateToolName:
		return "adjudicate", true
	}
	return "", false
}

// envelopeOps lists the operations that explain the tools and system sections' difference between
// in and out. It returns nil when either body has no conversation. On the Responses wire the
// system section is instructions.
func envelopeOps(in, out []byte) []accountant.Operation {
	return wire.EnvelopeOps(in, out, envelopeOperatorPrefix, envelopeChangeNS, envelopeOwner)
}
