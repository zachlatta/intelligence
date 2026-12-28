package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const tagTestRepo = "github.com/example/app"

// tagRig is a landed commit, and a checkout to tag it from. Every remote is a local bare repository.
type tagRig struct {
	*landRig
	c      TagCheckout
	target string
}

func newTagRig(t *testing.T) *tagRig {
	t.Helper()
	g := &tagRig{landRig: newLandRig(t, "")}
	g.target = g.moveMain("release", map[string]string{ReleaseFile: `{"CI":["test","lint"]}`})
	g.c = TagCheckout{Env: g.env(), Dir: g.clone, Repo: tagTestRepo, Key: func(remote string) (string, bool) {
		return tagTestRepo, remote == g.remote
	}}
	return g
}

func (g *tagRig) tags(dir string) string {
	g.t.Helper()
	return gitT(g.t, dir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/tags/")
}

func (g *tagRig) made(name string) string {
	g.t.Helper()
	if _, _, err := g.c.Review(g.t.Context(), name, g.target, g.target); err != nil {
		g.t.Fatal(err)
	}
	object, err := g.c.Make(g.t.Context(), name, g.target)
	if err != nil {
		g.t.Fatal(err)
	}
	return object
}

func (g *tagRig) hook(name, body string) {
	g.t.Helper()
	g.hookIn(g.remote, name, body)
}

func (g *tagRig) hookIn(gitDir, name, body string) {
	g.t.Helper()
	dir := filepath.Join(gitDir, "hooks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		g.t.Fatal(err)
	}
}

func TestValidGatewayTag(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"gateway-v1": true, "gateway-v42": true,
		"": false, "gateway-v0": false, "gateway-v07": false, "gateway-v": false, "v7": false, "gateway-v7.1": false,
		"refs/tags/gateway-v7": false, "+gateway-v7": false, "gateway-v7:main": false, "gateway-v7\n": false, "main": false,
		"--delete": false, "gateway-v*": false, "Gateway-v7": false, "gateway-v1234567890": false,
	} {
		if got := ValidGatewayTag(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
}

func TestTagPublishesOneAnnotatedTag(t *testing.T) {
	t.Parallel()
	g := newTagRig(t)
	object := g.made("gateway-v7")
	ref, err := g.c.DryRun(t.Context(), "gateway-v7", object)
	if err != nil || ref != "refs/tags/gateway-v7" {
		t.Fatalf("dry run: %q %v", ref, err)
	}
	if got := g.tags(g.remote) + g.tags(g.clone); got != "" {
		t.Fatalf("a tag is there before the push: %s", got)
	}
	main := g.remoteMain()
	o := g.c.Publish(t.Context(), "gateway-v7", object, g.target)
	if o.Outcome != TagPublished || o.Object != object || o.Target != g.target {
		t.Fatalf("published: %+v", o)
	}
	if got := g.tags(g.remote); got != "refs/tags/gateway-v7 "+object {
		t.Errorf("the remote's tags: %s", got)
	}
	if kind := gitT(t, g.remote, "cat-file", "-t", "refs/tags/gateway-v7"); kind != "tag" {
		t.Errorf("the tag is a %s, want annotated", kind)
	}
	if heads := gitT(t, g.remote, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/"); heads != "refs/heads/main "+main {
		t.Errorf("the push touched a branch: %s", heads)
	}
	if got := g.tags(g.clone); got != "" {
		t.Errorf("a local tag was left: %s", got)
	}
}

// Push settings that would send other refs along, or force, must not.
func TestTagPushTakesNothingAlong(t *testing.T) {
	t.Parallel()
	g := newTagRig(t)
	gitT(t, g.clone, "tag", "-a", "-m", "other", "other", "HEAD")
	gitT(t, g.clone, "config", "push.followTags", "true")
	gitT(t, g.clone, "config", "remote.origin.mirror", "true")
	object := g.made("gateway-v7")
	if _, err := g.c.DryRun(t.Context(), "gateway-v7", object); err != nil {
		t.Fatal(err)
	}
	if o := g.c.Publish(t.Context(), "gateway-v7", object, g.target); o.Outcome != TagPublished {
		t.Fatalf("%+v", o)
	}
	if got := g.tags(g.remote); got != "refs/tags/gateway-v7 "+object {
		t.Errorf("the remote's tags: %s", got)
	}
}

func TestTagReview(t *testing.T) {
	t.Parallel()
	t.Run("accounts for each later commit", func(t *testing.T) {
		t.Parallel()
		g := newTagRig(t)
		one := g.moveMain("one", map[string]string{"one": "1"})
		two := g.moveMain("two", map[string]string{"two": "2"})
		main, between, err := g.c.Review(t.Context(), "gateway-v7", g.target, one)
		if err != nil || main != two || !slices.Equal(between, []string{two, one}) {
			t.Fatalf("%s %v %v", main, between, err)
		}
	})
	for name, tc := range map[string]struct {
		rig  func(*tagRig) (target, live string)
		says string
	}{
		"a tag on the remote": {func(g *tagRig) (string, string) {
			gitT(g.t, g.remote, "update-ref", "refs/tags/gateway-v7", g.target)
			return g.target, g.target
		}, "already has the tag"},
		"a tag in the checkout": {func(g *tagRig) (string, string) {
			gitT(g.t, g.clone, "tag", "gateway-v7", "HEAD")
			return g.target, g.target
		}, "already has a tag"},
		"a commit not on main": {func(g *tagRig) (string, string) {
			return g.commit(g.clone, "mine", map[string]string{"mine": "x"}), g.target
		}, "is not on origin's main"},
		"no such commit": {func(g *tagRig) (string, string) {
			return strings.Repeat("a", 40), g.target
		}, "is not on origin's main"},
		"live is behind": {func(g *tagRig) (string, string) {
			return g.target, gitT(g.t, g.other, "rev-parse", g.target+"^")
		}, "does not have"},
		"live is elsewhere": {func(g *tagRig) (string, string) {
			return g.target, g.commit(g.clone, "mine", map[string]string{"mine": "x"})
		}, "live commit"},
		"a short id": {func(g *tagRig) (string, string) { return g.target[:12], g.target }, "whole 40-digit"},
		"another origin": {func(g *tagRig) (string, string) {
			gitT(g.t, g.clone, "remote", "set-url", "origin", g.other)
			return g.target, g.target
		}, "no other repository"},
		"another push address": {func(g *tagRig) (string, string) {
			gitT(g.t, g.clone, "remote", "set-url", "--push", "origin", g.other)
			return g.target, g.target
		}, "no other repository"},
		"a second push address": {func(g *tagRig) (string, string) {
			gitT(g.t, g.clone, "remote", "set-url", "--push", "origin", g.remote)
			gitT(g.t, g.clone, "remote", "set-url", "--push", "--add", "origin", g.other)
			return g.target, g.target
		}, "no other repository"},
		"a rewritten push address": {func(g *tagRig) (string, string) {
			gitT(g.t, g.clone, "config", "url."+g.other+".pushInsteadOf", g.remote)
			return g.target, g.target
		}, "no other repository"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTagRig(t)
			target, live := tc.rig(g)
			before := g.tags(g.remote)
			if _, _, err := g.c.Review(t.Context(), "gateway-v7", target, live); err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("%v, want %q", err, tc.says)
			}
			if after := g.tags(g.remote); after != before {
				t.Errorf("the remote's tags changed: %q, then %q", before, after)
			}
		})
	}
}

