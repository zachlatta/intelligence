package workflow

import "testing"

func TestLandRepoKey(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://github.com/Acme/App":      "github.com/acme/app",
		"https://github.com/acme/app.git":  "github.com/acme/app",
		"https://GitHub.com/acme/my.lib/":  "github.com/acme/my.lib",
		"file:///srv/git/App.git":          "local/",
		"https://github.com/acme/app/tree": "",
		"ssh://github.com/acme/app":        "",
		"https://github.com/a_b/app":       "",
	} {
		got, err := landRepoKey(in)
		switch {
		case want == "" && err == nil:
			t.Errorf("%s: got %q, want a refusal", in, got)
		case want == "local/":
			if err != nil || len(got) != len("local/")+12+len("/app") || got[:6] != "local/" || got[len(got)-4:] != "/app" {
				t.Errorf("%s: got %q (%v)", in, got, err)
			}
		case want != "" && (err != nil || got != want):
			t.Errorf("%s: got %q (%v), want %q", in, got, err, want)
		}
	}
	a, _ := landRepoKey("file:///srv/a/app.git")
	b, _ := landRepoKey("file:///srv/b/app.git")
	if a == b {
		t.Errorf("two file repositories share the key %q", a)
	}
}
