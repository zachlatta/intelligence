package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Deploy verification (README, V2 workflow runs, Deploy verification; doc 04 §2.3 d). A repository
// that deploys on every push to its base branch declares where its deploy says which commit it runs
// (gates.yaml's deploy_version_url). After a V2 run lands, the runner polls that URL until it
// reports the landed commit (or a later commit that has it), for up to deploy_timeout, then runs the
// checks marked smoke: true against the deploy. On a failure the repository's deploy_on_failure
// decides: report (the default) says so; auto_revert also leaves a commit that reverts the landed
// range, which the land service lands like any other.

// What a repository's deploy verification does when the deploy fails (deploy_on_failure).
const (
	DeployReport     = "report"      // say so: the run's orchestrator reports it (the default)
	DeployAutoRevert = "auto_revert" // revert the landed range through the land service, then fail the run
)

// Limits on a deploy verification.
const (
	DefaultDeployTimeout = 30 * time.Minute
	MaxDeployTimeout     = 2 * time.Hour
	DefaultDeployPoll    = 15 * time.Second
	maxVersionBody       = 64 << 10
)

// DeployConfig is how a repository's deploy is verified after a land.
type DeployConfig struct {
	VersionURL   string        `json:"versionUrl"`
	Timeout      time.Duration `json:"timeout"`
	OnFailure    string        `json:"onFailure"`
	SmokeTimeout time.Duration `json:"smokeTimeout,omitempty"` // the smoke checks' timeouts together
}

// deployConfig reads the deploy_ keys of a gates.yaml: nil when it sets none.
func deployConfig(top map[string]string, checks []GateCheck) (*DeployConfig, error) {
	var smoke time.Duration
	for _, c := range checks {
		if c.Smoke {
			if c.Public {
				return nil, fmt.Errorf("%s: a check is smoke or public, not both", c.Name)
			}
			smoke += c.Timeout
		}
	}
	raw := top["deploy_version_url"]
	if raw == "" {
		if top["deploy_timeout"] != "" || top["deploy_on_failure"] != "" || smoke > 0 {
			return nil, errors.New("deploy_timeout, deploy_on_failure and smoke checks need deploy_version_url: where the deploy says which commit it runs")
		}
		return nil, nil
	}
	if raw == SelfDeployURL {
		// The Intelligence server itself, asked through the run's agent socket: never reverted by
		// itself, since a revert would land on the very server whose deploy failed.
		if top["deploy_on_failure"] == DeployAutoRevert {
			return nil, fmt.Errorf("deploy_version_url %s reports a failure, never reverts it: drop deploy_on_failure: auto_revert", SelfDeployURL)
		}
	} else if u, err := url.Parse(raw); err != nil || (u.Scheme != "https" && (u.Scheme != "http" || !loopbackHost(u.Hostname()))) || u.Host == "" || u.User != nil {
		// The run reaches the deploy only through the gateway's CONNECT tunnel, which carries https:
		// plain http is for a loopback address alone.
		return nil, fmt.Errorf("deploy_version_url %q: want an https URL (http only on a loopback address) or %s", raw, SelfDeployURL)
	}
	d := &DeployConfig{VersionURL: raw, Timeout: DefaultDeployTimeout, OnFailure: DeployReport, SmokeTimeout: smoke}
	if v := top["deploy_timeout"]; v != "" {
		t, err := time.ParseDuration(v)
		if err != nil || t < time.Second || t > MaxDeployTimeout {
			return nil, fmt.Errorf("deploy_timeout %q: want a duration up to %s, like 30m", v, MaxDeployTimeout)
		}
		d.Timeout = t
	}
	switch v := top["deploy_on_failure"]; v {
	case "":
	case DeployReport, DeployAutoRevert:
		d.OnFailure = v
	default:
		return nil, fmt.Errorf("deploy_on_failure %q: want report or auto_revert", v)
	}
	return d, nil
}

// The Intelligence server's own deploy (README, Deploy verification (V2)). Its /healthz is private
// to its own network, which a run's gateway proxy does not reach, and must not. So a repository
// whose deploy is the Intelligence server itself names SelfDeployURL as its deploy_version_url, and
// the runner asks the run's agent socket instead: the host forwards SelfHealthRoute, a fixed GET with
// nothing of the run's, to the /healthz of the server it already reports to. No address, URL or
// credential comes from the run.
const (
	SelfDeployURL   = "intelligence:healthz" // gates.yaml's deploy_version_url for the Intelligence server itself
	SelfHealthRoute = "/v2/server-health"    // the agent socket's route to the server's /healthz
)

