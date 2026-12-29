package pipeline

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/rossoctl/accountant"
)

// fakeAccountant records what the pipeline handed it, at the moment it handed it.
type fakeAccountant struct {
	calls       []string
	startClient string // pctx.ClientBody() at RequestStart
	endClient   string // pctx.ClientBody() at RequestEnd
	endBody     string // pctx.Body at RequestEnd
	pluginsRun  int    // how many plugins had run when RequestStart was called
	ran         *int
}

func (f *fakeAccountant) RequestStart(pctx *Context) {
	f.calls = append(f.calls, "start")
	f.startClient = string(pctx.ClientBody())
	if f.ran != nil {
		f.pluginsRun = *f.ran
	}
}

func (f *fakeAccountant) RequestEnd(pctx *Context) {
	f.calls = append(f.calls, "end")
	f.endClient = string(pctx.ClientBody())
	f.endBody = string(pctx.Body)
}

func (f *fakeAccountant) RequestFinish(pctx *Context) {
	f.calls = append(f.calls, "finish")
}

func TestRun_CallsStartBeforeFirstPluginAndEndAfterLast(t *testing.T) {
	ran := 0
	counting := func(name string, next *stubPlugin) *stubPlugin {
		return &stubPlugin{name: name, caps: next.caps, onReq: func(ctx context.Context, pctx *Context) Action {
			ran++
			return next.onReq(ctx, pctx)
		}}
	}
	acc := &fakeAccountant{ran: &ran}
	p, err := New([]Plugin{counting("a", appender("a", "+a")), counting("b", appender("b", "+b"))}, WithAccountant(acc))
	if err != nil {
		t.Fatal(err)
	}
	pctx := &Context{Body: []byte("client")}
	if act := p.Run(context.Background(), pctx); act.Type != Continue {
		t.Fatalf("action = %v", act.Type)
	}
	if got := len(acc.calls); got != 2 || acc.calls[0] != "start" || acc.calls[1] != "end" {
		t.Fatalf("calls = %v, want [start end]", acc.calls)
	}
	if acc.pluginsRun != 0 {
		t.Errorf("RequestStart ran after %d plugins, want before the first", acc.pluginsRun)
	}
	if acc.startClient != "client" || acc.endClient != "client" {
		t.Errorf("ClientBody = %q at start, %q at end; want the body before any plugin", acc.startClient, acc.endClient)
	}
	if acc.endBody != "client+a+b" {
		t.Errorf("pctx.Body at RequestEnd = %q, want the mutated body", acc.endBody)
	}
}

// Review Focus 1: a request a plugin rejects gets RequestStart but no RequestEnd, so no
// accounting work is started for a request that never went upstream.
func TestRun_RejectSkipsEnd(t *testing.T) {
	acc := &fakeAccountant{}
	deny := &stubPlugin{name: "deny", onReq: func(context.Context, *Context) Action {
		return Deny("no", "no")
	}}
	p, err := New([]Plugin{deny}, WithAccountant(acc))
	if err != nil {
		t.Fatal(err)
	}
	if act := p.Run(context.Background(), &Context{Body: []byte("x")}); act.Type != Reject {
		t.Fatalf("action = %v, want Reject", act.Type)
	}
	if len(acc.calls) != 1 || acc.calls[0] != "start" {
		t.Fatalf("calls = %v, want [start]", acc.calls)
	}
}

func TestRun_CancelSkipsEnd(t *testing.T) {
	acc := &fakeAccountant{}
	p, err := New([]Plugin{&stubPlugin{name: "a"}}, WithAccountant(acc))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if act := p.Run(ctx, &Context{}); act.Type != Reject {
		t.Fatalf("action = %v, want Reject", act.Type)
	}
	if len(acc.calls) != 1 || acc.calls[0] != "start" {
		t.Fatalf("calls = %v, want [start]", acc.calls)
	}
}

func TestRun_NoAccountantKeepsNoClientBody(t *testing.T) {
	p, err := New([]Plugin{appender("a", "+a")})
	if err != nil {
		t.Fatal(err)
	}
	pctx := &Context{Body: []byte("client")}
	p.Run(context.Background(), pctx)
	if pctx.ClientBody() != nil {
		t.Errorf("ClientBody = %q with no accountant, want nil", pctx.ClientBody())
	}
}

