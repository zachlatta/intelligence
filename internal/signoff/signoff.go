// Package signoff decides whether a V2 workflow run's sign-off step needs a human (README, Sign-off
// policy). A workflow's policy is none (never), always, or risk (the default): deterministic path
// rules and an independent classifier of the change's content both have to call the change low
// risk for it to be approved without Zach. A step's requireHumanSignoff always needs him.
//
// The change is what the run would land: its commits and uncommitted work since its merge base with
// its base branch (work the base branch gained meanwhile is not the run's), as
// the runner reads them from the run's checkout at the checkpoint it takes on entering the step
// (runner.WriteCheckpoint), never as the run's own agents describe it.
package signoff

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Policies a V2 workflow's signoff can name; "" is PolicyRisk.
const (
	PolicyNone   = "none"
	PolicyRisk   = "risk"
	PolicyAlways = "always"
)

// CheckPolicy says whether p is a policy ("" is risk).
func CheckPolicy(p string) error {
	switch p {
	case "", PolicyNone, PolicyRisk, PolicyAlways:
		return nil
	}
	return fmt.Errorf("signoff %q: want none, risk or always (or leave it empty for risk)", p)
}

// Limits on what the runner reports of a change, so a command result stays small. A change past
// them is Truncated, which needs a human.
const (
	MaxFiles      = 2000
	MaxAddedBytes = 256 << 10
)

// Diff is a run's change against its base: every file it touches and the lines it adds.
type Diff struct {
	// Head identifies the commit read separately from the working tree.
	Head  string `json:"head,omitempty"`
	Files []File `json:"files"`
	// Added is the change's added lines as `+++ b/<path>` headers each followed by its `+` lines
	// (a zero-context unified diff without its removals), at most MaxAddedBytes.
	Added string `json:"added,omitempty"`
	// Truncated says Files or Added was cut at its limit: the classifier did not see everything.
	Truncated bool `json:"truncated,omitempty"`
	// Base is the commit the change was read from: the merge base of the run's HEAD and its base
	// branch, so work already on the base branch is not counted as the run's ("" from an older
	// runner, which read it from the base branch's tip).
	Base string `json:"base,omitempty"`
	// Hold is why the runner could not tell the run's own change apart with confidence (no or
	// several merge bases, a base branch reset under the run, work both sides changed, a shallow
	// checkout): each needs a human.
	Hold []string `json:"hold,omitempty"`
	// Environment is what the change's commits do to the repository's environment file, which every
	// later run's container is set up with; nil from a runner that does not read it.
	Environment *EnvironmentChange `json:"environment,omitempty"`
}

// What a sign-off knows of a change to the environment file (EnvironmentChange.State).
const (
	EnvironmentChanged   = "changed"
	EnvironmentUnchanged = "unchanged"
	EnvironmentUnread    = "unread" // not read yet: a person's approval waits for it
	// EnvironmentUnreadable: it was read again as often as it is, and none did. A person can approve, and a
	// change of the file does not land on that approval.
	EnvironmentUnreadable = "unreadable"
	// EnvironmentUnavailable: this sign-off shows nothing of the file, and never will (nobody signs it,
	// or the run's container has a runner from before it was read). A change of the file does not land
	// on a person's approval from it.
	EnvironmentUnavailable = "unavailable"
)

// EnvironmentChange is what a change does to the repository's environment file, for a person to sign.
type EnvironmentChange struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"` // why it is not shown
	Fix    bool   `json:"fix,omitempty"`    // unread for what the commits hold: only other commits help
	Diff   string `json:"diff,omitempty"`   // unified, of a changed one
	Full   bool   `json:"full,omitempty"`   // Diff has all of the change
	// From and To name the versions of the file: a fingerprint, or "-" for no file.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// Scripts are the files its setup runs that the change touches as well.
	Scripts []string `json:"scripts,omitempty"`
}

