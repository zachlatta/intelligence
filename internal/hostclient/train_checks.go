package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

const (
	// An inspection has 10 seconds in all, so a request must end well before.
	releaseHTTPTimeout = 8 * time.Second
	// GitHub answers 60 calls an hour without a login. An answer is renewed before it is too old to stand
	// (as releaseCommandStands), so that polls between two calls do not break a watch. A call that fails
	// leaves no answer, and the next one waits longer.
	ciEvery    = 75 * time.Second
	ciStands   = 90 * time.Second
	ciRetry    = 2 * time.Minute
	maxCIPages = 5
	maxCIBody  = 8 << 20

	// The server counts an answer as seen when it gets it, and a watch must not run on an old one. So a
	// command's result stands for as long as the server lets pass between two answers, and one that must
	// run again within that time has to be short.
	releaseCommandEvery   = 30 * time.Second
	releaseCommandStands  = 90 * time.Second
	releaseCommandTimeout = time.Minute
	maxReleaseHeads       = 16

	// selfHealthName is the Intelligence server's own health (runner.SelfDeployURL), and reservedName what
	// this and the other fixed names begin with.
	selfHealthName = runner.SelfDeployURL
	reservedName   = "intelligence:"
)

// ReleaseCheckOptions is what a release host may look at to watch a delivered release. Nothing in it is a
// credential: check runs of the public repository are read with no login, and commands get only Env.
type ReleaseCheckOptions struct {
	Repo     string       // github.com/<owner>/<name>
	API      string       // "": GitHub's
	HTTP     *http.Client // nil: one that follows no redirect
	Lifetime context.Context
	// Health is the URL of a health name that is no URL itself. The URL answers 2xx, and names the
	// commit that runs there.
	Health map[string]string
	// Commands is the command of a post check's name. A name that is not in it is a command itself,
	// but for intelligence:<name>, which then has no answer. Each has to end within a minute.
	Commands map[string]string
	// Checkout gives a checkout of head for one command, and what to do with it after.
	Checkout func(ctx context.Context, head string) (dir string, done func(), err error)
	Env      []string      // of a command. Names that look like a secret's are left out
	Timeout  time.Duration // of a command; 0, or more than a minute: a minute
	Now      func() time.Time
}

type releaseChecks struct {
	ReleaseCheckOptions

	ciMu sync.Mutex // held over a request, so questions that come together make one
	ci   map[string]*ciAnswer

	mu       sync.Mutex
	deployed map[string]string // by commit, the URL that said it runs
	commands map[string]*releaseCommand
	workers  sync.WaitGroup // includes commands forgotten on rollback
}

// ReleaseChecks answers the ci, health, smoke and post questions about a delivered commit (TrainService.Check).
func ReleaseChecks(o ReleaseCheckOptions) func(ctx context.Context, head, name string) (TrainObservation, error) {
	return newReleaseChecks(o).check
}

