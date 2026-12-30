package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Mechanical gate checks (README, V2 workflow runs, Gate attestations). A repository declares the
// checks a V2 run's gates need in .intelligence/gates.yaml; the runner, not an agent, runs them on a
// clean checkout of one commit and reports each one's outcome, which the server keeps as that
// commit's gate attestations.

// GatesFile is where a repository declares its checks.
const GatesFile = ".intelligence/gates.yaml"

// GatesNone is a result's Source when the repository declares no checks and its AGENTS.md runs no
// `make test`: there is nothing to run, so it passes.
const GatesNone = "none"

const gatesAgents = "AGENTS.md"

// Limits on what a repository may declare.
const (
	DefaultGateTimeout = 30 * time.Minute
	MaxGateTimeout     = 3 * time.Hour
	MaxGateTotal       = 4 * time.Hour // all of a commit's checks together
	MaxGateChecks      = 20
	maxGatesFile       = 64 << 10
	maxAgentsFile      = 1 << 20
	maxGateOutput      = 8 << 10 // each check keeps the tail of its output
)

// The outcome of one check.
const (
	GatePass    = "pass"
	GateFail    = "fail"    // it exited non-zero
	GateTimeout = "timeout" // it ran past its timeout and was stopped
	GateSkipped = "skipped" // an earlier required check failed
	GateError   = "error"   // it could not run
)

// GateCheck is one declared check: a shell command run from the top of the checkout.
type GateCheck struct {
	Name     string        `json:"name"`
	Run      string        `json:"run"`
	Timeout  time.Duration `json:"timeout"`
	Heavy    bool          `json:"heavy,omitempty"`  // runs after the others, so a quick failure comes back first
	Required bool          `json:"required"`         // a failure fails the gate; an optional check's is only reported
	Public   bool          `json:"public,omitempty"` // the public-repository check: landing runs it again on the rebased range
	Smoke    bool          `json:"smoke,omitempty"`  // runs only after a land's deploy reports the landed commit, never as a gate
}

// How landing treats a rebase that changed the attested tree (gates.yaml's rebase_recheck).
const (
	RecheckAlways   = "always"   // run the required checks again (the default)
	RecheckDisjoint = "disjoint" // skip them when main's new commits touch none of the change's paths
)

// GatesConfig is a whole gates.yaml: its checks, how landing rechecks, and how a land's deploy is
// verified (nil: it is not).
type GatesConfig struct {
	Checks        []GateCheck
	RebaseRecheck string
	Deploy        *DeployConfig
}

// GateOutcome is one check's result at a commit; Output keeps only the last 8 KiB, tokens redacted.
type GateOutcome struct {
	Tests      *checkReport `json:"tests,omitempty"`
	Name       string       `json:"name"`
	Run        string       `json:"run"`
	Required   bool         `json:"required"`
	Heavy      bool         `json:"heavy,omitempty"`
	Result     string       `json:"result"`
	ExitCode   int          `json:"exitCode"`
	DurationMS int64        `json:"durationMs"`
	Output     string       `json:"output,omitempty"` // the tail of its output, tokens redacted
}

// GateResult is every check's outcome at one commit.
type GateResult struct {
	Head   string        `json:"head"`
	Source string        `json:"source"` // GatesFile, AGENTS.md (the make test fallback) or GatesNone
	Checks []GateOutcome `json:"checks"`
	// RebaseOf is the commits the gate was asked about (GateReviewedEnv) that Head is an ordinary
	// rebase of (RebaseOf).
	RebaseOf []string `json:"rebaseOf,omitempty"`
}

// Passed reports whether every required check passed (a commit with no checks passes).
func (r GateResult) Passed() bool {
	for _, c := range r.Checks {
		if c.Required && c.Result != GatePass {
			return false
		}
	}
	return true
}

var gateNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// ParseGates reads a gates.yaml: a list of checks under a top-level checks key (or the list
// alone), each a block or flow mapping of scalars. It is the small part of YAML such a file needs;
// anything else (nested values, anchors, block scalars, unknown keys) is refused rather than
// guessed at.
func ParseGates(src []byte) ([]GateCheck, error) {
	cfg, err := ParseGatesConfig(src)
	return cfg.Checks, err
}

