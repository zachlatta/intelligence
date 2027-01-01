// Package preflight runs the mechanical checks that otherwise send a branch back at a review gate,
// in seconds, on the branch's outgoing commits (base..HEAD) and its working tree:
//
//   - private: no private address, home path, credential, listed private string (such as a host's
//     name) or agent output in any outgoing commit, commit message or uncommitted file. A string
//     a commit adds is published with the push even if a later commit removes it.
//   - whats-new: a change to the web interface's pages, styles, images or scripts adds a What's New
//     entry, or a commit says it needs none (a What's-New: none trailer); each note with a file of
//     its own (internal/whatsnew/entries/<id>.json) is well formed; a new entry's demo is in
//     internal/whatsnew/media and under 1.5 MiB.
//   - migrations: a new migration is well named and orders after every migration on the base,
//     which production has applied already; no migration on the base is renamed or deleted; and
//     the version before it can serve while it runs, or it says that the deploy must restart; and
//     one that makes or drops a table, a view, a column, a function or a trigger says so.
//   - bundle: when the browser scripts' sources change, internal/web/dist matches a fresh build.
//   - busybox: the lines the branch adds to shell scripts a Go test runs use no GNU-only option
//     that BusyBox, which the Dockerfile's test stage runs the tests with, rejects.
//
// `make preflight` runs it; the commit hooks in .githooks run the private check on what is being
// committed, so a private string never enters history.
package preflight

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/hygiene"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/whatsnew/notes"
)

// Checks and their outcomes.
const (
	CheckPrivate    = "private"
	CheckWhatsNew   = "whats-new"
	CheckMigrations = "migrations"
	CheckBundle     = "bundle"
	CheckBusyBox    = "busybox"
	CheckBase       = "base" // how fresh the base preflight compares with is

	OK   = "ok"
	Fail = "fail"
	Skip = "skip"
	Warn = "warn" // something to know that is no problem to fix: preflight still passes

	HookPreCommit = "pre-commit"
	HookCommitMsg = "commit-msg"
)

// Options say what to check.
type Options struct {
	Root    string   // the repository's top level
	Base    string   // what the branch is pushed onto; default origin/main
	Private []string // a person's own strings that must not be published, matched as whole words, any case
	// Hosts, Repos, IDs and Secrets are the account's own, from the host client (LoadPrivate): host
	// names, private repositories (owner/name), recent runs, proposals and sessions ("<kind> <id>")
	// and its secret catalog's names (never a value).
	Hosts   []string
	Repos   []string
	IDs     []string
	Secrets []string
	// NoHygiene checks only the strings above and production timestamps, not internal/hygiene's
	// rules: the host's commit hooks in another public repository, which does not follow them.
	NoHygiene bool
	Bun       string // bun's path for the bundle check: "" uses make preflight-bundle, "-" has none
	// NoFetch compares with the local base ref as it is. By default Run first fetches the base
	// (origin/main from origin's main), since a migration only goes out of order against one that
	// landed after the branch last fetched.
	NoFetch bool
	// AtGate is a review gate of a run that has yet to land. A migration that main overtook only warns there: the land gives
	// it a later name, which its approval covers, and checks the result, where the same is an error.
	AtGate bool
	Now    func() time.Time
}

// A Problem is one thing to fix: where it is, what is wrong and how to fix it.
type Problem struct {
	Check  string
	Where  string // file:line, a file, or "commit message:line"
	Commit string // the outgoing commit it is in, or "" for the working tree
	Reason string
	Fix    string
}

// A Result is one check's outcome.
type Result struct {
	Check    string
	Status   string
	Note     string // why it was skipped, or what it covered
	Problems []Problem
}