// pollSelf asks the server's /healthz through the run's agent socket. It returns the version the
// server reports, and an error unless it answered 200 with status ok and its database ok; a server
// that runs a version but is not healthy gives both.
func pollSelf(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agent-socket"+SelfHealthRoute, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("the run's agent socket: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxVersionBody))
	if err != nil {
		return "", err
	}
	var h healthSummary // the agent socket's re-encoded summary (agentProxy.serverHealth)
	if json.Unmarshal(b, &h) != nil || (h.Status == "" && h.Version == "") {
		// The agent socket's own refusal or failure (a host message, never the upstream's body).
		var sock struct {
			Message string `json:"message"`
		}
		if resp.StatusCode/100 != 2 && json.Unmarshal(b, &sock) == nil && sock.Message != "" {
			return "", fmt.Errorf("the run's agent socket answered %d: %s", resp.StatusCode, reportedVersion(sock.Message))
		}
		if resp.StatusCode/100 != 2 {
			return "", fmt.Errorf("the server's /healthz answered %d: %s", resp.StatusCode, reportedVersion(string(b)))
		}
		return "", fmt.Errorf("the server's /healthz answered 200 with what is not the server's health: %s", reportedVersion(string(b)))
	}
	version := strings.TrimSpace(h.Version)
	switch {
	case resp.StatusCode/100 != 2:
		return version, fmt.Errorf("the server's /healthz answered %d: %s", resp.StatusCode, h.Status)
	case h.Status != "ok":
		return version, fmt.Errorf("the server is not healthy: %s", h.Status)
	case h.Database != "ok":
		return version, fmt.Errorf("the server is not healthy: database %s", h.Database)
	}
	return version, nil
}

// selfClient reaches the run's agent socket (EnvAgentSock in env) and nothing else.
func selfClient(env []string) *http.Client {
	sock := envOf(env, EnvAgentSock)
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if sock == "" {
				return nil, errors.New("no agent socket (" + EnvAgentSock + ")")
			}
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
		DisableKeepAlives: true, // each poll dials again: a restarted host serves a new socket
	}}
}

// loopbackHost says host is localhost or a loopback address.
func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// The outcome of a deploy verification.
const (
	VerifyVerified    = "verified"     // the deploy reported the landed commit and every smoke check passed
	VerifyTimedOut    = "timed_out"    // the deploy never reported the landed commit in time
	VerifySmokeFailed = "smoke_failed" // a required smoke check failed against the deploy
	VerifyNone        = "none"         // the landed commit's gates.yaml declares no deploy verification
)

// VerifyResultName is the result `runner verify` writes in its out directory.
const VerifyResultName = "verify.json"

// VerifyResult is what the server keeps of a deploy verification.
type VerifyResult struct {
	Outcome  string        `json:"outcome"`
	Sha      string        `json:"sha"` // the landed commit
	URL      string        `json:"url,omitempty"`
	Policy   string        `json:"policy,omitempty"`
	Seen     string        `json:"seen,omitempty"` // the version the deploy last reported (a commit id, or the start of its answer)
	Polls    int           `json:"polls"`
	WaitedMS int64         `json:"waitedMs"`
	Checks   []GateOutcome `json:"checks,omitempty"` // the smoke checks
	Detail   string        `json:"detail,omitempty"`
	Revert   string        `json:"revert,omitempty"`  // auto_revert: a commit, on the landed one, that reverts Reverts
	Reverts  string        `json:"reverts,omitempty"` // base..landed
	// NoRevert says why auto_revert made no revert commit.
	NoRevert string `json:"noRevert,omitempty"`
}

// Failed says the deploy did not verify.
func (r VerifyResult) Failed() bool {
	return r.Outcome == VerifyTimedOut || r.Outcome == VerifySmokeFailed
}

// VerifyOptions: Base is the base branch's commit the land rebased on; Base..Sha is what an
// auto_revert reverts ("" or Sha: the land pushed nothing of its own).
type VerifyOptions struct {
	Sha      string
	Base     string
	Branch   string
	Remote   string // where to fetch a later deployed commit from; "" is origin
	Scratch  string // a directory for the smoke checks' scratch worktree, outside the checkout
	Client   *http.Client
	Interval time.Duration // between polls; zero: DefaultDeployPoll
	Timeout  time.Duration // zero: the repository's deploy_timeout

	now func() time.Time // the clock of the timeout in tests; nil: time.Now
}

