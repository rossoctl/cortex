//go:build windows

package cli

import "io/fs"

// ownedByMe is true on Windows, where a file's owner is not a uid and a user's temp
// directory is not shared with other users.
func ownedByMe(fs.FileInfo) bool { return true }
