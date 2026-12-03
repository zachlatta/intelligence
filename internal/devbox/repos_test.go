package devbox

import (
	"errors"
	"testing"
)

func TestParseRepoSpecStringForms(t *testing.T) {
	t.Parallel()
	ok := map[string]RepoSpec{
		"org-b/my-repo":                                   {Repo: "org-b/my-repo"},
		"org-b/my-repo:/srv/code/org-a/my-repo":           {Repo: "org-b/my-repo", Directory: "/srv/code/org-a/my-repo"},
		"org-b/my-repo:~/dev/org-a/my-repo/":              {Repo: "org-b/my-repo", Directory: "~/dev/org-a/my-repo"},
		"/srv/code/org-a/my-repo":                         {Repo: "org-a/my-repo", Directory: "/srv/code/org-a/my-repo"},
		"https://github.com/org-b/my-repo.git:/srv/x/y":   {Repo: "org-b/my-repo", Directory: "/srv/x/y"},
		"git@" + "github.com:org-b/my-repo.git:~/dev/a/b": {Repo: "org-b/my-repo", Directory: "~/dev/a/b"},
	}
	for in, want := range ok {
		got, err := ParseRepoSpecString(in)
		if err != nil || got != want {
			t.Errorf("ParseRepoSpecString(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	bad := []string{
		"",
		"org/repo:relative/dir",
		"org/repo:/srv/../etc",
		"org/repo:~/../etc",
		"/dev",
		"https://user:" + "pw@" + "github.com/org/repo",
		"https://example.com/org/repo",
	}
	for _, in := range bad {
		if got, err := ParseRepoSpecString(in); !errors.Is(err, ErrInvalidRepo) {
			t.Errorf("ParseRepoSpecString(%q) = %+v, %v; want ErrInvalidRepo", in, got, err)
		}
	}
}

func TestNormalizeRepoSpecsDedupesAndMatchesReported(t *testing.T) {
	t.Parallel()
	got, err := NormalizeRepoSpecs([]RepoSpec{
		{Repo: "org/app"},
		{Repo: "ORG/app"},
		{Repo: "org/app", Directory: "/srv/code/org/app"},
		{Repo: "org/app", Directory: "/srv/code/org/app/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("NormalizeRepoSpecs = %+v, want 2 entries", got)
	}
	cases := []struct {
		spec RepoSpec
		dir  string
		want bool
	}{
		{RepoSpec{Repo: "org/app"}, "/home/someone/dev/org/app", true},
		{RepoSpec{Repo: "org/app"}, "/home/someone/dev/org/app-two", false},
		{RepoSpec{Repo: "org/app", Directory: "~/dev/a/app"}, "/home/someone/dev/a/app", true},
		{RepoSpec{Repo: "org/app", Directory: "/srv/code/app"}, "/srv/code/app/", true},
		{RepoSpec{Repo: "org/app", Directory: "/srv/code/app"}, "/srv/code/other", false},
		{RepoSpec{Repo: "org/app"}, "", false},
	}
	for _, c := range cases {
		if got := repoMatchesReported(c.spec, c.dir); got != c.want {
			t.Errorf("repoMatchesReported(%+v, %q) = %v, want %v", c.spec, c.dir, got, c.want)
		}
	}
}
