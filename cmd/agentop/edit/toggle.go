package edit

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/rossoctl/cortex/cmd/agentop/apiclient"
)

// onErrorOff is the on_error value that keeps an entry, with its settings, and does not run it.
const onErrorOff = "off"

// EnablePlugin returns src with the plugin named name turned on: each of its entries under
// on_error: off gets back the on_error DisablePlugin noted, or loses the line, and with no
// entry at all, one is added to pipeline.outbound with no settings. src itself comes back
// when the plugin already runs. catalog is the plugins this Cortex has; with nil, nothing is
// checked.
func EnablePlugin(src []byte, name string, catalog []apiclient.PluginCatalogEntry) ([]byte, error) {
	chains, err := readChains(src)
	if err != nil {
		return nil, err
	}
	if err := chains.editable(name); err != nil {
		return nil, err
	}
	entry, known := catalogEntry(catalog, name)
	if catalog != nil && !known {
		return nil, fmt.Errorf("this Cortex has no plugin named %q", name)
	}
	var changes []ConfigChange
	for _, chain := range chainNames {
		for _, e := range chains[chain] {
			if e.name == name && e.off {
				changes = append(changes, ConfigChange{Chain: chain, Plugin: name, EntryOnError: new(e.was), EntryOnErrorNote: e.comment})
			}
		}
	}
	if len(changes) == 0 && !chains.has(name) {
		if missing := settingsWithoutDefault(entry.Fields); len(missing) > 0 {
			which := "which has no default"
			if len(missing) > 1 {
				which = "which have no defaults"
			}
			return nil, fmt.Errorf("%s needs %s, %s; add its entry to the config by hand (see its page in docs/plugin-catalog.md)",
				name, strings.Join(missing, " and "), which)
		}
		// At the end, unless a plugin it needs later, or one that needs it, comes sooner.
		ch := ConfigChange{Chain: "outbound", Plugin: name, CreatePlugin: true}
		for i, e := range chains["outbound"] {
			other, _ := catalogEntry(catalog, e.name)
			if !e.off && (slices.Contains(entry.RequiresLater, e.name) ||
				slices.Contains(other.Requires, name) || slices.Contains(other.RequiresAny, name)) {
				ch.BeforeEntry = i + 1
				break
			}
		}
		changes = append(changes, ch)
	}
	return applyToggle(src, chains, changes, catalog, func(after chainSet) error {
		return unmetNeeds(after, entry, func(need string) string { return "turn " + need + " on first" })
	})
}

// DisablePlugin returns src with each entry of the plugin named name set to on_error: off,
// which keeps its settings for EnablePlugin, and notes the on_error it had in a comment. src
// itself comes back when no entry runs. It refuses a change that leaves a running plugin
// without one it needed and had.
func DisablePlugin(src []byte, name string, catalog []apiclient.PluginCatalogEntry) ([]byte, error) {
	chains, err := readChains(src)
	if err != nil {
		return nil, err
	}
	if err := chains.editable(name); err != nil {
		return nil, err
	}
	var changes []ConfigChange
	for _, chain := range chainNames {
		for _, e := range chains[chain] {
			if e.name != name || e.off {
				continue
			}
			ch := ConfigChange{Chain: chain, Plugin: name, EntryOnError: new(onErrorOff)}
			if e.onError != "" {
				ch.EntryOnErrorNote = wasPrefix + e.onError
				if e.comment != "" {
					ch.EntryOnErrorNote += "  # " + e.comment
				}
			}
			changes = append(changes, ch)
		}
	}
	if len(changes) == 0 && name == implicitPlugin && !chains.has(name) {
		// Cortex runs this one with no entry, and stops adding it once an entry is off.
		changes = append(changes, ConfigChange{Chain: "outbound", Plugin: name, CreatePlugin: true, OnError: onErrorOff})
	}
	return applyToggle(src, chains, changes, catalog, func(after chainSet) error {
		for _, chain := range chainNames {
			for _, e := range after.running(chain) {
				other, _ := catalogEntry(catalog, e.name)
				fix := func(string) string { return "turn " + e.name + " off first" }
				if err := unmetNeeds(after, other, fix); err != nil && unmetNeeds(chains, other, fix) == nil {
					return err
				}
			}
		}
		return nil
	})
}

// applyToggle applies changes to src, then has check look at the chains they leave, and
// refuses an order of plugins the proxy would refuse and before did not. Both checks are
// skipped without a catalog.
func applyToggle(src []byte, before chainSet, changes []ConfigChange, catalog []apiclient.PluginCatalogEntry,
	check func(chainSet) error) ([]byte, error) {
	if len(changes) == 0 {
		return src, nil
	}
	out := src
	for _, ch := range changes {
		var err error
		if out, err = SetPluginConfig(out, ch); err != nil {
			return nil, err
		}
	}
	if catalog == nil {
		return out, nil
	}
	after, err := readChains(out)
	if err != nil {
		return nil, err
	}
	if err := check(after); err != nil {
		return nil, err
	}
	// Positions shift when an entry is turned on or off, so a problem is told apart without them.
	var had []string
	for _, p := range orderProblems(before, catalog) {
		had = append(had, digits.ReplaceAllString(p, ""))
	}
	for _, p := range orderProblems(after, catalog) {
		if !slices.Contains(had, digits.ReplaceAllString(p, "")) {
			return nil, fmt.Errorf("%s; edit the config by hand", p)
		}
	}
	return out, nil
}

var digits = regexp.MustCompile(`[0-9]+`)

