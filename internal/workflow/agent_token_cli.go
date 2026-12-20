package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// AgentTokenCLIUsage is `intelligence agent-token`'s help.
const AgentTokenCLIUsage = `usage: intelligence agent-token <command> [...]

Ask Zach for a temporary agent approval token, then approve, deny or answer workflow runs with it
on his behalf, only within the scope, actions and time he allows (README, Agent approval tokens).

  request --scope all|repo|workflow|run [--repo <path>|.|origin|<host/owner/name>] [--workflow <id>] [--run <id>]
          --actions approve,deny,input [--ttl 1h] [--reason <text>|@<file>|-] [--wait <duration>]
                                ask with this host's key; prints the approval URL to give Zach. The
                                scope is inferred from --repo, --workflow or --run when --scope is
                                left out. --repo names exactly one repository: . is this checkout's
                                path (what a V1 run's selected checkout matches), origin its remote
                                as host/owner/name (what a V2 run's repository URL matches); a bare
                                name such as widget, or alpha/widget without its host, is refused.
                                --ttl is a duration
                                (90m, 8h, 7d; at most 30d) from when Zach approves. --wait claims the
                                token once he approves, waiting up to that long
  claim   <id> [--wait <duration>]
                                fetch the token once Zach approved it (shown once): it is saved, mode
                                600, in ~/.config/intelligence/agent-tokens/<id>.token, never printed
  status                        the token's scope, actions and expiry
  approve --run <id> [--text <text>|@<file>|-]   approve the run's sign-off step (needs approve)
  deny    --run <id> [--text <text>|@<file>|-]   deny what the waiting run asked (needs deny)
  reply   --run <id> --text <text>|@<file>|-     answer the run's ask without approving (needs input)
  input   --run <id> --text <text>|@<file>|-     send a live run more input (needs input)
  revoke                        end the token now

A token covers only these decisions on workflow runs: approving a sign-off step, denying what a
waiting run asked, replying to an ask, and sending a live run more input. It never approves or
rejects proposals (workflow changes, run proposals, schedules) and never answers a run waiting on
secrets: those stay with Zach in Intelligence.

The token comes from INTELLIGENCE_AGENT_TOKEN, --token-file <path>, --token <request id>, or the
only token saved in ~/.config/intelligence/agent-tokens. --run takes a prefix of the id. What you
send reaches the orchestrator as this agent's, with Zach's token, never as Zach's own words.`