func TestReportOps_StampsOperatorAndDryRun(t *testing.T) {
	report := func(name string, ops ...accountant.Operation) *stubPlugin {
		return &stubPlugin{name: name, onReq: func(_ context.Context, pctx *Context) Action {
			pctx.ReportOps(ops...)
			return Action{Type: Continue}
		}}
	}
	p, err := New([]Plugin{
		report("p1", accountant.Operation{ID: "1"}, accountant.Operation{ID: "2", Operator: "p1.sub"}),
		report("p2", accountant.Operation{ID: "3"}),
	}, WithPolicies(ErrorPolicyEnforce, ErrorPolicyObserve))
	if err != nil {
		t.Fatal(err)
	}
	pctx := &Context{}
	p.Run(context.Background(), pctx)
	ops := pctx.ReportedOps()
	if len(ops) != 3 {
		t.Fatalf("ops = %+v, want 3", ops)
	}
	want := []struct {
		id, operator string
		dry          bool
	}{{"1", "p1", false}, {"2", "p1.sub", false}, {"3", "p2", true}}
	for i, w := range want {
		if ops[i].ID != w.id || ops[i].Operator != w.operator || ops[i].DryRun != w.dry {
			t.Errorf("op %d = {ID:%q Operator:%q DryRun:%v}, want {%q %q %v}",
				i, ops[i].ID, ops[i].Operator, ops[i].DryRun, w.id, w.operator, w.dry)
		}
	}
	// A copy: a caller cannot change what the pipeline recorded.
	ops[0].Operator = "changed"
	if pctx.ReportedOps()[0].Operator != "p1" {
		t.Error("ReportedOps returned the context's own slice")
	}
}

func TestReportOps_KeepsAnExplicitDryRun(t *testing.T) {
	pctx := &Context{}
	pctx.setCurrent("p", InvocationPhaseRequest, ErrorPolicyEnforce)
	pctx.ReportOps(accountant.Operation{DryRun: true})
	pctx.clearCurrent()
	if !pctx.ReportedOps()[0].DryRun {
		t.Error("an op the plugin marked DryRun lost the mark")
	}
}

func TestNeedsRequestBody_TrueWithAccountant(t *testing.T) {
	plain, err := New([]Plugin{&stubPlugin{name: "a"}})
	if err != nil {
		t.Fatal(err)
	}
	if plain.NeedsRequestBody() {
		t.Fatal("a pipeline with no body reader needs no request body")
	}
	acc, err := New([]Plugin{&stubPlugin{name: "a"}}, WithAccountant(&fakeAccountant{}))
	if err != nil {
		t.Fatal(err)
	}
	if !acc.NeedsRequestBody() {
		t.Error("an accountant needs the request body buffered")
	}
}

// The client body is the slice the listener handed in, not a copy: that is safe only while no
// mutator writes into that slice, and SetBody replaces the slice rather than writing it.
func TestClientBody_NotAliasedByMutator(t *testing.T) {
	acc := &fakeAccountant{}
	p, err := New([]Plugin{appender("a", "+a")}, WithAccountant(acc))
	if err != nil {
		t.Fatal(err)
	}
	// Spare capacity, so an in-place append would write into the client's backing array.
	client := make([]byte, 6, 64)
	copy(client, "client")
	pctx := &Context{Body: client}
	p.Run(context.Background(), pctx)
	if got := string(pctx.ClientBody()); got != "client" {
		t.Errorf("ClientBody = %q, want %q", got, "client")
	}
	if got := string(client[:cap(client)][:8]); got[6:] != "\x00\x00" {
		t.Errorf("the mutator wrote into the client body's backing array: %q", got)
	}
}

func TestAccountingThread(t *testing.T) {
	pctx := &Context{}
	if _, _, ok := pctx.AccountingThread(); ok {
		t.Fatal("ok before any SetAccountingThread")
	}
	pctx.SetAccountingThread("t1", "main")
	id, parent, ok := pctx.AccountingThread()
	if !ok || id != "t1" || parent != "main" {
		t.Errorf("AccountingThread = %q %q %v", id, parent, ok)
	}
	pctx.SetAccountingThread("", "x")
	if _, _, ok := pctx.AccountingThread(); !ok {
		t.Error("an empty id must not clear a thread set before")
	}
}

