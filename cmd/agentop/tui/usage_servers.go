package tui

import (
	"strings"

	"github.com/rossoctl/cortex/cmd/agentop/servers"
	"github.com/rossoctl/cortex/core/cost/usage"
	"github.com/rossoctl/cortex/core/plugins/inferencerouter/routerconfig"
)

// noServerLabel is the series for hosts no server is on, such as MCP servers and direct vendor
// calls. The parentheses keep it from reading as a server's name.
const noServerLabel = "(no server)"

// serverSeries names each endpoint series of snap by its servers (servers.OnEndpoint) and folds
// the rest into noServerLabel. Servers one endpoint cannot tell apart share a series that names
// them all; the aggregator's overflow keeps its name.
func serverSeries(snap *usage.Snapshot, router routerconfig.Config) *usage.Snapshot {
	return regroupSeries(snap, func(label string) string {
		if label == tailLabel {
			return label
		}
		names := servers.OnEndpoint(router, label)
		if len(names) == 0 {
			return noServerLabel
		}
		for i, name := range names {
			names[i] = sanitizeLabel(name)
		}
		return strings.Join(names, "+")
	})
}

// usageByServer reports whether the host breakdown shows servers, and the router that names them:
// on the host axis, unscoped, while a router routes. It reads the endpoint axis, whose port tells
// local servers apart.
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