// ParseGatesConfig reads a gates.yaml as ParseGates does, with its optional top-level
// rebase_recheck: always (the default) or disjoint.
//
// It also reads the post-land deploy verification keys (README, Deploy verification):
// deploy_version_url, deploy_timeout and deploy_on_failure (report or auto_revert), and the checks
// marked smoke: true, which run only once the deploy reports the landed commit.
func ParseGatesConfig(src []byte) (GatesConfig, error) {
	cfg := GatesConfig{RebaseRecheck: RecheckAlways}
	checks, top, err := parseGates(src)
	if err != nil {
		return cfg, err
	}
	cfg.Checks = checks
	if v := top["rebase_recheck"]; v != "" {
		cfg.RebaseRecheck = v
	}
	cfg.Deploy, err = deployConfig(top, checks)
	return cfg, err
}

// The top-level scalar keys a gates.yaml may set besides checks.
var gatesTopKeys = map[string]bool{"rebase_recheck": true, "deploy_version_url": true, "deploy_timeout": true, "deploy_on_failure": true}

func parseGates(src []byte) ([]GateCheck, map[string]string, error) {
	if len(src) > maxGatesFile {
		return nil, nil, fmt.Errorf("%s is over %d KiB", GatesFile, maxGatesFile>>10)
	}
	top := map[string]string{}
	var items []map[string]string
	var cur map[string]string
	listIndent, keyIndent := -1, -1
	sawChecks := false
	for i, raw := range strings.Split(string(src), "\n") {
		n := i + 1
		raw = strings.TrimRight(raw, "\r")
		body := strings.TrimLeft(raw, " ")
		if strings.HasPrefix(body, "\t") {
			return nil, nil, fmt.Errorf("line %d: indent with spaces, not tabs", n)
		}
		line := stripComment(body)
		if line == "" || line == "---" {
			continue
		}
		indent := len(raw) - len(body)
		switch {
		case strings.HasPrefix(line, "- ") || line == "-":
			if listIndent < 0 {
				if indent == 0 && !sawChecks && len(items) == 0 {
					sawChecks = true // a list at the top level
				}
				if !sawChecks {
					return nil, nil, fmt.Errorf("line %d: the checks go in a list under the checks key", n)
				}
				listIndent = indent
			}
			if indent != listIndent {
				return nil, nil, fmt.Errorf("line %d: a list item at the wrong indent", n)
			}
			cur = map[string]string{}
			items = append(items, cur)
			keyIndent = -1
			rest := strings.TrimSpace(strings.TrimPrefix(line, "-"))
			if rest == "" {
				continue
			}
			if strings.HasPrefix(rest, "{") {
				if err := parseFlow(rest, cur); err != nil {
					return nil, nil, fmt.Errorf("line %d: %w", n, err)
				}
				keyIndent = -2 // a flow item takes no more keys
				continue
			}
			keyIndent = indent + (len(line) - len(strings.TrimLeft(strings.TrimPrefix(line, "-"), " "))) // the key's column
			if err := parsePair(rest, cur); err != nil {
				return nil, nil, fmt.Errorf("line %d: %w", n, err)
			}
		case indent == 0:
			k, v, ok := strings.Cut(line, ":")
			if key := strings.TrimSpace(k); ok && gatesTopKeys[key] {
				val, err := scalar(strings.TrimSpace(v))
				if _, dup := top[key]; err != nil || dup || val == "" {
					return nil, nil, fmt.Errorf("line %d: %s is given once, with a value", n, key)
				}
				if key == "rebase_recheck" && val != RecheckAlways && val != RecheckDisjoint {
					return nil, nil, fmt.Errorf("line %d: rebase_recheck is always or disjoint", n)
				}
				top[key] = val
				listIndent, cur = -1, nil
				continue
			}
			if !ok || strings.TrimSpace(k) != "checks" || strings.TrimSpace(v) != "" || sawChecks {
				return nil, nil, fmt.Errorf("line %d: want the top-level key checks:, holding a list (and optionally rebase_recheck: and the deploy_ keys)", n)
			}
			sawChecks = true
		default:
			if cur == nil || keyIndent == -2 || indent <= listIndent {
				return nil, nil, fmt.Errorf("line %d: a key outside a check", n)
			}
			if keyIndent >= 0 && indent != keyIndent {
				return nil, nil, fmt.Errorf("line %d: a key at the wrong indent", n)
			}
			keyIndent = indent
			if err := parsePair(line, cur); err != nil {
				return nil, nil, fmt.Errorf("line %d: %w", n, err)
			}
		}
	}
	if len(items) == 0 {
		return nil, nil, fmt.Errorf("%s declares no checks", GatesFile)
	}
	if len(items) > MaxGateChecks {
		return nil, nil, fmt.Errorf("%s declares %d checks, more than %d", GatesFile, len(items), MaxGateChecks)
	}
	seen := map[string]bool{}
	var total time.Duration
	out := make([]GateCheck, 0, len(items))
	for i, it := range items {
		c, err := gateCheck(it)
		if err != nil {
			return nil, nil, fmt.Errorf("check %d: %w", i+1, err)
		}
		if seen[c.Name] {
			return nil, nil, fmt.Errorf("check %d: the name %q is taken", i+1, c.Name)
		}
		seen[c.Name] = true
		total += c.Timeout
		out = append(out, c)
	}
	if total > MaxGateTotal {
		return nil, nil, fmt.Errorf("the checks' timeouts add up to %s, more than %s", total, MaxGateTotal)
	}
	return out, top, nil
}

