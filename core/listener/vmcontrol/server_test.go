//go:build unix

package vmcontrol

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
)

// These tests drive the control server the way vmpool's client does: one
// framed request, one framed reply, the Register fd riding the sendmsg. They
// are the in-tree stand-ins for moca's own control tests (same semantics,
// different repo — the module boundary is why they live here at all).

// testClient is a minimal control client: synchronous round trips, no
// reconnect logic. Calls are sequential; each sends one frame and reads one.
type testClient struct {
	t    *testing.T
	conn *net.UnixConn
}

func dialControl(t *testing.T, path string) *testClient {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	tc := &testClient{t: t, conn: c.(*net.UnixConn)}
	t.Cleanup(func() { _ = tc.conn.Close() })
	return tc
}

func (tc *testClient) call(req *ControlRequest, fd int) *ControlReply {
	tc.t.Helper()
	if err := writeFrame(tc.conn, marshalControlRequest(req), fd); err != nil {
		tc.t.Fatal(err)
	}
	body, fds, err := readFrame(tc.conn)
	if err != nil {
		tc.t.Fatal(err)
	}
	closeFDs(fds) // replies never carry fds
	rep, err := decodeControlReply(body)
	if err != nil {
		tc.t.Fatal(err)
	}
	return rep
}

func (tc *testClient) register(vm, sid string, grant []byte, f *os.File) *ControlReply {
	tc.t.Helper()
	fd := -1
	if f != nil {
		fd = int(f.Fd())
	}
	return tc.call(&ControlRequest{Register: &Register{VmID: vm, Sid: sid, Grant: grant}}, fd)
}

// handover registers vm the way vmpool does: ln.File() dups the fd, the
// SCM_RIGHTS send duplicates it again into the server, and once the reply is
// in the test closes both of its own copies. From then on the handler's
// listener is the only thing keeping the socket alive — which is what the
// refuses-new-dials assertions below depend on, and what moca's harness does.
func (tc *testClient) handover(vm, sid string, ln *net.UnixListener) *ControlReply {
	tc.t.Helper()
	f, err := ln.File()
	if err != nil {
		tc.t.Fatal(err)
	}
	rep := tc.register(vm, sid, nil, f)
	_ = f.Close()
	_ = ln.Close()
	return rep
}

func (tc *testClient) unregister(vm string) *ControlReply {
	tc.t.Helper()
	return tc.call(&ControlRequest{Unregister: &Unregister{VmID: vm}}, -1)
}

// ownedVM is one (control connection, vm_id) binding key, as the server hands
// it to the Handler.
type ownedVM struct {
	owner ConnKey
	vm    string
}

// recordingHandler is a Handler that records calls, for the semantics that are
// the server's to enforce. It is called from the server's goroutines, so
// everything it touches is locked, and it owns its listeners the way the real
// handler does — closing them on Unregister — so a socket really does stop
// accepting once its binding is gone.
type recordingHandler struct {
	mu           sync.Mutex
	registered   []ownedVM
	unregistered []ownedVM
	lns          map[ownedVM]net.Listener
	// unregisteredCh is signalled after each Unregister.
	unregisteredCh chan struct{}
	// onUnregistered, when set, runs at the end of each Unregister.
	onUnregistered func()
}

func newRecordingHandler() *recordingHandler {
	return &recordingHandler{lns: map[ownedVM]net.Listener{}, unregisteredCh: make(chan struct{}, 1)}
}

func (h *recordingHandler) Register(owner ConnKey, vmID, _ string, _ []byte, ln net.Listener) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := ownedVM{owner, vmID}
	h.registered = append(h.registered, k)
	h.lns[k] = ln
	return nil
}

func (h *recordingHandler) Unregister(owner ConnKey, vmID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	k := ownedVM{owner, vmID}
	h.unregistered = append(h.unregistered, k)
	if ln := h.lns[k]; ln != nil {
		_ = ln.Close()
		delete(h.lns, k)
	}
	select {
	case h.unregisteredCh <- struct{}{}:
	default:
	}
	if h.onUnregistered != nil {
		h.onUnregistered()
	}
	return nil
}

func (h *recordingHandler) calls() (registered, unregistered []ownedVM) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.registered), slices.Clone(h.unregistered)
}

// held is the set of bindings the handler holds now.
func (h *recordingHandler) held() []ownedVM {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []ownedVM
	for k := range h.lns {
		out = append(out, k)
	}
	return out
}