// RunVerify verifies the deploy of o.Sha from the checkout repo. The error is for a verification
// that could not run at all; a deploy that failed is in the result.
func RunVerify(ctx context.Context, env []string, repo string, o VerifyOptions) (VerifyResult, error) {
	res := VerifyResult{Sha: o.Sha}
	if !shaRE.MatchString(o.Sha) || (o.Base != "" && !shaRE.MatchString(o.Base)) {
		return res, errors.New("verify needs a commit's id")
	}
	if !ValidBranch(o.Branch) {
		return res, fmt.Errorf("%q is not a branch name", o.Branch)
	}
	if o.Scratch == "" {
		return res, errors.New("verify needs a scratch directory")
	}
	if _, err := git(ctx, env, repo, "rev-parse", "--verify", "--quiet", o.Sha+"^{commit}"); err != nil {
		return res, fmt.Errorf("commit %s is not in the checkout", short(o.Sha))
	}
	cfg, _, err := gatesConfigAt(ctx, env, repo, o.Sha)
	if err != nil {
		return res, err
	}
	if cfg.Deploy == nil {
		res.Outcome, res.Detail = VerifyNone, "the landed commit's "+GatesFile+" declares no deploy_version_url"
		return res, nil
	}
	d := *cfg.Deploy
	res.URL, res.Policy = d.VersionURL, d.OnFailure
	timeout := d.Timeout
	if o.Timeout > 0 {
		timeout = o.Timeout
	}
	interval := o.Interval
	if interval <= 0 {
		interval = DefaultDeployPoll
	}
	self := d.VersionURL == SelfDeployURL
	client := o.Client
	switch {
	case self:
		// Only ever the run's agent socket, whatever client the caller gave.
		client = selfClient(env)
	case client == nil:
		client = &http.Client{Timeout: 30 * time.Second, Transport: proxyTransport(env)}
	}
	poll := func() (string, error) { return pollVersion(ctx, client, d.VersionURL) }
	if self {
		poll = func() (string, error) { return pollSelf(ctx, client) }
	}
	remote := o.Remote
	if remote == "" {
		remote = "origin"
	}
	now := o.now
	if now == nil {
		now = time.Now
	}
	start := now()
	deadline := start.Add(timeout)
	fetched := map[string]bool{}
	var lastErr string
	for {
		res.Polls++
		body, err := poll()
		if err != nil {
			lastErr = err.Error()
			if body != "" {
				// It runs something, but is not healthy: what it runs is the record.
				res.Seen = reportedVersion(body)
			}
		} else {
			lastErr = ""
			if m := versionMatch(body, o.Sha); m != "" {
				res.Seen = m
				break
			}
			res.Seen = reportedVersion(body)
			if later := laterDeploy(ctx, env, repo, remote, o, body, fetched); later != "" {
				res.Seen = later
				break
			}
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		left := deadline.Sub(now())
		if left <= 0 {
			res.WaitedMS = now().Sub(start).Milliseconds()
			res.Outcome = VerifyTimedOut
			res.Detail = fmt.Sprintf("%s never reported %s in %s (%d %s)", d.VersionURL, short(o.Sha), timeout, res.Polls, plural(res.Polls, "poll", "polls"))
			switch {
			case lastErr != "":
				res.Detail += "; the last poll failed: " + Redact(lastErr)
			case res.Seen != "":
				res.Detail += "; it last reported " + res.Seen
			}
			return revertIfAsked(ctx, env, repo, o, res)
		}
		wait := interval
		if wait > left {
			wait = left
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return res, ctx.Err()
		case <-t.C:
		}
	}
	res.WaitedMS = now().Sub(start).Milliseconds()
	smoke := cfg.smokeChecks()
	if len(smoke) == 0 {
		res.Outcome = VerifyVerified
		res.Detail = fmt.Sprintf("%s reported %s", d.VersionURL, res.Seen)
		if self {
			res.Detail = fmt.Sprintf("the Intelligence server reported %s, healthy (status ok, database ok)", res.Seen)
		}
		return res, nil
	}
	out, ok, err := runSmoke(ctx, env, repo, o, d, smoke)
	if err != nil {
		return res, err
	}
	res.Checks = out
	if ok {
		res.Outcome = VerifyVerified
		res.Detail = fmt.Sprintf("%s reported %s and every smoke check passed", d.VersionURL, res.Seen)
		return res, nil
	}
	res.Outcome = VerifySmokeFailed
	res.Detail = fmt.Sprintf("%s reported %s, and a smoke check failed against it", d.VersionURL, res.Seen)
	return revertIfAsked(ctx, env, repo, o, res)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// proxyTransport is an HTTP transport that goes through the HTTPS_PROXY of env (the run's network
// reaches only the gateway, whose CONNECT port the run's git uses too).
func proxyTransport(env []string) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	p := envOf(env, "HTTPS_PROXY")
	if p == "" {
		p = envOf(env, "https_proxy")
	}
	if pu, err := url.Parse(p); p != "" && err == nil {
		// The gateway's proxy port only tunnels (CONNECT), so only https goes through it.
		t.Proxy = func(req *http.Request) (*url.URL, error) {
			if req.URL.Scheme != "https" {
				return nil, nil
			}
			return pu, nil
		}
	} else {
		t.Proxy = nil
	}
	return t
}

func pollVersion(ctx context.Context, client *http.Client, u string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json, text/plain;q=0.9, */*;q=0.5")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxVersionBody))
	if err != nil {
		return "", err
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("%s answered %d", u, resp.StatusCode)
	}
	return string(b), nil
}

var hexTokenRE = regexp.MustCompile(`[0-9a-f]+`)

// versionTokens are the runs of hex digits in body that could be a commit's id: 7 to 64 long.
func versionTokens(body string) []string {
	var out []string
	for _, t := range hexTokenRE.FindAllString(strings.ToLower(body), -1) {
		if len(t) >= 7 && len(t) <= 64 {
			out = append(out, t)
		}
	}
	return out
}

// versionMatch is the token of body that names sha (the whole id or at least 7 of its first digits),
// or "".
func versionMatch(body, sha string) string {
	for _, t := range versionTokens(body) {
		if strings.HasPrefix(sha, t) {
			return t
		}
	}
	return ""
}

// reportedVersion is what the deploy said it runs, for the record: its first full commit id, else
// its first shorter one, else the start of its answer.
func reportedVersion(body string) string {
	toks := versionTokens(body)
	for _, t := range toks {
		if shaRE.MatchString(t) {
			return t
		}
	}
	if len(toks) > 0 {
		return toks[0]
	}
	s := strings.Join(strings.Fields(cleanOutput(body)), " ")
	if len(s) > 80 {
		s = s[:80] + "…"
	}
	return s
}

// laterDeploy is a full commit id in body that has o.Sha (another land deployed on top of this
// one), fetching the base branch once for an id the checkout does not have; "" when there is none.
func laterDeploy(ctx context.Context, env []string, repo, remote string, o VerifyOptions, body string, fetched map[string]bool) string {
	for _, t := range versionTokens(body) {
		if !shaRE.MatchString(t) {
			continue
		}
		if _, err := git(ctx, env, repo, "cat-file", "-e", t+"^{commit}"); err != nil && !fetched[t] {
			fetched[t] = true
			_, _ = git(ctx, env, repo, "fetch", "--quiet", "--no-tags", remote, "+refs/heads/"+o.Branch+":refs/remotes/origin/"+o.Branch)
		}
		if _, err := git(ctx, env, repo, "merge-base", "--is-ancestor", o.Sha, t); err == nil {
			return t
		}
	}
	return ""
}

// runSmoke runs the smoke checks on a scratch checkout of o.Sha, told the deploy's URL and commit.
func runSmoke(ctx context.Context, env []string, repo string, o VerifyOptions, d DeployConfig, smoke []GateCheck) ([]GateOutcome, bool, error) {
	scratch := o.Scratch
	if err := os.RemoveAll(scratch); err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(filepath.Dir(scratch), 0o700); err != nil {
		return nil, false, err
	}
	_, _ = git(ctx, env, repo, "worktree", "prune")
	if _, err := git(ctx, env, repo, "worktree", "add", "--detach", "--force", scratch, o.Sha); err != nil {
		return nil, false, err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, _ = git(cctx, env, repo, "worktree", "remove", "--force", scratch)
		_ = os.RemoveAll(scratch)
		_, _ = git(cctx, env, repo, "worktree", "prune")
	}()
	out, ok := runCheckList(ctx, withEnv(env, "INTELLIGENCE_GATE_SHA="+o.Sha, "INTELLIGENCE_DEPLOY_SHA="+o.Sha,
		"INTELLIGENCE_DEPLOY_URL="+d.VersionURL), scratch, smoke)
	return out, ok, nil
}

// revertIfAsked leaves, under the auto_revert policy, a commit on o.Sha whose tree is o.Base's:
// the revert of everything the land pushed, for the land service to land.
func revertIfAsked(ctx context.Context, env []string, repo string, o VerifyOptions, res VerifyResult) (VerifyResult, error) {
	if res.Policy != DeployAutoRevert {
		return res, nil
	}
	if o.Base == "" || o.Base == o.Sha {
		res.NoRevert = "the land pushed no commit of its own: there is nothing to revert"
		return res, nil
	}
	if _, err := git(ctx, env, repo, "merge-base", "--is-ancestor", o.Base, o.Sha); err != nil {
		res.NoRevert = fmt.Sprintf("%s is not on %s: the landed range is not known", short(o.Base), short(o.Sha))
		return res, nil
	}
	rng := o.Base + ".." + o.Sha
	subjects, err := git(ctx, env, repo, "log", "--format=%h %s", rng)
	if err != nil {
		return res, err
	}
	tree, err := git(ctx, env, repo, "rev-parse", o.Base+"^{tree}")
	if err != nil {
		return res, err
	}
	msg := fmt.Sprintf("Revert %s..%s: the deploy failed its verification\n\n%s\n\nIntelligence's land service reverts what landed:\n\n%s\n",
		short(o.Base), short(o.Sha), firstLine(res.Detail), subjects)
	sha, err := gitInput(ctx, env, repo, msg, "commit-tree", tree, "-p", o.Sha, "-F", "-")
	if err != nil {
		return res, fmt.Errorf("making the revert commit: %w", err)
	}
	// A ref keeps the commit until the land service has landed it.
	if _, err := git(ctx, env, repo, "update-ref", "refs/intelligence/reverts/"+o.Sha[:12], sha); err != nil {
		return res, err
	}
	res.Revert, res.Reverts = sha, rng
	return res, nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// gitInput runs git with stdin and returns its trimmed standard output.
func gitInput(ctx context.Context, env []string, dir, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args[:min(1, len(args))], ""), err, Redact(lastLines(strings.TrimSpace(errb.String()), 10)))
	}
	return strings.TrimSpace(out.String()), nil
}

// ReadVerifyResult reads a `runner verify` result from dir.
func ReadVerifyResult(dir string) (VerifyResult, error) {
	var r VerifyResult
	b, err := os.ReadFile(filepath.Join(dir, VerifyResultName))
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil || !shaRE.MatchString(r.Sha) || r.Outcome == "" {
		return r, errors.New("not a verify result")
	}
	return r, nil
}

// mainVerify is `intelligence runner verify --sha SHA [--base SHA] --out DIR`.
func mainVerify(ctx context.Context, c *Config, sha, base, out string) (VerifyResult, error) {
	dir := c.checkoutDir()
	if dir == "" {
		return VerifyResult{}, errors.New("this run has no repository")
	}
	env := c.gitEnv()
	if c.GitName != "" && c.GitEmail != "" {
		env = withEnv(env, "GIT_AUTHOR_NAME="+c.GitName, "GIT_AUTHOR_EMAIL="+c.GitEmail,
			"GIT_COMMITTER_NAME="+c.GitName, "GIT_COMMITTER_EMAIL="+c.GitEmail)
	}
	res, err := RunVerify(ctx, env, dir, VerifyOptions{Sha: sha, Base: base, Branch: landBranch(ctx, c, dir),
		Scratch: filepath.Join(c.Work, ".verify", sha[:12])})
	if err != nil {
		return res, err
	}
	b, err := json.Marshal(res)
	if err != nil {
		return res, err
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		return res, err
	}
	return res, writeFileAtomic(filepath.Join(out, VerifyResultName), b, 0o600)
}

// verifyArgs reads `runner verify`'s flags.
func verifyArgs(args []string) (sha, base, out string, ok bool) {
	for i := 0; i+1 < len(args); i += 2 {
		switch v := args[i+1]; args[i] {
		case "--sha":
			sha = v
		case "--base":
			base = v
		case "--out":
			out = v
		default:
			return "", "", "", false
		}
	}
	ok = len(args)%2 == 0 && shaRE.MatchString(sha) && (base == "" || shaRE.MatchString(base)) && filepath.IsAbs(out)
	return sha, base, filepath.Clean(out), ok
}
