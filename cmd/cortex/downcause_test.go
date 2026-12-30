package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	cli "github.com/rossoctl/cortex/cmd/agentop/cli"
)

// exitWith returns the error that cmd.Wait gives for a child that exits with code.
func exitWith(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	if err == nil {
		t.Fatalf("exit %d gave no error", code)
	}
	return err
}

func TestDownCause_PortInUse(t *testing.T) {
	// The child exits 3 for any listener it cannot bind, not only the forward address.
	last := `level=ERROR msg="cannot start: another process already holds this address" listener=session-api address=127.0.0.1:47601`
	c := classifyDown(exitWith(t, exitPortInUse), "", last, t.TempDir())
	if c.reason != "Cortex cannot start: port in use" {
		t.Errorf("reason = %q", c.reason)
	}
	for _, want := range []string{"another process holds an address Cortex needs", "address=127.0.0.1:47601", cli.EscapeCommand} {
		if !strings.Contains(c.body, want) {
			t.Errorf("body = %q, want it to contain %q", c.body, want)
		}
	}
	if strings.Contains(c.body, "47600") {
		t.Errorf("body = %q names the forward address, which is free", c.body)
	}
	if c := classifyDown(exitWith(t, exitPortInUse), "", "", t.TempDir()); !strings.Contains(c.body, "another process holds an address Cortex needs. ") {
		t.Errorf("body with no last line = %q", c.body)
	}
}

func TestDownCause_ConfigDoesNotLoad(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".cortex", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("mode: [\nlistener: {\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := classifyDown(exitWith(t, 1), path, "", home)
	if c.reason != "Cortex cannot start: config error" {
		t.Errorf("reason = %q", c.reason)
	}
	for _, want := range []string{"config error in ~/.cortex/config.yaml: ", cli.EscapeHint} {
		if !strings.Contains(c.body, want) {
			t.Errorf("body = %q, want it to contain %q", c.body, want)
		}
	}
}

func TestDownCause_LastLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	writeProxyConfig(t, path, anyPort)
	c := classifyDown(exitWith(t, 1), path, "level=ERROR msg=boom", "")
	if c.reason != "Cortex cannot start" {
		t.Errorf("reason = %q", c.reason)
	}
	if want := "Cortex cannot start: the proxy exits at start: level=ERROR msg=boom. Fix it, or " + cli.EscapeHint; c.body != want {
		t.Errorf("body = %q, want %q", c.body, want)
	}
	if c := classifyDown(exitWith(t, 1), path, "", ""); !strings.HasPrefix(c.body, "Cortex cannot start: the proxy exits at start. ") {
		t.Errorf("body with no last line = %q", c.body)
	}
}

func TestDownCause_LongCauseIsCapped(t *testing.T) {
	c := classifyDown(exitWith(t, 1), "", strings.Repeat("x", 2000), "")
	if n := strings.Count(c.body, "x"); n > downCauseMax {
		t.Errorf("the cause keeps %d bytes, want at most %d", n, downCauseMax)
	}
}

// The cause comes from the child's stderr, so it can hold any byte. The 502 must stay
// one valid HTTP response with a one-line body.
func TestFallback_CauseWithControlBytesStaysOneLine(t *testing.T) {
	c := classifyDown(exitWith(t, 1), "", "a\r\nb\x00\x7f", "")
	raw := refusalFor(&c)
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(raw)), nil)
	if err != nil {
		t.Fatalf("not a valid response: %v\n%q", err, raw)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(string(body), "\r\n\x00\x7f") {
		t.Errorf("body = %q, want one line with no control bytes", body)
	}
	if resp.ContentLength != int64(len(body)) {
		t.Errorf("Content-Length = %d, body is %d bytes", resp.ContentLength, len(body))
	}
	if n := bytes.Count(raw, []byte("HTTP/1.1 ")); n != 1 {
		t.Errorf("%d status lines, want 1:\n%q", n, raw)
	}
	if resp.Status != "502 Cortex cannot start" {
		t.Errorf("status = %q", resp.Status)
	}
}

