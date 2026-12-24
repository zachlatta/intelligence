package gatewayauth

// The gateway's secret-injection routes, as a gateway token's routes name them. The secret broker
// checks the same names itself (secretbroker's Proxy, PDWToken and GitHubProxy), so the gateway's
// check only refuses early: it never lets through what the broker would refuse.
const (
	RoutePDW     = "pdw"     // the run's PDW child token, on /pdw/
	RouteSecrets = "secrets" // every proxy secret granted to the run; "secrets/<name>" one of them
	RouteGit     = "git"     // fetch from the repositories granted to the run
	RouteLand    = "land"    // push, with git, while the run holds the repository's land lease
	// RouteEgress names no route: a token with it alone opens only what every live token does, tunnels
	// through the CONNECT port. A run's setup and check have it (README, Repository environments).
	RouteEgress = "egress"
)

// AllowsPDW is whether the token may use the /pdw/ route.
func (g Grant) AllowsPDW() bool { return contains(g.Routes, RoutePDW) }

// AllowsSecret is whether the token may use the proxy secret name: the secrets route, or
// secrets/<name> exactly. An empty name is never allowed.
func (g Grant) AllowsSecret(name string) bool {
	return name != "" && (contains(g.Routes, RouteSecrets) || contains(g.Routes, RouteSecrets+"/"+name))
}

// AllowsGit is whether the token may fetch (or, with push, push) through the /git/ route. It is
// only the token's scope: which repositories the run may reach is the broker's grant, and a push
// also needs the run to hold the land lease.
func (g Grant) AllowsGit(push bool) bool {
	return contains(g.Routes, RouteGit) && (!push || contains(g.Routes, RouteLand))
}