// A dry run counts only when it names the one new tag, from the one object, on the one repository.
func TestTagDryRunNamesOneRef(t *testing.T) {
	t.Parallel()
	object := strings.Repeat("b", 40)
	c := TagCheckout{Repo: tagTestRepo, Key: func(remote string) (string, bool) { return tagTestRepo, remote == "here" }}
	line := "*\t" + object + ":refs/tags/gateway-v7\t[new tag]\n"
	for name, before := range map[string]string{
		"no hook": "", "a hook's line": "checking 1 ref\n", "no end": "checking", "tabs": "ok\tprivate\nok\tlint\n",
		"words like git's": "Done\nTo do: nothing\n", "the refs a hook is given": "refs/tags/gateway-v7 " + object + " refs/tags/gateway-v7 " + strings.Repeat("0", 40) + "\n",
	} {
		if err := c.checkDryRun(before+"To here\n"+line+"Done\n", "gateway-v7", object); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := c.checkDryRun("To here\n"+line+"Done\nbye\n", "gateway-v7", object); err != nil {
		t.Errorf("a late line: %v", err)
	}
	for name, out := range map[string]string{
		"nothing":         "",
		"no end":          "To here\n" + line,
		"another remote":  "To there\n" + line + "Done\n",
		"a branch too":    "To here\n" + line + "*\tHEAD:refs/heads/main\t[new branch]\nDone\n",
		"a branch":        "To here\n*\t" + object + ":refs/heads/gateway-v7\t[new branch]\nDone\n",
		"another tag":     "To here\n*\t" + object + ":refs/tags/gateway-v8\t[new tag]\nDone\n",
		"two tags":        "To here\n" + line + line + "Done\n",
		"another object":  "To here\n*\t" + strings.Repeat("c", 40) + ":refs/tags/gateway-v7\t[new tag]\nDone\n",
		"a forced update": "To here\n+\t" + object + ":refs/tags/gateway-v7\t1111111...2222222 (forced update)\nDone\n",
		"a deletion":      "To here\n-\t:refs/tags/gateway-v7\t[deleted]\nDone\n",
		"up to date":      "To here\n=\t" + object + ":refs/tags/gateway-v7\t[up to date]\nDone\n",
		"rejected":        "To here\n!\t" + object + ":refs/tags/gateway-v7\t[rejected] (already exists)\n",

		"a hook's words and a branch":        "checking\nTo here\n" + line + "*\tHEAD:refs/heads/main\t[new branch]\nDone\n",
		"a branch at the end of a hook's":    "checking*\tHEAD:refs/heads/main\t[new branch]\nTo here\n" + line + "Done\n",
		"the tag at the end of a hook's":     "To here\nchecking" + line + "Done\n",
		"a hook that says it for the push":   line + "To here\nDone\n*\tHEAD:refs/heads/main\t[new branch]\n",
		"a hook's words and nothing pushed":  "checking\nTo here\nDone\n",
		"a hook's words and another's place": "checking\nTo there\n" + line + "Done\n",
	} {
		if err := c.checkDryRun(out, "gateway-v7", object); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

func TestTagPushOutcomes(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		rig  func(*tagRig)
		want string
		left func(g *tagRig, object string) string // the remote's tag after it, "" for none
	}{
		"a tag made meanwhile": {func(g *tagRig) {
			gitT(g.t, g.remote, "update-ref", "refs/tags/gateway-v7", g.remoteMain()+"^")
		}, TagRejected, func(g *tagRig, _ string) string { return gitT(g.t, g.remote, "rev-parse", g.target+"^") }},
		"refused by the remote": {func(g *tagRig) { g.hook("pre-receive", "exit 1") }, TagRejected, nil},
		"gone after the push": {func(g *tagRig) {
			g.hook("post-receive", "git update-ref -d refs/tags/gateway-v7")
		}, TagUnknown, nil},
		"lightweight after the push": {func(g *tagRig) {
			g.hook("post-receive", "git update-ref refs/tags/gateway-v7 "+g.target)
		}, TagMismatch, func(g *tagRig, _ string) string { return g.target }},
		"another commit after the push": {func(g *tagRig) {
			g.hook("post-receive", "git update-ref refs/tags/gateway-v7 "+g.target+"^")
		}, TagMismatch, func(g *tagRig, _ string) string { return gitT(g.t, g.remote, "rev-parse", g.target+"^") }},
		"no remote": {func(g *tagRig) {
			if err := os.Rename(g.remote, g.remote+".away"); err != nil {
				g.t.Fatal(err)
			}
		}, TagUnknown, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTagRig(t)
			object := g.made("gateway-v7")
			tc.rig(g)
			if o := g.c.Publish(t.Context(), "gateway-v7", object, g.target); o.Outcome != tc.want {
				t.Fatalf("%+v, want %s", o, tc.want)
			}
			if name == "no remote" {
				return
			}
			want := ""
			if tc.left != nil {
				want = "refs/tags/gateway-v7 " + tc.left(g, object)
			}
			if got := g.tags(g.remote); got != want {
				t.Errorf("the remote's tags: %q, want %q", got, want)
			}
		})
	}
}

// A pre-push hook runs for the dry run and the push. What it prints changes neither, and one push is made.
func TestTagPushWithAHookThatPrints(t *testing.T) {
	t.Parallel()
	for name, say := range map[string]string{
		"on stdout":              "echo 'checking the push'",
		"on stdout with no end":  "printf 'checking the push'",
		"on stderr":              "echo 'checking the push' >&2",
		"on both, with the refs": "echo start; cat; echo 'warning: slow' >&2; printf 'Done\\nTo do: nothing'",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newTagRig(t)
			ran, pushed := filepath.Join(t.TempDir(), "ran"), filepath.Join(t.TempDir(), "pushed")
			g.hookIn(filepath.Join(g.clone, ".git"), "pre-push", "echo x >> '"+ran+"'\n"+say)
			g.hook("post-receive", "cat >> '"+pushed+"'")
			object := g.made("gateway-v7")
			if ref, err := g.c.DryRun(t.Context(), "gateway-v7", object); err != nil || ref != "refs/tags/gateway-v7" {
				t.Fatalf("dry run: %q %v", ref, err)
			}
			if o := g.c.Publish(t.Context(), "gateway-v7", object, g.target); o.Outcome != TagPublished {
				t.Fatalf("%+v", o)
			}
			lines := func(path string) int {
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return strings.Count(string(b), "\n")
			}
			if n := lines(ran); n != 2 {
				t.Errorf("the hook ran %d times, want for the dry run and the push", n)
			}
			if n := lines(pushed); n != 1 {
				t.Errorf("the remote took %d refs, want 1", n)
			}
			if got := g.tags(g.remote); got != "refs/tags/gateway-v7 "+object {
				t.Errorf("the remote's tags: %s", got)
			}
		})
	}
	t.Run("and refuses", func(t *testing.T) {
		t.Parallel()
		g := newTagRig(t)
		g.hookIn(filepath.Join(g.clone, ".git"), "pre-push", "echo 'found a problem'; exit 1")
		if ref, err := g.c.DryRun(t.Context(), "gateway-v7", g.made("gateway-v7")); err == nil {
			t.Fatalf("a hook's refusal was passed over: %q", ref)
		}
		if got := g.tags(g.remote); got != "" {
			t.Errorf("the remote's tags: %s", got)
		}
	})
}

func TestTagRequiredCI(t *testing.T) {
	t.Parallel()
	g := newTagRig(t)
	if _, _, err := g.c.Review(t.Context(), "gateway-v7", g.target, g.target); err != nil {
		t.Fatal(err)
	}
	if got, err := g.c.RequiredCI(t.Context(), g.target); err != nil || !slices.Equal(got, []string{"test", "lint"}) {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := g.c.RequiredCI(t.Context(), g.target+"^"); err == nil {
		t.Errorf("a commit with no release rules needs %v", got)
	}
	none := g.moveMain("none", map[string]string{ReleaseFile: `{"CI":[]}`})
	gitT(t, g.clone, "fetch", "-q", "origin")
	if got, err := g.c.RequiredCI(t.Context(), none); err == nil {
		t.Errorf("rules with no CI need %v", got)
	}
}
