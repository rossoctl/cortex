package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	cli "github.com/rossoctl/cortex/cmd/agentop/cli"
	"github.com/rossoctl/cortex/core/config"
)

// The supervisor tells the user why the proxy does not start. It puts the cause in the
// 502 that the fallback sends, writes it to ~/.cortex/proxy-down.txt for `cortex
// doctor`, and sends an OS notification when the proxy stays down. Each message ends
// with the escape command. Cortex never unwires an agent by itself.

const (
	// downCauseMax caps the cause in the 502 body and in the notification.
	downCauseMax = 300
	// lastLineMax caps the child's stderr line that the supervisor keeps. It keeps the
	// head, where slog writes msg, listener and address.
	lastLineMax = 512
	// notifyTimeout stops a notifier command that hangs.
	notifyTimeout = 5 * time.Second
)

// superviseNotifyAfter is how long the proxy stays down before the first notification.
// superviseNotifyEvery is the time between two notifications while it stays down.
// Vars so that tests can change them.
var (
	superviseNotifyAfter = 60 * time.Second
	superviseNotifyEvery = 15 * time.Minute
)

// downCause is why the proxy does not start: a short ASCII reason phrase for the 502
// status line, and a one-line body that ends with the escape command.
type downCause struct{ reason, body string }

// classifyDown finds the cause of one failed start of the cortex child.
func classifyDown(werr error, configPath, lastLine, home string) downCause {
	reason, cause := "Cortex cannot start", "the proxy exits at start"
	switch {
	case portInUseExit(werr):
		// The child exits 3 for any listener it cannot bind. Its last line names which.
		reason, cause = "Cortex cannot start: port in use", "another process holds an address Cortex needs"
		if lastLine != "" {
			cause += ": " + lastLine
		}
	default:
		if err := configProblem(configPath); err != nil {
			shown := configPath
			if home != "" && strings.HasPrefix(configPath, home+string(filepath.Separator)) {
				shown = "~" + configPath[len(home):]
			}
			reason, cause = "Cortex cannot start: config error", "config error in "+shown+": "+err.Error()
		} else if lastLine != "" {
			cause += ": " + lastLine
		}
	}
	return downCause{reason: reason, body: "Cortex cannot start: " + oneLine(cause) + ". Fix it, or " + cli.EscapeHint}
}

// oneLine makes the cause safe for one HTTP body line: control bytes become spaces, and
// the text stops at downCauseMax bytes.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) > downCauseMax {
		s = strings.ToValidUTF8(s[:downCauseMax], "")
	}
	return strings.TrimSpace(s)
}

// configProblem returns why the child refuses the config at path, or nil. It does the
// same steps as supervisorConfig and supervisorChildren.
func configProblem(path string) error {
	if path == "" {
		return nil
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	cfg.Mode = config.ModeProxySidecar
	config.ApplyPreset(cfg)
	return config.Validate(cfg)
}

// stderrTee copies the child's stderr to w and to l. An error from w is dropped. If
// the tee returned it, os/exec would close the pipe, and the child would die of EPIPE
// on its next log write, for example when the log disk is full.
func stderrTee(w io.Writer, l *lastLineWriter) io.Writer {
	return io.MultiWriter(ignoreErr{w}, l)
}

type ignoreErr struct{ io.Writer }

func (w ignoreErr) Write(p []byte) (int, error) {
	_, _ = w.Writer.Write(p)
	return len(p), nil
}

// lastLineWriter keeps the last non-empty line that the child writes to stderr. The
// child writes its fatal error last, so no log protocol is necessary.
type lastLineWriter struct {
	mu   sync.Mutex
	cur  []byte // the line that has no newline yet
	last string // the last complete non-empty line
}

func (w *lastLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.add(p)
			break
		}
		w.add(p[:i])
		p = p[i+1:]
		if s := strings.TrimSpace(string(w.cur)); s != "" {
			w.last = s
		}
		w.cur = w.cur[:0]
	}
	return n, nil
}

func (w *lastLineWriter) add(b []byte) {
	w.cur = append(w.cur, b[:min(len(b), max(lastLineMax-len(w.cur), 0))]...)
}

