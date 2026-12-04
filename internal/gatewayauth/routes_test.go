package gatewayauth

import "testing"

func TestSecretRouteScopes(t *testing.T) {
	t.Parallel()
	g := Grant{Routes: []string{"pdw", "secrets/billing/STRIPE_RO_KEY", "git"}}
	cases := []struct {
		what string
		got  bool
		want bool
	}{
		{"pdw", g.AllowsPDW(), true},
		{"secret named", g.AllowsSecret("billing/STRIPE_RO_KEY"), true},
		{"secret another", g.AllowsSecret("billing/OTHER"), false},
		{"secret prefix only", g.AllowsSecret("billing"), false},
		{"secret empty", g.AllowsSecret(""), false},
		{"git fetch", g.AllowsGit(false), true},
		{"git push without land", g.AllowsGit(true), false},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: got %v, want %v", c.what, c.got, c.want)
		}
	}
	all := Grant{Routes: []string{"secrets", "git", "land"}}
	if !all.AllowsSecret("any/NAME") || !all.AllowsGit(true) || all.AllowsPDW() {
		t.Error("secrets allows every secret, git with land allows push, and pdw is its own route")
	}
	if (Grant{Routes: []string{"land"}}).AllowsGit(true) {
		t.Error("land alone is not the git route")
	}
	if (Grant{Routes: []string{"git/acme/widgets"}}).AllowsGit(false) {
		t.Error("the broker knows only the bare git route; a per-repository one would be refused there")
	}
	if (Grant{Routes: []string{"PDW", "Secrets"}}).AllowsPDW() || (Grant{Routes: []string{"Secrets"}}).AllowsSecret("x") {
		t.Error("route names are exact")
	}
}
