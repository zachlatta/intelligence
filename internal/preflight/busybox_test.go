package preflight

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// boxRepo is a fixture with a shell script that a Go test runs (deploy/box/upload, which
// deploy/box/box_test.go names) and one no test names (deploy/box/manual).
func boxRepo(t *testing.T) *repo {
	t.Helper()
	r := newRepo(t)
	r.git("checkout", "-q", "main")
	r.write("deploy/box/upload", "#!/bin/sh\nset -eu\ndir=$1\necho \"upload: $dir\"\n")
	r.write("deploy/box/manual", "#!/bin/sh\nset -eu\necho manual\n")
	r.write("deploy/box/box_test.go", "package box\n\nimport \"testing\"\n\n"+
		"func TestUpload(t *testing.T) { run(t, \"./upload\", \"x\") }\n")
	r.commit("box")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "feature")
	r.git("reset", "-q", "--hard", "main")
	return r
}

func appendLine(t *testing.T, r *repo, p, line string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.root, p))
	if err != nil {
		t.Fatal(err)
	}
	r.write(p, string(b)+line+"\n")
}

// The failure that kept production from deploying for 48 commits: GNU sha256sum's --quiet, in
// a script a test runs, passed CI on GNU tools and failed the image build's test stage on BusyBox.
func TestBusyBoxFlagsGNUOnlyOptionInScriptUnderTest(t *testing.T) {
	r := boxRepo(t)
	appendLine(t, r, "deploy/box/upload", `(cd "$dir" && sha256sum -c --quiet "$1.sha256") || exit 1`)
	r.commit("check the sum")
	p := wantProblem(t, run(t, r.opts()), CheckBusyBox, "deploy/box/upload:5", "sha256sum --quiet")
	for _, want := range []string{"BusyBox", "deploy/box/box_test.go", ">/dev/null", "docker build --target test ."} {
		if !strings.Contains(p.Reason+" "+p.Fix, want) {
			t.Errorf("problem does not mention %q: %+v", want, p)
		}
	}
}

func TestBusyBoxPassesThePortableFix(t *testing.T) {
	r := boxRepo(t)
	appendLine(t, r, "deploy/box/upload", `(cd "$dir" && sha256sum -c "$1.sha256" >/dev/null) || exit 1`)
	r.commit("check the sum")
	res := run(t, r.opts())
	if c := check(t, res, CheckBusyBox); c.Status != OK {
		t.Errorf("busybox: %s %v, want ok", c.Status, c.Problems)
	}
}

func TestBusyBoxChecksUncommittedAndUntrackedScripts(t *testing.T) {
	r := boxRepo(t)
	appendLine(t, r, "deploy/box/upload", "grep --quiet x \"$dir/log\"")
	r.write("deploy/box/fresh", "#!/bin/sh\nxargs -d '\\n' rm\n")
	r.write("deploy/box/fresh_test.go", "package box\n\nvar fresh = \"fresh\"\n")
	res := run(t, r.opts())
	p := wantProblem(t, res, CheckBusyBox, "deploy/box/upload:5", "grep --quiet")
	if !strings.Contains(p.Fix, "-q") {
		t.Errorf("fix does not offer the short form -q: %s", p.Fix)
	}
	wantProblem(t, res, CheckBusyBox, "deploy/box/fresh:2", "xargs -d")
}

func TestBusyBoxSkipsScriptsNoTestRuns(t *testing.T) {
	r := boxRepo(t)
	appendLine(t, r, "deploy/box/manual", "sha256sum -c --quiet x.sha256")
	r.commit("manual")
	res := run(t, r.opts())
	if c := check(t, res, CheckBusyBox); c.Status == Fail {
		t.Errorf("a script no test runs was flagged: %v", c.Problems)
	}
}

func TestBusyBoxFlagsOnlyLinesTheBranchAdds(t *testing.T) {
	r := newRepo(t)
	r.git("checkout", "-q", "main")
	r.write("deploy/box/upload", "#!/bin/sh\nsha256sum -c --quiet x.sha256\n")
	r.write("deploy/box/box_test.go", "package box\n\nvar s = \"upload\"\n")
	r.commit("box")
	r.git("update-ref", "refs/remotes/origin/main", "HEAD")
	r.git("checkout", "-q", "feature")
	r.git("reset", "-q", "--hard", "main")
	appendLine(t, r, "deploy/box/upload", "echo done")
	r.commit("more")
	if c := check(t, run(t, r.opts()), CheckBusyBox); c.Status == Fail {
		t.Errorf("a line already on the base was flagged: %v", c.Problems)
	}
}

func TestBusyBoxOptOut(t *testing.T) {
	r := boxRepo(t)
	appendLine(t, r, "deploy/box/upload", "sha256sum -c --quiet x.sha256 # gnu-only: runs on the box, never under a test")
	r.commit("box only")
	if c := check(t, run(t, r.opts()), CheckBusyBox); c.Status == Fail {
		t.Errorf("a line marked gnu-only was flagged: %v", c.Problems)
	}
}

