package workflow

import (
	"slices"
	"testing"
)

// folders are a host's, each a clone's own but those in aside.
func folders(repositories map[string]string, aside ...string) map[string]repoFolder {
	out := map[string]repoFolder{}
	for dir, repository := range repositories {
		out[dir] = repoFolder{repository, slices.Contains(aside, dir)}
	}
	return out
}

// on names one folder or none, never one of several.
func TestRepoPlacesNeverGuess(t *testing.T) {
	t.Parallel()
	const app, other = "example/app", "example/other"
	places := func(one, two map[string]string) repoPlaces {
		return repoPlaces{"host-1": folders(one), "host-2": folders(two)}
	}
	const scratch = "/trees/run-1/scratch/work" // inside a run's worktree
	for _, tc := range []struct {
		name string
		p    repoPlaces
		ref  repoRef
		want string // host-2's folder, "" for none
	}{
		{"its own folder", places(map[string]string{"/a/app": app}, map[string]string{"/b/app": app, "/b/x": other}), repoRef{"host-1", "/a/app"}, "/b/app"},
		{"the same path", places(map[string]string{"/a/app": app}, map[string]string{"/a/app": app}), repoRef{"host-1", "/a/app"}, "/a/app"},
		{"the same path, its origin unknown there", places(map[string]string{"/a/app": app}, map[string]string{"/a/app": ""}), repoRef{"host-1", "/a/app"}, "/a/app"},
		{"the same path, its origin unknown here", places(map[string]string{"/a/app": ""}, map[string]string{"/a/app": app}), repoRef{"host-1", "/a/app"}, "/a/app"},
		{"another project at the same path", places(map[string]string{"/a/app": app}, map[string]string{"/a/app": other}), repoRef{"host-1", "/a/app"}, ""},
		{"two there", places(map[string]string{"/a/app": app}, map[string]string{"/b/app": app, "/b/app2": app}), repoRef{"host-1", "/a/app"}, ""},
		{"two there, one at the path", places(map[string]string{"/a/app": app}, map[string]string{"/a/app": app, "/b/app2": app}), repoRef{"host-1", "/a/app"}, "/a/app"},
		{"two here", places(map[string]string{"/a/app": app, "/a/app2": app}, map[string]string{"/b/app": app}), repoRef{"host-1", "/a/app"}, ""},
		{"no origin", places(map[string]string{"/a/app": ""}, map[string]string{"/b/app": "", "/b/x": app}), repoRef{"host-1", "/a/app"}, ""},
		{"a path host-1 does not have, known from another", places(nil, map[string]string{"/b/app": app}), repoRef{"host-1", "/b/app"}, "/b/app"},
		{"nobody has the path", places(map[string]string{"/a/app": app}, map[string]string{"/b/app": app}), repoRef{"host-1", "/c/app"}, ""},
		{"the hosts with the path disagree", repoPlaces{"host-1": folders(map[string]string{"/a/app": app}), "host-3": folders(map[string]string{"/a/app": other}), "host-2": folders(map[string]string{"/b/app": app})}, repoRef{"", "/a/app"}, ""},
		{"the hosts with the path agree", repoPlaces{"host-1": folders(map[string]string{"/a/app": app}), "host-3": folders(map[string]string{"/a/app": app}), "host-2": folders(map[string]string{"/b/app": app})}, repoRef{"", "/a/app"}, "/b/app"},
		{"a host that reports nothing", repoPlaces{"host-1": folders(map[string]string{"/a/app": app})}, repoRef{"host-1", "/a/app"}, ""},
		{"a folder in a worktree here", repoPlaces{"host-1": folders(map[string]string{"/a/app": app, scratch: app}, scratch), "host-2": folders(map[string]string{"/b/app": app})}, repoRef{"host-1", "/a/app"}, "/b/app"},
		{"a folder in a worktree there", repoPlaces{"host-1": folders(map[string]string{"/a/app": app}), "host-2": folders(map[string]string{"/b/app": app, scratch: app}, scratch)}, repoRef{"host-1", "/a/app"}, "/b/app"},
		{"only a folder in a worktree there", repoPlaces{"host-1": folders(map[string]string{"/a/app": app}), "host-2": folders(map[string]string{scratch: app}, scratch)}, repoRef{"host-1", "/a/app"}, ""},
		{"two there, and a folder in a worktree", repoPlaces{"host-1": folders(map[string]string{"/a/app": app}), "host-2": folders(map[string]string{"/b/app": app, "/b/app2": app, scratch: app}, scratch)}, repoRef{"host-1", "/a/app"}, ""},
		{"the folder in the worktree itself", repoPlaces{"host-1": folders(map[string]string{"/a/app": app, scratch: app}, scratch), "host-2": folders(map[string]string{"/b/app": app})}, repoRef{"host-1", scratch}, ""},
		{"the folder in the worktree alone", repoPlaces{"host-1": folders(map[string]string{scratch: app}, scratch), "host-2": folders(map[string]string{"/b/app": app})}, repoRef{"host-1", scratch}, ""},
		{"a worktree at the same path", repoPlaces{"host-1": folders(map[string]string{"/a/app": app}), "host-2": folders(map[string]string{"/a/app": app}, "/a/app")}, repoRef{"host-1", "/a/app"}, ""},
		{"a worktree at the same path, and the clone elsewhere", repoPlaces{"host-1": folders(map[string]string{"/a/app": app}), "host-2": folders(map[string]string{"/a/app": app, "/b/app": app}, "/a/app")}, repoRef{"host-1", "/a/app"}, "/b/app"},
		{"another project's worktree at the same path", repoPlaces{"host-1": folders(map[string]string{"/a/app": app}), "host-2": folders(map[string]string{"/a/app": other}, "/a/app")}, repoRef{"host-1", "/a/app"}, ""},
	} {
		dir, ok := tc.p.on("host-2", tc.ref)
		if ok != (tc.want != "") || ok && dir != tc.want || !ok && dir != tc.ref.dir {
			t.Errorf("%s: on host-2 = %q, %v, want %q", tc.name, dir, ok, tc.want)
		}
	}

	// A directory named for a host is that host's own, whatever another keeps at the same path.
	p := places(map[string]string{"/a/app": app}, map[string]string{"/a/app": other, "/b/app": app})
	if dir, ok := p.named("host-2", "host-1", "/a/app"); !ok || dir != "/a/app" {
		t.Errorf("named for host-2 = %q, %v", dir, ok)
	}
	if dir, ok := p.on("host-2", repoRef{"host-1", "/a/app"}); !ok || dir != "/b/app" {
		t.Errorf("host-1's project on host-2 = %q, %v", dir, ok)
	}
}