// An engine's model calls run on goroutines of their own while the plugin is still dispatched
// (context-guru's extract stage runs six at once). OpReporter.Report must be safe beside them,
// beside the framework's own stamping on the request goroutine, and beside ReportedOps. Run with
// -race.
func TestOpReporter_ConcurrentWithDispatch(t *testing.T) {
	const n = 16
	pctx := &Context{}
	reporter := OpReporter{c: pctx, operator: "engine", dryRun: true}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if !reporter.Report(accountant.Operation{Kind: accountant.KindSpend}) {
				t.Error("OpReporter.Report dropped an op before the list was sealed")
			}
		}()
	}
	close(start)
	for i := 0; i < 50; i++ {
		pctx.setCurrent("other", InvocationPhaseRequest, ErrorPolicyEnforce)
		pctx.ReportOps(accountant.Operation{ID: "main"})
		_ = pctx.ReportedOps()
		pctx.clearCurrent()
	}
	wg.Wait()
	var spends int
	for _, op := range pctx.ReportedOps() {
		if op.Kind != accountant.KindSpend {
			continue
		}
		spends++
		if op.Operator != "engine" || !op.DryRun {
			t.Errorf("op = {Operator:%q DryRun:%v}, want the operator and dry run it was reported with", op.Operator, op.DryRun)
		}
	}
	if spends != n {
		t.Errorf("spend ops = %d, want %d", spends, n)
	}
}

// The zero OpReporter belongs to no request, so Report on it must not panic.
func TestOpReporter_ZeroValueReportsNothing(t *testing.T) {
	var r OpReporter
	if r.Report(accountant.Operation{ID: "1"}) {
		t.Error("zero OpReporter.Report returned true, want false")
	}
}

// OpReporter.Report takes the operator and dry-run state the reporter was built with and reads
// nothing of the plugin being dispatched, so an op reported after the plugin returned is not
// given another's name.
func TestOpReporter_ReadsNoDispatchState(t *testing.T) {
	pctx := &Context{}
	pctx.setCurrent("someone-else", InvocationPhaseRequest, ErrorPolicyObserve)
	reporter := OpReporter{c: pctx, operator: "engine", dryRun: false}
	reporter.Report(accountant.Operation{ID: "1"}, accountant.Operation{ID: "2", Operator: "engine.sub", DryRun: true})
	pctx.clearCurrent()
	ops := pctx.ReportedOps()
	if len(ops) != 2 {
		t.Fatalf("ops = %+v, want 2", ops)
	}
	if ops[0].Operator != "engine" || ops[0].DryRun {
		t.Errorf("op 0 = {Operator:%q DryRun:%v}, want {engine false}", ops[0].Operator, ops[0].DryRun)
	}
	if ops[1].Operator != "engine.sub" || !ops[1].DryRun {
		t.Errorf("op 1 = {Operator:%q DryRun:%v}, want its own operator and dry run kept", ops[1].Operator, ops[1].DryRun)
	}
}

// Run seals the op list right before RequestEnd hands it to the accountant. An op reported after
// that (a detached model call, a spec non-goal) is dropped and counted, not appended to a list
// nobody reads again.
func TestReportOps_AfterRunIsDroppedAndCounted(t *testing.T) {
	var held *Context
	keep := &stubPlugin{name: "keep", onReq: func(_ context.Context, pctx *Context) Action {
		held = pctx
		pctx.ReportOps(accountant.Operation{ID: "in-request"})
		return Action{Type: Continue}
	}}
	acc := &fakeAccountant{}
	p, err := New([]Plugin{keep}, WithAccountant(acc))
	if err != nil {
		t.Fatal(err)
	}
	pctx := &Context{Body: []byte("x")}
	p.Run(context.Background(), pctx)

	before := LateOpsDropped()
	reporter := OpReporter{c: held, operator: "keep", dryRun: false}
	done := make(chan bool)
	go func() { done <- reporter.Report(accountant.Operation{ID: "late"}) }()
	if <-done {
		t.Error("OpReporter.Report after Run returned true, want the op dropped")
	}
	held.ReportOps(accountant.Operation{ID: "late-2"})
	if got := LateOpsDropped() - before; got != 2 {
		t.Errorf("LateOpsDropped grew by %d, want 2", got)
	}
	ops := pctx.ReportedOps()
	if len(ops) != 1 || ops[0].ID != "in-request" {
		t.Errorf("ops = %+v, want only the in-request op", ops)
	}
}

