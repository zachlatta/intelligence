package secretbroker

import (
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/agenttext"
)

// Approvals, weakest first: none (delivered at once), per_run (Zach approves once for the run),
// per_use (Zach approves each delivery).
var approvalRank = map[string]int{"none": 0, "per_run": 1, "per_use": 2}

// defaultApproval is a catalog entry's approval when it sets none: spend (costs money) is
// per_use, high per_run, low none.
func defaultApproval(sensitivity string) string {
	switch sensitivity {
	case "spend":
		return "per_use"
	case "low":
		return "none"
	}
	return "per_run"
}

// effectiveApproval is what a delivery waits on: the catalog's approval (or its sensitivity's
// default), raised by the grant's if that is stricter. A grant never lowers it.
func effectiveApproval(catalog *string, sensitivity string, grant *string) string {
	a := defaultApproval(sensitivity)
	if catalog != nil {
		a = *catalog
	}
	if grant != nil && approvalRank[*grant] > approvalRank[a] {
		a = *grant
	}
	return a
}

// Deliveries, weakest first: a tmpfs file and an exec env put the value in the container; proxy
// keeps it in the gateway, which injects it into requests to the rule's host.
var deliveryRank = map[string]int{"tmpfs_file": 0, "exec_env": 1, "proxy": 2}

// effectiveDelivery is how a granted secret is delivered: as the grant pins it (a browser
// session decided), else as requested when that is at least as strong as the catalog's default,
// else the default. A run's or repository's request never weakens it.
func effectiveDelivery(grant *string, requested, catalogDefault string) string {
	if grant != nil {
		return *grant
	}
	if r, ok := deliveryRank[requested]; ok && r >= deliveryRank[catalogDefault] {
		return requested
	}
	return catalogDefault
}

// grant is one live secret_grants row that matched a run.
type grant struct {
	ID       string
	Kind     string
	Delivery *string
	Approval *string
	Access   *string
	// ExpiresAt is the grant's own deadline (nil: none). A lease delivered under the grant ends by
	// it.
	ExpiresAt *time.Time
}

// effectiveAccess is what a minting engine's credential may do: read when the grant or the run's
// request says read (either narrows it), else write. A request never widens a grant.
func effectiveAccess(grant, requested *string) string {
	if (grant != nil && *grant == "read") || (requested != nil && *requested == "read") {
		return "read"
	}
	return "write"
}

// standingKind is standing read-only PDW for every V2 run of the account (principal "all"): below
// every other grant, so a workflow's, a repository's or the account's still decides.
const standingKind = "v2_workflows"

var principalRank = map[string]int{standingKind: -1, "account_default": 0, "repo": 1, "workflow": 2}

// pickGrant is the most specific of the grants that matched: a workflow's over a repository's over
// the account's default.
func pickGrant(gs []grant) (grant, bool) {
	var best grant
	found := false
	for _, g := range gs {
		if !found || principalRank[g.Kind] > principalRank[best.Kind] {
			best, found = g, true
		}
	}
	return best, found
}

// repoPrincipals are the names a run's repository matches a repo grant by: the checkout's
// directory on its host and its last element ("acme").
func repoPrincipals(repo string) []string {
	repo = strings.TrimRight(repo, "/")
	if repo == "" {
		return nil
	}
	if base := path.Base(repo); base != repo {
		return []string{repo, base}
	}
	return []string{repo}
}

// knownDelivery is whether d is "" (as granted) or a delivery.
func knownDelivery(d string) bool {
	_, ok := deliveryRank[d]
	return d == "" || ok
}

// rootNameRE matches secret_broker_roots.name's check, so a bad name fails before a round trip.
var rootNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// validName is whether n can be a catalog name: what secret_catalog's check allows, and no
// credential.
func validName(n string) bool {
	return nameRE.MatchString(n) && agenttext.Validate(n) == nil
}
