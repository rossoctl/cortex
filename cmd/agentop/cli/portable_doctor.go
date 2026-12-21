package cli

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"

	"github.com/rossoctl/cortex/cmd/agentop/checklist"
	"github.com/rossoctl/cortex/core/config"
	"github.com/rossoctl/cortex/core/portable"
	"github.com/rossoctl/cortex/core/tlsbridge"
)

const portableDoctorUsage = `cortex --portable doctor - check this directory's portable Cortex

Usage:
  cortex --portable doctor

Checks what a portable Cortex has, in place of an install's service, shell profile and
agent settings: its directory and portable.json, whether its proxy and session API answer
on its ports, its CA, what the proxy passes through unread (and why it cannot name a
client, under a sandbox), and when it last looked for a newer release. It changes nothing.
Exits 1 when a check fails.
`

// runPortableDoctor is `cortex --portable doctor` (#2474 stage 4). The install's doctor
// plans setup's steps, which a portable Cortex does not have, so this checks what it does
// have instead. It reads only this directory's portable instance, never a borrowed one: a
// doctor of a Cortex elsewhere belongs in that directory.
func runPortableDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(stdout, portableSpell(portableDoctorUsage))
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "cortex: %v\n%s", err, portableSpell(portableDoctorUsage))
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "cortex: unexpected argument %q\n%s", fs.Arg(0), portableSpell(portableDoctorUsage))
		return 2
	}

	ui := checklist.New(stdout, isTerminal(stdout))
	defer ui.Close()
	ui.Header("rosso cortex · portable doctor", version+" · "+runtime.GOOS+"/"+runtime.GOARCH)
	ui.Blank()
	failed := portableDoctorChecks(ui, time.Now())
	ui.Blank()
	if !failed {
		ui.Plain("Nothing to fix.")
		return 0
	}
	ui.Plain(portableSpell("Run the fix lines above, then cortex --portable doctor again."))
	return 1
}

