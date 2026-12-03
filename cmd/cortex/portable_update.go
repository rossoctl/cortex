package main

import (
	"io"

	cli "github.com/rossoctl/cortex/cmd/agentop/cli"
	"github.com/rossoctl/cortex/core/portable"
)

// portablePaths is the directory this process is serving from, in portable mode. The
// zero value otherwise, which is what the shutdown path tests before touching it.
var portablePaths portable.Paths

// portableUpdateCheck is the daily "is there a newer release?" offer, run between setup
// and serve -- before any port is bound, so an accepted update is a plain syscall.Exec
// with nothing to unwind.
//
// A one-line wrapper because the implementation lives in cmd/agentop/cli, where the
// release download and verification already do: stageRelease checks each tarball's
// SHA-256 against the release's checksums.txt and extracts it under a path-traversal
// rule, and latestRelease reads the Latest redirect. A second copy here would be a second
// set of decisions about what a valid release is.
//
// done is true when the caller must stop: the binary has been replaced and either exec'd
// (which does not return) or, on Windows, needs a manual restart.
func portableUpdateCheck(stdout io.Writer, stdin io.Reader, p portable.Paths, unattended bool) (int, bool) {
	return cli.PortableUpdateCheck(stdout, stdin, p, unattended)
}
