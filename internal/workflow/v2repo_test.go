package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

// A V2 run's repository has one identity from proposal to broker: the https URL its container
// clones, and the canonical github.com/<owner>/<repo> the secret broker authorizes
// (workflow_runs.repo_url). Every way a caller may name a GitHub repository comes to the same pair.
func TestV2RepoIdentity(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, clone, canonical string }{
		{"https://github.com/example-org/example-repo", "https://github.com/example-org/example-repo", "github.com/example-org/example-repo"},
		{"https://github.com/Example-Org/Example-Repo.git", "https://github.com/Example-Org/Example-Repo", "github.com/example-org/example-repo"},
		{"https://github.com/example-org/example-repo/", "https://github.com/example-org/example-repo", "github.com/example-org/example-repo"},
		{"https://GitHub.com/example-org/example-repo", "https://github.com/example-org/example-repo", "github.com/example-org/example-repo"},
		{"git" + "@github.com:example-org/example-repo.git", "https://github.com/example-org/example-repo", "github.com/example-org/example-repo"},
		{"ssh://git" + "@github.com/example-org/example-repo.git", "https://github.com/example-org/example-repo", "github.com/example-org/example-repo"},
		{"github.com/example-org/example-repo", "https://github.com/example-org/example-repo", "github.com/example-org/example-repo"},
		{"  https://github.com/example-org/my.repo_1  ", "https://github.com/example-org/my.repo_1", "github.com/example-org/my.repo_1"},
		// Another forge clones, but the broker mints only GitHub App tokens: no repo_url.
		{"https://git.example.com/example-org/example-repo", "https://git.example.com/example-org/example-repo", ""},
		// A local mirror (tests): clones, no repo_url.
		{"file:///srv/mirrors/example-repo.git", "file:///srv/mirrors/example-repo.git", ""},
	} {
		clone, ok := v2RepoURL(tc.in)
		if !ok || clone != tc.clone {
			t.Errorf("v2RepoURL(%q) = %q, %v; want %q", tc.in, clone, ok, tc.clone)
			continue
		}
		if got := canonicalRepo(clone); got != tc.canonical {
			t.Errorf("canonicalRepo(%q) = %q, want %q", clone, got, tc.canonical)
		}
	}
	for _, in := range []string{
		"", "none", "/srv/example-repo", "example-repo", "github.com/example-org",
		"https://github.com/example-org", "https://github.com/example-org/example-repo/tree/main",
		"https://user:pw" + "@github.com/example-org/example-repo", "https://github.com/example-org/example-repo?x=1",
		"http://github.com/example-org/example-repo", "https://github.com/-bad/example-repo",
		"https://github.com/example-org/..", "git" + "@gitlab.example.com:example-org/example-repo.git",
	} {
		if clone, ok := v2RepoURL(in); ok {
			t.Errorf("v2RepoURL(%q) = %q, want refused", in, clone)
		}
	}
}

