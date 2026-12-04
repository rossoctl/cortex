# Keep the Bytes a Client Sends Behind Its CONNECT: Implementation Plan (#2363)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** When a client sends bytes in the same write as its `CONNECT`, Cortex sends those bytes to the upstream (opaque tunnel) or to the TLS bridge.

**Architecture:** `handleConnect` (`core/listener/forwardproxy/tunnel.go:534`) drops the `*bufio.ReadWriter` that `Hijack` returns. Its reader can hold bytes that `net/http` read past the request head. Keep it. If `Reader.Buffered() > 0`, wrap `clientConn` in the existing `peekedConn` (`sniff.go:152`) so that every later read (TLS-bridge peek, `bridgeServe`, `tunnelOrDial`, `tunnel`) gets those bytes first.

**Tech Stack:** Go, `net/http`, `bufio`.

**Spec:** issue #2363 (https://github.com/rossoctl/cortex/issues/2363). Parent: #2042.

## Global Constraints

- Log with `log/slog`.
- Tests wait on events, not on the clock (CONTRIBUTING.md "Tests and time"). The `check-test-timing` pre-commit hook enforces this. No `time.Sleep`, no polls.
- Sign off each commit (`git commit -s`). End each commit message with `Assisted-By: Claude (Anthropic AI) <noreply@anthropic.com>`.
- From `core/`: `GOWORK=off go vet ./...` and `gofmt -l .` must be clean.

## Decisions

- **Wrap with `peekedConn`, do not read from `brw.Reader` past its buffer.** After `Hijack`, a read from the hijacked `bufio.Reader` that goes past its buffer calls `net/http`'s `connReader`, which must not be used after a hijack. So take only the buffered bytes: `head, _ := brw.Reader.Peek(brw.Reader.Buffered())`, then `clientConn = &peekedConn{Conn: clientConn, r: bufio.NewReader(io.MultiReader(bytes.NewReader(head), clientConn))}`.
- **Wrap after `enableKeepalive(clientConn)`.** `enableKeepalive` type-asserts `*net.TCPConn`; a wrapper would make it a no-op.
- **Wrap only when `Buffered() > 0`.** The common path keeps the raw conn, so its behaviour does not change.
- `peekedConn` already has `CloseWrite` and `Peek`, so `tunnel`'s half-close and the bridge branch's second `peekedConn` wrap work on top of it. No new type.

## Review Focus

1. Pipelined bytes, then the client half-closes: the upstream gets the bytes, then EOF. Covered by the opaque subtests (the client calls `CloseWrite`).
2. Pipelined bytes with the bridge on but the port not bridged: the bridge branch's `Peek(5)` reads through the replay. Covered by the subtest "bridge on, port not bridged".
3. Pipelined TLS ClientHello on a bridged port: the bridge terminates TLS. Covered by the bridged subtest.
4. Fewer than 5 pipelined bytes with the bridge on: the peek gets them, then waits for the rest from the socket. Use a 64-byte payload in the opaque subtests; this case needs no extra test, because `io.MultiReader` continues to the socket.
5. A client that pipelines nothing: no wrap. Existing tests (`TestTunnel_BehavesLikeADirectConnection`, `TestConnectBridge`) cover it.

---

### Task T1: Keep the hijack buffer on the CONNECT path

**Depends on:** none.

**Files:**
- Modify: `core/listener/forwardproxy/tunnel.go:534-552` (the `Hijack` call and the code after `enableKeepalive(clientConn)`)
- Create: `core/listener/forwardproxy/connect_pipelined_test.go`

**Interfaces:**
- Consumes (existing test helpers, same package): `connectServer(t, store, bridge) *Server` (`tunnelreason_integration_test.go:268`), `connectProxy(t, s) (addr string, done <-chan struct{})` and `waitDone(t, done)` (`tunnelclose_test.go:75,123`), `bridgeEngine(t, originPort int, upstreamCA []byte) *tlsbridge.Engine` (`tunnelclose_test.go:400`), `serveOnce(t, serve func(net.Conn) string) (addr string, got <-chan string)` and `readCount` (`tunnelbehaviour_test.go:126,136`), `portOf(authority) int` (`tunnel.go`), `bufferedConn{Conn, r}` (`tlsbridge_integration_test.go:501`), `certPEM(*httptest.Server) []byte` (`redirect_test.go:177`).
- Produces: nothing that other tasks use.