// accepts reports whether the vm socket at path takes a new connection.
func accepts(path string) bool {
	c, err := net.Dial("unix", path)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// requireUnixBind skips the test when this environment refuses to bind Unix
// sockets — the macOS seatbelt sandbox does, and no flag inside the session
// lifts it. CI's Linux runners bind fine. The control channel is Unix-only by
// construction (SCM_RIGHTS, peer credentials), so there is no fallback path to
// test through; the registry's behavior is covered separately over TCP.
func requireUnixBind(t *testing.T) {
	t.Helper()
	path := filepath.Join(shortDir(t, "bindprobe", len("/probe.sock")), "probe.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Skipf("unix socket bind unavailable in this environment: %v", err)
	}
	_ = ln.Close()
}

// newTestServer starts a control server on a fresh socket, admitting this
// process's uid (overridable), and returns it with the socket path.
func newTestServer(t *testing.T, h Handler, allowedUIDs ...int) (*Server, string) {
	t.Helper()
	requireUnixBind(t)
	path := filepath.Join(shortDir(t, "ectl", len("/control.sock")), "control.sock")
	if len(allowedUIDs) == 0 {
		allowedUIDs = []int{os.Getuid()}
	}
	srv, err := NewServer(path, allowedUIDs, h)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv, path
}

// vmSocket binds a listener the way vmpool does, on a path the test's guests
// can dial. Unlink-on-close is off so the path survives the test closing its
// own copy after a successful handover.
func vmSocket(t *testing.T, name string) (*net.UnixListener, string) {
	t.Helper()
	requireUnixBind(t)
	path := filepath.Join(shortDir(t, "vmsock", 1+len(name)), name)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	return ln, path
}

func TestServerRegisterUnregister(t *testing.T) {
	h := newRecordingHandler()
	_, path := newTestServer(t, h)
	tc := dialControl(t, path)

	ln, _ := vmSocket(t, "vm-a.sock")
	if rep := tc.handover("vm-a", "sid-a", ln); !rep.Ok {
		t.Fatalf("register: %s: %s", rep.Code, rep.Message)
	}
	if rep := tc.unregister("vm-a"); !rep.Ok {
		t.Fatalf("unregister: %s: %s", rep.Code, rep.Message)
	}
	registered, unregistered := h.calls()
	if len(registered) != 1 || registered[0].vm != "vm-a" {
		t.Errorf("registered %v, want [vm-a]", registered)
	}
	if len(unregistered) != 1 || unregistered[0] != registered[0] {
		t.Errorf("unregistered %v, want %v", unregistered, registered)
	}
}

// An unknown uid is closed without a reply: the peer learns nothing about the
// gate, not even that there is one to fail.
func TestServerUIDGate(t *testing.T) {
	h := newRecordingHandler()
	_, path := newTestServer(t, h, os.Getuid()+1000) // nobody
	tc := dialControl(t, path)

	_ = writeFrame(tc.conn, marshalControlRequest(&ControlRequest{Register: &Register{VmID: "vm-a"}}), -1)
	if _, _, err := readFrame(tc.conn); err == nil {
		t.Fatal("unauthorized peer got a reply")
	}
	if registered, _ := h.calls(); len(registered) != 0 {
		t.Errorf("handler ran for an unauthorized peer: %v", registered)
	}
}

func TestServerRegisterWithoutFD(t *testing.T) {
	h := newRecordingHandler()
	_, path := newTestServer(t, h)
	tc := dialControl(t, path)

	rep := tc.register("vm-a", "sid-a", nil, nil)
	if rep.Ok || rep.Code != CodeBadRequest || rep.Message != "register carries no fd" {
		t.Fatalf("got %+v, want bad_request \"register carries no fd\"", rep)
	}
}

// Bindings are owned by the connection that registered them: when vmpool's
// connection dies, its VMs are unregistered even though nobody sent an
// Unregister — a crashed vmpool cannot leave the proxy serving VMs nobody
// manages.
func TestServerDropConnUnbinds(t *testing.T) {
	h := newRecordingHandler()
	_, path := newTestServer(t, h)
	tc := dialControl(t, path)

	ln, sockPath := vmSocket(t, "vm-a.sock")
	if rep := tc.handover("vm-a", "sid-a", ln); !rep.Ok {
		t.Fatalf("register: %s", rep.Message)
	}

	_ = tc.conn.Close() // vmpool goes away
	<-h.unregisteredCh
	_, unregistered := h.calls()
	if len(unregistered) != 1 || unregistered[0].vm != "vm-a" {
		t.Fatalf("unregistered %v, want [vm-a]", unregistered)
	}
	// The socket the VM dialed refuses new connections once the binding is gone.
	if c, err := net.Dial("unix", sockPath); err == nil {
		_ = c.Close()
		t.Error("vm socket still accepts after dropConn")
	}
}

// A redialled vmpool registers its VMs again on a new connection before the
// proxy sees the old one die. The new binding sits next to the stale one; the
// stale one goes only when its own connection closes.
func TestServerRedialKeepsBothBindings(t *testing.T) {
	h := newRecordingHandler()
	_, path := newTestServer(t, h)
	tc1 := dialControl(t, path)

	ln1, sock1 := vmSocket(t, "vm-a.sock")
	if rep := tc1.handover("vm-a", "sid-a", ln1); !rep.Ok {
		t.Fatalf("first register: %s", rep.Message)
	}

	tc2 := dialControl(t, path)
	ln2, sock2 := vmSocket(t, "vm-a-new.sock")
	if rep := tc2.handover("vm-a", "sid-a", ln2); !rep.Ok {
		t.Fatalf("redial register: %s: %s", rep.Code, rep.Message)
	}
	if !accepts(sock1) || !accepts(sock2) {
		t.Errorf("after the redial register: sock1 accepts %v, sock2 accepts %v, want both", accepts(sock1), accepts(sock2))
	}
	if _, unregistered := h.calls(); len(unregistered) != 0 {
		t.Errorf("unregistered %v, want none", unregistered)
	}

	_ = tc1.conn.Close()
	<-h.unregisteredCh
	if accepts(sock1) {
		t.Error("stale vm socket still accepts after its connection closed")
	}
	if !accepts(sock2) {
		t.Error("new vm socket refuses after the old connection closed")
	}
}

// Two control connections bind the same vm_id. An Unregister on one, in
// either order, and the close of one, leave the other's binding alone.
func TestServerSameVMOnTwoConnections(t *testing.T) {
	for _, first := range []int{0, 1} {
		t.Run(fmt.Sprintf("unregister on tc%d", first+1), func(t *testing.T) {
			h := newRecordingHandler()
			_, path := newTestServer(t, h)
			tcs := []*testClient{dialControl(t, path), dialControl(t, path)}
			var socks []string
			for i, tc := range tcs {
				ln, sock := vmSocket(t, fmt.Sprintf("vm-3-%d.sock", i))
				if rep := tc.handover("vm-3", fmt.Sprintf("s%d", i+1), ln); !rep.Ok {
					t.Fatalf("tc%d register: %s: %s", i+1, rep.Code, rep.Message)
				}
				socks = append(socks, sock)
			}
			other := 1 - first
			if rep := tcs[first].unregister("vm-3"); !rep.Ok {
				t.Fatalf("unregister: %s: %s", rep.Code, rep.Message)
			}
			if accepts(socks[first]) {
				t.Errorf("tc%d's socket still accepts after its Unregister", first+1)
			}
			if !accepts(socks[other]) {
				t.Errorf("tc%d's socket refuses after tc%d's Unregister", other+1, first+1)
			}

			// tc<first> binds vm-3 again, then closes: only its own binding goes.
			select {
			case <-h.unregisteredCh: // the Unregister above
			default:
			}
			ln, sock := vmSocket(t, "vm-3-again.sock")
			if rep := tcs[first].handover("vm-3", "s3", ln); !rep.Ok {
				t.Fatalf("register again: %s: %s", rep.Code, rep.Message)
			}
			_ = tcs[first].conn.Close()
			<-h.unregisteredCh
			if accepts(sock) {
				t.Errorf("tc%d's socket still accepts after its connection closed", first+1)
			}
			if !accepts(socks[other]) {
				t.Errorf("tc%d's socket refuses after tc%d closed", other+1, first+1)
			}
		})
	}
}

func TestServerDuplicateOnSameConnection(t *testing.T) {
	h := newRecordingHandler()
	_, path := newTestServer(t, h)
	tc := dialControl(t, path)

	ln, _ := vmSocket(t, "vm-3.sock")
	if rep := tc.handover("vm-3", "s1", ln); !rep.Ok {
		t.Fatalf("first register: %s", rep.Message)
	}
	ln2, _ := vmSocket(t, "vm-3-again.sock")
	if rep := tc.handover("vm-3", "s2", ln2); rep.Ok || rep.Code != CodeDuplicateVM {
		t.Fatalf("got %+v, want duplicate_vm", rep)
	}
}

// After moca's test of the same name (remote-worker/internal/egress/control
// rebind_test.go): the old connection's close, racing the new connection's
// Register of the same vm_id, must not take the new binding with it.
func TestReRegisterRacingADroppedConnectionEndsBound(t *testing.T) {
	h := newRecordingHandler()
	_, path := newTestServer(t, h)
	tc1 := dialControl(t, path)
	ln1, _ := vmSocket(t, "vm-3-old.sock")
	if rep := tc1.handover("vm-3", "s1", ln1); !rep.Ok {
		t.Fatalf("tc1 register: %s", rep.Message)
	}
	tc2 := dialControl(t, path)
	ln2, sock2 := vmSocket(t, "vm-3-new.sock")
	if rep := tc2.handover("vm-3", "s1", ln2); !rep.Ok {
		t.Fatalf("tc2 register: %s: %s", rep.Code, rep.Message)
	}

	_ = tc1.conn.Close()
	<-h.unregisteredCh
	if !accepts(sock2) {
		t.Error("tc2's socket refuses after tc1 closed")
	}
	registered, _ := h.calls()
	want := registered[len(registered)-1] // tc2's Register
	if held := h.held(); len(held) != 1 || held[0] != want {
		t.Errorf("handler holds %v, want exactly tc2's %v", held, want)
	}
}

func TestServerRegisterEmptySid(t *testing.T) {
	h := newRecordingHandler()
	_, path := newTestServer(t, h)
	tc := dialControl(t, path)

	ln, sock := vmSocket(t, "vm-a.sock")
	rep := tc.handover("vm-a", "", ln)
	if rep.Ok || rep.Code != CodeBadRequest || rep.Message != "empty sid" {
		t.Fatalf("got %+v, want bad_request \"empty sid\"", rep)
	}
	if registered, _ := h.calls(); len(registered) != 0 {
		t.Errorf("handler ran for an empty sid: %v", registered)
	}
	if accepts(sock) {
		t.Error("the refused register's socket still accepts")
	}
}

// The malformed-frame test above needs the reply read inline; this keeps its
// assertion honest by checking the reply really was a refusal.
func TestServerMalformedFrameReply(t *testing.T) {
	h := newRecordingHandler()
	_, path := newTestServer(t, h)
	tc := dialControl(t, path)

	if err := writeFrame(tc.conn, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, -1); err != nil {
		t.Fatal(err)
	}
	body, fds, err := readFrame(tc.conn)
	if err != nil {
		t.Fatal(err)
	}
	closeFDs(fds)
	rep, err := decodeControlReply(body)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Ok || rep.Code != CodeBadRequest || rep.Message != "malformed request" {
		t.Fatalf("got %+v, want bad_request \"malformed request\"", rep)
	}
	// The connection survives a bad frame: the next request still answers.
	ln, _ := vmSocket(t, "vm-ok.sock")
	if rep := tc.handover("vm-ok", "sid", ln); !rep.Ok {
		t.Fatalf("register after malformed frame: %s", rep.Message)
	}
}

// TestIsTemporaryAccept: the accept loop must retry what clears on its own and
// return only what does not. A returned error reaches fatalf, which exits the
// process and takes every VM's egress with it, so an EMFILE on a proxy holding
// a listener per VM must not be fatal (#1569 review). It lives in this
// unix-tagged file because isTemporaryAccept does; an untagged home broke the
// non-unix test build with `undefined: isTemporaryAccept` (#1569 review).
func TestIsTemporaryAccept(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"EMFILE: this process is out of fds", syscall.EMFILE, true},
		{"ENFILE: the system is", syscall.ENFILE, true},
		{"ECONNABORTED: peer gave up mid-handshake", syscall.ECONNABORTED, true},
		{"EINTR", syscall.EINTR, true},
		{"wrapped EMFILE", fmt.Errorf("accept: %w", syscall.EMFILE), true},
		{"EINVAL is permanent", syscall.EINVAL, false},
		{"a plain error is permanent", errors.New("boom"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTemporaryAccept(tc.err); got != tc.want {
				t.Errorf("isTemporaryAccept(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// close_flushes_the_sink_after_unregister: Close hands every binding to
// Unregister first and closes the sink closer only after the last one is
// done, so the audit lines the unregistrations queue are flushed (#2089).
func TestServerCloseFlushesSinkAfterUnregister(t *testing.T) {
	h := newRecordingHandler()
	srv, path := newTestServer(t, h)
	unregDone := make(chan struct{}, 1)
	h.onUnregistered = func() { unregDone <- struct{}{} }
	closer := &recordingCloser{after: unregDone}
	srv.SetSinkCloser(closer)
	tc := dialControl(t, path)

	ln, _ := vmSocket(t, "vm-a.sock")
	if rep := tc.handover("vm-a", "sid-a", ln); !rep.Ok {
		t.Fatalf("register: %s", rep.Message)
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if !closer.closed {
		t.Error("Close did not close the sink closer")
	}
	if !closer.sawUnregister {
		t.Error("sink closer ran before Unregister")
	}
	if _, unregistered := h.calls(); len(unregistered) != 1 {
		t.Errorf("unregistered %v, want the one binding", unregistered)
	}
}

// recordingCloser records that Close ran, and checks while closing that
// Unregister had already finished.
type recordingCloser struct {
	after         chan struct{}
	closed        bool
	sawUnregister bool
}

func (c *recordingCloser) Close() error {
	select {
	case <-c.after:
		c.sawUnregister = true
	default:
	}
	c.closed = true
	return nil
}
