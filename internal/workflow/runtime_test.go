package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

// A definition's runtime is optional: "", "v1" and "paseo" run on V1 (the host's Paseo daemon);
// "v2" and "container" run in a V2 run container; anything else is not a runtime.
func TestDefinitionRuntime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		runtime, want, err string
	}{
		{"", RuntimePaseo, ""},
		{RuntimeV1, RuntimePaseo, ""},
		{RuntimePaseo, RuntimePaseo, ""},
		{RuntimeV2, RuntimeContainer, ""},
		{RuntimeContainer, RuntimeContainer, ""},
		{"docker", "", `runtime "docker"`},
	} {
		d := Starting
		d.Host = "host-1"
		d.Runtime = tc.runtime
		err := d.Validate()
		if tc.err == "" {
			if err != nil {
				t.Errorf("runtime %q: %v", tc.runtime, err)
			}
			if got := d.EffectiveRuntime(); got != tc.want {
				t.Errorf("runtime %q: effective %q, want %q", tc.runtime, got, tc.want)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("runtime %q: error %v, want %q", tc.runtime, err, tc.err)
		}
	}
}

// A V2 workflow's runs clone their repository in their own container, so a fixed project names
// the repository's URL (not a host directory), a mapped project's routes name repositories by
// URL too (its Git outline, if any, is a host's checkout, read before the run), and the host is optional: empty or auto is any
// host of the pool, a name pins it.
func TestDefinitionV2Project(t *testing.T) {
	t.Parallel()
	v2 := func(f func(*Definition)) Definition {
		d := Starting
		d.Host = "host-1"
		d.Runtime = RuntimeV2
		f(&d)
		return d
	}
	for _, tc := range []struct {
		name string
		d    Definition
		err  string
	}{
		{"match", v2(func(*Definition) {}), ""},
		{"any host", v2(func(d *Definition) { d.Host = "" }), ""},
		{"auto host", v2(func(d *Definition) { d.Host = HostAuto }), ""},
		{"fixed url", v2(func(d *Definition) {
			d.Project = Project{Mode: ProjectFixed, Directory: "https://github.com/acme/app"}
		}), ""},
		{"fixed directory", v2(func(d *Definition) { d.Project = Project{Mode: ProjectFixed, Directory: "/srv/app"} }),
			"a V2 workflow's fixed project is its repository's https URL"},
		{"map of directories", v2(func(d *Definition) {
			d.Project = Project{Mode: ProjectMap, Routes: []ProjectRoute{{Keys: []string{"k"}, Directory: "/srv/app"}}}
		}), "a V2 route names its repository's https URL"},
		{"map of urls", v2(func(d *Definition) {
			d.Project = Project{Mode: ProjectMap, Routes: []ProjectRoute{{Keys: []string{"k"}, Directory: "https://github.com/acme/app"}}}
		}), ""},
		{"one key, two spellings of one repository", v2(func(d *Definition) {
			d.Project = Project{Mode: ProjectMap, Routes: []ProjectRoute{
				{Keys: []string{"k"}, Directory: "https://github.com/acme/app"},
				{Keys: []string{"k"}, Directory: "git" + "@github.com:Acme/App.git"},
			}}
		}), ""},
		{"one key, two repositories", v2(func(d *Definition) {
			d.Project = Project{Mode: ProjectMap, Routes: []ProjectRoute{
				{Keys: []string{"k"}, Directory: "https://github.com/acme/app"},
				{Keys: []string{"k"}, Directory: "https://github.com/acme/web"},
			}}
		}), "is mapped to both"},
		{"map with a git outline", v2(func(d *Definition) {
			d.Project = Project{Mode: ProjectMap, Routes: []ProjectRoute{{Keys: []string{"k"}, Directory: "https://github.com/acme/app"}},
				TreeSource: &ProjectTreeSource{Directory: "/srv/outline", Path: "outline.md"}}
		}), ""},
		{"map with a git outline outside its checkout", v2(func(d *Definition) {
			d.Project = Project{Mode: ProjectMap, Routes: []ProjectRoute{{Keys: []string{"k"}, Directory: "https://github.com/acme/app"}},
				TreeSource: &ProjectTreeSource{Directory: "/srv/outline", Path: "../outline.md"}}
		}), "treeSource"},
		{"bad host", v2(func(d *Definition) { d.Host = "no such host!" }), "is not a host's name"},
	} {
		err := tc.d.Validate()
		if tc.err == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.err)
		}
	}
	// V1 still needs its host and a host directory.
	d := Starting
	d.Host = ""
	if err := d.Validate(); err == nil {
		t.Error("a V1 workflow with no host was accepted")
	}
}