// orderProblems is each way the running entries break the proxy's ordering rules.
func orderProblems(chains chainSet, catalog []apiclient.PluginCatalogEntry) []string {
	var out []string
	for _, chain := range chainNames {
		running := chains.running(chain)
		positions := map[string]int{}
		for i, e := range running {
			if _, seen := positions[e.name]; !seen {
				positions[e.name] = i + 1
			}
		}
		for i, e := range running {
			c, _ := catalogEntry(catalog, e.name)
			for _, p := range CheckOrder(e.name, i+1, positions, c.Requires, c.RequiresAny, c.RequiresLater) {
				out = append(out, e.name+" would be out of order in "+chain+": "+p)
			}
		}
	}
	return out
}

// unmetNeeds says which plugin entry needs and no running entry of its chain gives,
// with fix after it, or nil when nothing is missing.
func unmetNeeds(chains chainSet, entry apiclient.PluginCatalogEntry, fix func(need string) string) error {
	for _, chain := range chainNames {
		running := chains.running(chain)
		if !slices.ContainsFunc(running, func(e chainEntry) bool { return e.name == entry.Name }) {
			continue
		}
		has := func(n string) bool {
			return slices.ContainsFunc(running, func(e chainEntry) bool { return e.name == n })
		}
		for _, need := range append(slices.Clone(entry.Requires), entry.RequiresLater...) {
			if !has(need) {
				return fmt.Errorf("%s needs %s: %s", entry.Name, need, fix(need))
			}
		}
		if len(entry.RequiresAny) > 0 && !slices.ContainsFunc(entry.RequiresAny, has) {
			need := strings.Join(entry.RequiresAny, " or ")
			return fmt.Errorf("%s needs %s: %s", entry.Name, need, fix(need))
		}
	}
	return nil
}

// settingsWithoutDefault names the required settings that have no default.
func settingsWithoutDefault(fields []apiclient.PluginFieldEntry) []string {
	var out []string
	for _, f := range fields {
		if f.Required && f.Default == "" {
			out = append(out, f.Name)
		}
	}
	return out
}

func catalogEntry(catalog []apiclient.PluginCatalogEntry, name string) (apiclient.PluginCatalogEntry, bool) {
	for _, e := range catalog {
		if e.Name == name {
			return e, true
		}
	}
	return apiclient.PluginCatalogEntry{Name: name}, false
}

var chainNames = []string{"inbound", "outbound"}

// chainEntry is one plugins list item.
type chainEntry struct {
	name    string
	onError string // as written, "" when unset
	comment string // on_error's own comment, without "# " and without DisablePlugin's note
	off     bool
	was     string // under off, the on_error DisablePlugin noted: enforce, observe or ""
	dir     string // a script slot's config.dir
}

// implicitPlugin is the plugin Cortex runs with no entry in the file: the default script slot.
const implicitPlugin = "script"

// wasPrefix starts the comment DisablePlugin leaves on on_error: off.
const wasPrefix = "was "

// chainSet is each chain's entries, in order.
type chainSet map[string][]chainEntry

func (c chainSet) has(name string) bool {
	for _, chain := range chainNames {
		if slices.ContainsFunc(c[chain], func(e chainEntry) bool { return e.name == name }) {
			return true
		}
	}
	return false
}

// editable is why name's entries are left to edit by hand: script slots that cortex script
// installed, or an on_error that is not enforce, observe or off, such as ${POLICY}.
func (c chainSet) editable(name string) error {
	for _, chain := range chainNames {
		for _, e := range c[chain] {
			switch {
			case e.name != name:
			case name == implicitPlugin && e.dir != "":
				return errors.New("the config has script slots that `cortex script install` added; " +
					"remove one with `cortex script remove <name>`, or edit the config by hand")
			case e.onError != "" && e.onError != "enforce" && e.onError != "observe" && e.onError != onErrorOff:
				return fmt.Errorf("the %s entry's on_error is %q, not enforce, observe or off; edit it by hand", name, e.onError)
			}
		}
	}
	return nil
}

// running is chain's entries that the proxy builds: all but those under on_error: off.
func (c chainSet) running(chain string) []chainEntry {
	var out []chainEntry
	for _, e := range c[chain] {
		if !e.off {
			out = append(out, e)
		}
	}
	return out
}

// readChains reads each chain's entries from src, bare names included.
func readChains(src []byte) (chainSet, error) {
	var doc struct {
		Pipeline map[string]struct {
			Plugins []yaml.Node `yaml:"plugins"`
		} `yaml:"pipeline"`
	}
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return nil, fmt.Errorf("reading the config's structure: %w", err)
	}
	if doc.Pipeline == nil {
		return nil, errors.New("the config has no pipeline")
	}
	out := chainSet{}
	for _, chain := range chainNames {
		for _, n := range doc.Pipeline[chain].Plugins {
			e := chainEntry{name: n.Value}
			if n.Kind == yaml.MappingNode {
				_, nv := mappingEntry(&n, "name")
				_, ov := mappingEntry(&n, "on_error")
				_, cv := mappingEntry(&n, "config")
				if _, dv := mappingEntry(cv, "dir"); dv != nil {
					e.dir = dv.Value
				}
				if nv != nil {
					e.name = nv.Value
				}
				if ov != nil {
					e.onError, e.off = ov.Value, ov.Value == onErrorOff
					e.comment = strings.TrimPrefix(ov.LineComment, "# ")
					if rest, ok := strings.CutPrefix(e.comment, wasPrefix); ok && e.off {
						was, user, _ := strings.Cut(rest, "  # ")
						if was == "enforce" || was == "observe" {
							e.was, e.comment = was, user
						}
					}
				}
			}
			out[chain] = append(out[chain], e)
		}
	}
	return out, nil
}
