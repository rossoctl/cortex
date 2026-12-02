package contextguru

import (
	"database/sql"
	"log/slog"
	"strings"
	"sync"

	cgstore "github.com/rossoctl/context-guru/store"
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

// eraseThreadSeen removes session's own row and every one of its threads (thread.Key(session,
// threadID) is session itself for the primary thread, or session + "\x00" + threadID otherwise
// -- thread.Key's own rule) from threadSeenTable on db. Called from EraseSession (erase.go), so
// erasing a session also erases this record, as docs/session-api.md promises for every other
// piece of per-session state in context-guru-state.db (review finding on #2295: this table was
// the one exception).
//
// The prefix match runs in Go, not SQL: SQLite's length() and substr() measure a TEXT value up to
// its first embedded NUL, not its real byte length (confirmed against modernc.org/sqlite v1.64.0
// -- hex() shows the full stored bytes, length() does not), so a WHERE clause built on them silently
// missed every non-primary thread (thread_key session + "\x00" + threadID). This reads the whole
// table, which erase can afford: it is pruned (pruneThreadSeen) and is a rare, non-request-path
// call.
func eraseThreadSeen(db *sql.DB, session string) error {
	if db == nil || session == "" || !ensureThreadSeenTable(db) {
		return nil
	}
	rows, err := db.Query(`SELECT thread_key FROM ` + threadSeenTable)
	if err != nil {
		return err
	}
	prefix := session + "\x00"
	var match []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return err
		}
		if k == session || strings.HasPrefix(k, prefix) {
			match = append(match, k)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, k := range match {
		if _, err := db.Exec(`DELETE FROM `+threadSeenTable+` WHERE thread_key = ?`, k); err != nil {
			return err
		}
	}
	return nil
}

// eraseAllThreadSeen empties threadSeenTable on db. Called from EraseAllSessions (erase.go).
func eraseAllThreadSeen(db *sql.DB) error {
	if db == nil || !ensureThreadSeenTable(db) {
		return nil
	}
	_, err := db.Exec(`DELETE FROM ` + threadSeenTable)
	return err
}

// pruneThreadSeen deletes every row older than cgstore.DefaultDiskRetention, the same lifetime
// docs/context-guru-plugin.md promises for every row in context-guru-state.db -- without this,
// threadSeenTable gained one row per (session, thread) ever seen and never lost one (review
// finding on #2295). Called once per instance, from Init, not on every write: the table only
// grows between restarts and reloads, so pruning at that cadence is enough. nowMs is the caller's
// own clock (p.wallNow, so a test can move it), not time.Now, so a test that sets an old nowMs
// cannot have its own fixture pruned out from under it.
func pruneThreadSeen(db *sql.DB, nowMs int64) {
	if db == nil || !ensureThreadSeenTable(db) {
		return
	}
	cutoff := nowMs - cgstore.DefaultDiskRetention.Milliseconds()
	if cutoff <= 0 {
		return
	}
	if _, err := db.Exec(`DELETE FROM `+threadSeenTable+` WHERE at_ms < ?`, cutoff); err != nil {
		slog.Warn("context-guru: could not prune the restart-grace table", "error", err)
	}
}