// A definition saved before runtimes existed has no runtime key, and one that names none still
// serializes without one: V1 definitions are unchanged byte for byte.
func TestDefinitionRuntimeIsOmittedWhenUnset(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(Starting)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"runtime"`) {
		t.Fatalf("unset runtime serialized: %s", raw)
	}
	var d Definition
	if err := json.Unmarshal([]byte(`{"runtime":"v2"}`), &d); err != nil || d.Runtime != RuntimeV2 {
		t.Fatalf("runtime = %q, %v", d.Runtime, err)
	}
}

// A V2 finder picks among the https origins of the account's repositories: GitHub ssh remotes
// become https, a trailing .git goes, and remotes a container cannot clone are left out.
func TestHTTPSOrigin(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://github.com/acme/app.git":           "https://github.com/acme/app",
		"https://github.com/acme/app":               "https://github.com/acme/app",
		"git" + "@github.com:acme/app.git":          "https://github.com/acme/app",
		"ssh://git" + "@github.com/acme/app.git":    "https://github.com/acme/app",
		"/srv/app":                                  "",
		"https://user:pw" + "@example.com/acme/app": "",
		"": "",
	} {
		if got := httpsOrigin(in); got != want {
			t.Errorf("httpsOrigin(%q) = %q, want %q", in, got, want)
		}
	}
}

// containerWaitFor: a gateway outage comes first (no call can go out at all), then a quota
// refusal; either clearing returns the run to running; other statuses are never touched.
func TestContainerWaitFor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status, state string
		noLogin       bool
		want          string
	}{
		{Running, "calling", false, Running},
		{Running, "gateway_down", false, WaitingGateway},
		{Running, "gateway_down", true, WaitingGateway}, // the outage wins over the quota refusal
		{Running, "calling", true, WaitingQuota},
		{Running, "idle", true, WaitingQuota},
		{WaitingGateway, "gateway_down", false, WaitingGateway},
		{WaitingGateway, "idle", false, Running},
		{WaitingGateway, "idle", true, WaitingQuota},
		{WaitingQuota, "streaming", false, Running},
		{WaitingQuota, "gateway_down", true, WaitingGateway},
		{Waiting, "gateway_down", true, Waiting},
		{WaitingBudget, "gateway_down", false, WaitingBudget},
		{StartingOrchestrator, "gateway_down", true, StartingOrchestrator},
		{Succeeded, "gateway_down", false, Succeeded},
	} {
		if got := containerWaitFor(tc.status, tc.state, tc.noLogin); got != tc.want {
			t.Errorf("containerWaitFor(%s, %s, noLogin %v) = %s, want %s", tc.status, tc.state, tc.noLogin, got, tc.want)
		}
	}
}

// A V2 map keeps its routes' URLs as written (a V1 map cleans its directories), and routes a
// run's keys by repository identity: two spellings of one repository are one, the first matched
// route's URL is what the container clones.
func TestV2RouteIdentity(t *testing.T) {
	t.Parallel()
	d := Definition{Runtime: RuntimeV2, Project: Project{Mode: ProjectMap, Routes: []ProjectRoute{
		{Keys: []string{"web"}, Directory: " https://github.com/Acme/Web.git "},
		{Keys: []string{"web-alt"}, Directory: "git" + "@github.com:acme/web"},
		{Keys: []string{"app"}, Directory: "https://github.com/acme/app"},
	}}}.normalized()
	if got := d.Project.Routes[0].Directory; got != "https://github.com/Acme/Web.git" {
		t.Fatalf("normalized V2 route %q", got)
	}
	rt, err := resolveV2Route(d, "---\nkeys: [web, web-alt]\n---\nFix it.", nil)
	if err != nil || rt.Directory != "https://github.com/Acme/Web" || canonicalRepo(rt.Directory) != "github.com/acme/web" {
		t.Fatalf("route %+v %v", rt, err)
	}
	if _, err := resolveV2Route(d, "---\nkeys: [web, app]\n---\nBoth.", nil); err == nil || !strings.Contains(err.Error(), "multiple repositories") {
		t.Fatalf("two repositories: %v", err)
	}
	v1 := Definition{Project: Project{Mode: ProjectMap, Routes: []ProjectRoute{{Keys: []string{"a"}, Directory: "/srv/app/"}}}}.normalized()
	if got := v1.Project.Routes[0].Directory; got != "/srv/app" {
		t.Fatalf("normalized V1 route %q", got)
	}
}