// SetClientCompaction keeps a verdict, and an empty one does not erase it.
func TestContext_ClientCompaction(t *testing.T) {
	var c Context
	if got := c.ClientCompaction(); got != "" {
		t.Fatalf("new Context: ClientCompaction = %q, want empty", got)
	}
	c.SetClientCompaction(accountant.CompactionUnknown)
	c.SetClientCompaction("")
	if got := c.ClientCompaction(); got != accountant.CompactionUnknown {
		t.Fatalf("ClientCompaction = %q, want %q", got, accountant.CompactionUnknown)
	}
}

// A key from a plugin's own config overrides the client's basis with what the key implies. A
// shape that BillingFrom cannot read counts as an API key, not as unknown.
//
// SetBillingFromOwnKey reads only the credential headers a plugin can actually write
// (credentialHeadersOnly): a leftover client header the plugin never touched, such as
// Chatgpt-Account-Id from a Codex client on a ChatGPT login, must not outrank the server's own
// key — accountant v0.29.0 checks its chatgpt-codex rule ahead of its header-only
// bearer-api-key rule (rossoctl/cortex#2590 review finding).
func TestSetBillingFromOwnKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    http.Header
		want accountant.BillingMode
	}{
		{"api key", http.Header{"Authorization": {"Bearer sk-ant-api03-own"}}, accountant.BillingAPI},
		{"subscription token", http.Header{"Authorization": {"Bearer sk-ant-oat01-own"}}, accountant.BillingSubscription},
		{"opaque key in a custom header", http.Header{"X-Custom-Key": {"opaque"}}, accountant.BillingAPI},
		{"opaque bearer", http.Header{"Authorization": {"Bearer gsk_opaque"}}, accountant.BillingAPI},
		{"leftover Chatgpt-Account-Id, sk- key written",
			http.Header{"Authorization": {"Bearer sk-ant-api03-own"}, "Chatgpt-Account-Id": {"acct_123"}}, accountant.BillingAPI},
		{"leftover Chatgpt-Account-Id under a non-canonical key, sk- key written",
			http.Header{"Authorization": {"Bearer sk-ant-api03-own"}, "CHATGPT-ACCOUNT-ID": {"acct_123"}}, accountant.BillingAPI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Context{Headers: tc.h}
			c.SetBillingFromOwnKey()
			if got, ok := c.BillingOverride(); !ok || got != tc.want {
				t.Errorf("BillingOverride = %q, %v; want %q, true", got, ok, tc.want)
			}
		})
	}
}