func gateCheck(it map[string]string) (GateCheck, error) {
	c := GateCheck{Name: it["name"], Run: it["run"], Timeout: DefaultGateTimeout, Required: true}
	for k := range it {
		switch k {
		case "name", "run", "timeout", "heavy", "required", "public", "smoke":
		default:
			return c, fmt.Errorf("unknown key %q (want name, run, timeout, heavy, required, public, smoke)", k)
		}
	}
	if !gateNameRE.MatchString(c.Name) {
		return c, fmt.Errorf("name %q: want lower-case letters, digits, '.', '_' or '-'", c.Name)
	}
	if c.Name == setUpCheck {
		return c, fmt.Errorf("the name %q is Intelligence's own, for a setup that failed before the checks", c.Name)
	}
	if strings.TrimSpace(c.Run) == "" || strings.ContainsAny(c.Run, "\n\x00") {
		return c, fmt.Errorf("%s needs run: one command line", c.Name)
	}
	if v, ok := it["timeout"]; ok {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > MaxGateTimeout {
			return c, fmt.Errorf("%s: timeout %q: want a duration up to %s, like 45m", c.Name, v, MaxGateTimeout)
		}
		c.Timeout = d
	}
	for k, dst := range map[string]*bool{"heavy": &c.Heavy, "required": &c.Required, "public": &c.Public, "smoke": &c.Smoke} {
		if v, ok := it[k]; ok {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return c, fmt.Errorf("%s: %s %q: want true or false", c.Name, k, v)
			}
			*dst = b
		}
	}
	return c, nil
}

// stripComment cuts a # comment (at the start or after a space, outside quotes) off line.
func stripComment(line string) string {
	var quote byte
	for i := 0; i < len(line); i++ {
		ch := line[i]
		switch {
		case quote == '"':
			if ch == '\\' {
				i++
			} else if ch == '"' {
				quote = 0
			}
		case quote == '\'':
			if ch == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++ // '' is a quote inside single quotes
				} else {
					quote = 0
				}
			}
		case ch == '"' || ch == '\'':
			if i == 0 || strings.IndexByte(" {[,:", line[i-1]) >= 0 {
				quote = ch
			}
		case ch == '#' && (i == 0 || line[i-1] == ' '):
			return strings.TrimSpace(line[:i])
		}
	}
	return strings.TrimSpace(line)
}

