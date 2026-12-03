package portable

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Descriptor is <dir>/portable.json: what a portable directory is.
//
// Its job is PROOF OF AUTHORSHIP. `--portable rm` does an os.RemoveAll of a path derived
// from $PWD, and a descriptor that parses in this schema is what makes that defensible.
// So it is written before the proxy boots -- a start that then fails on a port still
// leaves a directory `rm` can prove it owns -- and a directory without one is never
// deleted and never adopted.
//
// THE TYPE AND THE READER LIVE HERE, in the write-free package, and the WRITER lives in
// cmd/cortex. Reading is not writing, and both halves of the product need to read one:
// the client commands to find the ports, `rm` to prove ownership, the server to notice
// that the directory has been copied.
type Descriptor struct {
	// Dir is the directory THE CONFIG'S PATHS CURRENTLY POINT AT, not "where this file
	// is". The two are the same until somebody copies the directory, and then the
	// difference is the whole point: it is what makes a copy detectable instead of
	// silently writing to the original, whose absolute paths the copied config still
	// carries (core refuses a relative cost ledger, archive or CA directory).
	Dir string `json:"dir"`
	// PID is the serving process. cortex.pid holds the same number, written by the same
	// function from the same os.Getpid(): one fact recorded in two places is how two
	// places come to disagree.
	PID int `json:"pid"`
	// Version is the build that created the directory.
	Version string `json:"version"`
	// Addresses are the pinned addresses, so a client need not re-derive them -- and so
	// that a run with a moved port block is still discoverable by one that does not know
	// the base.
	Addresses map[string]string `json:"addresses"`
	// PortBase is the first of the five ports. Recorded rather than inferred from
	// Addresses, which carries display text for the pinned-and-never-bound one.
	PortBase int `json:"port_base"`
	// CreatedAt is when the directory was first created; it never changes.
	CreatedAt time.Time `json:"created_at"`
	// Schema is this file's shape. A descriptor whose schema this build does not know is
	// treated as unreadable, so the directory is refused rather than adopted -- an
	// adopted directory is one `rm` would delete.
	Schema int `json:"schema"`
}

// Schema is the descriptor shape this build writes and reads.
const Schema = 1

// Marshal renders d for writing. Here rather than in the writer so that the reader and
// the writer cannot disagree about the encoding.
func (d Descriptor) Marshal() ([]byte, error) {
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// ReadDescriptor reads a descriptor, refusing one this build cannot understand.
func ReadDescriptor(path string) (Descriptor, error) {
	b, err := os.ReadFile(path) //nolint:gosec // a path derived from $PWD by this process
	if err != nil {
		return Descriptor{}, err
	}
	var d Descriptor
	if err := json.Unmarshal(b, &d); err != nil {
		return Descriptor{}, err
	}
	if d.Schema != Schema || strings.TrimSpace(d.Dir) == "" {
		return Descriptor{}, fmt.Errorf("%s: schema %d is not the %d this build writes",
			path, d.Schema, Schema)
	}
	return d, nil
}

// PortsOf is the block a directory's descriptor records, and whether it had one. A
// descriptor from a build that did not record a base answers the default block, which is
// the only block such a build could have used.
func (d Descriptor) PortsOf() Ports {
	if d.PortBase <= 0 {
		return DefaultPorts()
	}
	return PortsFrom(d.PortBase)
}