func TestLastLineWriter(t *testing.T) {
	w := &lastLineWriter{}
	for _, s := range []string{"a\nb\n", "c", "d\n\n"} {
		if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if got := w.Line(); got != "cd" {
		t.Errorf("Line() = %q, want %q", got, "cd")
	}

	head := strings.Repeat("a", lastLineMax)
	w = &lastLineWriter{}
	_, _ = w.Write([]byte(head[:100]))
	_, _ = w.Write([]byte(head[100:] + strings.Repeat("b", 2000-lastLineMax) + "\n"))
	if got := w.Line(); got != head {
		t.Errorf("a 2000-byte line keeps %d bytes (%q...), want its first %d", len(got), got[:8], lastLineMax)
	}

	// A last line with no newline is the line the child wrote last.
	_, _ = w.Write([]byte("no newline"))
	if got := w.Line(); got != "no newline" {
		t.Errorf("Line() = %q, want the unterminated line", got)
	}
}

// The real "another Cortex holds this address" line is longer than lastLineMax with a
// long exe path. The cause must still name the listener and the address.
func TestDownCause_LongPortLineKeepsAddress(t *testing.T) {
	exe := "/Users/someone/" + strings.Repeat("x", 200) + "/bin/cortex"
	line := `time=2026-12-09T10:00:00.000-05:00 level=ERROR msg="cannot start: another Cortex already holds this address"` +
		` listener=forward address=127.0.0.1:47600 cause="listen tcp 127.0.0.1:47600: bind: address already in use"` +
		` holder_pid=4242 holder=` + exe + ` holder_parent_pid=4241` +
		` reason="a local install's ports are pinned, so two Cortex installs on one machine cannot both bind them"` +
		` fix="stop the other one — cortex service stop as the user who owns ` + exe + `, or uninstall it — and this one starts by itself once the address is free"`
	if len(line) <= lastLineMax {
		t.Fatalf("fixture: line is %d bytes, want more than %d", len(line), lastLineMax)
	}
	w := &lastLineWriter{}
	_, _ = w.Write([]byte(line + "\n"))
	c := classifyDown(exitWith(t, exitPortInUse), "", w.Line(), t.TempDir())
	for _, want := range []string{"listener=forward", "address=127.0.0.1:47600"} {
		if !strings.Contains(c.body, want) {
			t.Errorf("body = %q, want it to contain %q", c.body, want)
		}
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

func TestStderrTee_IgnoresLogError(t *testing.T) {
	l := &lastLineWriter{}
	w := stderrTee(failWriter{}, l)
	for _, s := range []string{"first\n", "fatal: port in use\n"} {
		if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v; want %d, nil", s, n, err, len(s))
		}
	}
	if got := l.Line(); got != "fatal: port in use" {
		t.Errorf("Line() = %q", got)
	}
}

func TestDownNotifier(t *testing.T) {
	t0 := time.Unix(1_000_000, 0)
	n := &downNotifier{}
	for _, step := range []struct {
		at       time.Duration
		disabled bool
		want     bool
	}{
		{0, false, false},
		{59 * time.Second, false, false},
		{60 * time.Second, false, true},
		{61 * time.Second, false, false},
		{60*time.Second + 15*time.Minute, true, false},
		{60*time.Second + 15*time.Minute, false, true},
		{60*time.Second + 16*time.Minute, false, false},
	} {
		if got := n.due(t0.Add(step.at), step.disabled); got != step.want {
			t.Errorf("due(t0+%v, disabled=%v) = %v, want %v", step.at, step.disabled, got, step.want)
		}
	}

	n.reset()
	t1 := t0.Add(time.Hour)
	if n.due(t1, false) {
		t.Error("the first call of a new episode notified")
	}
	if !n.due(t1.Add(superviseNotifyAfter), false) {
		t.Error("a new episode did not notify after superviseNotifyAfter")
	}
}

func TestNotifyOSDarwinEscapesQuotes(t *testing.T) {
	got := notifyCommand("darwin", "Cortex", `say "hi" \ ok`)
	want := []string{"osascript", "-e", `display notification "say \"hi\" \\ ok" with title "Cortex"`}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("darwin argv = %q, want %q", got, want)
	}
	got = notifyCommand("linux", "Cortex", "body")
	if want := []string{"notify-send", "Cortex", "body"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("linux argv = %q, want %q", got, want)
	}
	if got := notifyCommand("windows", "Cortex", "body"); got != nil {
		t.Errorf("windows argv = %q, want nil", got)
	}
}

// supervisorRig runs superviseChild for the cortex child on a shell script, with HOME
// moved, and reports each event of the loop on a channel.
type supervisorRig struct {
	home, addr string
	fallback   *fallbackServer
	stop       chan struct{}
	events     chan string
	done       chan error
}

func newSupervisorRig(t *testing.T) *supervisorRig {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, cortexDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &supervisorRig{home: home, addr: freeAddr(t), fallback: &fallbackServer{}}
	t.Cleanup(r.fallback.close)

	origHook := superviseEvent
	t.Cleanup(func() { superviseEvent = origHook })
	origDelay := superviseRestartDelay
	superviseRestartDelay = 0
	t.Cleanup(func() { superviseRestartDelay = origDelay })
	origAfter := superviseNotifyAfter
	superviseNotifyAfter = 0
	t.Cleanup(func() { superviseNotifyAfter = origAfter })
	origHealthy := superviseHealthyRun
	superviseHealthyRun = time.Hour
	t.Cleanup(func() { superviseHealthyRun = origHealthy })
	origNotify := notifyOS
	t.Cleanup(func() { notifyOS = origNotify })
	return r
}

// run starts the loop on a script with body. Call it after the vars are set.
func (r *supervisorRig) run(t *testing.T, body string) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "cortex.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.stop, r.events, r.done = make(chan struct{}), make(chan string), make(chan error, 1)
	stop, events := r.stop, r.events
	superviseEvent = func(e string) {
		select {
		case events <- e:
		case <-stop:
		}
	}
	spec := childSpec{name: cortexChild, path: script, fallback: r.fallback, fallbackAddr: r.addr}
	go func() { r.done <- superviseChild(spec, stop) }()
}