// parsePair reads "key: value" into m.
func parsePair(s string, m map[string]string) error {
	k, v, ok := strings.Cut(s, ":")
	k = strings.TrimSpace(k)
	if !ok || k == "" || strings.ContainsAny(k, " \"'{}[]") {
		return fmt.Errorf("want key: value, not %q", s)
	}
	if _, dup := m[k]; dup {
		return fmt.Errorf("%s is given twice", k)
	}
	val, err := scalar(strings.TrimSpace(v))
	if err != nil {
		return fmt.Errorf("%s: %w", k, err)
	}
	m[k] = val
	return nil
}

// parseFlow reads a one-line flow mapping, {k: v, k: v}, into m.
func parseFlow(s string, m map[string]string) error {
	if !strings.HasSuffix(s, "}") {
		return errors.New("a {…} check must close on its line")
	}
	inner := s[1 : len(s)-1]
	var parts []string
	var quote rune
	start := 0
	for i, r := range inner {
		switch {
		case quote != 0:
			if r == quote && (quote != '"' || inner[i-1] != '\\') {
				quote = 0
			}
		case r == '"' || r == '\'':
			quote = r
		case r == '{' || r == '}' || r == '[' || r == ']':
			return errors.New("a check's values are plain: no nested {} or []")
		case r == ',':
			parts = append(parts, inner[start:i])
			start = i + 1
		}
	}
	if quote != 0 {
		return errors.New("an unclosed quote")
	}
	parts = append(parts, inner[start:])
	for _, p := range parts {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if err := parsePair(p, m); err != nil {
			return err
		}
	}
	return nil
}

// scalar is a YAML scalar's value: double-quoted (Go escapes), single-quoted (a doubled quote is one) or
// plain. An empty value would start a nested block, which a check does not have.
func scalar(v string) (string, error) {
	switch {
	case v == "":
		return "", errors.New("needs a value on the same line")
	case v[0] == '"':
		s, err := strconv.Unquote(v)
		if err != nil {
			return "", errors.New("a bad double-quoted value")
		}
		return s, nil
	case v[0] == '\'':
		if len(v) < 2 || v[len(v)-1] != '\'' {
			return "", errors.New("an unclosed quote")
		}
		inner := v[1 : len(v)-1]
		if strings.Count(inner, "'")%2 != 0 || strings.Contains(strings.ReplaceAll(inner, "''", ""), "'") {
			return "", errors.New("a bad single-quoted value")
		}
		return strings.ReplaceAll(inner, "''", "'"), nil
	case strings.ContainsRune("[{&*!|>%@`", rune(v[0])):
		return "", fmt.Errorf("%q: quote a value that starts with %q", v, v[0])
	}
	return v, nil
}

// gateChecks reads the checks declared at sha: its gates.yaml, else a `make test` its AGENTS.md
// asks for, else none.
func gateChecks(ctx context.Context, env []string, repo, sha string) ([]GateCheck, string, error) {
	cfg, source, err := gatesConfigAt(ctx, env, repo, sha)
	return cfg.gateChecks(), source, err
}

// gateChecks are the checks a gate and a land run: every one but the smoke checks.
func (cfg GatesConfig) gateChecks() []GateCheck {
	var out []GateCheck
	for _, c := range cfg.Checks {
		if !c.Smoke {
			out = append(out, c)
		}
	}
	return out
}

// smokeChecks are the checks a deploy verification runs once the deploy reports the landed commit.
func (cfg GatesConfig) smokeChecks() []GateCheck {
	var out []GateCheck
	for _, c := range cfg.Checks {
		if c.Smoke {
			out = append(out, c)
		}
	}
	return out
}