func TestScanShell(t *testing.T) {
	flagged := map[string][]string{
		`sha256sum -c --quiet "$f.sha256"`:               {"sha256sum --quiet"},
		`sha256sum --check --status sums`:                {"sha256sum --check", "sha256sum --status"},
		`md5sum -cz x`:                                   {"md5sum -z"},
		`sed -z 's/a/b/' f`:                              {"sed -z"},
		`out=$(grep -P '\d+' f)`:                         {"grep -P"},
		`grep -r --include='*.go' x .`:                   {"grep --include"},
		`tar --sort=name --mtime=@0 -cf x.tar d`:         {"tar --sort", "tar --mtime"},
		`tar -I zstd -cf x.tar.zst d`:                    {"tar -I"},
		`find . -type f -printf '%p\n'`:                  {"find -printf"},
		`find . -newermt 2020-01-01 -delete`:             {"find -newermt"},
		`p=$(readlink -e "$1")`:                          {"readlink -e"},
		`ls | xargs -d '\n' rm`:                          {"xargs -d"},
		`if cmp x y; then stat --format=%s x; fi`:        {"stat --format"},
		`sudo cp --preserve=mode a b && ln -rs a b`:      {"cp --preserve", "ln -r"},
		`LC_ALL=C sort --reverse f | head --lines=1`:     {"sort --reverse", "head --lines"},
		`n=` + "`wc --lines < f`":                        {"wc --lines"},
		`/usr/bin/base64 --wrap=0 f`:                     {"base64 --wrap"},
		`realpath -m x`:                                  {"realpath -m"},
		`timeout --foreground 5 x`:                       {"timeout --foreground"},
		`date --iso-8601=seconds`:                        {"date --iso-8601"},
		`date -d yesterday +%F`:                          {"date -d yesterday"},
		`find . -name x | xargs sha256sum --tag`:         {"sha256sum --tag"},
		`env -S 'a b'`:                                   {"env -S"},
		`x=1; mktemp --suffix=.json`:                     {"mktemp --suffix"},
		`{ du --apparent-size -s d; } >out 2>&1`:         {"du --apparent-size"},
		`while read -r l; do cut --complement -c1; done`: {"cut --complement"},
	}
	for line, want := range flagged {
		var got []string
		for _, f := range scanShell(line) {
			got = append(got, f.what)
		}
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("scanShell(%q) = %q, want %q", line, got, want)
		}
	}
	portable := []string{
		`(cd "$dir" && sha256sum -c "$file.sha256" >/dev/null) || die "bad sum"`,
		`echo "$SHA256  gl.tgz" | sha256sum -c -`,
		`sed -i -E 's/a/b/' f && sed -n '1p' f`,
		`sed -i.bak -e 's/a/b/' f`,
		`grep -qE 'a|b' f; grep -c x f; grep -A3 -m1 x f`,
		`grep --color=never x f`,
		`head -n -1 f; head -c 4 f; head -1 f; tail -n +2 f`,
		`cp -a src dst; cp --parents a d; cp -rT a b`,
		`find . -maxdepth 1 -type f -name '*.sh' -print0 | xargs -0 -r chmod +x`,
		`find . -empty -delete; find . -mmin -5 -exec rm {} +`,
		`date -u +%Y%m%dT%H%M; date -d @0 +%s; date -d "$when" +%s`,
		`tar -czf out.tgz -C dir . --exclude=x --numeric-owner`,
		`sort -k1,1 -t, -u f | uniq -c`,
		`mktemp -d; mktemp -p "$dir" x.XXXXXX`,
		`stat -c %s "$artifact"`,
		`readlink -f "$0"`,
		`base64 -w 0 f; base64 -d f`,
		`du -sb d; du -d 1 d`,
		`xargs -I{} echo {}`,
		`install -Dm644 a b`,
		`echo "use sort --reverse or sha256sum --quiet"`,
		`printf '%s\n' "grep -P is GNU"`,
		`# sha256sum -c --quiet x`,
		`log "sha256sum --quiet"`,
		`curl --silent --fail --show-error -o x "$url"`,
		`git log --format=%H --reverse`,
		`ln -sfn a b`,
		`timeout 5s x; timeout -s KILL 5 x`,
		`env -i PATH=/bin x; env -u X x`,
		`wc -l < f`,
		`sh -c 'sha256sum --quiet x'`,
		`grep -- --quiet f`,
	}
	for _, line := range portable {
		if got := scanShell(line); len(got) > 0 {
			t.Errorf("scanShell(%q) flagged %+v, want nothing", line, got)
		}
	}
}

func TestScanScriptSkipsHeredocBodies(t *testing.T) {
	script := "#!/bin/sh\ncat <<EOF\nsort --reverse is GNU\nEOF\ncat <<-'END'\n\tgrep --quiet x\n\tEND\nsed -z x f\n"
	got := scanScript(script)
	if len(got) != 1 || got[0].line != 8 || got[0].what != "sed -z" {
		t.Errorf("scanScript = %+v, want only sed -z on line 8", got)
	}
}

