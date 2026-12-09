package peerproc

import (
	"context"
	"errors"
	"log/slog"
	"testing"
)

// The first refusal is the one kept: every later one says the same, and replacing it
// would move the time the report gives for when naming stopped.
func TestNoteExeRefused_KeepsTheFirst(t *testing.T) {
	resetExeRefused()
	t.Cleanup(resetExeRefused)
	if _, ok := ExeRefused(); ok {
		t.Fatal("a refusal before any was noted")
	}
	first := errors.New("operation not permitted")
	noteExeRefused(41, first, "allow it")
	noteExeRefused(42, errors.New("later"), "other advice")
	r, ok := ExeRefused()
	if !ok || r.PID != 41 || !errors.Is(r.Err, first) || r.Advice != "allow it" || r.At.IsZero() {
		t.Fatalf("ExeRefused() = %+v, %v; want pid 41's refusal, with its advice and a time", r, ok)
	}
}

// warnCount counts the WARN records a logger receives.
type warnCount struct{ n *int }

func (warnCount) Enabled(context.Context, slog.Level) bool { return true }
func (h warnCount) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		*h.n++
	}
	return nil
}
func (h warnCount) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h warnCount) WithGroup(string) slog.Handler      { return h }

// The CLI commands that share procInfo (cortex exec's ownership check, the opencode probe)
// must not print a WARN about client programs and the bridge CA: only a process that
// turned it on with WarnExeRefusals, the proxy, logs it. Both record the refusal.
func TestNoteExeRefused_WarnsOnlyWhenTurnedOn(t *testing.T) {
	resetExeRefused()
	t.Cleanup(resetExeRefused)
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	n := 0
	slog.SetDefault(slog.New(warnCount{&n}))

	noteExeRefused(41, errors.New("operation not permitted"), "allow it")
	if _, ok := ExeRefused(); !ok || n != 0 {
		t.Fatalf("without WarnExeRefusals: recorded = %v, warnings = %d; want recorded and no warning", ok, n)
	}

	resetExeRefused()
	WarnExeRefusals()
	noteExeRefused(41, errors.New("operation not permitted"), "allow it")
	noteExeRefused(42, errors.New("later"), "allow it")
	if _, ok := ExeRefused(); !ok || n != 1 {
		t.Fatalf("with WarnExeRefusals: recorded = %v, warnings = %d; want recorded and exactly one warning", ok, n)
	}
}