// File is one changed path: Status is git's (A, M, D, R, C, T), OldPath a rename's or copy's
// source, Added and Deleted its line counts (0 for a binary file).
type File struct {
	Path        string `json:"path"`
	OldPath     string `json:"oldPath,omitempty"`
	Status      string `json:"status"`
	Added       int    `json:"added"`
	Deleted     int    `json:"deleted"`
	Binary      bool   `json:"binary,omitempty"`
	Uncommitted bool   `json:"uncommitted,omitempty"` // an edit on top of Head
}

// Classifier is the independent half of the risk policy: it reads the change (not the run's
// account of it) and says whether it needs a human, and why either way.
type Classifier interface {
	Classify(ctx context.Context, d *Diff) (high bool, reasons []string, err error)
}

// Decision is whether a sign-off needs a human, and why.
type Decision struct {
	Human   bool     `json:"human"`
	Reasons []string `json:"reasons"`
}

// Decide applies policy to the change d (nil when it could not be read) for a step that does or
// does not require a human. The classifier is asked only when the path rules found nothing.
func Decide(ctx context.Context, policy string, requireHuman bool, d *Diff, c Classifier) Decision {
	switch {
	case requireHuman:
		return Decision{Human: true, Reasons: []string{"requireHumanSignoff: this step always needs Zach"}}
	case policy == PolicyAlways:
		return Decision{Human: true, Reasons: []string{"signoff: always"}}
	case policy == PolicyNone:
		return Decision{Reasons: []string{"signoff: none"}}
	case d == nil:
		return Decision{Human: true, Reasons: []string{"the change could not be read, so its risk is unknown"}}
	case len(d.Hold) > 0:
		return Decision{Human: true, Reasons: append(slices.Clone(d.Hold), PathRules(d)...)}
	case len(d.Files) == 0 && !d.Truncated:
		return Decision{Reasons: []string{"no changes to land"}}
	}
	if rules := PathRules(d); len(rules) > 0 {
		return Decision{Human: true, Reasons: rules}
	}
	if why := unreadableContent(d); len(why) != 0 {
		return Decision{Human: true, Reasons: why}
	}
	reasons := []string{fmt.Sprintf("paths: none of the %d changed files is high risk", changedFiles(d))}
	high, why, err := c.Classify(ctx, d)
	if err != nil {
		return Decision{Human: true, Reasons: append(reasons, "classifier failed: "+err.Error())}
	}
	return Decision{Human: high, Reasons: append(reasons, why...)}
}

// A pathRule marks a changed path high risk, by class.
type pathRule struct {
	class string
	match func(p string, segs []string, base string) bool
}

func anySeg(segs []string, names ...string) bool {
	for _, s := range segs {
		if slices.Contains(names, s) {
			return true
		}
	}
	return false
}