// Fixture paths are under ops/kit, which does not exist, so this file names no real script.
func TestScriptsUnderTest(t *testing.T) {
	tests := map[string]string{
		"ops/kit/kit_test.go": `run(t, nil, "", "./put"); scripts := []string{"image/make", "wipe/kit-wipe"}` +
			"\nvar raw = `./pail`\n",
		"ops/kit_host_test.go": `exec.Command("bash", "kit-host")`,
		"ops/x/x_test.go":      `os.ReadFile("../../ops/tool/helper")`,
	}
	scripts := []string{"ops/kit/put", "ops/kit/image/make", "ops/kit/wipe/kit-wipe",
		"ops/kit/pail", "ops/kit-host", "ops/tool/helper", "ops/kit/vm/run", "ops/kit-probe"}
	got := scriptsUnderTest(scripts, tests)
	want := map[string]string{
		"ops/kit/put":           "ops/kit/kit_test.go",
		"ops/kit/image/make":    "ops/kit/kit_test.go",
		"ops/kit/wipe/kit-wipe": "ops/kit/kit_test.go",
		"ops/kit/pail":          "ops/kit/kit_test.go",
		"ops/kit-host":          "ops/kit_host_test.go",
		"ops/tool/helper":       "ops/x/x_test.go",
	}
	if len(got) != len(want) {
		t.Errorf("scriptsUnderTest = %v, want %v", got, want)
	}
	for s, test := range want {
		if got[s] != test {
			t.Errorf("%s: run by %q, want %q", s, got[s], test)
		}
	}
}

func TestIsShellScript(t *testing.T) {
	for name, tc := range map[string]struct {
		path, head string
		want       bool
	}{
		"sh shebang":   {"deploy/x", "#!/bin/sh\n", true},
		"bash env":     {"deploy/x", "#!/usr/bin/env bash\nset -e\n", true},
		"ash":          {"x", "#!/bin/ash\n", true},
		".sh no bang":  {"lib.sh", "f() { :; }\n", true},
		"python":       {"repack.py", "#!/usr/bin/env python3\n", false},
		"go":           {"x.go", "package x\n", false},
		"no shebang":   {"README", "# readme\n", false},
		"env -S bash":  {"x", "#!/usr/bin/env -S bash -eu\n", true},
		"bash options": {"x", "#!/bin/bash -eu\n", true},
	} {
		if got := isShellScript(tc.path, []byte(tc.head)); got != tc.want {
			t.Errorf("%s: isShellScript = %v, want %v", name, got, tc.want)
		}
	}
}

// The test stage runs on Alpine, where these tools are BusyBox. There, every option preflight
// flags must really be one BusyBox rejects, so the table never sends back a line that works; a
// newer BusyBox that learns an option fails this test until the table drops it.
func TestBusyBoxRejectsEveryOptionPreflightFlags(t *testing.T) {
	bb, err := exec.LookPath("busybox")
	if err != nil {
		t.Skip("no busybox")
	}
	if target, err := filepath.EvalSymlinks(mustLookPath(t, "sha256sum")); err != nil || filepath.Base(target) != "busybox" {
		t.Skip("sha256sum here is not BusyBox's: the check runs where the tools are BusyBox (the Docker test stage)")
	}
	dir := t.TempDir()
	for cmd, opts := range busyboxMissing {
		for opt := range opts {
			args := []string{cmd, opt}
			if cmd == "find" {
				args = []string{cmd, dir, "-maxdepth", "0", opt}
				if a, ok := findArg[opt]; ok {
					args = append(args, a)
				}
			} else {
				args = append(args, filepath.Join(dir, "missing"))
			}
			c := exec.Command(bb, args...)
			c.Dir = dir
			out, _ := c.CombinedOutput()
			s := string(out)
			rejected := strings.Contains(s, "unrecognized") || strings.Contains(s, "invalid option") ||
				cmd == "realpath" && strings.Contains(s, opt+": No such file") // it takes no options: each is a path
			if !rejected {
				t.Errorf("busybox %s accepts %s, which preflight flags: drop it from busyboxMissing\n%s", cmd, opt, s)
			}
		}
	}
}

// findArg gives the find primaries that take an argument one.
var findArg = map[string]string{"-regextype": "posix-extended", "-files0-from": "x", "-amin": "1", "-anewer": "/",
	"-cmin": "1", "-cnewer": "/", "-context": "x", "-fstype": "ext4", "-gid": "0", "-ilname": "x", "-iwholename": "x",
	"-iregex": "x", "-lname": "x", "-newermt": "2020-01-01", "-uid": "0", "-used": "1", "-xtype": "f", "-printf": "x",
	"-fprintf": "x", "-fprint0": "x", "-fprint": "x", "-fls": "x", "-samefile": "/"}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skip("no " + name)
	}
	return p
}
