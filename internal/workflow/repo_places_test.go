package workflow

import "testing"

// on names one folder or none, never one of several.
func TestRepoPlacesNeverGuess(t *testing.T) {
	t.Parallel()
	const app, other = "example/app", "example/other"
	places := func(one, two map[string]string) repoPlaces { return repoPlaces{"host-1": one, "host-2": two} }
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
		{"the hosts with the path disagree", repoPlaces{"host-1": {"/a/app": app}, "host-3": {"/a/app": other}, "host-2": {"/b/app": app}}, repoRef{"", "/a/app"}, ""},
		{"the hosts with the path agree", repoPlaces{"host-1": {"/a/app": app}, "host-3": {"/a/app": app}, "host-2": {"/b/app": app}}, repoRef{"", "/a/app"}, "/b/app"},
		{"a host that reports nothing", repoPlaces{"host-1": {"/a/app": app}}, repoRef{"host-1", "/a/app"}, ""},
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