func newReleaseChecks(o ReleaseCheckOptions) *releaseChecks {
	if o.API == "" {
		o.API = "https://api.github.com"
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if o.Lifetime == nil {
		o.Lifetime = context.Background()
	}
	if o.Timeout <= 0 || o.Timeout > releaseCommandTimeout {
		o.Timeout = releaseCommandTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &releaseChecks{ReleaseCheckOptions: o, ci: map[string]*ciAnswer{}, deployed: map[string]string{}, commands: map[string]*releaseCommand{}}
}

func (c *releaseChecks) check(ctx context.Context, head, name string) (TrainObservation, error) {
	if !gitCommitSHARe.MatchString(head) {
		return TrainObservation{}, errTrain
	}
	kind, rest, ok := strings.Cut(name, ":")
	if !ok {
		return TrainObservation{}, errTrain
	}
	switch kind {
	case "ci":
		return c.checkRuns(ctx, head, rest)
	case "health":
		return c.health(ctx, head, rest)
	case "smoke", "post":
		command, ok := c.effective(kind, rest)
		if !ok {
			return TrainObservation{}, errTrain
		}
		return c.command(head, name, command)
	}
	return TrainObservation{}, errTrain
}

var smokeNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// effective is the shell command that a smoke or post check stands for. The release asks for
// smoke:<name>:<command>, from the repository's gates file, and post:<name or command>. One of the fixed
// names that this host was given no command for has none: in a shell it would fail, and stop the queue over
// a good release.
func (c *releaseChecks) effective(kind, rest string) (string, bool) {
	reserved := func(s string) bool { return strings.HasPrefix(strings.ToLower(strings.TrimSpace(s)), reservedName) }
	command := strings.TrimSpace(rest)
	if kind == "smoke" {
		label, run, ok := strings.Cut(command, ":")
		if !ok || !smokeNameRe.MatchString(label) || reserved(command) {
			return "", false
		}
		command = strings.TrimSpace(run)
	}
	if kind == "post" || reserved(command) {
		if mapped := strings.TrimSpace(c.Commands[command]); mapped != "" {
			command = mapped
		}
	}
	return command, command != "" && !reserved(command)
}

func (c *releaseChecks) saw(head, result string, at time.Time) TrainObservation {
	return TrainObservation{Head: head, Result: result, At: at.UTC()}
}

type checkRun struct {
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

type ciAnswer struct {
	runs []checkRun
	at   time.Time // of runs; zero: there is no answer now
	next time.Time // no request before it, also after one that failed
}

func (c *releaseChecks) checkRuns(ctx context.Context, head, name string) (TrainObservation, error) {
	c.ciMu.Lock()
	defer c.ciMu.Unlock()
	now := c.Now()
	a := c.ci[head]
	if a == nil {
		if len(c.ci) >= maxReleaseHeads {
			for old, other := range c.ci {
				if !now.Before(other.next) {
					delete(c.ci, old)
				}
			}
		}
		if len(c.ci) >= maxReleaseHeads {
			return TrainObservation{}, errTrain // each must still leave GitHub alone, so this one waits
		}
		a = &ciAnswer{}
		c.ci[head] = a
	}
	if !now.Before(a.next) {
		a.runs, a.at, a.next = nil, time.Time{}, now.Add(ciRetry)
		runs, wait, err := c.readCheckRuns(ctx, head)
		if err == nil {
			a.runs, a.at, a.next = runs, now, now.Add(ciEvery)
		} else if until := now.Add(min(wait, time.Hour)); until.After(a.next) {
			a.next = until
		}
	}
	if a.at.IsZero() || now.Sub(a.at) > ciStands {
		return TrainObservation{}, errTrain
	}
	return c.saw(head, ciResult(a.runs, name), a.at), nil
}

// ciResult is the outcome of the check runs called name, of all of them for "". A skipped or canceled run
// proves nothing, so one that passed is needed.
func ciResult(runs []checkRun, name string) string {
	passed, waiting := false, false
	for _, r := range runs {
		if name != "" && r.Name != name {
			continue
		}
		switch {
		case r.Status != "completed":
			waiting = true
		case r.Conclusion == "success":
			passed = true
		case r.Conclusion == "skipped" || r.Conclusion == "neutral":
		case r.Conclusion == "failure" || r.Conclusion == "timed_out" || r.Conclusion == "startup_failure" || r.Conclusion == "action_required":
			return "fail"
		default: // canceled, stale: a person may run it again
			waiting = true
		}
	}
	if passed && !waiting {
		return "pass"
	}
	return "waiting"
}

// readCheckRuns also says how long GitHub wants to be left alone, when it does.
func (c *releaseChecks) readCheckRuns(ctx context.Context, head string) ([]checkRun, time.Duration, error) {
	slug := githubSlug("https://" + c.Repo)
	if slug == "" {
		return nil, 0, errTrain
	}
	ctx, cancel := context.WithTimeout(ctx, releaseHTTPTimeout)
	defer cancel()
	var all []checkRun
	for page := 1; page <= maxCIPages; page++ {
		var body struct {
			Total int        `json:"total_count"`
			Runs  []checkRun `json:"check_runs"`
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			fmt.Sprintf("%s/repos/%s/commits/%s/check-runs?filter=latest&per_page=100&page=%d", strings.TrimRight(c.API, "/"), slug, head, page), nil)
		if err != nil {
			return nil, 0, errTrain
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "release-checks") // GitHub refuses a request without one
		data, status, header, err := c.get(req, maxCIBody)
		if err != nil {
			return nil, 0, err
		}
		if status != http.StatusOK {
			return nil, backoff(header, c.Now()), errTrain
		}
		if json.Unmarshal(data, &body) != nil {
			return nil, 0, errTrain
		}
		for _, r := range body.Runs {
			if r.HeadSHA != head {
				return nil, 0, errTrain
			}
		}
		all = append(all, body.Runs...)
		if len(all) >= body.Total {
			return all, 0, nil
		}
		if len(body.Runs) == 0 {
			break
		}
	}
	return nil, 0, errTrain // a list that is cut short could hide a failure
}

func backoff(h http.Header, now time.Time) time.Duration {
	var seconds int64
	if _, err := fmt.Sscan(h.Get("Retry-After"), &seconds); err == nil && seconds > 0 {
		return time.Duration(min(seconds, 3600)) * time.Second
	}
	if _, err := fmt.Sscan(h.Get("X-RateLimit-Reset"), &seconds); err == nil && h.Get("X-RateLimit-Remaining") == "0" {
		return time.Unix(seconds, 0).Sub(now)
	}
	return 0
}

func (c *releaseChecks) get(req *http.Request, most int64) ([]byte, int, http.Header, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, nil, errTrain
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, most+1))
	if err != nil || int64(len(data)) > most {
		return nil, 0, nil, errTrain
	}
	return data, resp.StatusCode, resp.Header, nil
}

var commitTokenRe = regexp.MustCompile(`[0-9a-f]+`)

// runsHead says a well answered health address has head, by its whole id or at least 7 of its first digits.
// A JSON answer says so in its version, and the server's own also that it and its database are ok. In plain
// text every commit named has to be head.
func runsHead(data []byte, head string, self bool) bool {
	is := func(s string) bool { return len(s) >= 7 && strings.HasPrefix(head, strings.ToLower(s)) }
	var said struct {
		Status   string `json:"status"`
		Database string `json:"database"`
		Version  string `json:"version"`
	}
	if text := strings.TrimSpace(string(data)); self || strings.HasPrefix(text, "{") {
		if json.Unmarshal(data, &said) != nil || !is(strings.TrimSpace(said.Version)) {
			return false
		}
		if self {
			return said.Status == "ok" && said.Database == "ok"
		}
		return (said.Status == "" || said.Status == "ok") && (said.Database == "" || said.Database == "ok")
	}
	named := slices.DeleteFunc(commitTokenRe.FindAllString(strings.ToLower(string(data)), -1), func(t string) bool { return len(t) < 7 })
	return len(named) > 0 && !slices.ContainsFunc(named, func(t string) bool { return !is(t) })
}

// health passes when the address answers well and has head. Anything else waits: until the deployment is
// through, the old version answers there, or nothing does. An answer without head also ends what commands
// found out about it, as the deployment they ran against is gone.
func (c *releaseChecks) health(ctx context.Context, head, name string) (TrainObservation, error) {
	target := name
	if u := c.Health[name]; u != "" {
		target = u
	}
	if u, err := url.Parse(target); err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return TrainObservation{}, errTrain
	}
	ctx, cancel := context.WithTimeout(ctx, releaseHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return TrainObservation{}, errTrain
	}
	req.Header.Set("Accept", "application/json, text/plain;q=0.9, */*;q=0.5")
	req.Header.Set("Cache-Control", "no-cache")
	data, status, _, err := c.get(req, 1<<20)
	if err != nil {
		return TrainObservation{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if status/100 != 2 || !runsHead(data, head, name == selfHealthName) {
		delete(c.deployed, head)
		for key := range c.commands {
			if strings.HasPrefix(key, head+":") {
				delete(c.commands, key) // one still running then answers nobody
			}
		}
		return c.saw(head, "waiting", c.Now()), nil
	}
	if len(c.deployed) >= maxReleaseHeads {
		clear(c.deployed)
	}
	c.deployed[head] = target
	return c.saw(head, "pass", c.Now()), nil
}

type releaseCommand struct {
	running bool
	result  string // of the last run that ended, "" when none did
	at      time.Time
}

// command answers with the last result of a command while that stands, and runs it again beside, as one may
// take longer than an inspection has. It starts only when health saw head deployed, as the
// version before it is not what the command is to judge.
func (c *releaseChecks) command(head, name, command string) (TrainObservation, error) {
	if strings.TrimSpace(command) == "" || c.Checkout == nil {
		return TrainObservation{}, errTrain
	}
	now := c.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	at, deployed := c.deployed[head]
	if !deployed {
		return c.saw(head, "waiting", now), nil
	}
	key := head + ":" + name
	r := c.commands[key]
	if r == nil {
		for old, r := range c.commands {
			if !r.running && !strings.HasPrefix(old, head) {
				delete(c.commands, old)
			}
		}
		r = &releaseCommand{}
		c.commands[key] = r
	}
	if !r.running && (r.at.IsZero() || now.Sub(r.at) >= releaseCommandEvery) {
		r.running = true
		c.workers.Go(func() {
			result := c.run(head, at, command)
			c.mu.Lock()
			defer c.mu.Unlock()
			r.running, r.result, r.at = false, result, c.Now()
		})
	}
	switch {
	case r.result == "" || now.Sub(r.at) > releaseCommandStands:
		return c.saw(head, "waiting", now), nil
	case r.result == "unknown":
		return TrainObservation{}, errTrain
	}
	return c.saw(head, r.result, r.at), nil
}

func (c *releaseChecks) run(head, deployedAt, command string) string {
	ctx, cancel := context.WithTimeout(c.Lifetime, c.Timeout)
	defer cancel()
	dir, done, err := c.Checkout(ctx, head)
	if done != nil {
		defer done()
	}
	if err != nil || dir == "" {
		return "unknown"
	}
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(releaseCommandEnv(c.Env), "INTELLIGENCE_GATE_SHA="+head, "INTELLIGENCE_DEPLOY_SHA="+head, "INTELLIGENCE_DEPLOY_URL="+deployedAt)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run() // its output may hold anything, so it is not kept
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // what it left behind
	}
	var exit *exec.ExitError
	switch {
	case c.Lifetime.Err() != nil:
		return "unknown" // the host stops: that says nothing about the release
	case err == nil:
		return "pass"
	case errors.As(err, &exit) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "fail"
	}
	return "unknown"
}

func releaseCommandEnv(env []string) []string {
	out := []string{"PATH=/usr/local/bin:/usr/bin:/bin"} // the last value of a name counts
	for _, v := range env {
		name, _, ok := strings.Cut(v, "=")
		secret := slices.ContainsFunc([]string{"TOKEN", "KEY", "SECRET", "PASSWORD", "AUTH"}, func(word string) bool {
			return strings.Contains(strings.ToUpper(name), word)
		})
		if ok && !secret {
			out = append(out, v)
		}
	}
	return out
}

// ReleaseMemberOptions is how a host with runs finds their checkouts.
type ReleaseMemberOptions struct {
	Dir func(ctx context.Context, workspace string) (string, error) // a workspace's folder
	// Generation is that of the container the run has here, false for none.
	Generation func(run string) (int, bool)
	// Exec runs argv in the run's container, in the folder that holds its checkout.
	Exec func(ctx context.Context, run string, argv []string) (runner.ExecResult, error)
	Repo string // github.com/<owner>/<name>: the checkout in a container has the repository's name
	Now  func() time.Time
}

// ReleaseMember reports the commit a run's checkout is at (TrainService.Member): pass when nothing in it is
// uncommitted, else fail. The server, which knows the signed commit, compares.
func ReleaseMember(o ReleaseMemberOptions) func(ctx context.Context, run, workspace string, generation int) (TrainObservation, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	return func(ctx context.Context, run, workspace string, generation int) (TrainObservation, error) {
		var git func(args ...string) (string, error)
		here := func() bool { return true }
		switch {
		case workspace != "" && generation == 0 && o.Dir != nil:
			dir, err := o.Dir(ctx, workspace)
			if err != nil || dir == "" {
				return TrainObservation{}, errTrain
			}
			git = func(args ...string) (string, error) {
				cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-C", dir}, args...)...)
				// The user's own Git settings say which files are ignored.
				cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "GIT_TERMINAL_PROMPT=0"}
				cmd.WaitDelay = time.Second
				out, err := cmd.Output()
				return string(out), err
			}
		case workspace == "" && generation > 0 && o.Generation != nil && o.Exec != nil && o.Repo != "":
			here = func() bool {
				n, ok := o.Generation(run)
				return ok && n == generation
			}
			git = func(args ...string) (string, error) {
				res, err := o.Exec(ctx, run, append([]string{"git", "--no-optional-locks", "-c", "core.fsmonitor=false", "-C", path.Base(o.Repo)}, args...))
				if err == nil && res.ExitCode != 0 {
					err = errTrain
				}
				return res.Output, err
			}
		default:
			return TrainObservation{}, errTrain
		}
		if !here() {
			return TrainObservation{}, errTrain
		}
		at := o.Now().UTC()
		head, err := git("rev-parse", "--verify", "HEAD")
		if err != nil {
			return TrainObservation{}, errTrain
		}
		status, err := git("status", "--porcelain", "--untracked-files=all")
		if err != nil {
			return TrainObservation{}, errTrain
		}
		// A commit or another container in between: the two answers are not of one state.
		if again, err := git("rev-parse", "--verify", "HEAD"); err != nil || again != head || !here() {
			return TrainObservation{}, errTrain
		}
		if head = strings.TrimSpace(head); !gitCommitSHARe.MatchString(head) {
			return TrainObservation{}, errTrain
		}
		v := TrainObservation{Head: head, Result: "pass", At: at}
		if strings.TrimSpace(status) != "" {
			v.Result = "fail"
		}
		return v, nil
	}
}