// portableDoctorChecks draws every check and reports whether one failed.
func portableDoctorChecks(ui *checklist.UI, now time.Time) (failed bool) {
	p, err := portableDir()
	if err != nil {
		ui.Fail("directory", err.Error())
		return true
	}
	d, err := portable.ReadDescriptor(p.Descriptor)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		ui.Fail("directory", "no portable Cortex was started here: there is no "+p.Descriptor)
		ui.Remedy("fix: ", portableSpell("cortex --portable"))
		return true
	case err != nil:
		ui.Fail("directory", p.Descriptor+" cannot be read: "+err.Error())
		ui.Remedy("fix: ", "move or remove "+p.Dir+" yourself (its session history and cost ledger are inside it)")
		return true
	case d.Dir != "" && filepath.Clean(d.Dir) != filepath.Clean(p.Dir):
		ui.Fail("directory", "it was copied or moved from "+d.Dir+": its config still names that place, "+
			"so a run here would write there")
		// The port block it keeps is the original's: right for a move, but a copy whose original
		// still runs then fails to bind, so the flag is named here (clawgenti on #2478).
		ui.Remedy("fix: ", "delete "+p.Config+" and start it again, to write a config for this place. "+
			"It keeps its port block, ports "+strconv.Itoa(d.PortsOf().Base)+"-"+strconv.Itoa(d.PortsOf().Health)+
			"; if the directory it was copied from still runs, start with --portable-port-base N instead. "+
			"The servers, script slots and pipeline edits in that config are not kept")
		// Stop here: the ports below come from the copied descriptor, so the checks would
		// describe the original directory's proxy, not this one (clawgenti on #2478).
		return true
	default:
		ui.Done("directory", p.Dir+" ("+portable.DescriptorFile+", made by "+orUnknown(d.Version)+")", 0)
	}

	ports := d.PortsOf()
	stats := "http://" + portable.Addr(ports.Stats)
	running := false
	cfg, err := runningConfigWithin(stats+"/", runningConfigTimeout)
	switch {
	case err != nil:
		ui.Fail("proxy", fmt.Sprintf("not running: nothing answers on %s", portable.Addr(ports.Stats)))
		ui.Remedy("start it: ", portableSpell("cortex --portable"))
		failed = true
	case !portableDoctorSameDir(cfg.TLSBridge, p):
		// The default block is shared by every portable directory: what answers may be
		// another directory's proxy, and then exec here records into that one (clawgenti on
		// #2478). Its CA directory says whose it is.
		other := "an unknown place"
		if cfg.TLSBridge != nil && cfg.TLSBridge.CADir != "" {
			other = filepath.Dir(cfg.TLSBridge.CADir)
		}
		ui.Fail("proxy", fmt.Sprintf("another Cortex holds ports %d-%d: its files are in %s, not %s",
			ports.Base, ports.Health, other, p.Dir))
		// Editing the listeners first: deleting the config also drops its servers, script
		// slots and pipeline edits (clawgenti on #2478). setupPortable reads the block from
		// the config, so the edited block is what the next start binds and records.
		ui.Remedy("fix: ", "stop that one, or give this directory its own ports: change the five "+
			"addresses in "+p.Config+" (the four under listener: and stats.address) to another five "+
			"consecutive ports, and start it again. "+
			"(Deleting that file and starting with --portable-port-base N also works, but drops the "+
			"servers, script slots and pipeline edits it holds.)")
		failed = true
	default:
		running = true
		ui.Done("proxy", fmt.Sprintf("running on loopback, ports %d-%d", ports.Base, ports.Health), 0)
	}
	if running {
		api := "http://" + portable.Addr(ports.SessionAPI)
		if localSessionAPIUp(api) {
			ui.Done("session API", "answers on "+portable.Addr(ports.SessionAPI)+" (observe, cost, report)", 0)
		} else {
			ui.Fail("session API", "nothing answers on "+portable.Addr(ports.SessionAPI)+", so observe, cost and report have nothing to read")
			ui.Remedy("fix: ", portableSpell("stop it with Ctrl-C and start it again: cortex --portable"))
			failed = true
		}
	}

	if portableDoctorCA(ui, p) {
		failed = true
	}
	if running {
		portableDoctorUnread(ui, stats)
	}
	portableDoctorUpdate(ui, p, now)
	return failed
}

// portableDoctorCA checks the CA files the proxy wrote: the certificate agents trust, and the
// bundle exec hands them.
func portableDoctorCA(ui *checklist.UI, p portable.Paths) (failed bool) {
	var ca []byte // what ca.crt holds
	for _, name := range []string{"ca.crt", tlsbridge.TrustBundleName} {
		path := filepath.Join(p.CADir, name)
		fi, err := os.Stat(path)
		if err != nil {
			ui.Fail("CA", "no "+name+" in "+p.CADir)
			ui.Remedy("fix: ", portableSpell("start it, which writes it: cortex --portable"))
			return true
		}
		// A regular file it can read: Stat also succeeds for a directory, which an agent
		// cannot load as a certificate (CodeRabbit on #2478).
		if !fi.Mode().IsRegular() {
			ui.Fail("CA", path+" is not a file")
			ui.Remedy("fix: ", "remove it, then "+portableSpell("start it again, which writes it: cortex --portable"))
			return true
		}
		b, err := os.ReadFile(path)
		if err != nil {
			ui.Fail("CA", path+" cannot be read: "+err.Error())
			return true
		}
		// A file that opens is not yet a certificate: an emptied ca.crt passed (CodeRabbit on
		// #2478). Every PEM block in ca.crt must be a certificate that parses, and there must be
		// one; the bundle must hold it.
		why := ""
		if name == tlsbridge.TrustBundleName {
			why = trustBundleProblem(b, ca)
		} else {
			ca, why = b, pemCertificatesProblem(b)
		}
		if why != "" {
			ui.Fail("CA", path+" "+why)
			ui.Remedy("fix: ", "remove it, then "+portableSpell("start it again, which writes it: cortex --portable"))
			return true
		}
	}
	ui.Done("CA", "ca.crt and "+tlsbridge.TrustBundleName+" in "+p.CADir+" (the CA built into cortex; its key is public)", 0)
	return false
}

