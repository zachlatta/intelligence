package secretbroker

import (
	"strings"
	"testing"
)

func ptr(s string) *string { return &s }

func TestEffectiveApproval(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		catalog     *string
		sensitivity string
		grant       *string
		want        string
	}{
		{nil, "spend", nil, "per_use"}, // spend secrets default per_use
		{nil, "high", nil, "per_run"},
		{nil, "low", nil, "none"},
		{ptr("none"), "spend", nil, "none"},     // the catalog may set it
		{nil, "spend", ptr("none"), "per_use"},  // a grant never lowers it
		{nil, "low", ptr("per_use"), "per_use"}, // but may raise it
		{ptr("per_run"), "low", ptr("none"), "per_run"},
		{ptr("per_run"), "low", ptr("per_use"), "per_use"},
	} {
		if got := effectiveApproval(c.catalog, c.sensitivity, c.grant); got != c.want {
			t.Errorf("effectiveApproval(%v, %s, %v) = %s, want %s", deref(c.catalog), c.sensitivity, deref(c.grant), got, c.want)
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func TestEffectiveDelivery(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		grant            *string
		requested, deflt string
		want             string
	}{
		{nil, "", "proxy", "proxy"},
		{nil, "exec_env", "proxy", "proxy"}, // a request cannot weaken the catalog's default
		{nil, "proxy", "exec_env", "proxy"}, // but may strengthen it
		{nil, "exec_env", "tmpfs_file", "exec_env"},
		{ptr("exec_env"), "proxy", "proxy", "exec_env"}, // the grant (from a browser session) decides
		{ptr("tmpfs_file"), "", "proxy", "tmpfs_file"},
	} {
		if got := effectiveDelivery(c.grant, c.requested, c.deflt); got != c.want {
			t.Errorf("effectiveDelivery(%v, %q, %s) = %s, want %s", deref(c.grant), c.requested, c.deflt, got, c.want)
		}
	}
}

func TestPickGrantPrefersTheMostSpecific(t *testing.T) {
	t.Parallel()
	gs := []grant{{ID: "a", Kind: "account_default"}, {ID: "w", Kind: "workflow"}, {ID: "r", Kind: "repo"}}
	if g, ok := pickGrant(gs, "repo"); !ok || g.ID != "w" {
		t.Fatalf("picked %+v", g)
	}
	if g, ok := pickGrant(gs[:1], "repo"); !ok || g.ID != "a" {
		t.Fatalf("picked %+v", g)
	}
	if _, ok := pickGrant(nil, "repo"); ok {
		t.Fatal("no grants picked one")
	}
}

func TestPickGrantBreaksRepositoryTiesByPrincipalThenID(t *testing.T) {
	t.Parallel()
	a := grant{ID: "b", Kind: "repo", Principal: "Demo"}
	b := grant{ID: "a", Kind: "repo", Principal: "github.com/example/demo"}
	c := grant{ID: "c", Kind: "repo", Principal: "Demo"}
	for _, grants := range [][]grant{{b, c, a}, {a, c, b}} {
		if got, ok := pickGrant(grants, "repo"); !ok || got.ID != a.ID {
			t.Errorf("picked %q, want %q", got.ID, a.ID)
		}
	}
}

func TestRepoPrincipals(t *testing.T) {
	t.Parallel()
	got := repoPrincipals("/srv/src/acme/")
	want := map[string]bool{"/srv/src/acme": true, "acme": true}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for _, g := range got {
		if !want[g] {
			t.Fatalf("got %v", got)
		}
	}
	if got := repoPrincipals(""); len(got) != 0 {
		t.Fatalf("no repo: %v", got)
	}
}

func TestValidName(t *testing.T) {
	t.Parallel()
	for _, n := range []string{"acme/APIFY_TOKEN", "billing/STRIPE_RO_KEY", "a"} {
		if !validName(n) {
			t.Errorf("%q refused", n)
		}
	}
	for _, n := range []string{"", "/abs", "has space", "irt_" + strings.Repeat("A", 43), string(make([]byte, 129))} {
		if validName(n) {
			t.Errorf("%q accepted", n)
		}
	}
}