func (r *supervisorRig) await(t *testing.T, want string) {
	t.Helper()
	for e := range r.events {
		if e == want {
			return
		}
	}
}

func (r *supervisorRig) end(t *testing.T) {
	t.Helper()
	close(r.stop)
	if err := <-r.done; err != nil {
		t.Errorf("superviseChild: %v", err)
	}
}

func (r *supervisorRig) downFile() string {
	return filepath.Join(r.home, cortexDirName, cli.ProxyDownFile)
}

func TestSupervisor_CrashLoopSetsCauseAndNotifies(t *testing.T) {
	r := newSupervisorRig(t)
	bodies, release := make(chan string), make(chan struct{})
	notifyOS = func(title, body string) error {
		bodies <- body
		<-release
		return nil
	}
	r.run(t, "echo 'fatal: boom' >&2\nexit 1")

	// The loop waits to send its "exited" event, so the fallback is open with this
	// exit's cause.
	body := <-bodies
	for _, want := range []string{"boom", cli.EscapeCommand} {
		if !strings.Contains(body, want) {
			t.Errorf("notification = %q, want it to contain %q", body, want)
		}
	}
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("CONNECT api.anthropic.com:443 HTTP/1.1\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, _ := io.ReadAll(c)
	_ = c.Close()
	if !strings.HasPrefix(string(resp), "HTTP/1.1 502 Cortex cannot start\r\n") || !strings.HasSuffix(string(resp), body) {
		t.Errorf("fallback answer = %q, want the cause and the escape", resp)
	}
	if got, err := os.ReadFile(r.downFile()); err != nil || strings.TrimSpace(string(got)) != body {
		t.Errorf("%s = %q, %v; want the notification body", cli.ProxyDownFile, got, err)
	}
	close(r.stop)
	close(release)
	if err := <-r.done; err != nil {
		t.Errorf("superviseChild: %v", err)
	}

	// A healthy run clears the cause from the file and from the fallback.
	superviseHealthyRun = 0
	r.run(t, "exec sleep 1000")
	r.await(t, "healthy")
	r.end(t)
	if _, err := os.Stat(r.downFile()); !os.IsNotExist(err) {
		t.Errorf("%s is still there after a healthy run: %v", cli.ProxyDownFile, err)
	}
	if got := string(r.fallback.refusal()); got != string(refusalFor(nil)) {
		t.Errorf("fallback answer after a healthy run = %q, want the default", got)
	}
}

func TestSupervisor_NoNotifyWhenAgentsDisabled(t *testing.T) {
	r := newSupervisorRig(t)
	if err := os.WriteFile(filepath.Join(r.home, cortexDirName, cli.AgentsDisabledFile), []byte(`{"agents":["codex"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	notifyOS = func(string, string) error { calls.Add(1); return nil }
	r.run(t, "echo 'fatal: boom' >&2\nexit 1")
	for range 3 {
		r.await(t, "exited")
	}
	r.end(t)
	if n := calls.Load(); n != 0 {
		t.Errorf("notifyOS ran %d times while %s exists", n, cli.AgentsDisabledFile)
	}
	if _, err := os.Stat(r.downFile()); err != nil {
		t.Errorf("%s: %v; the cause is still written while agents are disabled", cli.ProxyDownFile, err)
	}
}

// A notifier that hangs must not hold the restart loop or a stop.
func TestSupervisor_StopDoesNotWaitForNotify(t *testing.T) {
	r := newSupervisorRig(t)
	entered, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	notifyOS = func(string, string) error {
		close(entered)
		<-release
		return nil
	}
	r.run(t, "echo 'fatal: boom' >&2\nexit 1")
	<-entered
	r.await(t, "exited")
	r.end(t)
}

// A grandchild that keeps the child's stderr open must not hold cmd.Wait. Without
// cmd.WaitDelay this test hangs until the go test timeout.
func TestSupervisor_LastLineDoesNotBlockWait(t *testing.T) {
	r := newSupervisorRig(t)
	notifyOS = func(string, string) error { return nil }
	origGrace := superviseStopGrace
	superviseStopGrace = time.Nanosecond
	t.Cleanup(func() { superviseStopGrace = origGrace })
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		b, _ := os.ReadFile(pidFile)
		for _, f := range strings.Fields(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	// Only the first run starts the sleep: a restart stopped before its echo would leave one
	// no cleanup finds, holding the test binary's stdout.
	r.run(t, "[ -s '"+pidFile+"' ] && exit 1\nsleep 1000 &\necho $! >> '"+pidFile+"'\nexit 1")
	r.await(t, "exited")
	r.end(t)
}
