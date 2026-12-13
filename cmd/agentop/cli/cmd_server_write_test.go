package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/edit"
	"github.com/rossoctl/cortex/core/pipeline"
	"github.com/rossoctl/cortex/core/plugins/inferencerouter/routerconfig"
	"github.com/rossoctl/cortex/core/portable"
	"github.com/rossoctl/cortex/core/session"
	"github.com/rossoctl/cortex/core/sessionapi"
)

// fakeStats is a stats server whose /reload/status reports a reload at every poll,
// or, with failAfter > 0, a failed one from that poll on. It counts the polls.
type fakeStats struct {
	srv       *httptest.Server
	polls     atomic.Int32
	failAfter int32
}

func newFakeStats(t *testing.T, failAfter int32) *fakeStats {
	t.Helper()
	f := &fakeStats{failAfter: failAfter}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/reload/status" {
			http.NotFound(w, r)
			return
		}
		n := f.polls.Add(1)
		st := map[string]any{"last_success": time.Now(), "reloads_ok": 1, "reloads_failed": 0}
		if f.failAfter > 0 {
			st["last_success"] = time.Now().Add(-time.Hour)
			if n >= f.failAfter {
				st["reloads_failed"], st["last_error"] = 1, `configure "inference-router": refused`
			}
		}
		_ = json.NewEncoder(w).Encode(st)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// addr is the stats address a config names for this server.
