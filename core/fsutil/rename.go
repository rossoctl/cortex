// Package fsutil holds file operations that need care on Windows.
//
// Go opens files without FILE_SHARE_DELETE, so on Windows a file that any process has
// open cannot be renamed over: os.Rename fails with "Access is denied" (or a sharing
// violation) for as long as the reader holds it, and an open of a file that a rename is
// replacing fails with a sharing violation. A temp-and-rename save therefore fails now
// and then wherever something else reads the target: another agentop window, a running
// Cortex reloading its config, Claude Code reading its settings, a virus scanner or an
// indexer. Rename and Open retry through such a window. Elsewhere they are os.Rename and
// os.Open.
package fsutil

import "time"

// RetryWait waits between attempts on Windows; it is never called elsewhere. Exported for
// tests only: a test in a package that saves through Rename replaces it to act at the
// moment the save waits (close the reader that blocks it), instead of on a timer, and puts
// time.Sleep back after. A package variable, so a test that sets it must not run in parallel
// (t.Parallel) with any other test that saves through Rename or opens through Open.
var RetryWait = time.Sleep