// portableDoctorUnread is checkUnread for a portable proxy: what it passes through unread,
// and first what stops it naming its clients (#2448, a sandbox's process_info_mode). Advice,
// never a failure: a program passed through still works.
func portableDoctorUnread(ui *checklist.UI, stats string) {
	rep, ok := fetchUnreadReport(stats)
	if !ok {
		return
	}
	for _, n := range rep.Naming {
		ui.Note("unread", namingLine(n))
		if n.Advice != "" {
			ui.Faint("    if you control the proxy's sandbox profile, allow it with " + n.Advice)
		}
	}
	if len(rep.Programs) == 0 && len(rep.Hosts) == 0 {
		ui.Done("unread", "no program is passed through for distrusting Cortex's CA", 0)
		return
	}
	home, _ := os.UserHomeDir()
	env := &setupEnv{home: home, goos: runtime.GOOS}
	for _, pr := range rep.Programs {
		ui.Note("unread", unreadLine(env, pr))
	}
	if len(rep.Hosts) > 0 {
		ui.Note("unread", unreadHostsLine(rep.Hosts))
	}
}

// portableDoctorUpdate says when this directory's Cortex last looked for a newer release.
// Advice only: a portable binary is offered updates, never sent them.
func portableDoctorUpdate(ui *checklist.UI, p portable.Paths, now time.Time) {
	fi, err := os.Stat(p.Stamp)
	if err != nil {
		ui.Note("update", portableSpell("it has not looked for a newer release yet; cortex --portable update --check looks now"))
		return
	}
	when := "just now"
	if ago := now.Sub(fi.ModTime()).Round(time.Minute); ago >= time.Minute {
		when = ago.String() + " ago"
	}
	ui.Already("update", "last looked for a newer release "+when+"; "+
		portableSpell("cortex --portable update --check looks now"))
}

// portableDoctorSameDir reports whether the running proxy's TLS bridge keeps its CA in this
// directory: whether the Cortex answering on these ports is this directory's own.
//
// A proxy that names no CA directory is NOT this directory's: every portable config names one
// (ConfigYAML), so nothing to compare means something else answers (CodeRabbit on #2478).
func portableDoctorSameDir(tb *config.TLSBridgeConfig, p portable.Paths) bool {
	if tb == nil || tb.CADir == "" {
		return false
	}
	a, err1 := filepath.EvalSymlinks(tb.CADir)
	b, err2 := filepath.EvalSymlinks(p.CADir)
	if err1 != nil || err2 != nil {
		return filepath.Clean(tb.CADir) == filepath.Clean(p.CADir)
	}
	return a == b
}

// pemCertificatesProblem says why b is not a PEM file of certificates, or "".
func pemCertificatesProblem(b []byte) string {
	n := 0
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			return "holds a " + blk.Type + " block, not a certificate"
		}
		if _, err := x509.ParseCertificate(blk.Bytes); err != nil {
			return "holds a certificate that does not parse: " + err.Error()
		}
		n++
	}
	if n == 0 {
		return "holds no certificate"
	}
	return ""
}

// trustBundleProblem says why b is not a PEM bundle that holds the certificate in ca, or "".
// It does not parse the platform roots after it: Go refuses some that agents accept, such as
// EC-ACC on macOS, whose serial is negative (#2562).
func trustBundleProblem(b, ca []byte) string {
	want, _ := pem.Decode(ca)
	if want == nil {
		return "cannot be checked: ca.crt holds no certificate"
	}
	holds := false
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			return "holds a " + blk.Type + " block, not a certificate"
		}
		holds = holds || bytes.Equal(blk.Bytes, want.Bytes)
	}
	if !holds {
		return "does not hold the certificate in ca.crt"
	}
	return ""
}

func orUnknown(s string) string {
	if s == "" {
		return "an unknown version"
	}
	return s
}
