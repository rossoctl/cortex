package main

import (
	"log/slog"

	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/session/archive"
)

// openEnvoyArchive opens the session archive and registers it on the store, so that sessions
// survive a pod restart. It runs only when session.archive.dir names a directory (raw prompts on a
// volume need that explicit choice), session.archive.enabled is not false, and a store exists. It
// returns nil otherwise. A failure to open is a warning, not a fatal error, as in cmd/cortex: the
// archive is observability. No ledger runs in this binary, so no ledger retention is passed.
func openEnvoyArchive(cfg *config.Config, sessions *session.Store) *archive.Archive {
	ac := cfg.Session.Archive
	if sessions == nil || !ac.DirSet() || (ac.Enabled != nil && !*ac.Enabled) {
		return nil
	}
	arch, err := archive.Open(ac.Dir, archive.WithRetentionDays(ac.RetentionDays), archive.WithMaxBytes(ac.MaxBytes))
	if err != nil {
		slog.Warn("session archive disabled — could not open it", "dir", ac.Dir, "error", err,
			"effect", "sessions do not survive a restart or eviction")
		return nil
	}
	sessions.AddRecorder(arch)
	st := arch.Stats()
	slog.Info("session archive enabled — sessions survive a restart and the store's eviction",
		"dir", ac.Dir, "retentionDays", st.RetentionDays, "maxBytes", st.MaxBytes, "bytes", st.Bytes,
		"holds", "raw prompts, completions and tool results; readable by anyone who can read this directory")
	return arch
}