// A credential a plugin got for the client overrides the basis only when it reads as an API key.
// Since accountant v0.29.0, BillingFrom's default for any credential it cannot place more
// specifically is BillingAPI, not BillingUnknown — so a gateway or IdP JWT with no subscription
// marker (no chatgpt-account-id header, no chatgpt.com destination) now overrides too, including
// over an earlier override: the credential this server hands the destination is what the
// destination bills, and accountant no longer assumes that credential shape alone means a
// subscription login.
func TestSetBillingIfAPIKey(t *testing.T) {
	jwt := "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJhbGljZSJ9.c2lnbmF0dXJl"
	for _, tc := range []struct {
		name   string
		h      http.Header
		before accountant.BillingMode
		want   accountant.BillingMode
		wantOK bool
	}{
		{"api key overrides", http.Header{"Authorization": {"Bearer sk-vault-key"}}, "", accountant.BillingAPI, true},
		{"IdP JWT overrides (api by default)", http.Header{"Authorization": {"Bearer " + jwt}}, "", accountant.BillingAPI, true},
		{"opaque bearer overrides (api by default)", http.Header{"Authorization": {"Bearer opaque"}}, "", accountant.BillingAPI, true},
		{"IdP JWT now replaces an earlier override", http.Header{"Authorization": {"Bearer " + jwt}}, accountant.BillingSubscription, accountant.BillingAPI, true},
		{"no credential does not override", http.Header{}, accountant.BillingSubscription, accountant.BillingSubscription, true},
		{"sk- key overrides despite a leftover Chatgpt-Account-Id",
			http.Header{"Authorization": {"Bearer sk-vault-key"}, "Chatgpt-Account-Id": {"acct_123"}}, "", accountant.BillingAPI, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Context{Headers: tc.h}
			c.SetBillingOverride(tc.before)
			c.SetBillingIfAPIKey()
			if got, ok := c.BillingOverride(); ok != tc.wantOK || got != tc.want {
				t.Errorf("BillingOverride = %q, %v; want %q, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// TestBillingSnapshot_ClassifiesFromHeaderAndDestination covers rossoctl/cortex#2590's three
// cases: BillingSnapshot now reads the client's destination (Host, Path) as well as its headers,
// through accountant's BillingClassifier (accountant v0.29.0).
func TestBillingSnapshot_ClassifiesFromHeaderAndDestination(t *testing.T) {
	gatewayJWT := "eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiJrZXljbG9hayJ9.c2lnbmF0dXJl"
	for _, tc := range []struct {
		name string
		c    *Context
		want accountant.BillingMode
	}{
		{
			name: "gateway JWT to a non-subscription host -> api",
			c: &Context{
				Headers: http.Header{"Authorization": {"Bearer " + gatewayJWT}},
				Host:    "api.anthropic.com", Path: "/v1/messages",
			},
			want: accountant.BillingAPI,
		},
		{
			name: "opaque bearer -> api",
			c: &Context{
				Headers: http.Header{"Authorization": {"Bearer gsk_abcdef123456"}},
				Host:    "api.anthropic.com", Path: "/v1/messages",
			},
			want: accountant.BillingAPI,
		},
		{
			name: "ya29. to cloudcode-pa.googleapis.com/v1internal:generateContent -> subscription",
			c: &Context{
				Headers: http.Header{"Authorization": {"Bearer ya29.a0AfH6SMabcdef"}},
				Host:    "cloudcode-pa.googleapis.com", Path: "/v1internal:generateContent",
			},
			want: accountant.BillingSubscription,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.c.BillingSnapshot().Mode; got != tc.want {
				t.Errorf("BillingSnapshot().Mode = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBillingSnapshot_KeepsClientsOriginalHostAcrossARedirect checks that a routing plugin's
// Redirect and SetRedirectPath, which overwrite Context.Host and Context.Path in place
// (destination.go), do not change what BillingSnapshot already captured. Pipeline.Run takes the
// snapshot before any plugin runs (pipeline.go), so a request inference-router sends on to
// another host must still be classified on the host and path the CLIENT addressed.
//
// The ya29. credential here matches the bearer-api-key rule (BillingAPI) against the client's
// original destination. It would instead match the host-and-path gemini-code-assist rule
// (BillingSubscription) if read against the redirect target — cloudcode-pa.googleapis.com's
// /v1internal: path — which is exactly the misclassification a snapshot read too late would
// cause.
func TestBillingSnapshot_KeepsClientsOriginalHostAcrossARedirect(t *testing.T) {
	plugin := redirector(true, func(c *Context) {
		if err := c.Redirect(mustURL("https://cloudcode-pa.googleapis.com")); err != nil {
			t.Fatalf("Redirect: %v", err)
		}
		if err := c.SetRedirectPath("/v1internal:generateContent"); err != nil {
			t.Fatalf("SetRedirectPath: %v", err)
		}
	})
	p, err := New([]Plugin{plugin})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	pctx := &Context{
		Direction: Outbound, Scheme: "http", Host: "a.example", Path: "/v1/messages",
		Headers: http.Header{"Authorization": {"Bearer ya29.a0AfH6SMabcdef"}},
	}
	pctx.MarkRedirectable()
	if act := p.Run(context.Background(), pctx); act.Type != Continue {
		t.Fatalf("Run: action = %v", act.Type)
	}

	if pctx.Host != "cloudcode-pa.googleapis.com" || pctx.Path != "/v1internal:generateContent" {
		t.Fatalf("pctx after redirect = %s%s, want the redirect target", pctx.Host, pctx.Path)
	}
	if got := pctx.BillingSnapshot(); got.Mode != accountant.BillingAPI {
		t.Errorf("BillingSnapshot().Mode = %q, want %q (classified on the client's original "+
			"a.example destination, before the redirect, not on the redirect target)",
			got.Mode, accountant.BillingAPI)
	}
}