// gatesConfigAt is the gates configuration declared at sha, and where it came from.
func gatesConfigAt(ctx context.Context, env []string, repo, sha string) (GatesConfig, string, error) {
	cfg := GatesConfig{RebaseRecheck: RecheckAlways}
	if there, err := inTree(ctx, env, repo, sha, GatesFile); err != nil {
		return cfg, "", err
	} else if there {
		src, err := configBlob(ctx, env, repo, sha+":"+GatesFile)
		if err != nil {
			return cfg, "", err
		}
		cfg, err = ParseGatesConfig(src)
		if err != nil {
			return cfg, "", fmt.Errorf("%s at %s: %w", GatesFile, short(sha), err)
		}
		return cfg, GatesFile, nil
	}
	if there, err := inTree(ctx, env, repo, sha, gatesAgents); err != nil {
		return cfg, "", err
	} else if there {
		src, err := boundedBlob(ctx, env, repo, sha+":"+gatesAgents, maxAgentsFile, errors.New("configuration exceeds byte limit"))
		if err != nil {
			return cfg, "", err
		}
		if strings.Contains(src, "make test") {
			cfg.Checks = []GateCheck{{Name: "test", Run: "make test", Timeout: 45 * time.Minute, Heavy: true, Required: true}}
			return cfg, gatesAgents, nil
		}
	}
	return cfg, GatesNone, nil
}

// RunGates runs the checks declared at sha in a scratch checkout of it (a new directory beside
// scratch, <scratch>-*), outside repo's working tree, so only what is committed counts. After a required check fails the rest are skipped.
func RunGates(ctx context.Context, env []string, repo, sha, scratch string) (GateResult, error) {
	return runGates(ctx, env, env, repo, sha, scratch, nil)
}

// runGates is RunGates with env for the runner's own Git commands and checkEnv for the checks. A check
// whose command is in passed, which passed at sha before, does not run again, but for a public one: it
// reads the range to be pushed, whose base moves.
func runGates(ctx context.Context, env, checkEnv []string, repo, sha, scratch string, passed []string) (GateResult, error) {
	res := GateResult{Head: sha}
	if !shaRE.MatchString(sha) {
		return res, fmt.Errorf("%q is not a commit's id", sha)
	}
	if _, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", sha+"^{commit}"); err != nil {
		return res, fmt.Errorf("commit %s is not in the checkout", short(sha))
	}
	checks, source, err := gateChecks(ctx, env, repo, sha)
	if err != nil {
		return res, err
	}
	res.Source = source
	res.Checks = []GateOutcome{}
	if len(checks) == 0 {
		return res, nil
	}
	if scratch == "" {
		return res, errors.New("gate needs a scratch directory")
	}
	wt, cleanup, err := addScratchWorktree(ctx, env, repo, scratch, sha)
	if err != nil {
		return res, err
	}
	defer cleanup()
	ordered := make([]GateCheck, 0, len(checks))
	for _, heavy := range []bool{false, true} {
		for _, c := range checks {
			if c.Heavy == heavy {
				ordered = append(ordered, c)
			}
		}
	}
	failed := false
	if o := setUpChecks(ctx, checkEnv, repo, sha, scratch+"-setup"); o != nil {
		failed, res.Checks = true, append(res.Checks, *o)
	}
	for _, c := range ordered {
		o := GateOutcome{Name: c.Name, Run: c.Run, Required: c.Required, Heavy: c.Heavy, Result: GateSkipped}
		switch {
		case !c.Public && slices.Contains(passed, c.Run):
			o.Result, o.Output = GatePass, "Passed at this commit before, so it did not run again."
			o.Tests = &checkReport{State: "cached"}
		case !failed:
			o = runCheck(ctx, withEnv(checkEnv, "INTELLIGENCE_GATE_CHECK="+c.Name, "INTELLIGENCE_GATE_SHA="+sha), wt, c)
			failed = c.Required && o.Result != GatePass
		}
		res.Checks = append(res.Checks, o)
	}
	return res, nil
}

func runCheck(ctx context.Context, env []string, dir string, c GateCheck) GateOutcome {
	return runLoggedCheck(ctx, env, dir, c, nil)
}