func anyPrefix(base string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

// sensitiveWord matches auth, session and crypto code by a path segment or file name.
var sensitiveWord = regexp.MustCompile(`(^|[^a-z])(auth|oauth|session|crypto|jwt|password|passwd|credential|secret|login|permission|rbac|acl|tls|cert|signing)`)

var pathRules = []pathRule{
	{"migration", func(p string, segs []string, base string) bool {
		return anySeg(segs[:len(segs)-1], "migrations", "migration", "migrate", "alembic") ||
			path.Ext(base) == ".sql" || base == "schema.rb" || base == "structure.sql"
	}},
	{"auth", func(p string, _ []string, _ string) bool {
		return sensitiveWord.MatchString(strings.ToLower(p))
	}},
	{"deploy", func(p string, segs []string, base string) bool {
		return anyPrefix(base, "dockerfile", "docker-compose", "compose.y", "procfile", "fly.toml", "nixpacks", "railway.", "render.yaml",
			"vercel.json", "netlify.toml", ".env", "coolify") || strings.HasSuffix(base, ".dockerfile") ||
			path.Ext(base) == ".tf" || path.Ext(base) == ".service" ||
			anySeg(segs[:len(segs)-1], "deploy", "deployment", "deployments", "k8s", "kubernetes", "helm", "charts", "terraform", "ansible", "infra")
	}},
	{"dependency", func(_ string, segs []string, base string) bool {
		return slices.Contains([]string{"go.mod", "go.sum", "package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock",
			"pnpm-lock.yaml", "bun.lockb", "bun.lock", "pyproject.toml", "poetry.lock", "uv.lock", "pipfile", "pipfile.lock", "setup.py",
			"setup.cfg", "gemfile", "gemfile.lock", "cargo.toml", "cargo.lock", "composer.json", "composer.lock", "mix.exs", "mix.lock",
			"build.gradle", "pom.xml", "flake.nix", "flake.lock"}, base) ||
			(strings.HasPrefix(base, "requirements") && strings.HasSuffix(base, ".txt")) ||
			anySeg(segs[:len(segs)-1], "vendor", "node_modules")
	}},
	{"ci", func(_ string, segs []string, base string) bool {
		return anySeg(segs[:len(segs)-1], ".github", ".circleci", ".buildkite", ".githooks", ".husky") ||
			slices.Contains([]string{".gitlab-ci.yml", "jenkinsfile", "makefile", ".pre-commit-config.yaml", "lefthook.yml"}, base) ||
			strings.HasPrefix(base, ".golangci")
	}},
	{"agents", func(_ string, segs []string, base string) bool {
		return slices.Contains([]string{"agents.md", "claude.md", "gemini.md", ".cursorrules"}, base) ||
			anySeg(segs[:len(segs)-1], ".claude", ".cursor")
	}},
	{"visibility", func(_ string, segs []string, base string) bool {
		return slices.Contains([]string{".gitignore", ".gitattributes", ".gitmodules", ".dockerignore", "codeowners", "security.md"}, base) ||
			anyPrefix(base, ".gitleaks", "license", "copying") ||
			anySeg(segs[:len(segs)-1], "hygiene", ".intelligence")
	}},
}

var ruleWhy = map[string]string{
	"migration":  "a database migration",
	"auth":       "auth, session or crypto code",
	"deploy":     "deploy configuration",
	"dependency": "a dependency manifest",
	"ci":         "CI or build configuration",
	"agents":     "agent instructions",
	"visibility": "a file that decides what the public repository shows",
}

// PathRules lists, one per class and in rule order, why the change's paths need a human: a
// migration, auth/session/crypto code, deploy configuration, a dependency manifest, CI, agent
// instructions (AGENTS.md and the like), or a file that decides what a public repository shows.
// A rename's or copy's source path counts as well.
func PathRules(d *Diff) []string {
	hits := map[string][]string{}
	for _, f := range d.Files {
		for _, p := range []string{f.Path, f.OldPath} {
			if p == "" {
				continue
			}
			lower := strings.ToLower(strings.TrimPrefix(path.Clean("/"+p), "/"))
			segs := strings.Split(lower, "/")
			base := segs[len(segs)-1]
			for _, r := range pathRules {
				if r.match(lower, segs, base) && !slices.Contains(hits[r.class], p) {
					hits[r.class] = append(hits[r.class], p)
				}
			}
		}
	}
	var out []string
	for _, r := range pathRules {
		ps := hits[r.class]
		if len(ps) == 0 {
			continue
		}
		shown := ps
		if len(shown) > 3 {
			shown = shown[:3]
		}
		more := ""
		if len(ps) > 3 {
			more = fmt.Sprintf(" and %d more", len(ps)-3)
		}
		out = append(out, fmt.Sprintf("%s: %s touches %s%s", r.class, strings.Join(shown, ", "), ruleWhy[r.class], more))
	}
	return out
}

// ContentClassifier is the default Classifier: deterministic, and blind to the path rules. It
// calls a change high risk when it is too big to review at a glance, deletes much, touches a binary
// file, or adds a line that looks like a secret, a schema change, a program run,
// a piped install or TLS checks turned off.
type ContentClassifier struct{}

// Thresholds of ContentClassifier.
const (
	maxLowFiles   = 50
	maxLowLines   = 2000
	maxLowDeletes = 10
)

var contentRules = []struct {
	why string
	re  *regexp.Regexp
}{
	{"adds what looks like a private key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{"adds what looks like a credential", regexp.MustCompile(`\b(AKIA[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9]{30,}|sk-[A-Za-z0-9_-]{20,}|xox[abpr]-[A-Za-z0-9-]{10,})`)},
	{"adds a schema change", regexp.MustCompile(`(?i)\b(DROP|ALTER|TRUNCATE)\s+(TABLE|SCHEMA|DATABASE|ROLE|INDEX|VIEW|COLUMN)\b|\bGRANT\s+\w+.*\bTO\b`)},
	{"runs programs", regexp.MustCompile(`\bexec\.Command(Context)?\(|"os/exec"|\bsubprocess\.|\bchild_process\b|\beval\(|\bos\.system\(`)},
	{"pipes a download into a shell", regexp.MustCompile(`(?i)\b(curl|wget)\b[^|\n]*\|\s*(sudo\s+)?(ba|z)?sh\b`)},
	{"turns off TLS verification", regexp.MustCompile(`InsecureSkipVerify:\s*true|verify\s*=\s*False|NODE_TLS_REJECT_UNAUTHORIZED`)},
	{"removes files recursively from the root", regexp.MustCompile(`\brm\s+-[a-z]*r[a-z]*f?\s+/(\s|$)`)},
}

// changedFiles counts d's paths: one with a committed and an uncommitted version is one file.
func changedFiles(d *Diff) int {
	paths := map[string]bool{}
	for _, f := range d.Files {
		paths[f.Path] = true
	}
	return len(paths)
}

// unreadableContent says why no classifier can judge d by its added lines.
func unreadableContent(d *Diff) []string {
	var why []string
	if d.Truncated {
		why = append(why, "content: the change is too large to read whole")
	}
	for _, f := range d.Files {
		if reason := "content: touches a binary file, " + f.Path; f.Binary && !slices.Contains(why, reason) {
			why = append(why, reason)
		}
	}
	return why
}

// Classify implements Classifier.
func (ContentClassifier) Classify(_ context.Context, d *Diff) (bool, []string, error) {
	why := unreadableContent(d)
	lines, deletes := 0, 0
	for _, f := range d.Files {
		lines += f.Added + f.Deleted
		if f.Status == "D" {
			deletes++
		}
	}
	if n := changedFiles(d); n > maxLowFiles {
		why = append(why, fmt.Sprintf("content: changes %d files (more than %d)", n, maxLowFiles))
	}
	if lines > maxLowLines {
		why = append(why, fmt.Sprintf("content: a large change, %d lines (more than %d)", lines, maxLowLines))
	}
	if deletes > maxLowDeletes {
		why = append(why, fmt.Sprintf("content: deletes %d files (more than %d)", deletes, maxLowDeletes))
	}
	file := ""
	seen := map[string]bool{}
	for line := range strings.SplitSeq(d.Added, "\n") {
		if name, ok := strings.CutPrefix(line, "+++ "); ok {
			file = strings.TrimPrefix(name, "b/")
			continue
		}
		added, ok := strings.CutPrefix(line, "+")
		if !ok {
			continue
		}
		for _, r := range contentRules {
			if !seen[r.why+file] && r.re.MatchString(added) {
				seen[r.why+file] = true
				why = append(why, fmt.Sprintf("content: %s %s", file, r.why))
			}
		}
	}
	if len(why) > 0 {
		return true, why, nil
	}
	return false, []string{fmt.Sprintf("content: %d changed lines in %d files, nothing risky added", lines, len(d.Files))}, nil
}
