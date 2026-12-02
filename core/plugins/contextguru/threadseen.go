package contextguru

import (
	"database/sql"
	"log/slog"
	"sync"
)

// threadSeenTable is Cortex's own table for the restart-grace record (rossoctl/cortex#2277 item
// 1): a thread's last real activity (a finished request or a keep-alive ping), keyed by the exact
// string modes.Tracker itself builds (thread.Key(session, threadID)).
//
// It lives in the same SQLite file as context-guru's own session_state table (p.stateDB) because
// that is the one place Cortex already keeps state across a restart or a config reload. But
// context-guru's own store.Disk never reads or writes this table: its prefix allowlist
// (store.StatePrefixes) is fixed, so a record under any other prefix stays in memory only and is
// lost on a restart -- the review finding on #2295 that this file fixes.
const threadSeenTable = "cortex_contextguru_thread_seen"

// threadSeenTables remembers, per *sql.DB, whether threadSeenTable already exists. Several plugin
// instances can share one handle (a config reload keeps the draining instance's handle open
// alongside the new one -- see stateDBs in statedb.go), so this runs CREATE TABLE once per
// handle, not once per instance.
var (
	threadSeenTablesMu sync.Mutex
	threadSeenTables   = map[*sql.DB]bool{}
)

// ensureThreadSeenTable makes threadSeenTable on db if it is not there yet, and reports whether db
// now has it. Fails open: a database that cannot create it is logged once and treated as absent,
// same as no state database at all (lastThreadSeen and markThreadSeen then do nothing, and
// modes.Tracker's own #759 start-time rule answers instead).
func ensureThreadSeenTable(db *sql.DB) bool {
	threadSeenTablesMu.Lock()
	defer threadSeenTablesMu.Unlock()
	if threadSeenTables[db] {
		return true
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ` + threadSeenTable + ` (
		thread_key TEXT PRIMARY KEY,
		at_ms INTEGER NOT NULL
	)`); err != nil {
		slog.Warn("context-guru: the restart-grace table could not be created; "+
			"a thread's real activity will not survive a restart or a config reload", "error", err)
		return false
	}
	threadSeenTables[db] = true
	return true
}