// runLoggedCheck is runCheck that also writes the check's whole output to log, when it is not nil.
// The outcome keeps only the tail, as runCheck's does.
func runLoggedCheck(ctx context.Context, env []string, dir string, c GateCheck, log io.Writer) GateOutcome {
	o := GateOutcome{Name: c.Name, Run: c.Run, Required: c.Required, Heavy: c.Heavy}
	// The run's environment: a check finds the services and values its setup did.
	env, err := withCheckEnvironment(env)
	if err != nil {
		o.Result, o.ExitCode, o.Output = GateError, -1, err.Error()
		return o
	}
	// A parent make or the check environment can put nested invocations
	// in print-only, touch or ignore-errors mode.
	if c.Required {
		for _, k := range []string{"MAKEFLAGS", "MFLAGS", "GNUMAKEFLAGS", "MAKEOVERRIDES"} {
			env = withoutEnv(env, k)
		}
	}
	cctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sh", "-c", c.Run)
	cmd.Dir, cmd.Env = dir, env
	// Its own process group, so a timeout stops everything it started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out := &tailBuffer{max: maxGateOutput}
	// Redacted before it is cut: a token cut in two is no longer known as one.
	tail := &redactWriter{w: out}
	var w io.Writer = tail
	if log != nil {
		w = io.MultiWriter(tail, log) // neither returns an error
	}
	// A literal Go JSON check has a dedicated event stream. Do not
	// interpret shell pipelines, command echoes or arbitrary text as results.
	var scan goEvidence
	if directJSONCheck.MatchString(c.Run) {
		w = io.MultiWriter(w, &scan)
	}
	cmd.Stdout, cmd.Stderr = w, w
	start := time.Now()
	err = cmd.Run()
	o.DurationMS = time.Since(start).Milliseconds()
	var ee *exec.ExitError
	switch {
	case cctx.Err() != nil && ctx.Err() == nil:
		o.Result, o.ExitCode = GateTimeout, -1
		_, _ = fmt.Fprintf(w, "\n[stopped after its timeout, %s]", c.Timeout)
	case err == nil:
		o.Result = GatePass
	case errors.As(err, &ee):
		o.Result, o.ExitCode = GateFail, ee.ExitCode()
	default:
		o.Result, o.ExitCode = GateError, -1
		_, _ = io.WriteString(w, "\n"+err.Error())
	}
	tail.Close()
	o.Output = cleanOutput(out.String())
	if directJSONCheck.MatchString(c.Run) {
		r := checkReport(scan.report(checkTests))
		o.Tests = &r
	}
	return o
}

// cleanOutput is valid UTF-8 with no NUL (Postgres's jsonb takes neither) and no run tokens.
func cleanOutput(s string) string {
	return Redact(strings.ReplaceAll(strings.ToValidUTF8(s, "?"), "\x00", ""))
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
	cut bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
		t.cut = true
	}
	return len(p), nil
}

func (t *tailBuffer) WriteString(s string) { _, _ = t.Write([]byte(s)) }

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cut {
		return "…" + string(t.b)
	}
	return string(t.b)
}

// GateResultName is the result `runner gate` writes in its out directory.
const GateResultName = "result.json"

// ReadGateResult reads a `runner gate` result from dir without following symlinks or reading
// non-regular or oversized files.
func ReadGateResult(dir string) (GateResult, error) {
	var r GateResult
	b, err := readGuestResult(dir, GateResultName, maxAttemptResultBytes)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil || !shaRE.MatchString(r.Head) {
		return r, errors.New("not a gate result")
	}
	return r, nil
}

// GateReviewedEnv carries the commits of the run that its gates reviewed or its sign-offs decided
// on (comma-separated) to `intelligence runner gate`, which says which of them the checked commit
// is an ordinary rebase of (RebaseOf). An environment variable, not a flag: a runner that predates
// it ignores it, and its gates then count only the reviewed commit itself.
const GateReviewedEnv = "INTELLIGENCE_GATE_REVIEWED"

// GatePassedEnv carries the commands (a JSON list) of the checks that passed at the gate's commit before to
// `intelligence runner gate`, which does not run them again. A runner that predates it runs them all.
const GatePassedEnv = "INTELLIGENCE_GATE_PASSED"

// maxGateReviewed bounds the commits one gate run compares.
const maxGateReviewed = 50