// unclear says why a host that has the project cannot be told to take it, naming every folder in
// question, and nothing about a host that can take it or does not have it.
func TestRepoPlacesSayWhatIsUnclear(t *testing.T) {
	t.Parallel()
	const app = "example/app"
	one := map[string]string{"/a/app": app}
	for _, tc := range []struct {
		name string
		p    repoPlaces
		dir  string
		want string
	}{
		{"clear", repoPlaces{"host-1": folders(one), "host-2": folders(map[string]string{"/b/app": app})}, "/a/app", ""},
		{"not there", repoPlaces{"host-1": folders(one), "host-2": folders(map[string]string{"/b/x": "example/x"})}, "/a/app", ""},
		{"no origin", repoPlaces{"host-1": folders(map[string]string{"/a/app": ""}), "host-2": folders(map[string]string{"/b/app": app})}, "/a/app", ""},
		{"two here", repoPlaces{"host-1": folders(map[string]string{"/a/app": app, "/a/app2": app}), "host-2": folders(map[string]string{"/b/app": app})}, "/a/app",
			"host-2 cannot take it: which folder is its project is unclear, as example/app is in 2 folders on host-1 (/a/app, /a/app2)"},
		{"two there", repoPlaces{"host-1": folders(one), "host-2": folders(map[string]string{"/b/app": app, "/b/app2": app})}, "/a/app",
			"host-2 cannot take it: which folder is its project is unclear, as example/app is in 2 folders on host-2 (/b/app, /b/app2)"},
		{"two on both", repoPlaces{"host-1": folders(map[string]string{"/a/app": app, "/a/app2": app}), "host-2": folders(map[string]string{"/b/app": app, "/b/app2": app})}, "/a/app",
			"host-2 cannot take it: which folder is its project is unclear, as example/app is in 2 folders on host-1 (/a/app, /a/app2) and example/app is in 2 folders on host-2 (/b/app, /b/app2)"},
		{"a worktree's own folder", repoPlaces{"host-1": folders(map[string]string{"/a/app": app, "/t/run": app}, "/t/run"), "host-2": folders(map[string]string{"/b/app": app})}, "/t/run",
			"host-2 cannot take it: which folder is its project is unclear, as /t/run on host-1 is a worktree or a folder inside a checkout of example/app, not a clone of its own"},
	} {
		if got := tc.p.unclear("host-2", []repoRef{{"host-1", tc.dir}}); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
	// A host that lacks another project of the run could not take it anyway.
	p := repoPlaces{"host-1": folders(map[string]string{"/a/app": app, "/a/app2": app, "/a/x": "example/x"}), "host-2": folders(map[string]string{"/b/app": app})}
	if got := p.unclear("host-2", []repoRef{{"host-1", "/a/app"}, {"host-1", "/a/x"}}); got != "" {
		t.Errorf("without the run's other project: %q", got)
	}
}

// A host has all another's repositories by what they are, not where: a second clone or a worktree is no
// other repository, and one without a known origin is its path.
func TestRepoPlacesHasAllOf(t *testing.T) {
	t.Parallel()
	home := map[string]repoFolder{"/a/app": {repository: "acme/app"}, "/a/app2": {repository: "acme/app"}, "/a/tree": {repository: "acme/tree", aside: true}, "/a/notes": {}}
	for name, tc := range map[string]struct {
		there map[string]repoFolder
		want  bool
	}{
		"in other folders":      {map[string]repoFolder{"/b/app": {repository: "acme/app"}, "/a/notes": {}}, true},
		"lacks one":             {map[string]repoFolder{"/a/notes": {}}, false},
		"only a worktree of it": {map[string]repoFolder{"/b/app": {repository: "acme/app", aside: true}, "/a/notes": {}}, false},
		"lacks the path":        {map[string]repoFolder{"/b/app": {repository: "acme/app"}, "/b/notes": {}}, false},
	} {
		if got := (repoPlaces{"host-1": home, "host-2": tc.there}).hasAllOf("host-2", "host-1"); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if !(repoPlaces{"host-1": home}).hasAllOf("host-1", "host-1") {
		t.Error("a host has all its own")
	}
}