- [ ] **Step 1: Write the failing test `TestHandleConnect_KeepsPipelinedBytes`** in `connect_pipelined_test.go`.

  Helper in the same file: `dialPipelined(t *testing.T, proxyAddr, target string, after []byte) net.Conn` dials the proxy and writes `"CONNECT <target> HTTP/1.1\r\nHost: <target>\r\n\r\n"` plus `after` in ONE `Write` call. It does not read the `200`.

  Opaque subtests, table over `{"bridge off", nil}` and `{"bridge on, port not bridged", bridgeEngine(t, 443, nil)}`:
  - `payload := bytes.Repeat([]byte("p"), 64)`.
  - `origin, got := serveOnce(t, func(c net.Conn) string { b, err := io.ReadAll(c); if err != nil { return err.Error() }; return string(b) })`.
  - `store := session.New(5*time.Minute, 100, 0)`; `defer store.Close()`; `s := connectServer(t, store, engine)`; `addr, done := connectProxy(t, s)`. (No existing test passes a nil store, so do not pass one.)
  - `c := dialPipelined(t, addr, origin, payload)`; then `c.(*net.TCPConn).CloseWrite()`.
  - Read the response with `http.ReadResponse(bufio.NewReader(c), nil)`; assert `StatusCode == 200`.
  - Assert `<-got == string(payload)`. Close `c`, then `waitDone(t, done)`.

  Bridged subtest ("bridge on, port bridged"):
  - Origin: `httptest.NewTLSServer` that writes `OK-PIPELINED` on `/x`. `target := strings.TrimPrefix(origin.URL, "https://")`. Engine: `bridgeEngine(t, portOf(target), certPEM(origin))` (`certPEM` is in `redirect_test.go:177`). Same store and proxy setup as the opaque subtests.
  - Client: a `net.Conn` wrapper type `pipelineConn` whose first `Write` sends the CONNECT head plus the bytes that `crypto/tls` writes (the ClientHello) in one `Write` on the socket, and whose `Read` first consumes the `200` with `http.ReadResponse` on a `bufio.Reader` and then reads from that reader (same idea as `bufferedConn`).
  - `tls.Client(pipelineConn, &tls.Config{ServerName: "127.0.0.1", RootCAs: pool, NextProtos: []string{"http/1.1"}})`; Build `pool := x509.NewCertPool(); pool.AppendCertsFromPEM(engine.CAPEM)` first. `Handshake()` must succeed.
  - Write `GET /x` from a goroutine and read the response with `http.ReadResponse` (the same split as `TestConnectBridge`, because the bridge does an upstream round-trip). Assert body `OK-PIPELINED`.

- [ ] **Step 2: Run it and see it fail**

  Run (from `core/`): `GOWORK=off go test -timeout 60s -run TestHandleConnect_KeepsPipelinedBytes ./listener/forwardproxy/`
  Expected: the opaque subtests FAIL with an origin body of `""` (the payload is lost and the half-close reaches the origin). The bridged subtest hangs until `-timeout` (the ClientHello is lost); this is the expected failure for it.

- [ ] **Step 3: Implement the fix in `handleConnect`**

  Change `clientConn, _, err := w.(http.Hijacker).Hijack()` to keep `brw`. After `enableKeepalive(clientConn)` and before the `200` write, wrap as the "Decisions" section says. Add a one-line comment: `net/http can read past the CONNECT head; replay those bytes before the socket.` Add `bytes` and `io` imports if `tunnel.go` does not have them.

- [ ] **Step 4: Run the test and see it pass; mutation-check**

  Run: `GOWORK=off go test -race -timeout 120s ./listener/forwardproxy/` from `core/`. Expected: PASS.
  Mutation check: put the `_` back in the `Hijack` call, run Step 2's command, and see the failures that Step 2 lists. Restore the fix.

- [ ] **Step 5: Lint and commit**

  From `core/`: `GOWORK=off go vet ./...` and `gofmt -l listener/forwardproxy` (no output).
  `git add core/listener/forwardproxy/tunnel.go core/listener/forwardproxy/connect_pipelined_test.go`
  `git commit -s -m "Fix: Keep the bytes a client sends behind its CONNECT"` with the body `Fixes #2363.` and the `Assisted-By` trailer.

## PRs

| PR | Title | Parent | Tasks | estLines |
|---|---|---|---|---|
| P1 | `Fix: Keep the bytes a client sends behind its CONNECT` | none | T1 | 180 |

## Gate

Run from the worktree root:

```sh
cd core && GOWORK=off go vet ./... && test -z "$(gofmt -l .)" && GOWORK=off go test -race -timeout 300s ./listener/forwardproxy/... && cd .. && pre-commit run --from-ref 9cc4f9b3b283f334761f2b287fedc6180b1def7d --to-ref HEAD
```

The vet and gofmt steps were run on the unchanged base on 2026-12-04. Both are clean.

## For a human after review

- Run moca's conformance case `connect_tunnel_opaque` (moca `remote-worker/egress/conformance/cases.go:645-690`) against `hostegress` built from P1, with the local DNS probe from #2042 "Measured". Expected: no `pipelined bytes: ... i/o timeout`. The case can still fail later on the audit fields that #2089 adds. Needs T1.