func (o *Options) defaults() {
	if o.Base == "" {
		o.Base = "origin/main"
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// Run runs every check on base..HEAD and the working tree.
func Run(ctx context.Context, o Options) ([]Result, error) {
	o.defaults()
	g := gitRunner{ctx: ctx, root: o.Root}
	base := fetchBase(ctx, g, o)
	if _, err := g.run("rev-parse", "--verify", "-q", o.Base+"^{commit}"); err != nil {
		return nil, fmt.Errorf("no %s to compare against: run `git fetch origin main` (or pass -base)", o.Base)
	}
	mergeBase, err := g.run("merge-base", o.Base, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("git merge-base %s HEAD: %w", o.Base, err)
	}
	mergeBase = strings.TrimSpace(mergeBase)
	changed, err := g.changedPaths(mergeBase)
	if err != nil {
		return nil, err
	}
	messages, err := g.messages(o.Base)
	if err != nil {
		return nil, err
	}
	private, err := checkPrivate(g, o, mergeBase, messages)
	if err != nil {
		return nil, err
	}
	whatsNew, err := checkWhatsNew(g, o, mergeBase, changed, messages)
	if err != nil {
		return nil, err
	}
	migrations, err := checkMigrations(g, o, mergeBase)
	if err != nil {
		return nil, err
	}
	busybox, err := checkBusyBox(g, o, mergeBase, changed)
	if err != nil {
		return nil, err
	}
	bundle, err := checkBundle(ctx, g, o, changed)
	if err != nil {
		return nil, err
	}
	return []Result{base, private, whatsNew, migrations, bundle, busybox}, nil
}

// fetchTimeout bounds the base's fetch: preflight runs in seconds, offline too.
const fetchTimeout = 15 * time.Second

// fetchBase brings o.Base (remote/branch) up to date from its remote, and says how that went: a
// base that could not be fetched is compared with as it is, with its age, so a stale one shows.
func fetchBase(ctx context.Context, g gitRunner, o Options) Result {
	res := Result{Check: CheckBase, Status: OK}
	if o.NoFetch {
		res.Status, res.Note = Skip, "not fetched (-fetch=false): comparing with the local "+o.Base+refAge(g, o)
		return res
	}
	remote, branch, ok := strings.Cut(o.Base, "/")
	if !ok || branch == "" {
		res.Status, res.Note = Skip, o.Base+" is not a remote branch: not fetched"
		return res
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", g.root, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", remote,
		"+refs/heads/"+branch+":refs/remotes/"+o.Base)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		why := strings.TrimSpace(string(out))
		if ctx.Err() != nil {
			why = fmt.Sprintf("no answer within %s", fetchTimeout)
		}
		if i := strings.IndexByte(why, '\n'); i >= 0 {
			why = why[:i]
		}
		if why == "" {
			why = err.Error()
		}
		res.Status = Warn
		res.Note = fmt.Sprintf("could not fetch %s from %s (%s): comparing with the local %s%s; "+
			"a migration that landed since then is not checked", branch, remote, why, o.Base, refAge(g, o))
		return res
	}
	res.Note = "fetched " + o.Base
	return res
}

// refAge says when the local base ref last changed (its reflog), as ", updated 3h ago".
func refAge(g gitRunner, o Options) string {
	var at time.Time
	out, err := g.run("log", "-g", "-1", "--format=%ct", "refs/remotes/"+o.Base, "--")
	if secs, perr := strconv.ParseInt(strings.TrimSpace(out), 10, 64); err == nil && perr == nil {
		at = time.Unix(secs, 0)
	} else if common, err := g.run("rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
		// no reflog (a clone writes none): the ref file's time, the last fetch's, or packed refs'
		dir := strings.TrimSpace(common)
		for _, f := range []string{filepath.Join("refs", "remotes", filepath.FromSlash(o.Base)), "FETCH_HEAD", "packed-refs"} {
			if info, err := os.Stat(filepath.Join(dir, f)); err == nil {
				at = info.ModTime()
				break
			}
		}
	}
	if at.IsZero() {
		return ", which has no record of when it was last fetched"
	}
	age := o.Now().Sub(at)
	switch {
	case age < time.Minute:
		return ", updated under a minute ago"
	case age < time.Hour:
		return fmt.Sprintf(", updated %dm ago", int(age.Minutes()))
	case age < 48*time.Hour:
		return fmt.Sprintf(", updated %dh ago", int(age.Hours()))
	default:
		return fmt.Sprintf(", updated %d days ago", int(age.Hours()/24))
	}
}

// Hook runs the private check on what a commit is about to record: the staged changes
// (HookPreCommit) or the message in msgFile (HookCommitMsg).
func Hook(ctx context.Context, o Options, kind, msgFile string) ([]Result, error) {
	o.defaults()
	g := gitRunner{ctx: ctx, root: o.Root}
	res := Result{Check: CheckPrivate}
	switch kind {
	case HookPreCommit:
		patch, err := g.run(append([]string{"diff", "--cached"}, patchFlags...)...)
		if err != nil {
			return nil, err
		}
		lines := parsePatch(patch)
		if _, err := g.run("rev-parse", "--verify", "-q", "MERGE_HEAD"); err == nil {
			// Concluding a merge stages the other side's lines too; only the lines that neither
			// side has are this commit's own.
			theirs, err := g.run(append([]string{"diff", "--cached", "MERGE_HEAD"}, patchFlags...)...)
			if err != nil {
				return nil, err
			}
			alsoNew := map[string]bool{}
			for _, l := range parsePatch(theirs) {
				alsoNew[l.path+"\x00"+l.text] = true
			}
			var own []addedLine
			for _, l := range lines {
				if alsoNew[l.path+"\x00"+l.text] {
					own = append(own, l)
				}
			}
			lines = own
		}
		res.Problems = append(res.Problems, scanLines(lines, o.scanner(g, headTree(g)), "hook")...)
		if o.NoHygiene {
			break
		}
		names, err := g.run("diff", "--cached", "--name-only", "--diff-filter=A", "--no-renames", "-z")
		if err != nil {
			return nil, err
		}
		res.Problems = append(res.Problems, outputProblems(splitZ(names), "", "hook")...)
	case HookCommitMsg:
		b, err := os.ReadFile(msgFile)
		if err != nil {
			return nil, err
		}
		res.Problems = scanMessage("", commitMessage(string(b)), o.scanner(g, headTree(g)), "hook")
	default:
		return nil, fmt.Errorf("unknown hook %q: want %s or %s", kind, HookPreCommit, HookCommitMsg)
	}
	return []Result{finish(res)}, nil
}

// headTree is what the repository has published so far as a hook sees it: HEAD, or "" before the
// first commit.
func headTree(g gitRunner) string {
	if _, err := g.run("rev-parse", "--verify", "-q", "HEAD"); err != nil {
		return ""
	}
	return "HEAD"
}

func finish(r Result) Result {
	if r.Status == "" {
		r.Status = OK
		if len(r.Problems) > 0 {
			r.Status = Fail
		}
	}
	return r
}

// Write prints each check's outcome, every problem with its file, reason and fix, and reports
// whether any check failed.
func Write(w io.Writer, results []Result) (failed bool) {
	problems := 0
	for _, r := range results {
		switch r.Status {
		case Fail:
			failed = true
			problems += len(r.Problems)
			fmt.Fprintf(w, "FAIL %s: %d problem%s\n", r.Check, len(r.Problems), plural(len(r.Problems)))
			for _, p := range r.Problems {
				where := p.Where
				if p.Commit != "" {
					where += " (commit " + p.Commit + ")"
				}
				fmt.Fprintf(w, "  %s: %s\n    fix: %s\n", where, p.Reason, p.Fix)
			}
		case Skip:
			fmt.Fprintf(w, "skip %s: %s\n", r.Check, r.Note)
		case Warn:
			fmt.Fprintf(w, "WARN %s: %s\n", r.Check, r.Note)
		default:
			if r.Note != "" {
				fmt.Fprintf(w, "ok   %s: %s\n", r.Check, r.Note)
			} else {
				fmt.Fprintf(w, "ok   %s\n", r.Check)
			}
		}
	}
	if failed {
		fmt.Fprintf(w, "preflight failed: %d problem%s. Fix each one, then run make preflight again.\n", problems, plural(problems))
	}
	return failed
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// The private check.

func checkPrivate(g gitRunner, o Options, mergeBase string, messages []message) (Result, error) {
	res := Result{Check: CheckPrivate}
	sc := o.scanner(g, mergeBase)
	// Every outgoing commit's own lines: a merge's combined diff keeps only lines neither parent had.
	patch, err := g.run(append([]string{"log", "--diff-merges=dense-combined", "--format=\x01%h"}, append(patchFlags, o.Base+"..HEAD")...)...)
	if err != nil {
		return res, err
	}
	res.Problems = append(res.Problems, scanLines(parsePatch(patch), sc, mergeBase)...)
	for _, m := range messages {
		res.Problems = append(res.Problems, scanMessage(m.commit, m.body, sc, mergeBase)...)
	}
	if _, err := g.run("rev-parse", "--verify", "-q", "HEAD"); err == nil {
		wt, err := g.run(append([]string{"diff", "HEAD"}, patchFlags...)...)
		if err != nil {
			return res, err
		}
		res.Problems = append(res.Problems, scanLines(parsePatch(wt), sc, mergeBase)...)
	}
	untracked, err := g.untracked()
	if err != nil {
		return res, err
	}
	for _, p := range untracked {
		data, err := os.ReadFile(filepath.Join(o.Root, filepath.FromSlash(p)))
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			continue // gone since listed, a directory link, or binary
		}
		var lines []addedLine
		for i, text := range strings.Split(string(data), "\n") {
			lines = append(lines, addedLine{path: p, line: i + 1, text: text})
		}
		res.Problems = append(res.Problems, scanLines(lines, sc, mergeBase)...)
	}
	outgoing, err := hygiene.OutgoingOutput(o.Root, o.Base)
	if err != nil {
		return res, err
	}
	res.Problems = append(res.Problems, outputProblems(outgoing, "an outgoing commit", mergeBase)...)
	staged, err := g.run("diff", "HEAD", "--name-only", "--diff-filter=A", "--no-renames", "-z")
	if err != nil {
		return res, err
	}
	res.Problems = append(res.Problems, outputProblems(splitZ(staged), "", mergeBase)...)
	res.Note = "outgoing commits, their messages and the working tree"
	return finish(res), nil
}

// ruleFix says how to fix each hygiene rule's finding.
var ruleFix = map[string]string{
	"private-ip":     "use a documentation address (192.0.2.0/24, 198.51.100.0/24 or 203.0.113.0/24) or 127.0.0.1",
	"tailnet-name":   "use a placeholder host such as host-a",
	"home-path":      "use /home/someone, ~ or a path relative to the repository",
	"email":          "use someone@example.com",
	"private-key":    "remove the key, and rotate it if it was ever real",
	"token":          "remove the credential, and rotate it if it was ever real",
	"private-string": "replace it with a synthetic name such as host-a",
	"private-host":   `write "a host" (or a placeholder such as host-a)`,
	"private-repo":   `write "a private repo"`,
	"secret-name":    `write "a secret" (or a placeholder such as example/API_KEY)`,
	"run-id":         `write "a run"`,
	"proposal-id":    `write "a proposal"`,
	"session-id":     `write "a session"`,
	"production-time": `say what happened without when it happened ("recently", "in production"), ` +
		"or use a made-up time such as 2024-01-02T03:04:05Z in a test",
}

// ruleFixFor says how to fix a finding of rule.
func ruleFixFor(rule string) string {
	if f, ok := ruleFix[rule]; ok {
		return f
	}
	if kind, ok := strings.CutSuffix(rule, "-id"); ok {
		return fmt.Sprintf("write %q", "a "+kind) // an id of a kind with no entry above
	}
	return "remove it"
}

// where says how to get rid of a problem in a commit, the working tree or (base "hook") the commit
// being made.
func locationFix(commit, base string) string {
	switch {
	case base == "hook":
		return " before committing."
	case commit == "":
		return " in the working tree before committing it."
	default:
		return fmt.Sprintf(", then rewrite commit %s, which added it: the push publishes it even if a later commit removes it "+
			"(for example `git reset --soft %s`, fix, and commit again).", commit, short(base))
	}
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func scanLines(lines []addedLine, sc scanner, base string) []Problem {
	var out []Problem
	for _, l := range lines {
		for _, f := range sc.scan(l.text, comment(l.path, l.text)) {
			out = append(out, Problem{Check: CheckPrivate, Where: fmt.Sprintf("%s:%d", l.path, l.line), Commit: l.commit,
				Reason: f.reason, Fix: ruleFixFor(f.rule) + locationFix(l.commit, base)})
		}
	}
	return out
}

func scanMessage(commit, body string, sc scanner, base string) []Problem {
	var out []Problem
	for i, text := range strings.Split(body, "\n") {
		if i == 0 {
			text = ownWords(text)
		}
		for _, f := range sc.scan(text, true) {
			fix := ruleFixFor(f.rule) + " in the commit message before committing."
			if base != "hook" {
				fix = ruleFixFor(f.rule) + fmt.Sprintf(", and reword the message of commit %s (`git commit --amend` for the last commit; "+
					"otherwise rewrite the branch, for example `git reset --soft %s` and commit again).", commit, short(base))
			}
			out = append(out, Problem{Check: CheckPrivate, Where: fmt.Sprintf("commit message:%d", i+1), Commit: commit,
				Reason: f.reason, Fix: fix})
		}
	}
	return out
}

func outputProblems(paths []string, what, base string) []Problem {
	var out []Problem
	for _, p := range paths {
		if !hygiene.IsOutput(p) {
			continue
		}
		fix := "keep it in .factory-scratch/ (git-ignored) and deliver it privately: " +
			"`git rm --cached " + p + "`"
		switch {
		case base == "hook":
			fix += " before committing."
		case what != "":
			fix += ", then rewrite the commit that added it: the push publishes it even if a later commit deletes it."
		default:
			fix += " before committing."
		}
		reason := "agent output or data file in a public repository"
		if what != "" {
			reason += ", added by " + what
		}
		out = append(out, Problem{Check: CheckPrivate, Where: p, Reason: reason, Fix: fix})
	}
	return out
}

type finding struct{ rule, reason string }

// scan finds what text must not publish; prose (a message or comment) is checked for production
// timestamps too.
func (sc scanner) scan(text string, prose bool) []finding {
	var out []finding
	if sc.hygiene {
		for _, f := range hygiene.Scan("", []byte(text)) {
			if f.Rule == "email" && noReply(f.Match) {
				continue // no one's address: Co-Authored-By trailers use them
			}
			match := f.Match
			if f.Rule == "token" || f.Rule == "private-key" {
				match = redact(match)
			}
			out = append(out, finding{f.Rule, fmt.Sprintf("%s %q", f.Rule, match)})
		}
	}
	out = append(out, wordFindings(text, "private-string", "private-string", sc.private)...)
	out = append(out, wordFindings(text, "private-host", "host", sc.hosts)...)
	out = append(out, sc.stemFindings(text)...)
	out = append(out, wordFindings(text, "private-repo", "private repository", sc.repos)...)
	out = append(out, sc.refFindings(text)...)
	out = append(out, wordFindings(text, "secret-name", "secret name", sc.secrets)...)
	out = append(out, sc.idFindings(text)...)
	if prose {
		out = append(out, sc.timeFindings(text)...)
	}
	return out
}

func noReply(email string) bool {
	local, _, _ := strings.Cut(strings.ToLower(email), "@")
	return local == "noreply" || local == "no-reply"
}

func wordByte(b byte) bool {
	return b == '-' || b == '_' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

// redact keeps a credential's kind (its first characters) and hides the rest.
func redact(s string) string {
	if len(s) <= 6 {
		return "…"
	}
	return s[:6] + "…"
}

// commitMessage drops what git strips from a message: comment lines and everything after the
// scissors line of a verbose commit.
func commitMessage(s string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, "# ------------------------ >8 ------------------------") {
			break
		}
		if strings.HasPrefix(l, "#") {
			keep = append(keep, "") // keep line numbers
			continue
		}
		keep = append(keep, l)
	}
	return strings.Join(keep, "\n")
}

// The What's New check.

const (
	whatsNewDir = "internal/whatsnew"
	entriesPath = whatsNewDir + "/" + notes.ListFile // legacy list, frozen: new notes belong in notesDir
	notesDir    = whatsNewDir + "/" + notes.Dir      // a file for each entry: the form for a new one
	mediaDir    = whatsNewDir + "/media"
	maxMedia    = 1536 << 10 // internal/whatsnew's limit on a demo: every one is built into the binary
)

var noEntryTrailer = regexp.MustCompile(`(?im)^\s*what['’]?s[- ]new:\s*none\b`)

// visible reports whether p is part of what people see in the web interface: a page template,
// style sheet, browser script, image or icon, or the web app manifest. Go handlers are not: most
// of internal/web's Go is JSON routes, and a page's visible change shows in its template. Tests,
// fixtures, type declarations and the built bundles (derived from internal/web/ts) are not either.
func visible(p string) bool {
	rest, ok := strings.CutPrefix(p, "internal/web/")
	if !ok {
		return false
	}
	for _, dir := range []string{"dist/", "testdata/", "types/", "ts/testutil/"} {
		if strings.HasPrefix(rest, dir) {
			return false
		}
	}
	if strings.HasSuffix(p, ".test.ts") || strings.HasSuffix(p, ".test.tsx") || strings.HasSuffix(p, ".d.ts") {
		return false
	}
	switch path.Ext(p) {
	case ".html", ".css", ".js", ".ts", ".tsx", ".webmanifest", ".png", ".svg", ".ico", ".gif", ".jpg", ".webp":
		return true
	}
	return false
}

// whatsNewEntry is the part of an entry in entriesPath the check reads.
type whatsNewEntry struct {
	ID    string `json:"id"`
	Media string `json:"media"`
}

// shotFix says how to make a real demo: reviewers send back mock-ups.
const shotFix = "capture a real one from a local instance with throwaway data: " +
	"`make whatsnew-shot PAGE=/the/page OUT=" + mediaDir + "/<id>.png` (AGENTS.md's What's New section), never a mock-up"

func checkWhatsNew(g gitRunner, o Options, mergeBase string, changed []string, messages []message) (Result, error) {
	res := Result{Check: CheckWhatsNew}
	if slices.Contains(changed, entriesPath) {
		res.Problems = append(res.Problems, Problem{
			Check:  CheckWhatsNew,
			Where:  entriesPath,
			Reason: "legacy " + entriesPath + " is frozen; do not add, edit or remove entries there",
			Fix:    "restore " + entriesPath + " (`git checkout " + o.Base + " -- " + entriesPath + "`) and put new release notes in " + notesDir + "/<id>.json instead.",
		})
		return finish(res), nil
	}
	before, err := entriesAt(g, mergeBase)
	if err != nil {
		return res, err
	}
	b, err := os.ReadFile(filepath.Join(o.Root, filepath.FromSlash(entriesPath)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	entries, err := parseEntries(b)
	if err != nil {
		res.Problems = append(res.Problems, Problem{Check: CheckWhatsNew, Where: entriesPath, Reason: "not a JSON list of entries: " + err.Error(),
			Fix: "fix the JSON; What's New in docs/architecture.md has the format."})
		return finish(res), nil
	}
	now := map[string]bool{}
	var added []string
	for _, e := range entries {
		now[e.ID] = true
	}
	files, bad, err := notes.ReadDir(os.DirFS(filepath.Join(o.Root, filepath.FromSlash(whatsNewDir))), now)
	if err != nil {
		return res, err
	}
	for _, p := range bad {
		res.Problems = append(res.Problems, Problem{Check: CheckWhatsNew, Where: whatsNewDir + "/" + p.File, Reason: p.Reason,
			Fix: "fix the file; " + notesDir + "/README.md has the format."})
	}
	for _, e := range files {
		now[e.ID] = true
		file := notesDir + "/" + e.ID + ".json"
		if !before[e.ID] {
			added = append(added, e.ID)
		}
		if !before[e.ID] || slices.Contains(changed, file) {
			res.Problems = append(res.Problems, demoProblems(o, file, e.Media)...)
		}
	}
	if len(res.Problems) > 0 {
		return finish(res), nil
	}
	res = entryFor(changed, added, messages)
	var gone []string
	for id := range before {
		if !now[id] {
			gone = append(gone, id)
		}
	}
	if len(gone) > 0 && res.Status != Fail {
		sort.Strings(gone)
		res.Status = Warn
		res.Note += "; removes entry " + strings.Join(gone, ", ") + ", and at the next deploy the record of who had seen it: " +
			"put it back unless its feature is gone"
	}
	return res, nil
}

// entriesAt is the ids of the entries, in either form, at rev.
func entriesAt(g gitRunner, rev string) (map[string]bool, error) {
	ids := map[string]bool{}
	if list, err := g.run("show", rev+":"+entriesPath); err == nil {
		entries, err := parseEntries([]byte(list))
		if err != nil {
			return nil, fmt.Errorf("%s at %s: %w", entriesPath, short(rev), err)
		}
		for _, e := range entries {
			ids[e.ID] = true
		}
	}
	listing, err := g.run("ls-tree", "--name-only", "-z", rev, notesDir+"/")
	if err != nil {
		return nil, err
	}
	for _, p := range splitZ(listing) {
		if id, ok := strings.CutSuffix(path.Base(p), ".json"); ok {
			ids[id] = true // a note's file is named after its id
		}
	}
	return ids, nil
}

// entryFor checks that a change people can see comes with a new entry, or a commit that says it
// needs none.
func entryFor(changed, added []string, messages []message) Result {
	res := Result{Check: CheckWhatsNew}
	var shown []string
	for _, p := range changed {
		if visible(p) {
			shown = append(shown, p)
		}
	}
	if len(added) > 0 {
		res.Note = "adds entry " + strings.Join(added, ", ")
		return finish(res)
	}
	if len(shown) == 0 {
		res.Status, res.Note = Skip, "no page, style, image or browser script changed"
		return res
	}
	for _, m := range messages {
		if noEntryTrailer.MatchString(m.body) {
			res.Status, res.Note = OK, "commit "+m.commit+" says it needs no entry (What's-New: none)"
			return res
		}
	}
	where := strings.Join(shown, ", ")
	if len(shown) > 3 {
		where = strings.Join(shown[:3], ", ") + fmt.Sprintf(" and %d more", len(shown)-3)
	}
	res.Problems = append(res.Problems, Problem{Check: CheckWhatsNew, Where: where,
		Reason: "the web interface changed, but there is no new What's New entry",
		Fix: "if people can see the change (a new page, tab, button or visible behaviour), add it as a file of its own, " + notesDir +
			"/<id>.json, with a demo in " + mediaDir + "/ (" + notesDir + "/README.md has the format; " + shotFix + "); if it is a fix, refactor or internal change, " +
			"add a `What's-New: none (<why>)` line to a commit message."})
	return finish(res)
}

// demoProblems checks that the demo (media) of the entry at where is there and small enough, as
// internal/whatsnew's tests do, so a missing demo is found in seconds rather than by the suite or
// at review.
func demoProblems(o Options, where, media string) []Problem {
	if strings.TrimSpace(media) == "" {
		return []Problem{{Check: CheckWhatsNew, Where: where, Reason: "the new entry has no demo (media)",
			Fix: "add a GIF of the feature in use, or a screenshot of where it shows, to " + mediaDir + "/ and name it in media; " + shotFix + "."}}
	}
	p := mediaDir + "/" + media
	info, err := os.Stat(filepath.Join(o.Root, filepath.FromSlash(p)))
	switch {
	case err != nil:
		return []Problem{{Check: CheckWhatsNew, Where: where, Reason: "its demo " + media + " is not in " + mediaDir,
			Fix: "add the file (and `git add` it); " + shotFix + "."}}
	case info.Size() > maxMedia:
		return []Problem{{Check: CheckWhatsNew, Where: where,
			Reason: fmt.Sprintf("its demo %s is %d bytes, over 1.5 MiB", media, info.Size()),
			Fix:    "make it smaller: about 800 pixels wide, fewer frames (3 a second) and colours (64)."}}
	}
	return nil
}

func parseEntries(b []byte) ([]whatsNewEntry, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	var entries []whatsNewEntry
	if err := json.Unmarshal(b, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// The migrations check.

const migrationsDir = "internal/db/migrations"

// migrationName is a new migration's name (internal/db's timestampName): legacy four-digit names
// are closed.
var migrationName = regexp.MustCompile(`^([0-9]{8}T[0-9]{4})_([a-z0-9]+(?:_[a-z0-9]+)*)\.sql$`)

// checkOverlap refuses a migration that the version before it cannot live with while a deploy has both
// running, unless its file says how to deploy it (db.DeployMark). It judges only the ones the branch
// adds, each with those before it: one may change what another of the branch made.
func checkOverlap(o Options, added []string, res *Result) error {
	var before []string
	for _, name := range added {
		b, err := os.ReadFile(filepath.Join(o.Root, filepath.FromSlash(migrationsDir), name))
		if err != nil {
			return err
		}
		sql := string(b)
		why := runner.OverlapProblems(sql, before...)
		before = append(before, sql)
		if mode, _ := db.DeployMark(sql); mode != "" || why == "" {
			continue
		}
		res.Problems = append(res.Problems, Problem{Check: CheckMigrations, Where: migrationsDir + "/" + name,
			Reason: "the version before it still serves while a deploy migrates, and may not live with this: " + why,
			Fix: "only add, and do slow work outside the migration; what goes away goes in a later change, once nothing uses it. " +
				"If it must be so, add the line `-- deploy: restart (<why>)`: the server then stops answering while that deploy migrates. " +
				"If this check is wrong about it, add `-- deploy: overlap (<why the old version is safe>)`."})
	}
	return nil
}

// checkGrowth refuses a migration that makes or drops a table, a view, a column, a function or a trigger and does
// not say how the schema grows (db.SchemaGrowth): once it landed, the sum would be wrong for everybody. Whether
// its numbers are right takes a database, and the test counts. landed are the base's migrations.
func checkGrowth(o Options, landed, added []string, res *Result) error {
	var before []string
	for i, name := range slices.Concat(landed, added) {
		b, err := os.ReadFile(filepath.Join(o.Root, filepath.FromSlash(migrationsDir), name))
		if err != nil {
			return err
		}
		sql := string(b)
		if i >= len(landed) {
			reason := ""
			if _, said, err := db.SchemaGrowth(sql); err != nil {
				reason = "its schema-growth line cannot be read: " + err.Error()
			} else if what := runner.SchemaChange(sql, before...); what != "" && !said {
				reason = "it changes what the schema holds (" + what + ") and does not say by how much"
			}
			if reason != "" {
				res.Problems = append(res.Problems, Problem{Check: CheckMigrations, Where: migrationsDir + "/" + name, Reason: reason,
					Fix: "add one line with what it changes, like `-- schema-growth: tables +1, columns +9, views -2 (<why nothing that exists fits>)`, of " +
						strings.Join(db.GrowthKinds[:], ", ") + ". `-- schema-growth: none` says that in the end it changes none, as when it drops a view and makes it again. " +
						"`scripts/with-test-postgres --package go test -run '^TestSchemaGrowth$' ./internal/db` counts, and prints the line. " + db.InsteadOfATable})
			}
		}
		before = append(before, sql)
	}
	return nil
}

// checkMigrations compares the working tree's migrations with base's, which production has
// applied, and with mergeBase's, the ones the branch started from (and so may not rename or delete).
func checkMigrations(g gitRunner, o Options, mergeBase string) (Result, error) {
	res := Result{Check: CheckMigrations}
	names := func(rev string) (map[string]bool, string, error) {
		listing, err := g.run("ls-tree", "--name-only", "-z", rev, migrationsDir+"/")
		if err != nil {
			return nil, "", err
		}
		set, newest := map[string]bool{}, ""
		for _, p := range splitZ(listing) {
			name := path.Base(p)
			set[name] = true
			newest = max(newest, name)
		}
		return set, newest, nil
	}
	onBase, newest, err := names(o.Base)
	if err != nil {
		return res, err
	}
	started, _, err := names(mergeBase)
	if err != nil {
		return res, err
	}
	entries, err := os.ReadDir(filepath.Join(o.Root, filepath.FromSlash(migrationsDir)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	here := map[string]bool{}
	var landed, added []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue // Go embed leaves these out: never applied
		}
		here[name] = true
		if onBase[name] {
			landed = append(landed, name)
		} else {
			added = append(added, name)
		}
	}
	sort.Strings(added)
	stamp := o.Now().UTC().Format("20060102T1504")
	var late []string // overtaken by main's newest, at a gate
	for _, name := range added {
		p := migrationsDir + "/" + name
		m := migrationName.FindStringSubmatch(name)
		if m == nil {
			res.Problems = append(res.Problems, Problem{Check: CheckMigrations, Where: p,
				Reason: "bad name: a new migration is YYYYMMDDTHHMM_lower_snake_description.sql (UTC); four-digit numbers are closed, and nothing else belongs in " + migrationsDir,
				Fix:    fmt.Sprintf("rename it to %s_<description>.sql (`date -u +%%Y%%m%%dT%%H%%M`), or move a file that is not a migration elsewhere.", stamp)})
			continue
		}
		if at, err := time.Parse("20060102T1504", m[1]); err != nil || at.Year() < 2026 {
			res.Problems = append(res.Problems, Problem{Check: CheckMigrations, Where: p,
				Reason: "bad name: its timestamp is not a UTC time from 2026 on",
				Fix:    fmt.Sprintf("git mv %s %s/%s_%s.sql", p, migrationsDir, stamp, m[2])})
			continue
		}
		if name < newest && o.AtGate {
			late = append(late, name)
		} else if name < newest {
			res.Problems = append(res.Problems, Problem{Check: CheckMigrations, Where: p,
				Reason: fmt.Sprintf("orders before %s, which is on %s and applied in production already, so it would run out of order", newest, o.Base),
				Fix:    fmt.Sprintf("it has not landed, so rename it to the current UTC time: git mv %s %s/%s_%s.sql", p, migrationsDir, stamp, m[2])})
		}
	}
	if len(res.Problems) == 0 {
		if err := checkOverlap(o, added, &res); err != nil {
			return res, err
		}
		if err := checkGrowth(o, landed, added, &res); err != nil {
			return res, err
		}
	}
	var gone []string
	for name := range started {
		if onBase[name] && !here[name] && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_") {
			gone = append(gone, name)
		}
	}
	sort.Strings(gone)
	for _, name := range gone {
		p := migrationsDir + "/" + name
		res.Problems = append(res.Problems, Problem{Check: CheckMigrations, Where: p,
			Reason: "renamed or deleted, but it is on " + o.Base + ": production records a migration by its name",
			Fix:    fmt.Sprintf("restore it: git checkout %s -- %s (put a change in a new migration instead)", o.Base, p)})
	}
	if len(added) == 0 && len(gone) == 0 {
		res.Note = "no migration added"
	}
	if len(late) > 0 && len(res.Problems) == 0 {
		res.Status = Warn
		res.Note = fmt.Sprintf("%s order%s before %s, which is on %s: nothing to do now, the land gives a later time and checks the result",
			strings.Join(late, ", "), map[bool]string{true: "s"}[len(late) == 1], newest, o.Base)
	}
	return finish(res), nil
}

// The bundle check.

const (
	distDir       = "internal/web/dist"
	distGitignore = distDir + "/.gitignore"
)

// bundleInput reports whether p affects the generated browser bundles.
func bundleInput(p string) bool {
	return strings.HasPrefix(p, "internal/web/ts/") ||
		p == "scripts/build-web.mjs" || p == ".bun-version" || p == "package.json" || p == "bun.lock"
}

var bundleProblem = regexp.MustCompile(`^(stale|missing|orphaned|unexpected|failed) `)

func checkBundle(ctx context.Context, g gitRunner, o Options, changed []string) (Result, error) {
	res := Result{Check: CheckBundle}
	tracked, err := g.run("ls-files", "-z", "--", distDir)
	if err != nil {
		return res, err
	}
	for _, p := range splitZ(tracked) {
		if p == distGitignore {
			continue
		}
		res.Problems = append(res.Problems, Problem{
			Check:  CheckBundle,
			Where:  p,
			Reason: "generated web bundle is tracked in Git; internal/web/dist/ is built on demand, not committed",
			Fix:    "untrack it with `git rm --cached " + p + "` (make build-web generates internal/web/dist/ on demand).",
		})
	}
	if len(res.Problems) > 0 {
		return finish(res), nil
	}
	touched := false
	for _, p := range changed {
		if bundleInput(p) {
			touched = true
			break
		}
	}
	if !touched {
		res.Status, res.Note = Skip, "no browser script sources changed"
		return res, nil
	}
	if o.Bun == "-" {
		res.Status, res.Note = Skip, "browser script sources changed, but there is no Bun here; CI's make build-web checks it"
		return res, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute) // the first run may fetch Bun
	defer cancel()
	// The runner's setup and checks use separate worktrees. Let Make prepare the
	// pinned dependencies in this one without building dist or running lint.
	cmd := exec.CommandContext(ctx, "make", "preflight-bundle")
	if o.Bun != "" {
		cmd = exec.CommandContext(ctx, o.Bun, "scripts/build-web.mjs", "--dry-run")
	}
	cmd.Dir = o.Root
	out, err := cmd.CombinedOutput()
	if err == nil {
		res.Status, res.Note = OK, "internal/web/ts bundles cleanly"
		return res, nil
	}
	fix := "fix the browser bundle error and run `make build-web` to verify."
	var other []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(sc.Text()), "build-web:"))
		line = strings.TrimSpace(strings.TrimPrefix(line, "-"))
		if bundleProblem.MatchString(line) {
			res.Problems = append(res.Problems, Problem{Check: CheckBundle, Where: "internal/web/dist/", Reason: line, Fix: fix})
		} else if line != "" {
			other = append(other, line)
		}
	}
	if len(res.Problems) == 0 {
		if len(other) > 20 {
			other = other[len(other)-20:]
		}
		res.Problems = append(res.Problems, Problem{Check: CheckBundle, Where: "internal/web/dist/",
			Reason: "bun scripts/build-web.mjs --dry-run failed (" + err.Error() + "): " + strings.Join(other, " / "), Fix: fix})
	}
	return finish(res), nil
}

// Git.

// patchFlags make a patch preflight can parse whatever the user's git configuration says.
var patchFlags = []string{"-p", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-relative",
	"--src-prefix=a/", "--dst-prefix=b/"}

type gitRunner struct {
	ctx  context.Context
	root string
}

func (g gitRunner) run(args ...string) (string, error) {
	cmd := exec.CommandContext(g.ctx, "git", append([]string{"-C", g.root, "-c", "core.quotePath=false"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func (g gitRunner) untracked() ([]string, error) {
	out, err := g.run("ls-files", "-z", "--others", "--exclude-standard")
	return splitZ(out), err
}

// changedPaths lists the files the branch and its working tree change since mergeBase, untracked
// files included.
func (g gitRunner) changedPaths(mergeBase string) ([]string, error) {
	out, err := g.run("diff", "--name-only", "-z", "--no-renames", "--no-relative", mergeBase)
	if err != nil {
		return nil, err
	}
	paths := splitZ(out)
	untracked, err := g.untracked()
	if err != nil {
		return nil, err
	}
	paths = append(paths, untracked...)
	sort.Strings(paths)
	return paths, nil
}

type message struct{ commit, body string }

func (g gitRunner) messages(base string) ([]message, error) {
	out, err := g.run("log", "--format=%h%x02%B%x03", base+"..HEAD")
	if err != nil {
		return nil, err
	}
	var msgs []message
	for _, rec := range strings.Split(out, "\x03") {
		rec = strings.TrimLeft(rec, "\n")
		commit, body, ok := strings.Cut(rec, "\x02")
		if ok {
			msgs = append(msgs, message{commit, body})
		}
	}
	return msgs, nil
}

func splitZ(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == 0 })
}

type addedLine struct {
	commit, path string
	line         int
	text         string
}

// parsePatch reads the lines a patch adds, with their line numbers in the new file. In git log
// output each commit starts with a line "\x01<sha>"; a combined diff (a merge) counts only lines
// added against every parent, which neither side of the merge had.
func parsePatch(patch string) []addedLine {
	var out []addedLine
	var commit, file string
	line, parents := 0, 1
	inHunk := false
	for _, l := range strings.Split(patch, "\n") {
		switch {
		case strings.HasPrefix(l, "\x01"):
			commit, file, inHunk = strings.TrimPrefix(l, "\x01"), "", false
			continue
		case strings.HasPrefix(l, "diff --git ") || strings.HasPrefix(l, "diff --cc ") || strings.HasPrefix(l, "diff --combined "):
			file, inHunk = "", false
			continue
		case strings.HasPrefix(l, "@@"):
			n := len(l) - len(strings.TrimLeft(l, "@"))
			parents = n - 1
			line = hunkStart(l)
			inHunk = parents > 0 && line >= 0
			continue
		}
		if !inHunk {
			if p, ok := strings.CutPrefix(l, "+++ "); ok {
				file = strings.TrimPrefix(p, "b/")
				if p == "/dev/null" {
					file = ""
				}
			}
			continue
		}
		if l == "" || l[0] == '\\' || len(l) < parents {
			continue
		}
		prefix := l[:parents]
		if strings.Contains(prefix, "-") {
			continue // a line only a parent has
		}
		if file != "" && strings.Count(prefix, "+") == parents {
			out = append(out, addedLine{commit: commit, path: file, line: line, text: l[parents:]})
		}
		line++
	}
	return out
}

// hunkStart reads the new file's first line from a hunk header (@@ -a,b +c,d @@, or @@@ ... for
// a combined diff), or -1.
func hunkStart(h string) int {
	for _, f := range strings.Fields(h) {
		if rest, ok := strings.CutPrefix(f, "+"); ok {
			n, _, _ := strings.Cut(rest, ",")
			v, err := strconv.Atoi(n)
			if err != nil {
				return -1
			}
			return v
		}
	}
	return -1
}
