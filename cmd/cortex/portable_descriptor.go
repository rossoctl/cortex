package main

import (
	"fmt"
	"os"
	"time"

	"github.com/rossoctl/cortex/core/portable"
)

// writePortableDescriptor writes the descriptor and the pid file, from one os.Getpid().
func writePortableDescriptor(p portable.Paths, ports portable.Ports) error {
	created := time.Now().UTC()
	if old, err := portable.ReadDescriptor(p.Descriptor); err == nil && !old.CreatedAt.IsZero() {
		created = old.CreatedAt // first creation, never updated
	}
	d := portable.Descriptor{
		Dir:     p.Dir,
		PID:     os.Getpid(),
		Version: version,
		Addresses: map[string]string{
			"forward_proxy":     portable.Addr(ports.Forward),
			"session_api":       portable.Addr(ports.SessionAPI),
			"stats":             portable.Addr(ports.Stats),
			"health":            portable.Addr(ports.Health),
			"transparent_proxy": portable.Addr(ports.Transparent) + " (pinned, never bound)",
		},
		PortBase:  ports.Base,
		CreatedAt: created,
		Schema:    portable.Schema,
	}
	b, err := d.Marshal()
	if err != nil {
		return fmt.Errorf("portable mode: %w", err)
	}
	if err := os.WriteFile(p.Descriptor, b, 0o600); err != nil {
		return fmt.Errorf("portable mode: %w", err)
	}
	// The pid file, named cortex.pid rather than .pid: greppable, says what it belongs
	// to if seen on its own, and a second dotfile inside a dot-directory is a file
	// people stop seeing.
	//
	// It looks redundant beside the descriptor's PID field and is not, because of where
	// this runs: INSIDE A macOS SEATBELT SANDBOX A PROCESS CANNOT SEE PROCESSES OUTSIDE
	// IT, so "find the server and stop it" has no answer from the process table -- `ps
	// -A` prints nothing and `ps -p <pid>` answers "operation not permitted" while the
	// ports are plainly bound. The ports here are pinned, so a stray server does not
	// merely look untidy: it blocks the next start outright.
	if err := os.WriteFile(p.PID, []byte(fmt.Sprintf("%d\n", d.PID)), 0o600); err != nil {
		return fmt.Errorf("portable mode: %w", err)
	}
	return nil
}

// removePortablePIDFile deletes the pid file on a clean shutdown. A file naming a dead
// process -- or worse, a pid the OS has since reused -- misleads more than no file does.
func removePortablePIDFile(p portable.Paths) {
	if err := os.Remove(p.PID); err != nil && !os.IsNotExist(err) {
		return
	}
}