// Line returns the last non-empty line, or the line with no newline when it is not empty.
func (w *lastLineWriter) Line() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := strings.TrimSpace(string(w.cur)); s != "" {
		return s
	}
	return w.last
}

// writeDownFile writes the cause to dir/proxy-down.txt. An error is logged at DEBUG
// only: a pod has no writable home.
func writeDownFile(dir string, c downCause) {
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, cli.ProxyDownFile), []byte(c.body+"\n"), 0o600)
	}
	if err != nil {
		slog.Debug("supervisor: cannot write the down file", "dir", dir, "error", err)
	}
}

// removeDownFile removes dir/proxy-down.txt, so that no old cause stays.
func removeDownFile(dir string) {
	if err := os.Remove(filepath.Join(dir, cli.ProxyDownFile)); err != nil && !os.IsNotExist(err) {
		slog.Debug("supervisor: cannot remove the down file", "dir", dir, "error", err)
	}
}

// downNotifier decides when to send the OS notification during one failure episode.
type downNotifier struct{ since, last time.Time }

// due reports whether to notify now. The first call of an episode starts it.
func (n *downNotifier) due(now time.Time, disabled bool) bool {
	if n.since.IsZero() {
		n.since = now
	}
	if disabled || now.Sub(n.since) < superviseNotifyAfter ||
		(!n.last.IsZero() && now.Sub(n.last) < superviseNotifyEvery) {
		return false
	}
	n.last = now
	return true
}

// reset ends the episode: the proxy runs healthy.
func (n *downNotifier) reset() { *n = downNotifier{} }

// notifyCommand returns the argv that shows a notification on goos, or nil.
func notifyCommand(goos, title, body string) []string {
	switch goos {
	case "darwin":
		q := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
		return []string{"osascript", "-e",
			`display notification "` + q.Replace(body) + `" with title "` + q.Replace(title) + `"`}
	case "linux":
		return []string{"notify-send", title, body}
	}
	return nil
}

// notifyOS shows an OS notification. A var so that tests do not show one.
var notifyOS = func(title, body string) error {
	argv := notifyCommand(runtime.GOOS, title, body)
	if argv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	return exec.CommandContext(ctx, argv[0], argv[1:]...).Run() //nolint:gosec // fixed commands, body is one argument
}

// superviseEvent is called by the restart loop with "healthy" or "exited". A var so
// that tests wait on the loop, not on the clock.
var superviseEvent = func(string) {}

// downState is the cortex child's down bookkeeping in the restart loop. dir is "" when
// there is no home: then the loop writes no file and sends no notification.
type downState struct {
	dir, home string
	notifier  downNotifier
	explained bool
}

func newDownState() *downState {
	d := &downState{}
	d.home, _ = os.UserHomeDir()
	if dir, err := defaultCortexDir(); err == nil {
		d.dir = dir
	}
	return d
}

// up clears the cause: the proxy runs healthy.
func (d *downState) up(spec childSpec) {
	d.notifier.reset()
	d.explained = false
	if spec.fallback != nil {
		spec.fallback.setCause(nil)
	}
	if d.dir != "" {
		removeDownFile(d.dir)
	}
}

// down records the cause of one failed start, and notifies when it is time.
func (d *downState) down(spec childSpec, werr error, lastLine string) {
	c := classifyDown(werr, spec.configPath, lastLine, d.home)
	if spec.fallback != nil {
		spec.fallback.setCause(&c)
	}
	if !d.explained {
		d.explained = true
		slog.Error("supervisor: Cortex cannot start", "cause", c.body, "escape", cli.EscapeCommand)
	}
	if d.dir == "" {
		return
	}
	writeDownFile(d.dir, c)
	_, err := os.Stat(filepath.Join(d.dir, cli.AgentsDisabledFile))
	if d.notifier.due(time.Now(), err == nil) {
		// Not in the loop: a stop must not wait for the notifier.
		go func(notify func(title, body string) error) {
			if err := notify("Cortex", c.body); err != nil {
				slog.Debug("supervisor: cannot show the notification", "error", err)
			}
		}(notifyOS)
	}
}