// RebaseOf is those of reviewed that head is an ordinary rebase of, with base the ref of the base
// branch. Git must prove it on the whole tree: the reviewed commit's merge base with base is an
// ancestor of head's (head sits on the same base or one that moved on from it), and replaying
// the reviewed commit's change from its merge base onto head's (git merge-tree, as a rebase
// does) merges cleanly to exactly head's tree. A reworded commit and a clean rebase on a moved
// base are; any edit is not, wherever it is and however alike the code around it, and neither is
// anything git cannot show (a conflict, an older base, an unknown commit). head itself is never
// listed: the server compares that.
func RebaseOf(ctx context.Context, env []string, repo, head, base string, reviewed []string) []string {
	if !shaRE.MatchString(head) {
		return nil
	}
	headTree, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", head+"^{tree}")
	if err != nil {
		return nil
	}
	headBase, err := git(ctx, env, repo, "merge-base", base, head)
	if err != nil {
		return nil
	}
	var out []string
	seen := map[string]bool{head: true}
	for _, r := range reviewed {
		if seen[r] || !shaRE.MatchString(r) || len(seen) > maxGateReviewed {
			continue
		}
		seen[r] = true
		rBase, err := git(ctx, env, repo, "merge-base", base, r)
		if err != nil {
			continue
		}
		if _, err := git(ctx, env, repo, "merge-base", "--is-ancestor", rBase, headBase); err != nil {
			continue
		}
		tree, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", r+"^{tree}")
		if err != nil {
			continue
		}
		if rBase != headBase {
			// A conflict exits non-zero: not proven.
			merged, err := git(ctx, env, repo, "merge-tree", "--write-tree", "--no-messages", "--merge-base="+rBase, headBase, r)
			if err != nil {
				continue
			}
			tree, _, _ = strings.Cut(merged, "\n")
		}
		if tree == headTree {
			out = append(out, r)
		}
	}
	return out
}

// baseRef is the remote-tracking ref of the run's base branch in its checkout: the configured
// base, else origin's default branch; "" when there is none.
func (c *Config) baseRef(ctx context.Context, dir string) string {
	base := c.Base
	if base == "" {
		ref, err := git(ctx, c.gitEnv(), dir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
		if err != nil {
			return ""
		}
		base = strings.TrimPrefix(ref, "origin/")
	}
	ref := "refs/remotes/origin/" + base
	if _, err := git(ctx, c.gitEnv(), dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		return ""
	}
	return ref
}

// checkoutDir is the run's checkout in the container, or "" when it has no repository.
func (c *Config) checkoutDir() string {
	if c.Repo == "" {
		return ""
	}
	_, name, err := CloneURL(c.Repo)
	if err != nil {
		return ""
	}
	return filepath.Join(c.Work, name)
}

// mainHead is `intelligence runner head`: the checkout's HEAD.
func mainHead(ctx context.Context, c *Config) (string, error) {
	dir := c.checkoutDir()
	if dir == "" {
		return "", errors.New("this run has no repository")
	}
	return git(ctx, c.gitEnv(), dir, "rev-parse", "HEAD")
}

// mainGate is `intelligence runner gate --sha SHA --out DIR`: the checks at SHA, written to DIR.
func mainGate(ctx context.Context, c *Config, sha, out string, reviewed, passed []string) (GateResult, error) {
	dir := c.checkoutDir()
	if dir == "" {
		return GateResult{}, errors.New("this run has no repository")
	}
	env := asPushed(c.gitEnv()) // the runner's git and the checks': a pass stands for the commit as it is pushed
	res, err := runGates(ctx, env, env, dir, sha, filepath.Join(c.Work, ".gates", sha[:12]), passed)
	if err != nil {
		return res, err
	}
	if ref := c.baseRef(ctx, dir); ref != "" && len(reviewed) > 0 {
		// Without it the server holds each review to the commit itself.
		res.RebaseOf = RebaseOf(ctx, env, dir, sha, ref, reviewed)
	}
	b, err := json.Marshal(res)
	if err != nil {
		return res, err
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return res, err
	}
	return res, writeFileAtomic(filepath.Join(out, GateResultName), b, 0o600)
}