// A V2 workflow gets read-only PDW by default, as a V1 run's agents get the host's own PDW login
// without asking: a definition that names no pdw (older ones included) requests read access and
// puts the pdw route on its runs' gateway tokens. It may ask for write, or opt out with none. The
// request grants nothing: the secret broker gives a run PDW only where an owner's grant meets it.
// A V1 workflow cannot ask for PDW through the gateway: its agents use the host's own PDW login.
func TestDefinitionPDW(t *testing.T) {
	t.Parallel()
	base := func(runtime, pdw string) Definition {
		return Definition{Host: "host-a", Trigger: TriggerTask, Runtime: runtime, PDW: pdw,
			Project:      Project{Mode: ProjectFixed, Directory: "https://github.com/example-org/example-repo"},
			Orchestrator: Orchestrator{Provider: "claude", Model: "claude-opus-5-5", Instructions: "Run it."},
			Steps:        []Step{{ID: "a", Kind: KindStep, Title: "A", Instructions: "Do it."}}}
	}
	for _, pdw := range []string{"", PDWRead, PDWWrite, PDWNone} {
		if err := base(RuntimeV2, pdw).Validate(); err != nil {
			t.Errorf("V2 with pdw %q: %v", pdw, err)
		}
	}
	if err := base(RuntimeV2, "admin").Validate(); err == nil || !strings.Contains(err.Error(), "pdw") {
		t.Errorf("pdw admin: %v", err)
	}
	for _, pdw := range []string{PDWRead, PDWWrite} {
		v1 := base("", pdw)
		v1.Project.Directory = "/srv/example-repo"
		if err := v1.Validate(); err == nil || !strings.Contains(err.Error(), "V2") {
			t.Errorf("a V1 workflow declaring pdw %s: %v", pdw, err)
		}
	}
	v1 := base("", PDWNone)
	v1.Project.Directory = "/srv/example-repo"
	if err := v1.Validate(); err != nil {
		t.Errorf("a V1 workflow naming pdw none (what it has through the gateway): %v", err)
	}
	raw, _ := json.Marshal(base(RuntimeV2, ""))
	if strings.Contains(string(raw), `"pdw"`) {
		t.Errorf("unset pdw serialized: %s", raw)
	}
	for _, tc := range []struct{ runtime, pdw, want string }{
		{RuntimeV2, "", PDWRead}, // the default, older definitions included
		{RuntimeV2, PDWRead, PDWRead},
		{RuntimeV2, PDWWrite, PDWWrite},
		{RuntimeV2, PDWNone, ""},
		{RuntimeContainer, "", PDWRead},
		{"", "", ""}, // V1: the host's own login, never the gateway's route
		{RuntimeV1, "", ""},
		{"", PDWNone, ""},
	} {
		d := base(tc.runtime, tc.pdw)
		if got := d.EffectivePDW(); got != tc.want {
			t.Errorf("runtime %q pdw %q: EffectivePDW %q, want %q", tc.runtime, tc.pdw, got, tc.want)
		}
		want := "" // a V1 run's token carries no secret routes
		if d.IsV2() {
			want = "ssh,git" // every V2 run may ask for SSH sessions: each still needs the owner's grant
		}
		if tc.want != "" {
			want += ",pdw"
		}
		if got := strings.Join(d.containerRoutes(), ","); got != want {
			t.Errorf("runtime %q pdw %q: routes %q, want %q", tc.runtime, tc.pdw, got, want)
		}
	}
}

// A V2 workflow declares the catalog's proxy secrets its runs use; each is requested at admission
// and becomes its own secrets/<name> route on the run's gateway token.
func TestV2WorkflowDeclaresProxySecrets(t *testing.T) {
	t.Parallel()
	d := Definition{Host: "host-a", Trigger: TriggerTask, Runtime: RuntimeV2, Secrets: []string{"acme/STRIPE_KEY", "ops/APIFY_TOKEN"},
		Project:      Project{Mode: ProjectFixed, Directory: "https://github.com/example-org/example-repo"},
		Orchestrator: Orchestrator{Provider: "claude", Model: "claude-opus-5-5", Instructions: "Run it."},
		Steps:        []Step{{ID: "a", Kind: KindStep, Title: "A", Instructions: "Do it."}}}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	// The default (no pdw named) and the opt-out (none) both keep the ssh route and the declared
	// secrets' routes: only pdw itself comes and goes.
	for _, tc := range []struct{ pdw, want string }{
		{"", "ssh,git,pdw,secrets/acme/STRIPE_KEY,secrets/ops/APIFY_TOKEN"},
		{PDWWrite, "ssh,git,pdw,secrets/acme/STRIPE_KEY,secrets/ops/APIFY_TOKEN"},
		{PDWNone, "ssh,git,secrets/acme/STRIPE_KEY,secrets/ops/APIFY_TOKEN"},
	} {
		c := d
		c.PDW = tc.pdw
		if err := c.Validate(); err != nil {
			t.Fatalf("pdw %q: %v", tc.pdw, err)
		}
		if got := strings.Join(c.containerRoutes(), ","); got != tc.want {
			t.Errorf("pdw %q: routes %s, want %s", tc.pdw, got, tc.want)
		}
	}
	for _, bad := range [][]string{{"no spaces"}, {"acme/A", "acme/A"}, {""}, make([]string, 21)} {
		b := d
		b.Secrets = bad
		if err := b.Validate(); err == nil || !strings.Contains(err.Error(), "secrets") {
			t.Errorf("secrets %q: %v", bad, err)
		}
	}
	v1 := d
	v1.Runtime = ""
	v1.Project.Directory = "/srv/example-repo"
	if err := v1.Validate(); err == nil || !strings.Contains(err.Error(), "V2") {
		t.Errorf("a V1 workflow declaring secrets: %v", err)
	}
	raw, _ := json.Marshal(Definition{Runtime: RuntimeV2})
	if strings.Contains(string(raw), `"secrets"`) {
		t.Errorf("unset secrets serialized: %s", raw)
	}
}
