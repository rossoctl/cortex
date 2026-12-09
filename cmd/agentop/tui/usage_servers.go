package tui

import (
	"github.com/rossoctl/cortex/cmd/agentop/servers"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/plugins/inferencerouter/routerconfig"
)

// noServerLabel is the usage series for hosts no server of the router has: Model Context
// Protocol (MCP) servers, direct calls to a vendor, any traffic that is not the router's. In
// parentheses, as sessionServerCell dims a host, so it cannot read as a server's name.
const noServerLabel = "(no server)"

// serverSeries is a group=endpoint snapshot by inference server: each endpoint's series carries
// the name of its server (servers.ForHost, as the router matches a request), and every other
// endpoint folds into noServerLabel. An upstream reached as both "host" and "host:443" joins one
// server's series. The aggregator's own overflow keeps its name: it is no one endpoint's.
func serverSeries(snap *usage.Snapshot, router routerconfig.Config) *usage.Snapshot {
	return regroupSeries(snap, func(label string) string {
		if label == tailLabel {
			return label
		}
		if name, ok := servers.ForHost(router, label); ok {
			return sanitizeLabel(name)
		}
		return noServerLabel
	})
}

// usageByServer reports whether the usage pane shows its host breakdown by server, and the router
// it names them from: on the host axis, with no agent or project scope taking that axis, while a
// router routes to a server. It reads the endpoint axis, whose labels keep the port that tells
// servers on one machine apart.
func (m *model) usageByServer() (routerconfig.Config, bool) {
	router, on := m.activeRouter()
	return router, on && len(router.Servers) > 0 && m.usage.group == usage.GroupHost &&
		m.agentScope == "" && m.projectScope == ""
}

// usageGroupName is the header's word for group. The wire's "method" is the model series under
// the name it shipped with (usage.GroupMethod), so it reads as the model.
func usageGroupName(group usage.Group, byServer bool) string {
	switch {
	case group == usage.GroupMethod:
		return string(usage.GroupModel)
	case group == usage.GroupHost && byServer:
		return "server"
	}
	return string(group)
}