func (f *fakeStats) addr() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func readConfig(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// stubKeyPrompt stands in for the terminal: it returns key and records the server
// name it was asked for. A test that must not prompt passes key "" and checks the
// name stayed empty.
func stubKeyPrompt(t *testing.T, key string) *string {
	t.Helper()
	var asked string
	prev := readServerKey
	readServerKey = func(name string) (string, error) { asked = name; return key, nil }
	t.Cleanup(func() { readServerKey = prev })
	return &asked
}

// stubConfirm answers the replace question with answer and counts the asks.
func stubConfirm(t *testing.T, answer bool) *int {
	t.Helper()
	var asks int
	prev := serverConfirm
	serverConfirm = func(io.Writer) bool { asks++; return answer }
	t.Cleanup(func() { serverConfirm = prev })
	return &asks
}

func TestServerAdd_CreatesTheRouterAtTheEndOfTheChain(t *testing.T) {
	stats := newFakeStats(t, 0)
	path := serverEnv(t, stats.addr(), "")
	code, out, errOut := runServerCmd(t, "sk-ete\n", "add", "ete", "https://ete.example.com/", "--main", "opus", "--helper", "haiku", "--key-stdin", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "Added ete. No agent uses it yet") || !strings.Contains(out, "cortex server use ete --agent claude-code") {
		t.Errorf("stdout:\n%s", out)
	}
	want := `      - name: tool-prune
        config:
          remove: []
      - name: inference-router
        config:
          servers:
            ete:
              url: https://ete.example.com
              key: sk-ete
              main: opus
              helper: haiku
`
	if got := readConfig(t, path); !strings.HasSuffix(got, want) {
		t.Errorf("config does not end with the new entry:\n%s", got)
	}
}

func TestServerAdd_ReadsTheKeyAtTheHiddenPrompt(t *testing.T) {
	asked := stubKeyPrompt(t, "sk-typed")
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	if code, _, errOut := runServerCmd(t, "", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--config", path); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if *asked != "ete" {
		t.Errorf("prompted for %q, want ete", *asked)
	}
	if !strings.Contains(readConfig(t, path), "key: sk-typed") {
		t.Error("the typed key was not written")
	}
}

func TestServerAdd_ReplacingAsksFirst(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	before := readConfig(t, path)

	asks := stubConfirm(t, false)
	asked := stubKeyPrompt(t, "sk-rotated")
	code, out, _ := runServerCmd(t, "", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--config", path)
	if code != exitDeclined || *asks != 1 || !strings.Contains(out, "ete is already configured (ete.example.com)") {
		t.Errorf("declined: exit %d, %d asks, stdout:\n%s", code, *asks, out)
	}
	if *asked != "" || readConfig(t, path) != before {
		t.Error("a declined replace read a key or wrote the file")
	}

	code, out, errOut := runServerCmd(t, "", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--yes", "--config", path)
	if code != 0 || *asks != 1 || !strings.Contains(out, "Replaced ete.") {
		t.Errorf("--yes: exit %d, %d asks, stdout:\n%s%s", code, *asks, out, errOut)
	}
	if got := readConfig(t, path); !strings.Contains(got, "key: sk-rotated") || strings.Contains(got, "key: sk-ete") {
		t.Errorf("the key was not rotated:\n%s", got)
	}
}

func TestServerAdd_AnUnchangedServerIsNotRewritten(t *testing.T) {
	stubConfirm(t, true)
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, out, _ := runServerCmd(t, "sk-ete", "add", "ete", "https://ete.example.com:443", "--main", "opus", "--helper", "haiku", "--key-stdin", "--yes", "--config", path)
	if code != 0 || !strings.Contains(out, "ete already has that URL, key and models; nothing to change.") {
		t.Errorf("exit %d, stdout:\n%s", code, out)
	}
}

// Two servers can have one URL, for example two teams' keys for one gateway: agentop names a
// session's server from the name the proxy records, not from the host.
func TestServerAdd_AddsASecondServerOnOneHost(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, out, errOut := runServerCmd(t, "sk-east", "add", "east", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--key-stdin", "--yes", "--config", path)
	if code != 0 || !strings.Contains(out, "Added east.") {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	got := readConfig(t, path)
	for _, name := range []string{"ete", "east"} {
		if want := "            " + name + ":\n              url: https://ete.example.com\n"; !strings.Contains(got, want) {
			t.Errorf("config has no %s on https://ete.example.com:\n%s", name, got)
		}
	}
}

func TestServerAdd_RefusesABadNameOrURLBeforeAskingForAKey(t *testing.T) {
	asked := stubKeyPrompt(t, "sk")
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	for _, args := range [][]string{
		{"add", "ETE", "https://ete.example.com"},
		{"add", "ete", "https://ete.example.com/v1/../x"},
		{"add", "ete", "https://ete.example.com:99999"},
		{"add", "ete"},
	} {
		if code, _, _ := runServerCmd(t, "", append(args, "--config", path)...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if *asked != "" {
		t.Error("asked for a key for an invalid server")
	}
}

func TestServerAdd_RefusesAKeyTheConfigLoaderWouldExpand(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	before := readConfig(t, path)
	code, _, errOut := runServerCmd(t, "sk-$HOME", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--key-stdin", "--config", path)
	if code != 1 || !strings.Contains(errOut, "the key contains $") || strings.Contains(errOut, "sk-$HOME") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

func TestServerAdd_WarnsOnPlainHTTPToAnotherMachine(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	_, _, errOut := runServerCmd(t, "sk", "add", "lan", "http://10.0.0.5:4000", "--main", "opus", "--helper", "haiku", "--key-stdin", "--config", path)
	if !strings.Contains(errOut, "plain http on another machine") {
		t.Errorf("stderr:\n%s", errOut)
	}
}

func TestServerAdd_WritesMainAndHelperAndSaysWhatTheyName(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	stubServerModels(t, map[string][]string{"glm.example.com": {"rits/zai-org/glm-4-6", "rits/zai-org/glm-5-3", "rits/nvidia/nemotron-3"}}, nil)
	code, out, errOut := runServerCmd(t, "sk-glm", "add", "glm", "https://glm.example.com",
		"--main", "glm", "--helper", "nemotron", "--key-stdin", "--config", path)
	if code != 0 || !strings.Contains(out, "Added glm.") {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if !strings.Contains(out, "main glm → rits/zai-org/glm-5-3") || !strings.Contains(out, "helper nemotron → rits/nvidia/nemotron-3") {
		t.Errorf("stdout does not say what each word names now:\n%s", out)
	}
	want := `      - name: inference-router
        config:
          servers:
            glm:
              url: https://glm.example.com
              key: sk-glm
              main: glm
              helper: nemotron
`
	if got := readConfig(t, path); !strings.HasSuffix(got, want) {
		t.Errorf("config does not end with the new entry:\n%s", got)
	}
}

// Both words, refused before the key is asked for: a typo should not cost the user a
// pasted key.
func TestServerAdd_RefusesAMissingWordBeforeAskingForAKey(t *testing.T) {
	asked := stubKeyPrompt(t, "sk")
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	before := readConfig(t, path)
	code, _, errOut := runServerCmd(t, "", "add", "glm", "https://glm.example.com", "--main", "glm", "--config", path)
	if code != 2 || !strings.Contains(errOut, "--helper is empty") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if *asked != "" || readConfig(t, path) != before {
		t.Error("a missing word asked for a key or wrote the file")
	}
}

// Neither word given: one run names both, so the user does not learn of the second
// only after fixing the first.
func TestServerAdd_NamesBothMissingWordsAtOnce(t *testing.T) {
	asked := stubKeyPrompt(t, "sk")
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	code, _, errOut := runServerCmd(t, "", "add", "glm", "https://glm.example.com", "--config", path)
	if code != 2 || !strings.Contains(errOut, "--main and --helper are empty") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if *asked != "" {
		t.Error("missing words asked for a key")
	}
}

// The usage line names the two required flags, so a user who gave only a name
// learns of them in the same run.
func TestServerAdd_UsageNamesTheRequiredFlags(t *testing.T) {
	code, _, errOut := runServerCmd(t, "", "add", "glm")
	if code != 2 || !strings.Contains(errOut, "cortex server add <name> <url> --main WORD --helper WORD") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
}

// A word is checked against the server's own list, read with the key just given, so
// a word naming none of its models is refused with the list to choose from, and a
// list that cannot be read stops the add: its URL or key is wrong.
func TestServerAdd_RefusesAWordTheServersListDoesNotName(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	before := readConfig(t, path)
	code, _, errOut := runServerCmd(t, "sk", "add", "glm", "https://glm.example.com", "--main", "gemini", "--helper", "nemotron",
		"--key-stdin", "--config", path)
	if code != 1 || !strings.Contains(errOut, "--main gemini names none of glm's models: "+strings.Join(anyModels, ", ")) {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	stubServerModels(t, nil, nil)
	code, _, errOut = runServerCmd(t, "sk-wrong", "add", "glm", "https://glm.example.com", "--main", "glm", "--helper", "nemotron",
		"--key-stdin", "--config", path)
	if code != 1 || !strings.Contains(errOut, "could not read glm's model list: the server answered 401") || strings.Contains(errOut, "sk-wrong") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("a refused add wrote the file")
	}
}

// config.Load expands $NAME across the whole file, so a $ in a word would reach the
// router as something else.
func TestServerAdd_RefusesAWordTheConfigLoaderWouldExpand(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	code, _, errOut := runServerCmd(t, "sk", "add", "glm", "https://glm.example.com",
		"--main", "glm-$V", "--helper", "glm", "--key-stdin", "--config", path)
	if code != 2 || !strings.Contains(errOut, "--main contains $") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
}

// Replacing a server replaces its words too, and the question says what they will
// be.
func TestServerAdd_ReplacingSaysWhatTheServerWillUse(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	stubConfirm(t, true)
	code, out, errOut := runServerCmd(t, "sk-glm", "add", "glm", "https://glm.example.com:8443",
		"--main", "nemotron", "--helper", "nemotron", "--key-stdin", "--config", path)
	if code != 0 || !strings.Contains(out, "Replacing it gives it this URL, key and models (main nemotron · helper nemotron)") {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if got := readConfig(t, path); strings.Contains(got, "main: glm") {
		t.Errorf("the replaced server kept its old main word:\n%s", got)
	}
}

func TestServerAdd_WithNoProxyRunningWritesForTheNextStart(t *testing.T) {
	path := serverEnv(t, closedAddr(t), "")
	code, out, errOut := runServerCmd(t, "sk-ete", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--key-stdin", "--config", path)
	if code != 0 || !strings.Contains(out, "applies when the proxy next starts") {
		t.Errorf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if !strings.Contains(readConfig(t, path), "key: sk-ete") {
		t.Error("the config was not written")
	}
}

func TestServerAdd_ReportsAReloadTheProxyRefused(t *testing.T) {
	// Poll 1 is serverTarget's probe and poll 2 the baseline; the reload fails after.
	path := serverEnv(t, newFakeStats(t, 3).addr(), "")
	before := readConfig(t, path)
	code, _, errOut := runServerCmd(t, "sk-ete", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--key-stdin", "--config", path)
	if code != 1 || !strings.Contains(errOut, "the proxy refused it and keeps its previous configuration") ||
		!strings.Contains(errOut, `configure "inference-router": refused`) {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	// The refused change was taken back out, so the message must not claim the
	// file holds it, and the file must not: a refused config left on disk is what
	// the proxy would next start from.
	if strings.Contains(errOut, "wrote") || !strings.Contains(errOut, "was put back as it was") {
		t.Errorf("want the file reported as put back, not as written:\n%s", errOut)
	}
	if got := readConfig(t, path); strings.Contains(got, "key: sk-ete") || got != before {
		t.Errorf("the refused change is still in the config:\n%s", got)
	}
}

func TestServerRemove_RefusesAServerAnAgentIsRoutedTo(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	before := readConfig(t, path)
	code, _, errOut := runServerCmd(t, "", "remove", "glm", "--config", path)
	if code != 1 || !strings.Contains(errOut, "glm is claude-code's server for new sessions. Pick another first:\n  cortex server use ete --agent claude-code") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

// TestServerRemove_PortableRefusalNamesThePortableCommand (clawgenti on #2477): in portable
// mode the refusal's next step is `cortex --portable server use ...`, which changes this
// directory's config. The install's `cortex server use ...`, run as printed from a portable
// directory, would re-route the agent in ~/.cortex/config.yaml.
func TestServerRemove_PortableRefusalNamesThePortableCommand(t *testing.T) {
	prev := portableReq
	t.Cleanup(func() { portableReq = prev })
	portableReq = portable.Request{On: true}
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, _, errOut := runServerCmd(t, "", "remove", "glm", "--config", path)
	if code != 1 || !strings.Contains(errOut, "--portable server use ete --agent claude-code") {
		t.Errorf("exit %d; the refusal does not name the portable command:\n%s", code, errOut)
	}
	if strings.Contains(errOut, "\n  cortex server use") {
		t.Errorf("the refusal still names the install's command:\n%s", errOut)
	}
}

func TestServerRemove_RemovesAServerNoAgentUses(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 0 || !strings.Contains(out, "Removed ete.") {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	got := readConfig(t, path)
	if strings.Contains(got, "ete.example.com") || !strings.Contains(got, "glm.example.com") {
		t.Errorf("want only ete gone:\n%s", got)
	}
}

// onlyEte is routerBlock with ete its only server and no agent routed.
var onlyEte = strings.Replace(routerBlock, `            glm:
              url: https://glm.example.com:8443
              key: sk-glm
              main: glm
              helper: nemotron
          agents:
            claude-code: glm
`, "", 1)

// onlyGlm is routerBlock with glm its only server, claude-code still routed to it.
var onlyGlm = strings.Replace(routerBlock, `            ete:
              url: https://ete.example.com
              key: sk-ete
              main: opus
              helper: haiku
`, "", 1)

// The router needs a server, so removing the last one takes the router's entry out
// with it. With nothing routed there and no running session on it, that changes no
// traffic, so nothing is asked.
func TestServerRemove_TheOnlyServerTakesTheRouterOut(t *testing.T) {
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessionsAPI(t), onlyEte)
	before := readConfig(t, path)
	asks := stubConfirm(t, false)
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	for _, want := range []string{
		"Removed ete, the only server, and the inference-router entry with it.",
		"Requests now go where each agent sends them.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if *asks != 0 {
		t.Errorf("asked %d times; with no running session on it the removal changes no traffic", *asks)
	}
	if got, want := readConfig(t, path), strings.TrimSuffix(before, onlyEte); got != want {
		t.Errorf("want the router's entry gone and nothing else changed:\n%s", got)
	}
}

// The first add creates the router's entry, so removing the server it added must
// leave the config byte for byte as it was before.
func TestServerRemove_TheOnlyServerUndoesItsFirstAdd(t *testing.T) {
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessionsAPI(t), "")
	before := readConfig(t, path)
	if code, _, errOut := runServerCmd(t, "sk-ete\n", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--key-stdin", "--config", path); code != 0 {
		t.Fatalf("add: exit %d: %s", code, errOut)
	}
	if readConfig(t, path) == before {
		t.Fatal("add wrote nothing")
	}
	if code, _, errOut := runServerCmd(t, "", "remove", "ete", "--config", path); code != 0 {
		t.Fatalf("remove: exit %d: %s", code, errOut)
	}
	if got := readConfig(t, path); got != before {
		t.Errorf("add then remove changed the config:\nbefore:\n%s\nafter:\n%s", before, got)
	}
}

// Agents routed to the only server and sessions moved to it are named in one
// refusal, so the user is not refused again after taking the first step.
func TestServerRemove_TheOnlyServerNamesEveryStepAtOnce(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), onlyGlm+
		"            opencode: glm\n          sessions:\n            s0: glm\n")
	before := readConfig(t, path)
	code, _, errOut := runServerCmd(t, "", "remove", "glm", "--config", path)
	if code != 1 {
		t.Fatalf("exit %d, stderr:\n%s", code, errOut)
	}
	want := "cortex server remove: glm is the only server, so removing it takes the inference-router entry out of ~/cortex.yaml. " +
		"First stop routing to it: cortex server reset --agent claude-code cortex server reset --agent opencode " +
		"cortex server move s0 own Then cortex server remove glm takes it out."
	if !strings.Contains(flat(errOut), want) {
		t.Errorf("want %q in stderr:\n%s", want, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

// With the router gone nothing holds a running session where it was, so the
// sessions that last used the only server go where their agent sends them,
// partway through their conversation: remove says so and asks first.
func TestServerRemove_TheOnlyServerAsksWhenSessionsRanOnIt(t *testing.T) {
	sessions := sessionsAPI(t, "ete.example.com", "glm.example.com:8443")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, onlyEte)
	before := readConfig(t, path)
	asks := stubConfirm(t, false)
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != exitDeclined || *asks != 1 {
		t.Fatalf("exit %d after %d asks, want %d after 1:\n%s%s", code, *asks, exitDeclined, out, errOut)
	}
	if want := "ete is the only server, so removing it takes the inference-router entry out, and 1 running session " +
		"last sent inference to it. With no router, each goes where its agent sends it from its next request, " +
		"partway through its conversation; adding ete back takes it back there."; !strings.Contains(flat(out), want) {
		t.Errorf("want %q in stdout:\n%s", want, out)
	}
	if readConfig(t, path) != before {
		t.Fatal("a declined remove wrote the config")
	}

	code, out, errOut = runServerCmd(t, "", "remove", "ete", "--yes", "--config", path)
	if code != 0 || *asks != 1 || !strings.Contains(out, "Removed ete, the only server") {
		t.Fatalf("--yes: exit %d after %d asks:\n%s%s", code, *asks, out, errOut)
	}
	if strings.Contains(readConfig(t, path), "inference-router") {
		t.Error("--yes left the router's entry in")
	}
}

// A proxy that answers but whose sessions cannot be read may have sessions on the only
// server, so its removal asks, as it does when it can count some (CodeRabbit on #1914).
func TestServerRemove_TheOnlyServerAsksWhenTheSessionsCannotBeRead(t *testing.T) {
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), closedAddr(t), onlyEte)
	before := readConfig(t, path)
	asks := stubConfirm(t, false)
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != exitDeclined || *asks != 1 {
		t.Fatalf("exit %d after %d asks, want %d after 1:\n%s%s", code, *asks, exitDeclined, out, errOut)
	}
	if want := "ete is the only server, so removing it takes the inference-router entry out, and cortex could not read " +
		"the proxy's running sessions, so some may have last sent inference to it."; !strings.Contains(flat(out), want) {
		t.Errorf("want %q in stdout:\n%s", want, out)
	}
	if readConfig(t, path) != before {
		t.Error("a declined remove wrote the config")
	}
}

// The only server's removal takes the whole router entry out, so a server added while
// remove waited at its question must stop it, not go with the entry (CodeRabbit on
// #1914).
func TestServerRemove_TheOnlyServerWritesNothingIfTheRouterChanged(t *testing.T) {
	sessions := sessionsAPI(t, "ete.example.com")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, onlyEte)
	const zai = "            zai:\n              url: https://zai.example.com\n              key: sk-zai\n              main: glm\n              helper: glm\n"
	prev := serverConfirm
	serverConfirm = func(io.Writer) bool {
		// Another agentop adds a server while this one waits for the answer.
		cfg := strings.Replace(readConfig(t, path), "          servers:\n", "          servers:\n"+zai, 1)
		if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		return true
	}
	t.Cleanup(func() { serverConfirm = prev })
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 1 || !strings.Contains(flat(errOut), "the inference-router entry changed since cortex read it, so nothing was written; "+
		"run cortex server remove ete again") {
		t.Fatalf("exit %d:\n%s%s", code, out, errOut)
	}
	if !strings.Contains(readConfig(t, path), zai) {
		t.Errorf("the server added meanwhile went with the entry:\n%s", readConfig(t, path))
	}
}

func TestServerRemove_NamesTheServersThatExist(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, _, errOut := runServerCmd(t, "", "remove", "east", "--config", path)
	if code != 1 || !strings.Contains(errOut, "no server named east; configured: ete, glm") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
}

func TestServerUse_RoutesTheAgentsNewSessions(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, out, errOut := runServerCmd(t, "", "use", "ete", "--agent", "opencode", "--config", path)
	// A running session stays because the proxy holds its pin or the request its
	// history records.
	if code != 0 || out != "New opencode sessions → ete.\nSessions already running stay where they are.\n" {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if !strings.Contains(readConfig(t, path), "            claude-code: glm\n            opencode: ete\n") {
		t.Errorf("config:\n%s", readConfig(t, path))
	}
}

func TestServerUse_AnAgentAlreadyThereIsNotRewritten(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, out, _ := runServerCmd(t, "", "use", "glm", "--agent", "claude-code", "--config", path)
	if code != 0 || !strings.Contains(out, "New claude-code sessions already go to glm.") {
		t.Errorf("exit %d, stdout:\n%s", code, out)
	}
}

func TestServerUse_RefusesAServerThatIsNotConfigured(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, _, errOut := runServerCmd(t, "", "use", "east", "--agent", "claude-code", "--config", path)
	if code != 1 || !strings.Contains(errOut, "no server named east; configured: ete, glm. Add it first:\n  cortex server add east <url>") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
}

func TestServerUse_RefusesABadAgentName(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	for _, agent := range []string{"Claude Code", "unknown", ""} {
		if code, _, _ := runServerCmd(t, "", "use", "ete", "--agent", agent, "--config", path); code != 2 {
			t.Errorf("--agent %q: exit %d, want 2", agent, code)
		}
	}
}

// use and remove check the server name first, as add does: a name no server can
// have is a usage error (exit 2) before any config is read, and the refusal quotes
// it, so a control sequence typed or pasted into the argument never reaches the
// terminal raw. Every later message names a server that passed the check.
func TestServerUseAndRemove_RefuseABadServerNameFirst(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	before := readConfig(t, path)
	missing := filepath.Join(t.TempDir(), "no-such-config.yaml")
	for _, args := range [][]string{
		{"use", "ETE", "--agent", "claude-code", "--config", path},
		{"use", "a\x1b[2Jb", "--agent", "claude-code", "--config", path},
		{"use", "a\x1b[2Jb", "--agent", "claude-code", "--config", missing},
		{"remove", "ETE", "--config", path},
		{"remove", "a\x1b[2Jb", "--config", path},
		{"remove", "a\x1b[2Jb", "--config", missing},
		{"rename", "ETE", "zai", "--config", path},
		{"rename", "ete", "a\x1b[2Jb", "--config", path},
		{"rename", "a\x1b[2Jb", "zai", "--config", missing},
	} {
		code, out, errOut := runServerCmd(t, "", args...)
		if code != 2 || !strings.Contains(errOut, "is not a server name") {
			t.Errorf("%q: exit %d, want 2 and the name refused; stderr:\n%s", args, code, errOut)
		}
		if strings.ContainsRune(out+errOut, '\x1b') {
			t.Errorf("%q: a raw ESC reached the output:\n%q", args, out+errOut)
		}
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

func TestServerReset_StopsRoutingTheAgent(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, out, errOut := runServerCmd(t, "", "reset", "--agent", "claude-code", "--config", path)
	if code != 0 || !strings.Contains(out, "New claude-code sessions are no longer routed.") {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if got := readConfig(t, path); strings.Contains(got, "agents:") {
		t.Errorf("want the emptied agents map gone:\n%s", got)
	}
}

func TestServerReset_AnAgentThatIsNotRoutedChangesNothing(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	before := readConfig(t, path)
	code, out, _ := runServerCmd(t, "", "reset", "--agent", "opencode", "--config", path)
	if code != 0 || !strings.Contains(out, "opencode is not routed; nothing to change.") || readConfig(t, path) != before {
		t.Errorf("exit %d, stdout:\n%s", code, out)
	}
}

func TestServerUse_KeyOfRoutesTheKey(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, out, errOut := runServerCmd(t, "", "use", "ete", "--key-of", "glm", "--config", path)
	if code != 0 || !strings.Contains(out, "New sessions that send glm's key → ete.") {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if got := readConfig(t, path); !strings.Contains(got, "key_routes:") || !strings.Contains(got, "glm: ete") {
		t.Errorf("config:\n%s", got)
	}
}

func TestServerUseAndReset_KeyOfRemovesTheEntry(t *testing.T) {
	routed := routerBlock + "          key_routes:\n            glm: ete\n"
	for _, args := range [][]string{
		{"reset", "--key-of", "glm"},
		{"use", "glm", "--key-of", "glm"},
	} {
		path := serverEnv(t, newFakeStats(t, 0).addr(), routed)
		code, out, errOut := runServerCmd(t, "", append(args, "--config", path)...)
		if code != 0 {
			t.Fatalf("%q: exit %d, stdout:\n%s%s", args, code, out, errOut)
		}
		if got := readConfig(t, path); strings.Contains(got, "key_routes:") {
			t.Errorf("%q: want the entry gone:\n%s", args, got)
		}
	}
}

func TestServerReset_KeyOfNotRoutedChangesNothing(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	before := readConfig(t, path)
	code, out, _ := runServerCmd(t, "", "reset", "--key-of", "glm", "--config", path)
	if code != 0 || !strings.Contains(out, "nothing to change") || readConfig(t, path) != before {
		t.Errorf("exit %d, stdout:\n%s", code, out)
	}
	// use X --key-of X with no entry is a removal of nothing: no write.
	code, out, _ = runServerCmd(t, "", "use", "glm", "--key-of", "glm", "--config", path)
	if code != 0 || !strings.Contains(out, "glm's key is not routed to another server; nothing to change.") || readConfig(t, path) != before {
		t.Errorf("use glm --key-of glm: exit %d, stdout:\n%s", code, out)
	}
}

// The router matches no server by a key two servers share, so an entry for that
// key does nothing: the command still writes it, and says so.
func TestServerUse_KeyOfWarnsOfASharedKey(t *testing.T) {
	block := strings.Replace(routerBlock, "          agents:\n",
		"            glm2:\n              url: https://glm2.example.com\n              key: sk-glm\n              main: glm\n              helper: nemotron\n          agents:\n", 1)
	path := serverEnv(t, newFakeStats(t, 0).addr(), block)
	code, out, errOut := runServerCmd(t, "", "use", "ete", "--key-of", "glm", "--config", path)
	if code != 0 || !strings.Contains(errOut, "Warning: glm2 has the same key as glm") {
		t.Errorf("exit %d, stdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	if strings.Contains(errOut, "sk-glm") {
		t.Errorf("the warning shows the key:\n%s", errOut)
	}
	// A server with a key of its own gets no warning.
	_, _, errOut = runServerCmd(t, "", "use", "glm", "--key-of", "ete", "--config", path)
	if strings.Contains(errOut, "Warning") {
		t.Errorf("warned for a key no other server has:\n%s", errOut)
	}
}

func TestServerUseAndReset_AgentAndKeyOfAreExclusive(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	before := readConfig(t, path)
	for _, args := range [][]string{
		{"use", "ete", "--agent", "claude-code", "--key-of", "glm", "--config", path},
		{"reset", "--agent", "claude-code", "--key-of", "glm", "--config", path},
	} {
		code, _, errOut := runServerCmd(t, "", args...)
		if code != 2 || !strings.Contains(errOut, "exclusive") {
			t.Errorf("%q: exit %d, stderr:\n%s", args, code, errOut)
		}
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

func TestServerUseAndReset_KeyOfRefusesAnUnknownServer(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	for _, args := range [][]string{
		{"use", "ete", "--key-of", "east"},
		{"use", "east", "--key-of", "glm"},
		{"reset", "--key-of", "east"},
	} {
		code, _, errOut := runServerCmd(t, "", append(args, "--config", path)...)
		if code != 1 || !strings.Contains(errOut, "no server named east; configured: ete, glm") {
			t.Errorf("%q: exit %d, stderr:\n%s", args, code, errOut)
		}
	}
	code, _, errOut := runServerCmd(t, "", "use", "ete", "--key-of", "ETE", "--config", path)
	if code != 2 || !strings.Contains(errOut, "is not a server name") {
		t.Errorf("--key-of ETE: exit %d, stderr:\n%s", code, errOut)
	}
}

func TestServerRemove_RefusesAServerAKeyRouteNames(t *testing.T) {
	block := strings.Replace(routerBlock, "          agents:\n            claude-code: glm\n",
		"          key_routes:\n            glm: ete\n", 1)
	path := serverEnv(t, newFakeStats(t, 0).addr(), block)
	before := readConfig(t, path)
	for _, s := range []string{"ete", "glm"} {
		code, _, errOut := runServerCmd(t, "", "remove", s, "--config", path)
		if code != 1 || !strings.Contains(errOut, "key_routes.glm: ete names "+s) ||
			!strings.Contains(errOut, "cortex server reset --key-of glm") {
			t.Errorf("remove %s: exit %d, stderr:\n%s", s, code, errOut)
		}
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

// Every write is checked against the plugin's own rules before it lands, so a
// config the proxy would refuse is never written — here, one a hand edit left with
// a field main and helper replaced.
func TestServerWrites_NeverWriteAConfigThePluginRefuses(t *testing.T) {
	broken := strings.Replace(routerBlock, "              key: sk-ete\n", "              key: sk-ete\n              opus: glm-5.3\n", 1)
	path := serverEnv(t, newFakeStats(t, 0).addr(), broken)
	before := readConfig(t, path)
	code, _, errOut := runServerCmd(t, "", "use", "ete", "--agent", "opencode", "--config", path)
	if code != 1 || !strings.Contains(errOut, "servers.ete.opus: opus, sonnet and haiku were replaced by main and helper") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

// Replacing a server whose stored URL took the key for its host (see
// TestServer_AKeyTakenForTheHostIsNeverShown) names it without that URL.
func TestServerAdd_ReplacingShowsNothingOfARefusedStoredURL(t *testing.T) {
	stubConfirm(t, true)
	for _, raw := range []string{
		"https://sk-SECRET/x@h.example.com",
		"https://sk-SECRET?x@h.example.com",
		"https://sk-SECRET#x@h.example.com",
	} {
		t.Run(raw, func(t *testing.T) {
			path := serverEnv(t, newFakeStats(t, 0).addr(), strings.Replace(routerBlock, "https://ete.example.com", raw, 1))
			code, out, errOut := runServerCmd(t, "sk-new", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--key-stdin", "--yes", "--config", path)
			if code != 0 {
				t.Fatalf("exit %d: %s%s", code, out, errOut)
			}
			if all := strings.ToLower(out + errOut); strings.Contains(all, "secret") {
				t.Errorf("prints the stored key:\n%s%s", out, errOut)
			}
			if !strings.Contains(out, "ete is already configured (not a valid URL).") {
				t.Errorf("stdout:\n%s", out)
			}
		})
	}
}

// stubWrite stands in for edit.WritePluginConfig with a fixed answer.
func stubWrite(t *testing.T, res edit.WriteResult, err error) {
	t.Helper()
	prev := writePluginConfig
	writePluginConfig = func(context.Context, edit.ConfigWrite) (edit.WriteResult, error) { return res, err }
	t.Cleanup(func() { writePluginConfig = prev })
}

// A proxy that stopped answering refused nothing. The command says what happened —
// it stopped answering, and the file was put back — and exits 1, rather than
// reporting a refusal the proxy never made.
func TestServerWrites_TellAProxyThatStoppedAnsweringFromARefusal(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	stubWrite(t, edit.WriteResult{Outcome: edit.WriteStatusUnreachable, RolledBack: true,
		ReloadError: "reload status endpoint unreachable (is the local proxy still running?)"}, nil)
	code, out, errOut := runServerCmd(t, "", "use", "ete", "--agent", "opencode", "--config", path)
	if code != 1 {
		t.Errorf("exit %d, want 1; stdout:\n%s", code, out)
	}
	if strings.Contains(errOut, "refused") || !strings.Contains(errOut, "stopped answering") ||
		!strings.Contains(errOut, "was put back as it was") || !strings.Contains(errOut, "is the local proxy still running?") {
		t.Errorf("stderr:\n%s", errOut)
	}
}

// --key-stdin reads the key from stdin as typed, so on a terminal every character
// of the key would echo. The command refuses before asking anything, and reads and
// writes nothing.
func TestServerAdd_RefusesKeyStdinFromATerminal(t *testing.T) {
	prev := stdinIsTerminal
	stdinIsTerminal = func(io.Reader) bool { return true }
	t.Cleanup(func() { stdinIsTerminal = prev })
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	before := readConfig(t, path)

	code, _, errOut := runServerCmd(t, "sk-typed\n", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--key-stdin", "--config", path)
	if code != 1 || !strings.Contains(errOut, "stdin is a terminal") || !strings.Contains(errOut, "Pipe the key in, or drop --key-stdin") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

// observeRouter is routerBlock with the router's entry under on_error: policy.
func observeRouter(policy string) string {
	return strings.Replace(routerBlock, "      - name: inference-router\n",
		"      - name: inference-router\n        on_error: "+policy+"\n", 1)
}

// Under on_error: observe the router moves nothing and only records would_route,
// and under off it does not run: either way nothing is routed, which use, add and
// the listing must say rather than report a route that will not happen.
func TestServer_SaysWhenTheRouterCannotRoute(t *testing.T) {
	for policy, want := range map[string]string{
		"observe": "on_error: observe, so nothing is routed",
		"off":     "on_error: off, so it does not run and nothing is routed",
	} {
		t.Run(policy, func(t *testing.T) {
			path := serverEnv(t, newFakeStats(t, 0).addr(), observeRouter(policy))
			_, out, _ := runServerCmd(t, "", "--config", path)
			if !strings.Contains(flat(out), "✗ The "+routerName+" entry runs under "+want) {
				t.Errorf("listing:\n%s", out)
			}
			_, out, errOut := runServerCmd(t, "", "use", "ete", "--agent", "opencode", "--config", path)
			if !strings.Contains(flat(out), want) {
				t.Errorf("use:\n%s%s", out, errOut)
			}
			_, out, errOut = runServerCmd(t, "sk-lan", "add", "lan", "http://127.0.0.1:4000", "--main", "opus", "--helper", "haiku", "--key-stdin", "--config", path)
			if !strings.Contains(flat(out), want) {
				t.Errorf("add:\n%s%s", out, errOut)
			}
		})
	}
	path := serverEnv(t, newFakeStats(t, 0).addr(), observeRouter("enforce"))
	if _, out, _ := runServerCmd(t, "", "use", "ete", "--agent", "opencode", "--config", path); strings.Contains(out, "on_error") {
		t.Errorf("enforce named on_error:\n%s", out)
	}
}

// The only server, with an agent routed to it, needs two steps to remove, and the
// refusal names both at once rather than one and then, after it, the other.
func TestServerRemove_TheOnlyServerWithAnAgentNamesBothSteps(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), onlyGlm)
	code, _, errOut := runServerCmd(t, "", "remove", "glm", "--config", path)
	for _, want := range []string{"glm is the only server", "cortex server reset --agent claude-code", "Then cortex server remove glm takes it out."} {
		if !strings.Contains(flat(errOut), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
}

// Written for the next start, the change must not promise that running sessions
// stay where they are.
func TestServerWrites_ForTheNextStartPromiseNoRunningSessionStays(t *testing.T) {
	for _, tc := range []struct {
		name, router string
		args         []string
	}{
		{"use", routerBlock, []string{"use", "ete", "--agent", "opencode"}},
		{"reset", routerBlock, []string{"reset", "--agent", "claude-code"}},
		{"remove", routerBlock, []string{"remove", "ete"}},
		{"remove the only server", onlyEte, []string{"remove", "ete"}},
		{"rename", routerBlock, []string{"rename", "glm", "zai"}},
	} {
		args := tc.args
		t.Run(tc.name, func(t *testing.T) {
			path := serverEnv(t, closedAddr(t), tc.router)
			code, out, errOut := runServerCmd(t, "", append(args, "--config", path)...)
			if code != 0 || !strings.Contains(out, "applies when the proxy next starts") {
				t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
			}
			if strings.Contains(out, "stay where they are") || strings.Contains(out, "now gets an error") {
				t.Errorf("promises what a restart does not keep:\n%s", out)
			}
			if strings.Contains(out, "new one") {
				t.Errorf("says the next start takes running sessions for new ones:\n%s", out)
			}
		})
	}
}

// sessionsAPI is a real session API over a store holding one session per host in hosts, each
// with one inference request there, and one session with only a tunnel row. It returns the
// address a config names for it.
func sessionsAPI(t *testing.T, hosts ...string) string {
	t.Helper()
	store := session.New(0, 0, 0)
	for i, h := range hosts {
		store.Append(fmt.Sprintf("s%d", i), inferenceTo(h))
	}
	store.Append("tunnel-only", tunnelTo("ete.example.com:443"))
	return serveSessions(t, store)
}

// inferenceTo is one inference request sent to host; tunnelTo a CONNECT tunnel-open to it.
func inferenceTo(host string) pipeline.SessionEvent {
	return pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, Host: host,
		Inference: &pipeline.InferenceExtension{Model: "claude-opus-5-5"}}
}

// routedInferenceTo is inferenceTo that the inference-router routed to server.
func routedInferenceTo(host, server string) pipeline.SessionEvent {
	e := inferenceTo(host)
	e.Invocations = &pipeline.Invocations{Outbound: []pipeline.Invocation{{Plugin: "inference-router",
		Action: pipeline.ActionModify, Reason: "routed", Phase: pipeline.InvocationPhaseRequest,
		Details: map[string]string{"server": server}}}}
	return e
}

func tunnelTo(host string) pipeline.SessionEvent {
	return pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionRequest, Tunnel: true, HTTPMethod: "CONNECT", Host: host}
}

// serveSessions is a real session API over store, closed with the test; it returns the address a
// config names for it.
func serveSessions(t *testing.T, store *session.Store) string {
	t.Helper()
	ts := httptest.NewServer(sessionapi.New(":0", store).Server().Handler)
	t.Cleanup(func() {
		ts.Close()
		store.Close()
	})
	return strings.TrimPrefix(ts.URL, "http://")
}

// historyKeeper is a session archive reduced to what ListSessions asks of one: for each id it
// holds, one event of history (seq 1) folded as the archive folds it. A store it is added to
// numbers that id's entry after the history, and lists the two together.
type historyKeeper map[string]*session.SummaryFold

func (k historyKeeper) Record(string, *pipeline.SessionEvent) {}

func (k historyKeeper) LastSeq(id string) uint64 {
	if k[id] != nil {
		return 1
	}
	return 0
}

func (k historyKeeper) Prior(id string, after uint64) (session.Prior, bool) {
	f := k[id]
	return session.Prior{Fold: f}, f != nil && after == 1
}

// Removing a server that running sessions still use goes ahead, and says how many last sent
// their inference there. Counted from where each session's inference went, port and case
// ignored, so ete's two count and glm's one and the tunnel-only session do not.
func TestServerRemove_WarnsHowManyRunningSessionsUseIt(t *testing.T) {
	sessions := sessionsAPI(t, "ete.example.com", "ETE.example.com:443", "glm.example.com:8443")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock)
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 0 || !strings.Contains(out, "Removed ete.") {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if want := "warning: 2 running sessions last sent inference to ete. A session the proxy routed there gets an error " +
		"asking for a new session, until ete is added back."; !strings.Contains(flat(errOut), want) {
		t.Errorf("want %q in stderr:\n%s", want, errOut)
	}
	if want := "A session the proxy routed to it now gets an error asking for a new session. " +
		"Adding ete back routes them to it again."; !strings.Contains(flat(out), want) {
		t.Errorf("want %q in stdout:\n%s", want, out)
	}
}

// With two servers on one host, a session counts for the server the proxy routed it to. An
// unrouted session has no server name, so it counts for the first name on its host in sorted
// order (ete), as before.
func TestServerRemove_CountsTheSessionsByServerName(t *testing.T) {
	block := strings.Replace(routerBlock, "            glm:\n", "            team-b:\n"+
		"              url: https://ete.example.com\n              key: sk-team-b\n              main: opus\n              helper: haiku\n"+
		"            glm:\n", 1)
	for _, tc := range []struct{ remove, want string }{
		{"team-b", "warning: 1 running session last sent inference to team-b."},
		{"ete", "warning: 2 running sessions last sent inference to ete."},
	} {
		t.Run(tc.remove, func(t *testing.T) {
			store := session.New(0, 0, 0)
			store.Append("s0", routedInferenceTo("ete.example.com", "team-b"))
			store.Append("s1", routedInferenceTo("ete.example.com", "ete"))
			store.Append("s2", inferenceTo("ete.example.com"))
			path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), serveSessions(t, store), block)
			code, out, errOut := runServerCmd(t, "", "remove", tc.remove, "--config", path)
			if code != 0 || !strings.Contains(errOut, tc.want) {
				t.Errorf("exit %d, want %q, stdout:\n%s\nstderr:\n%s", code, tc.want, out, errOut)
			}
		})
	}
}

// The listener's synthetic sessions — the default bucket and an agent's pending one — hold many
// conversations, so the router never pins them: their requests follow the agent's current
// server, which a remove cannot be (it refuses while an agent is routed there). None of them can
// get the error, whatever their last host, so none is counted.
func TestServerRemove_LeavesOutTheSessionsTheRouterNeverPins(t *testing.T) {
	store := session.New(0, 0, 0)
	store.Append(session.DefaultSessionID, inferenceTo("ete.example.com"))
	store.Append(session.PendingPrefix+"claude-code", inferenceTo("ete.example.com"))
	store.Append("pinned", inferenceTo("ete.example.com"))
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), serveSessions(t, store), routerBlock)
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 0 || !strings.Contains(errOut, "warning: 1 running session last sent inference to ete.") {
		t.Errorf("exit %d, stdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
}

func TestServerRemove_SaysNothingWhenNoRunningSessionUsesIt(t *testing.T) {
	sessions := sessionsAPI(t, "glm.example.com:8443")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock)
	code, _, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 0 || strings.Contains(errOut, "warning") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
}

// The count comes from the proxy the config names, and only when it answered: with no proxy
// running the remove still goes ahead, quietly.
func TestServerRemove_WithNoProxyRunningCountsNothing(t *testing.T) {
	sessions := sessionsAPI(t, "ete.example.com")
	path := serverEnvWithSessions(t, closedAddr(t), sessions, routerBlock)
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 0 || strings.Contains(errOut, "warning") || !strings.Contains(out, "applies when the proxy next starts") {
		t.Errorf("exit %d, stdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
}

// A session resumed after a restart that has sent no inference since lists its history's host,
// and its pin survived the restart in the plugin store: it is held where it was, as the session
// whose own request this proxy saw is, so both are counted.
func TestServerRemove_CountsASessionResumedAfterARestart(t *testing.T) {
	earlier := session.NewSummaryFold()
	e := inferenceTo("ete.example.com")
	earlier.Add("resumed", &e)
	store := session.New(0, 0, 0)
	store.AddRecorder(historyKeeper{"resumed": earlier})
	store.Append("resumed", tunnelTo("ete.example.com:443"))
	store.Append("seen", inferenceTo("ete.example.com"))
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), serveSessions(t, store), routerBlock)
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 0 || !strings.Contains(errOut, "warning: 2 running sessions ") {
		t.Errorf("exit %d, stdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
}

// add points at both ways to route the new server: the agents pane's S and the command.
func TestServerAdd_NamesBothWaysToRouteIt(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	_, out, _ := runServerCmd(t, "sk-ete", "add", "ete", "https://ete.example.com", "--main", "opus", "--helper", "haiku", "--key-stdin", "--config", path)
	if want := "Added ete. No agent uses it yet: press S on cortex observe's agents pane (A), or run\n  cortex server use ete --agent claude-code"; !strings.Contains(out, want) {
		t.Errorf("want %q in stdout:\n%s", want, out)
	}
}

// One session reads in the singular, and the warning names the server and nothing of its URL
// or key: a number and a name.
func TestServerRemove_WarnsOfOneSessionInTheSingularAndShowsNoCredential(t *testing.T) {
	sessions := sessionsAPI(t, "ete.example.com")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock)
	code, out, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 0 || !strings.Contains(errOut, "warning: 1 running session last sent inference to ete. A session the proxy routed there") {
		t.Fatalf("exit %d, stdout:\n%s\nstderr:\n%s", code, out, errOut)
	}
	for _, leak := range []string{"sk-ete", "ete.example.com", "https://"} {
		if strings.Contains(errOut, leak) {
			t.Errorf("stderr shows %q:\n%s", leak, errOut)
		}
	}
}

// The router folds retired agent spellings when it reads agents:, so agentop's own
// reads and writes of the same map must fold too — otherwise `server reset --agent bob`
// on a config written before the rename reports "not routed" while the proxy keeps
// routing, and a use-then-reset leaves the retired key shadowing today's spelling.
func TestServerReset_ARetiredSpellingIsStillRouted(t *testing.T) {
	block := strings.Replace(routerBlock, "            claude-code: glm\n", "            bob-shell: glm\n", 1)
	path := serverEnv(t, newFakeStats(t, 0).addr(), block)
	code, out, errOut := runServerCmd(t, "", "reset", "--agent", "bob", "--config", path)
	if code != 0 || !strings.Contains(out, "New bob sessions are no longer routed.") {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if got := readConfig(t, path); strings.Contains(got, "agents:") || strings.Contains(got, "bob-shell") {
		t.Errorf("the retired spelling survived the reset:\n%s", got)
	}
}

// use then reset must leave nothing behind: a config naming the retired spelling
// gets the whole agents: map rewritten under today's spellings, so no shadowed key
// resumes routing after a reset that reported success.
func TestServerUseAndReset_RetiredSpellingsLeaveNoShadowedKey(t *testing.T) {
	block := strings.Replace(routerBlock, "            claude-code: glm\n", "            bob-shell: glm\n", 1)
	path := serverEnv(t, newFakeStats(t, 0).addr(), block)
	if code, out, errOut := runServerCmd(t, "", "use", "ete", "--agent", "bob", "--config", path); code != 0 {
		t.Fatalf("use: exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if got := readConfig(t, path); !strings.Contains(got, "bob: ete") || strings.Contains(got, "bob-shell") {
		t.Fatalf("use left the retired spelling in the config:\n%s", got)
	}
	if code, out, errOut := runServerCmd(t, "", "reset", "--agent", "bob", "--config", path); code != 0 {
		t.Fatalf("reset: exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if got := readConfig(t, path); strings.Contains(got, "agents:") || strings.Contains(got, "bob-shell") {
		t.Errorf("a shadowed key survived the reset:\n%s", got)
	}
}

// The --agent parameter folds too: naming a retired spelling routes today's, and
// writes the config under the spelling the router and every view report.
func TestServerUse_FoldsARetiredAgentParam(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, out, errOut := runServerCmd(t, "", "use", "ete", "--agent", "bob-shell", "--config", path)
	if code != 0 || !strings.Contains(out, "New bob sessions → ete.") {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if got := readConfig(t, path); !strings.Contains(got, "bob: ete") || strings.Contains(got, "bob-shell") {
		t.Errorf("config:\n%s", got)
	}
}

// An agent's write touches only that agent's spellings: a sibling key — its value,
// its order, a comment beside it — survives byte for byte. The whole-agents-map
// replacement this replaces rewrote the block, so a concurrent write for another
// agent (or a hand edit) was silently reverted from the snapshot the command read.
func TestServerUse_LeavesSiblingAgentsByteIdentical(t *testing.T) {
	block := strings.Replace(routerBlock, "          agents:\n            claude-code: glm\n",
		"          agents:\n            # claude goes to glm\n            claude-code: glm\n            opencode: ete\n", 1)
	path := serverEnv(t, newFakeStats(t, 0).addr(), block)
	if code, out, errOut := runServerCmd(t, "", "use", "ete", "--agent", "bob", "--config", path); code != 0 {
		t.Fatalf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	got := readConfig(t, path)
	for _, want := range []string{
		"            # claude goes to glm\n            claude-code: glm\n            opencode: ete\n",
		"            bob: ete\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("config lost a sibling key's bytes:\n%s", got)
		}
	}
	if strings.Contains(got, "bob-shell") {
		t.Errorf("the retired spelling survived:\n%s", got)
	}
}

// move writes a sessions: entry for the named session: the move `agentop server
// move` and the TUI's S on a session row make.
func TestServerMove_MovesTheSession(t *testing.T) {
	sessions := sessionsAPI(t, "glm.example.com:8443")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock)
	code, out, errOut := runServerCmd(t, "", "move", "s0", "ete", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if !strings.Contains(readConfig(t, path), "          sessions:\n            s0: ete\n") {
		t.Errorf("config:\n%s", readConfig(t, path))
	}
	if !strings.Contains(out, "Session s0 → ete.") {
		t.Errorf("stdout:\n%s", out)
	}
}

// own stops routing the session: the entry STAYS, as "", because removing it
// would let the session's pin route it right back. The entry is inert once the
// pin matches it, and it keeps the user's instruction where they can see it.
func TestServerMove_OwnKeepsTheEntry(t *testing.T) {
	sessions := sessionsAPI(t, "glm.example.com:8443")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock+
		"          sessions:\n            s0: glm\n")
	code, out, errOut := runServerCmd(t, "", "move", "s0", "own", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if !strings.Contains(readConfig(t, path), "s0: \"\"\n") {
		t.Errorf("config:\n%s", readConfig(t, path))
	}
	if !strings.Contains(out, "Session s0 → its own provider.") {
		t.Errorf("stdout:\n%s", out)
	}
}

func TestServerMove_RefusesAServerThatIsNotConfigured(t *testing.T) {
	path := serverEnvWithSessions(t, closedAddr(t), closedAddr(t), routerBlock)
	code, _, errOut := runServerCmd(t, "", "move", "s0", "east", "--config", path)
	if code != 1 || !strings.Contains(errOut, "no server named east") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
}

func TestServerMove_WantsASessionAndAServer(t *testing.T) {
	path := serverEnvWithSessions(t, closedAddr(t), closedAddr(t), routerBlock)
	for _, args := range [][]string{{"move"}, {"move", "s0"}, {"move", "s0", "ete", "extra"}} {
		if code, _, _ := runServerCmd(t, "", append(args, "--config", path)...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestServerMove_RefusesASyntheticSession(t *testing.T) {
	path := serverEnvWithSessions(t, closedAddr(t), closedAddr(t), routerBlock)
	for _, id := range []string{"default", "pending:claude-code", ""} {
		if code, _, _ := runServerCmd(t, "", "move", id, "ete", "--config", path); code != 2 {
			t.Errorf("move %q: exit %d, want 2", id, code)
		}
	}
}

// A move prunes the overrides of sessions neither live nor archived: inert config
// a move left behind. With no session API reachable, nothing is pruned — a live
// session must never lose its override to a blind prune.
func TestServerMove_PrunesDeadOverrides(t *testing.T) {
	sessions := sessionsAPI(t, "glm.example.com:8443")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock+
		"          sessions:\n            s0: glm\n            dead: glm\n")
	code, out, errOut := runServerCmd(t, "", "move", "s0", "ete", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	cfg := readConfig(t, path)
	if !strings.Contains(cfg, "s0: ete") || strings.Contains(cfg, "dead:") {
		t.Errorf("config:\n%s", cfg)
	}

	blind := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), closedAddr(t), routerBlock+
		"          sessions:\n            s0: glm\n            dead: glm\n")
	code, out, errOut = runServerCmd(t, "", "move", "s0", "ete", "--config", blind)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if cfg := readConfig(t, blind); !strings.Contains(cfg, "dead: glm") {
		t.Errorf("a blind prune removed a session's override:\n%s", cfg)
	}
}

// The cost line: the session's prompt context is re-sent uncached on the first
// turn at the new server.
func TestServerMove_StatesTheUncachedContext(t *testing.T) {
	store := session.New(0, 0, 0)
	store.Append("s0", pipeline.SessionEvent{At: time.Now(), Phase: pipeline.SessionResponse,
		Host: "glm.example.com:8443",
		Inference: &pipeline.InferenceExtension{Model: "claude-opus-5-5", AgentRole: pipeline.AgentRoleMain,
			PromptTokens: 81234, Tools: []pipeline.InferenceTool{{Name: "lookup"}}}})
	sessions := serveSessions(t, store)
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock)
	code, out, errOut := runServerCmd(t, "", "move", "s0", "ete", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if want := "81234 tokens of s0's context go to ete uncached on its first turn there."; !strings.Contains(flat(out), flat(want)) {
		t.Errorf("stdout:\n%s", out)
	}
}

// Removing a server a sessions: entry names would leave a config that cannot
// reload — and, with the proxy stopped, one it cannot start from. Refused, naming
// the step that clears the entry.
func TestServerRemove_RefusesWhileASessionOverrideNamesIt(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock+
		"          sessions:\n            s0: ete\n")
	code, _, errOut := runServerCmd(t, "", "remove", "ete", "--config", path)
	if code != 1 {
		t.Fatalf("exit %d, stderr:\n%s", code, errOut)
	}
	if want := "1 session moved to ete; stop routing s0 with: cortex server move s0 own"; !strings.Contains(flat(errOut), want) {
		t.Errorf("stderr:\n%s", errOut)
	}
}

// The prune keeps an override whose session only the archive holds — a resumed
// session's pin survived the restart, so its override must too. The stub answers
// only the archived listing, so a prune that read the live one instead would be
// blind and keep the dead entry too.
func TestServerMove_PruneKeepsAnArchivedSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/reload/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"last_success": time.Now(), "reloads_ok": 1, "reloads_failed": 0})
		case r.URL.Path == "/v1/sessions" && r.URL.Query().Get("archived") == "true":
			_ = json.NewEncoder(w).Encode(map[string]any{"sessions": []map[string]any{{"id": "s0"}, {"id": "archived"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")
	path := serverEnvWithSessions(t, addr, addr, routerBlock+
		"          sessions:\n            s0: glm\n            archived: glm\n            dead: glm\n")
	code, out, errOut := runServerCmd(t, "", "move", "s0", "ete", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	cfg := readConfig(t, path)
	if !strings.Contains(cfg, "archived: glm") {
		t.Errorf("the prune removed an archived session's override:\n%s", cfg)
	}
	if strings.Contains(cfg, "dead: glm") {
		t.Errorf("the prune kept a dead session's override:\n%s", cfg)
	}
}

// A session that already holds an entry but that the listing does not show —
// the archive off, or the session not seen since a restart — keeps the entry this
// move writes: the prune must not remove it after the move sets it.
func TestServerMove_PruneSparesTheMovedSession(t *testing.T) {
	sessions := sessionsAPI(t, "glm.example.com:8443") // lists s0, not moved
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock+
		"          sessions:\n            moved: glm\n            dead: glm\n")
	code, out, errOut := runServerCmd(t, "", "move", "moved", "ete", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	cfg := readConfig(t, path)
	if !strings.Contains(cfg, "moved: ete") {
		t.Errorf("the prune removed the moved session's entry:\n%s", cfg)
	}
	if strings.Contains(cfg, "dead:") {
		t.Errorf("the prune kept a dead session's override:\n%s", cfg)
	}
}

// A server named own could not be reached by `server move <id> own`, so add refuses
// the name.
func TestServerAdd_RefusesTheNameOwn(t *testing.T) {
	asked := stubKeyPrompt(t, "sk")
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	code, _, errOut := runServerCmd(t, "", "add", "own", "https://own.example.com", "--main", "opus", "--helper", "haiku", "--config", path)
	if code != 2 || !strings.Contains(errOut, "reserved") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if *asked != "" {
		t.Error("asked for a key for a server named own")
	}
}

// A listing that holds no session at all — the archive off after a restart, or
// just cleared — sees nothing dead: the move prunes no other session's entry,
// whose move may not have taken effect yet.
func TestServerMove_AnEmptyListingPrunesNothing(t *testing.T) {
	sessions := serveSessions(t, session.New(0, 0, 0))
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock+
		"          sessions:\n            pending: glm\n")
	code, out, errOut := runServerCmd(t, "", "move", "moved", "ete", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	cfg := readConfig(t, path)
	if !strings.Contains(cfg, "pending: glm") {
		t.Errorf("an empty listing pruned another session's override:\n%s", cfg)
	}
	if !strings.Contains(cfg, "moved: ete") {
		t.Errorf("config:\n%s", cfg)
	}
}

// Rule C4: the three fields are written under the server, the maps sorted, and a
// second --api for one protocol replaces the first.
func TestServerAdd_WritesTheAPIAuthHeaderAndHeaders(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	code, _, errOut := runServerCmd(t, "sk-bob", "add", "bob", "https://bob.example.com", "--main", "opus", "--helper", "haiku",
		"--api", "chat-completions=/x", "--api", "chat-completions=/v1/chat/completions", "--api", "anthropic-messages=/v1/messages",
		"--auth-header", "x-api-key", "--header", "User-Agent=bob-shell", "--header", "X-Client=cortex",
		"--key-stdin", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	want := `            bob:
              url: https://bob.example.com
              key: sk-bob
              main: opus
              helper: haiku
              api:
                anthropic-messages: /v1/messages
                chat-completions: /v1/chat/completions
              auth_header: x-api-key
              headers:
                User-Agent: bob-shell
                X-Client: cortex
`
	if got := readConfig(t, path); !strings.HasSuffix(got, want) {
		t.Errorf("config does not end with the new entry:\n%s", got)
	}
}

// Each bad flag is refused with exit 2 before the key is asked for, and the file is
// not written.
func TestServerAdd_RefusesABadAPIOrHeaderFlagBeforeAskingForAKey(t *testing.T) {
	asked := stubKeyPrompt(t, "sk")
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	before := readConfig(t, path)
	for _, tc := range []struct {
		flags []string
		want  string
	}{
		{[]string{"--api", "bogus=/x"}, "valid protocols: anthropic-messages, chat-completions, responses"},
		{[]string{"--api", "chat-completions"}, "want <protocol>=<path>"},
		{[]string{"--api", "chat-completions=v1"}, "must be absolute"},
		{[]string{"--auth-header", "Host"}, "cannot carry the key"},
		{[]string{"--header", "X-A=$HOME"}, "--header X-A: the value contains $"},
		{[]string{"--header", "Authorization=x"}, `"Authorization" cannot be set here`},
		{[]string{"--header", "X-A"}, "want <name>=<value>"},
	} {
		args := append([]string{"add", "bob", "https://bob.example.com", "--main", "opus", "--helper", "haiku", "--config", path}, tc.flags...)
		code, _, errOut := runServerCmd(t, "", args...)
		if code != 2 || !strings.Contains(errOut, tc.want) {
			t.Errorf("%v: exit %d, stderr:\n%s", tc.flags, code, errOut)
		}
		if strings.Contains(errOut, "$HOME") {
			t.Errorf("%v: stderr repeats the header value:\n%s", tc.flags, errOut)
		}
	}
	if *asked != "" || readConfig(t, path) != before {
		t.Error("a bad flag asked for a key or wrote the file")
	}
}

// realServerFuncs puts back the real serverModels and probeServer for the rest of
// the test, so that serverAdd talks to a fake server on loopback.
func realServerFuncs(t *testing.T, models func(routerconfig.Server) ([]string, string, error)) {
	t.Helper()
	prevModels, prevProbe := serverModels, probeServer
	serverModels, probeServer = models, probeAPI
	t.Cleanup(func() { serverModels, probeServer = prevModels, prevProbe })
}

func TestServerAdd_ProbesAndWritesTheAuthHeader(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	realServerFuncs(t, fetchServerModels)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("X-Api-Key") != "sk-k":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/v1/models":
			io.WriteString(w, `{"data":[{"id":"glm-5-3"}]}`)
		case r.URL.Path == "/v1/chat/completions":
			io.WriteString(w, `{"choices":[{"message":{"content":"p"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	code, out, errOut := runServerCmd(t, "sk-k", "add", "loc", srv.URL, "--main", "glm", "--helper", "glm", "--key-stdin", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "api chat-completions → /v1/chat/completions\n") || !strings.Contains(out, "auth_header → x-api-key\n") {
		t.Errorf("stdout:\n%s", out)
	}
	want := `              api:
                chat-completions: /v1/chat/completions
              auth_header: x-api-key
`
	if got := readConfig(t, path); !strings.HasSuffix(got, want) {
		t.Errorf("config does not end with the probed fields:\n%s", got)
	}
}

func TestServerAdd_ProbeFailureWritesNothing(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	realServerFuncs(t, fetchServerModels)
	before := readConfig(t, path)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"data":[{"id":"glm-5-3"}]}`)
			return
		}
		io.WriteString(w, `{"error":{}}`)
	}))
	t.Cleanup(srv.Close)
	code, _, errOut := runServerCmd(t, "sk-k", "add", "loc", srv.URL, "--main", "glm", "--helper", "glm", "--key-stdin", "--config", path)
	if code != 1 || !strings.Contains(errOut, "cortex server add: could not find which protocols loc serves: ") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("a failed probe wrote the config")
	}
}

func TestServerAdd_APIFlagSkipsTheProbe(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	prev := probeServer
	probeServer = func(context.Context, *http.Client, routerconfig.Server, string, string, bool) (map[string]string, string, error) {
		t.Error("the probe ran with --api")
		return nil, "", nil
	}
	t.Cleanup(func() { probeServer = prev })
	code, _, errOut := runServerCmd(t, "sk-k", "add", "loc", "https://loc.example.com", "--main", "glm", "--helper", "glm",
		"--api", "chat-completions=/v1/chat/completions", "--key-stdin", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

// bobStubs records what serverModels and probeServer see, and answers as Bob does.
type bobStubs struct {
	models routerconfig.Server
	probe  routerconfig.Server
	header string
	fixed  bool
}

func stubBob(t *testing.T) *bobStubs {
	t.Helper()
	got := &bobStubs{}
	prevModels, prevProbe := serverModels, probeServer
	serverModels = func(s routerconfig.Server) ([]string, string, error) {
		got.models = s
		return []string{"premium-ide", "fast"}, s.AuthHeader, nil
	}
	probeServer = func(_ context.Context, _ *http.Client, s routerconfig.Server, _, header string, fixed bool) (map[string]string, string, error) {
		got.probe, got.header, got.fixed = s, header, fixed
		return map[string]string{"chat-completions": "/v1/chat/completions"}, header, nil
	}
	t.Cleanup(func() { serverModels, probeServer = prevModels, prevProbe })
	return got
}

// The Bob command the docs show: the flags reach the model list and the probe,
// and the header stays fixed, so the probe does not try Bearer.
func TestServerAdd_BobDocumentedCommand(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	got := stubBob(t)
	code, out, errOut := runServerCmd(t, "sk-bob", "add", "bob", "https://api.us-east.bob.ibm.com/inference",
		"--main", "premium-ide", "--helper", "fast", "--auth-header", "x-api-key", "--header", "User-Agent=bob-shell",
		"--key-stdin", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	ua := map[string]string{"User-Agent": "bob-shell"}
	if got.models.AuthHeader != "x-api-key" || !maps.Equal(got.models.Headers, ua) {
		t.Errorf("serverModels saw auth_header %q, headers %v", got.models.AuthHeader, got.models.Headers)
	}
	if !got.fixed || got.header != "x-api-key" || !maps.Equal(got.probe.Headers, ua) {
		t.Errorf("probe saw header %q, fixed %v, headers %v", got.header, got.fixed, got.probe.Headers)
	}
	if strings.Contains(out, "auth_header →") {
		t.Errorf("a fixed header was shown as found by the probe:\n%s", out)
	}
	want := `            bob:
              url: https://api.us-east.bob.ibm.com/inference
              key: sk-bob
              main: premium-ide
              helper: fast
              api:
                chat-completions: /v1/chat/completions
              auth_header: x-api-key
              headers:
                User-Agent: bob-shell
`
	if cfg := readConfig(t, path); !strings.HasSuffix(cfg, want) {
		t.Errorf("config does not end with the Bob entry:\n%s", cfg)
	}
}

// add has no per-vendor defaults: a Bob host without the flags gets no auth
// header and no headers.
func TestServerAdd_BobHostGetsNoHiddenDefaults(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), "")
	got := stubBob(t)
	code, _, errOut := runServerCmd(t, "sk-bob", "add", "bob", "https://api.us-east.bob.ibm.com/inference",
		"--main", "premium-ide", "--helper", "fast", "--key-stdin", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got.models.AuthHeader != "" || len(got.models.Headers) != 0 || got.fixed || len(got.probe.Headers) != 0 {
		t.Errorf("defaults were added: models %+v, probe header %q fixed %v", got.models, got.header, got.fixed)
	}
	if cfg := readConfig(t, path); strings.Contains(cfg, "bob-shell") || strings.Contains(cfg, "auth_header") {
		t.Errorf("config:\n%s", cfg)
	}
}

// rename gives the server a new name in place, and every agents: and sessions: value
// naming it follows in the same write. Nothing else in the file changes.
func TestServerRename_RenamesTheServerAndWhatNamesIt(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock+
		"            opencode: glm\n          sessions:\n            s0: glm\n            s1: ete\n")
	before := readConfig(t, path)
	code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if want := "Renamed glm to zai. New claude-code and opencode sessions go to zai."; !strings.Contains(out, want) {
		t.Errorf("want %q in stdout:\n%s", want, out)
	}
	want := strings.NewReplacer(
		"            glm:\n", "            zai:\n",
		"            claude-code: glm\n", "            claude-code: zai\n",
		"            opencode: glm\n", "            opencode: zai\n",
		"            s0: glm\n", "            s0: zai\n",
	).Replace(before)
	if got := readConfig(t, path); got != want {
		t.Errorf("config:\n%s\nwant:\n%s", got, want)
	}
}

// The server's own lines stay byte for byte: the comments on and above it, and a key
// written as an environment variable reference, which a rename that copied the
// loaded value to a new key would write out as the secret itself.
func TestServerRename_KeepsTheServersBytesAndAnEnvReference(t *testing.T) {
	t.Setenv("GLM_KEY", "sk-glm-from-env")
	block := strings.Replace(routerBlock, "            glm:\n              url: https://glm.example.com:8443\n              key: sk-glm\n",
		"            # the GLM gateway\n            glm:   # added in October\n              url: https://glm.example.com:8443\n              key: ${GLM_KEY}\n", 1)
	path := serverEnv(t, newFakeStats(t, 0).addr(), block)
	if code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	got := readConfig(t, path)
	if want := "            # the GLM gateway\n            zai:   # added in October\n              url: https://glm.example.com:8443\n              key: ${GLM_KEY}\n"; !strings.Contains(got, want) {
		t.Errorf("the server's lines changed:\n%s", got)
	}
	if strings.Contains(got, "sk-glm-from-env") {
		t.Errorf("the environment variable's value was written into the file:\n%s", got)
	}
}

func TestServerRename_RefusesAnUnknownServer(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	before := readConfig(t, path)
	code, _, errOut := runServerCmd(t, "", "rename", "nope", "zai", "--config", path)
	if code != 1 || !strings.Contains(errOut, "no server named nope") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

// rename does not merge two servers: a name another server has is refused, with the
// way to free it.
func TestServerRename_RefusesATakenName(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	before := readConfig(t, path)
	code, _, errOut := runServerCmd(t, "", "rename", "glm", "ete", "--config", path)
	if code != 1 || !strings.Contains(errOut, "there is already a server named ete; remove it first") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

func TestServerRename_RefusesOwnAsTheNewName(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	code, _, errOut := runServerCmd(t, "", "rename", "glm", "own", "--config", path)
	if code != 2 || !strings.Contains(errOut, `"own" is reserved`) {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
}

func TestServerRename_ToItsOwnNameChangesNothing(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	before := readConfig(t, path)
	code, out, errOut := runServerCmd(t, "", "rename", "glm", "glm", "--config", path)
	if code != 0 || !strings.Contains(out, "nothing to change") {
		t.Errorf("exit %d, stdout:\n%s%s", code, out, errOut)
	}
	if readConfig(t, path) != before {
		t.Error("the config was written")
	}
}

func TestServerRename_WantsTwoNames(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock)
	for _, args := range [][]string{{"rename", "glm"}, {"rename", "glm", "zai", "extra"}} {
		code, _, errOut := runServerCmd(t, "", append(args, "--config", path)...)
		if code != 2 || !strings.Contains(errOut, "cortex server rename <name> <new-name>") {
			t.Errorf("%q: exit %d, stderr:\n%s", args, code, errOut)
		}
	}
}

// routedSessionsAPI is sessionsAPI with session s<i> routed by the router to servers[i]
// on hosts[i], as the proxy records it.
func routedSessionsAPI(t *testing.T, hosts, servers []string) string {
	t.Helper()
	store := session.New(0, 0, 0)
	for i, h := range hosts {
		store.Append(fmt.Sprintf("s%d", i), routedInferenceTo(h, servers[i]))
	}
	return serveSessions(t, store)
}

// The router pins a running session to its server by name and cannot rename its pins,
// so rename moves each running session it routed to the old name, by the sessions:
// entry agentop server move would write, in the same write. It asks nothing.
func TestServerRename_MovesTheRunningSessions(t *testing.T) {
	asks := stubConfirm(t, false)
	sessions := routedSessionsAPI(t,
		[]string{"glm.example.com:8443", "GLM.example.com:8443", "ete.example.com"}, []string{"glm", "glm", "ete"})
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock)
	before := readConfig(t, path)
	code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if want := "Renamed glm to zai. New claude-code sessions go to zai. 2 running sessions on glm move to zai with it."; !strings.Contains(flat(out), want) {
		t.Errorf("want %q in stdout:\n%s", want, out)
	}
	if errOut != "" {
		t.Errorf("stderr:\n%s", errOut)
	}
	want := strings.NewReplacer(
		"            glm:\n", "            zai:\n",
		"            claude-code: glm\n", "            claude-code: zai\n",
	).Replace(before) + "          sessions:\n            s0: zai\n            s1: zai\n"
	if got := readConfig(t, path); got != want {
		t.Errorf("want s0 and s1 moved with the rename, and s2, on ete, left alone:\n%s", got)
	}
	if *asks != 0 {
		t.Errorf("asked %d times", *asks)
	}
}

// A session that only sent to the server's host, with no server recorded, was not routed
// by the router, so it holds no pin to the old name. An entry would pull it into the
// router, onto the new name's key, so it gets none, and the warning says why (#2083
// review).
func TestServerRename_LeavesAnUnroutedSessionOnTheHostAlone(t *testing.T) {
	sessions := sessionsAPI(t, "glm.example.com:8443")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock)
	code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path)
	if code != 0 || strings.Contains(out, "move to zai with it") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if strings.Contains(readConfig(t, path), "sessions:") {
		t.Errorf("wrote a sessions: entry for a session the router did not route:\n%s", readConfig(t, path))
	}
	if want := "cortex server rename: warning: 1 running session last sent inference to glm with no server recorded, so none " +
		"of them moves. One the proxy routed there gets an error asking for a new session: cortex server move <session-id> zai moves it."; !strings.Contains(flat(errOut), want) {
		t.Errorf("want %q in stderr:\n%s", want, errOut)
	}
}

// A session that already has a sessions: entry naming the server follows by the entry's
// rewrite, so it is counted, and gets no second entry.
func TestServerRename_RewritesAMovedSessionsEntryOnce(t *testing.T) {
	sessions := routedSessionsAPI(t, []string{"glm.example.com:8443", "glm.example.com:8443"}, []string{"glm", "glm"})
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock+"          sessions:\n            s0: glm\n")
	code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path)
	if code != 0 || !strings.Contains(out, "2 running sessions on glm move to zai with it.") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	got := readConfig(t, path)
	if !strings.HasSuffix(got, "          sessions:\n            s0: zai\n            s1: zai\n") {
		t.Errorf("want s0's entry rewritten and one entry added for s1:\n%s", got)
	}
}

// A session the user moved elsewhere that has sent nothing since still shows the old
// server as its last, but its sessions: entry is the user's choice: rename leaves it,
// and does not count it.
func TestServerRename_LeavesASessionMovedElsewhere(t *testing.T) {
	sessions := routedSessionsAPI(t, []string{"glm.example.com:8443"}, []string{"glm"})
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock+"          sessions:\n            s0: ete\n")
	code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path)
	if code != 0 || strings.Contains(out, "running session") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if got := readConfig(t, path); !strings.HasSuffix(got, "          sessions:\n            s0: ete\n") {
		t.Errorf("want s0 left on ete:\n%s", got)
	}
}

// A session list that cannot be read adds no entry, but an entry that already names the
// server is still rewritten, so the warning says only those move, and gives the command
// that moves another (#2083 review).
func TestServerRename_WarnsWhenTheSessionsCannotBeRead(t *testing.T) {
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), closedAddr(t), routerBlock+"          sessions:\n            s0: glm\n")
	code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path)
	if code != 0 || !strings.Contains(out, "Renamed glm to zai.") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if want := "cortex server rename: warning: cortex could not read the proxy's running sessions, so only a session whose " +
		"sessions: entry named glm moves to zai. Another the proxy routed to glm gets an error asking for a new session: " +
		"cortex server move <session-id> zai moves it."; !strings.Contains(flat(errOut), want) {
		t.Errorf("want %q in stderr:\n%s", want, errOut)
	}
	if got := readConfig(t, path); !strings.HasSuffix(got, "          sessions:\n            s0: zai\n") {
		t.Errorf("want only s0's entry, rewritten:\n%s", got)
	}
}

// rename decides its entries from one read of the file and writes on a later one, so a
// server move written between them, for a session it moves, must stop the write, not be
// replaced by it (CodeRabbit on #2083).
func TestServerRename_WritesNothingIfTheRouterChanged(t *testing.T) {
	store := session.New(0, 0, 0)
	store.Append("s0", routedInferenceTo("glm.example.com:8443", "glm"))
	api := sessionapi.New(":0", store).Server().Handler
	var path string
	var moved atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Another agentop moves s0 to ete while this rename reads the sessions.
		if moved.CompareAndSwap(false, true) {
			if err := os.WriteFile(path, []byte(readConfig(t, path)+"          sessions:\n            s0: ete\n"), 0o600); err != nil {
				t.Error(err)
			}
		}
		api.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		ts.Close()
		store.Close()
	})
	path = serverEnvWithSessions(t, newFakeStats(t, 0).addr(), strings.TrimPrefix(ts.URL, "http://"), routerBlock)
	code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path)
	if code != 1 || !strings.Contains(flat(errOut), "the inference-router entry changed since cortex read it, so nothing was written; "+
		"run cortex server rename glm zai again") {
		t.Fatalf("exit %d:\n%s%s", code, out, errOut)
	}
	got := readConfig(t, path)
	if !strings.HasSuffix(got, "          sessions:\n            s0: ete\n") || !strings.Contains(got, "            glm:\n") {
		t.Errorf("want the move to ete kept and nothing renamed:\n%s", got)
	}
}

// With no running session on the server, rename moves none and says nothing of it.
func TestServerRename_SaysNothingWhenNoRunningSessionUsesIt(t *testing.T) {
	sessions := sessionsAPI(t, "ete.example.com")
	path := serverEnvWithSessions(t, newFakeStats(t, 0).addr(), sessions, routerBlock)
	code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path)
	if code != 0 || errOut != "" || strings.Contains(out, "running session") || strings.Contains(readConfig(t, path), "sessions:") {
		t.Errorf("exit %d: %s%s", code, out, errOut)
	}
}

// A key_routes: entry naming the server, on either side, follows the rename: without it
// the config would not load.
func TestServerRename_RewritesTheKeyRoutesThatNameIt(t *testing.T) {
	for _, tc := range []struct{ name, routes, want string }{
		{"its key", "            glm: ete\n", "            zai: ete\n"},
		{"its server", "            ete: glm\n", "            ete: zai\n"},
		{"both", "            glm: glm\n", "            zai: zai\n"},
		{"both entries", "            ete: glm\n            glm: ete\n", "            ete: zai\n            zai: ete\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := serverEnv(t, newFakeStats(t, 0).addr(), routerBlock+"          key_routes:\n"+tc.routes)
			before := readConfig(t, path)
			code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path)
			if code != 0 {
				t.Fatalf("exit %d: %s%s", code, out, errOut)
			}
			want := strings.NewReplacer(
				"            glm:\n", "            zai:\n",
				"            claude-code: glm\n", "            claude-code: zai\n",
				tc.routes, tc.want,
			).Replace(before)
			if got := readConfig(t, path); got != want {
				t.Errorf("want:\n%s\ngot:\n%s", want, got)
			}
		})
	}
}

// An agent named by a retired spelling is written under today's, as use writes it.
func TestServerRename_MovesARetiredAgentSpelling(t *testing.T) {
	path := serverEnv(t, newFakeStats(t, 0).addr(), strings.Replace(routerBlock,
		"            claude-code: glm\n", "            bob-shell: glm\n", 1))
	if code, out, errOut := runServerCmd(t, "", "rename", "glm", "zai", "--config", path); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	got := readConfig(t, path)
	if !strings.Contains(got, "            bob: zai\n") || strings.Contains(got, "bob-shell") {
		t.Errorf("want bob: zai and no retired spelling:\n%s", got)
	}
}
