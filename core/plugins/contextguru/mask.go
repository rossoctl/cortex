package contextguru

import (
	"net/http"

	"github.com/rossoctl/context-guru/credmask"
)

// credID is a per-process opaque id for the caller credential a request carried, for
// keepalive.Record.Cred. Cortex pings with the CALLER's own credential (cortexDispatcher.hold),
// so the keeper must be able to tell one caller's key from another's: with Cred "" the package
// treats the key as server-held and feeds a 401/403 to the route breaker, whose key is shared by
// every caller of that host, path and model — so one caller's revoked key would stop keep-alive
// for every other caller for an hour. With an id, a refusal marks only that credential dead.
//
// The generic mask/zero/HMAC-id algorithm lives in the library package credmask (accountant#150
// Track B): an HMAC-SHA256 over the held auth slots, each value as `name\x00value`, sorted and
// joined with `\x01`, truncated to 16 bytes, hex, with the values hashed in their masked form
// (credmask.Mask, a bijection). Only Cortex's own INPUT SELECTION stays here, by design: which
// auth slots are held (authHeaderNames), and the rule that the id is "" only when the request
// carries no auth header at all. Cortex pings with the caller's own credential, so it keeps an id
// even for a server-held route — unlike the proxy host, which drops the id (Cred "") for a
// server-held key. credmask.ID is pure ("" on an empty set) and imposes no choice; see its doc
// comment. The masked copies are zeroed after. The id is never logged or stored by this plugin.
func credID(hdr http.Header) string {
	var held []credmask.HeldHeader
	for _, name := range authHeaderNames {
		for _, v := range hdr.Values(name) {
			b := []byte(v)
			credmask.Mask(b)
			held = append(held, credmask.HeldHeader{Name: name, Val: b})
		}
	}
	defer credmask.ZeroHeaders(held)
	return credmask.ID(held)
}