// AgentTokenCLI runs `intelligence agent-token args...` and returns its exit code. sleep waits
// between claims (time.Sleep; tests pass their own).
func AgentTokenCLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client, sleep func(time.Duration)) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s\n", err, AgentTokenCLIUsage)
		return 2
	}
	if len(args) == 0 {
		return usage(errors.New("want request, claim, status, approve, deny, reply, input or revoke"))
	}
	if agentSock(getenv) != "" {
		fmt.Fprintln(stderr, "intelligence agent-token does not work inside a run's container: its agent socket serves only the run's own moves")
		return 1
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	c := agentTokenClient{ctx: ctx, getenv: getenv, stdout: stdout, stderr: stderr, client: client, sleep: sleep}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "request":
		return c.request(rest, stdin, usage)
	case "claim":
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			return usage(errors.New("claim needs the request's id"))
		}
		fs := flag.NewFlagSet("claim", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		wait := fs.Duration("wait", 0, "")
		if err := fs.Parse(rest[1:]); err != nil {
			return usage(err)
		}
		return c.claim(rest[0], *wait)
	case "status", "revoke":
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		tokenFile := fs.String("token-file", "", "")
		tokenID := fs.String("token", "", "")
		if err := fs.Parse(rest); err != nil {
			return usage(err)
		}
		token, path, err := c.token(*tokenFile, *tokenID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if cmd == "status" {
			return c.print(c.do(http.MethodGet, "/api/agent-token", token, nil))
		}
		code := c.print(c.do(http.MethodPost, "/api/agent-token/revoke", token, struct{}{}))
		if code == 0 && path != "" {
			_ = os.Remove(path)
		}
		return code
	case AgentTokenApprove, AgentTokenDeny, "reply", AgentTokenInput:
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		runRef := fs.String("run", "", "")
		text := fs.String("text", "", "")
		tokenFile := fs.String("token-file", "", "")
		tokenID := fs.String("token", "", "")
		if err := fs.Parse(rest); err != nil {
			return usage(err)
		}
		if fs.NArg() > 0 {
			return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
		}
		ref := strings.ToLower(strings.TrimSpace(*runRef))
		if ref == "" {
			return usage(fmt.Errorf("%s needs --run <id>", cmd))
		}
		tf := textFlags{stdin: stdin}
		if err := tf.resolve("--text", text); err != nil {
			return usage(err)
		}
		if (cmd == "reply" || cmd == AgentTokenInput) && strings.TrimSpace(*text) == "" {
			return usage(fmt.Errorf("%s needs --text", cmd))
		}
		for _, w := range tf.warnings {
			fmt.Fprintln(stderr, w)
		}
		token, _, err := c.token(*tokenFile, *tokenID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return c.print(c.do(http.MethodPost, "/api/agent-token/runs/"+ref+"/"+cmd, token, map[string]string{"text": *text}))
	}
	return usage(fmt.Errorf("unknown command %q", cmd))
}

type agentTokenClient struct {
	ctx            context.Context
	getenv         func(string) string
	stdout, stderr io.Writer
	client         *http.Client
	sleep          func(time.Duration)
}

// agentTokenDir is where claim secrets and tokens are kept, mode 700.
func agentTokenDir(getenv func(string) string) string {
	return filepath.Join(getenv("HOME"), ".config", "intelligence", "agent-tokens")
}

type agentTokenAnswer struct {
	status int
	body   []byte
	err    error
}

// do sends body (JSON) to path on the server, authorised by auth: a token, or "" for the host key.
func (c agentTokenClient) do(method, path, auth string, body any) agentTokenAnswer {
	server, key, err := hostConfig(c.getenv)
	if err != nil {
		return agentTokenAnswer{err: err}
	}
	if auth == "" {
		auth = key
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(c.ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(server, "/")+path, rd)
	if err != nil {
		return agentTokenAnswer{err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+auth)
	if agent := strings.TrimSpace(c.getenv("PASEO_AGENT_ID")); agent != "" {
		req.Header.Set(AgentHeader, agent)
	}
	resp, err := HostClient(c.getenv, c.client).Do(req)
	if err != nil {
		return agentTokenAnswer{err: err}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return agentTokenAnswer{status: resp.StatusCode, body: b}
}

func (a agentTokenAnswer) message() string {
	var out struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(a.body, &out) != nil || out.Message == "" {
		return strings.TrimSpace(string(a.body))
	}
	return out.Message
}

// print shows the answer's message, on stdout for a 2xx, else on stderr with the status.
func (c agentTokenClient) print(a agentTokenAnswer) int {
	if a.err != nil {
		fmt.Fprintln(c.stderr, a.err)
		return 1
	}
	if a.status/100 != 2 {
		fmt.Fprintf(c.stderr, "%s (%d %s)\n", a.message(), a.status, http.StatusText(a.status))
		return 1
	}
	fmt.Fprintln(c.stdout, a.message())
	return 0
}

func (c agentTokenClient) request(args []string, stdin io.Reader, usage func(error) int) int {
	fs := flag.NewFlagSet("request", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scope := fs.String("scope", "", "")
	repo := fs.String("repo", "", "")
	wf := fs.String("workflow", "", "")
	run := fs.String("run", "", "")
	actions := fs.String("actions", "", "")
	ttl := fs.String("ttl", "1h", "")
	reason := fs.String("reason", "", "")
	wait := fs.Duration("wait", 0, "")
	if err := fs.Parse(args); err != nil {
		return usage(err)
	}
	if fs.NArg() > 0 {
		return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	given := 0
	for _, v := range []string{*repo, *wf, *run} {
		if v != "" {
			given++
		}
	}
	if given > 1 {
		return usage(errors.New("give only one of --repo, --workflow and --run"))
	}
	value := ""
	switch {
	case *repo != "":
		value = repoOf(c.ctx, *repo, c.getenv("PWD"))
		if *scope == "" {
			*scope = AgentTokenScopeRepo
		}
	case *wf != "":
		value = *wf
		if *scope == "" {
			*scope = AgentTokenScopeWorkflow
		}
	case *run != "":
		value = *run
		if *scope == "" {
			*scope = AgentTokenScopeRun
		}
	}
	if *scope == "" {
		return usage(errors.New("request needs --scope (all for every run) or one of --repo, --workflow and --run"))
	}
	if *actions == "" {
		return usage(errors.New("request needs --actions, some of approve, deny and input"))
	}
	tf := textFlags{stdin: stdin}
	if err := tf.resolve("--reason", reason); err != nil {
		return usage(err)
	}
	for _, w := range tf.warnings {
		fmt.Fprintln(c.stderr, w)
	}
	a := c.do(http.MethodPost, "/api/agent-tokens", "", AgentTokenRequest{
		Scope: *scope, ScopeValue: value, Actions: strings.Split(*actions, ","), TTL: *ttl, Reason: *reason,
	})
	if a.err != nil || a.status != http.StatusCreated {
		return c.print(a)
	}
	var out struct {
		ID          string `json:"id"`
		ApprovalURL string `json:"approvalURL"`
		ClaimSecret string `json:"claimSecret"`
	}
	if err := json.Unmarshal(a.body, &out); err != nil || out.ID == "" || out.ClaimSecret == "" {
		fmt.Fprintf(c.stderr, "unexpected answer: %s\n", a.body)
		return 1
	}
	dir := agentTokenDir(c.getenv)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintln(c.stderr, err)
		return 1
	}
	if err := os.WriteFile(filepath.Join(dir, out.ID+".claim"), []byte(out.ClaimSecret+"\n"), 0o600); err != nil {
		fmt.Fprintln(c.stderr, err)
		return 1
	}
	fmt.Fprintf(c.stdout, "Asked Zach for agent approval token %s. He approves or denies it at:\n%s\n", out.ID, out.ApprovalURL)
	if *wait <= 0 {
		fmt.Fprintf(c.stdout, "Once he approves: intelligence agent-token claim %s [--wait 30m]\n", out.ID)
		return 0
	}
	return c.claim(out.ID, *wait)
}

// repoOf is the repository --repo names: for ".", or a directory inside a checkout, the
// checkout's main repository (a worktree's too), as a V1 run's selected checkout names it; for
// "origin", the URL of this checkout's origin remote, as a V2 run's repository URL names it;
// otherwise raw itself, which the server refuses unless it names exactly one repository.
func repoOf(ctx context.Context, raw, pwd string) string {
	if raw == "origin" {
		out, err := exec.CommandContext(ctx, "git", "-C", pwd, "remote", "get-url", "origin").Output()
		if err != nil {
			return raw
		}
		return strings.TrimSpace(string(out))
	}
	dir := raw
	if raw == "." || strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") {
		dir = filepath.Join(pwd, raw)
	}
	if !filepath.IsAbs(dir) {
		return raw
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return filepath.Clean(dir)
	}
	common := strings.TrimSpace(string(out))
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	return filepath.Clean(dir)
}

func (c agentTokenClient) claim(id string, wait time.Duration) int {
	dir := agentTokenDir(c.getenv)
	claimPath := filepath.Join(dir, filepath.Base(id)+".claim")
	b, err := os.ReadFile(claimPath)
	if err != nil {
		fmt.Fprintf(c.stderr, "no claim secret for %s on this host (%v): only the agent that asked can claim it\n", id, err)
		return 1
	}
	deadline := time.Now().Add(wait)
	for {
		a := c.do(http.MethodPost, "/api/agent-tokens/"+id+"/claim", "", map[string]string{"claimSecret": strings.TrimSpace(string(b))})
		if a.err == nil && a.status == http.StatusAccepted {
			if wait <= 0 || time.Now().After(deadline) {
				fmt.Fprintf(c.stderr, "%s; claim it again once he decides: intelligence agent-token claim %s --wait 30m\n", a.message(), id)
				return 1
			}
			c.sleep(5 * time.Second)
			continue
		}
		if a.err != nil || a.status != http.StatusOK {
			return c.print(a)
		}
		var out struct {
			Token     string    `json:"token"`
			ExpiresAt time.Time `json:"expiresAt"`
			Message   string    `json:"message"`
		}
		if err := json.Unmarshal(a.body, &out); err != nil || !strings.HasPrefix(out.Token, AgentTokenPrefix) {
			fmt.Fprintln(c.stderr, "unexpected answer to the claim")
			return 1
		}
		tokenPath := filepath.Join(dir, filepath.Base(id)+".token")
		if err := os.WriteFile(tokenPath, []byte(out.Token+"\n"), 0o600); err != nil {
			fmt.Fprintln(c.stderr, err)
			return 1
		}
		_ = os.Remove(claimPath)
		fmt.Fprintf(c.stdout, "%s, expiring %s; saved to %s\n", out.Message, out.ExpiresAt.UTC().Format(time.RFC3339), tokenPath)
		return 0
	}
}

// token is the agent approval token to use and the file it came from ("" for the environment).
func (c agentTokenClient) token(file, id string) (string, string, error) {
	if t := strings.TrimSpace(c.getenv("INTELLIGENCE_AGENT_TOKEN")); t != "" && file == "" && id == "" {
		return t, "", nil
	}
	dir := agentTokenDir(c.getenv)
	switch {
	case file != "":
	case id != "":
		file = filepath.Join(dir, filepath.Base(id)+".token")
	default:
		matches, _ := filepath.Glob(filepath.Join(dir, "*.token"))
		switch len(matches) {
		case 0:
			return "", "", errors.New("no agent approval token here: ask for one with intelligence agent-token request, then claim it")
		case 1:
			file = matches[0]
		default:
			return "", "", fmt.Errorf("%d agent approval tokens are saved in %s: choose one with --token <id>", len(matches), dir)
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", "", fmt.Errorf("agent approval token: %w", err)
	}
	return strings.TrimSpace(string(b)), file, nil
}
