package cli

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

	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// AgentTokenCLIUsage is `intelligence agent-token`'s help.
const AgentTokenCLIUsage = `usage: intelligence agent-token <command> [...]

Ask Zach for a temporary agent approval token, then approve, deny or answer workflow runs, or
approve, reject, edit or withdraw proposals with it on his behalf, and, only if he grants it,
launch runs of the workflows he selects or create new workflows, within the scope, actions and
time he allows (README, Agent approval tokens).

  request --scope all|repo|workflow|workflows|run|bot|model_group|provider [--repo <path>|.|origin|<host/owner/name>]
          [--workflow <id>[,<id>...]]... [--run <id>]
          [--bot <slug or id>] [--model-group <token or id>] [--provider <name>]
          --actions approve,deny,input,launch,create,proposal-approve,proposal-reject,proposal-edit,proposal-withdraw,proposal-approve-privileged,proposal-auto-approve,proposal-auto-approve-privileged,bot_edit,bot_delete,bot_unarchive,bot_routine_edit,model_group_edit,plan_edit
          [--launch-repo <repo>]...
          [--ttl 1h] [--reason <text>|@<file>|-] [--wait <duration>]
                                ask with this host's key; prints the approval URL to give Zach. The
                                scope is inferred from --repo, --workflow or --run when --scope is
                                left out: several workflows (repeat --workflow or separate ids with
                                commas) are one workflows scope, which Zach reviews as a list and
                                may grant in part. launch starts runs of exactly those workflows;
                                --launch-repo (repeatable) asks to launch only in those
                                repositories. create makes new workflows and non-primary bots.
                                bot_edit edits any bot (model/model group, runtime, primary, PDW
                                capabilities, files, routines), says which hosts bots may run on
                                (intelligence hosts bot-turns), and requires --scope all.
                                bot_delete archives/deletes bots and requires --scope all.
                                bot_unarchive brings archived bots back, which bot_delete does not
                                allow, and requires --scope all. proposal-auto-approve has your own
                                proposals to start runs in scope apply as you file them (intelligence
                                workflow propose --auto-approve), and proposal-auto-approve-privileged
                                your workflow changes too; both need a repository or named workflows,
                                not --scope all.
                                bot_routine_edit (with --bot), model_group_edit (with --model-group) and
                                plan_edit (with --provider) are for the routines of one bot, one model
                                group and one provider's plan, and nothing else; propose files the
                                change. With --scope all each covers them all. All asked
                                actions start checked in Zach's review; he may uncheck any. --repo names
                                exactly one repository: . is this checkout's path (what a V1 run's selected checkout matches), origin its remote
                                as host/owner/name (what a V2 run's repository URL matches); a bare
                                name such as widget, or alpha/widget without its host, is refused.
                                --ttl is a duration
                                (90m, 8h, 7d; at most 30d) from when Zach approves. --wait claims the
                                token once he approves, waiting up to that long
  claim   <id> [--wait <duration>]
                                fetch the token once Zach approved it (shown once): it is saved, mode
                                600, in ~/.config/intelligence/agent-tokens/<id>.token, never printed
  status                        the token's scope, actions and expiry
  approve --run <id> [--text <text>|@<file>|-] [--hold 'land after run <id> lands']
                                approve the run's sign-off step (needs approve). The approval stays good when
                                main moves: never send a run back only to rebase. --hold has the run wait for
                                another one: "land after run <id> lands" or "land after run <id>'s watch ends",
                                never a time
  deny    --run <id> [--text <text>|@<file>|-]   deny what the waiting run asked (needs deny)
  reply   --run <id> --text <text>|@<file>|-     answer the run's ask without approving (needs input)
  input   --run <id> --text <text>|@<file>|-     send a live run more input (needs input)
  cancel  --run <id> (` + workflow.CancelOptions + `)  cancel a live run this token started (needs launch)
  hand    --run <id> --to <bot>  give a live run this token started to a bot, which then answers its
                                questions and sign-offs with the session it has (needs launch). Without
                                one they wait on Zach at once when this token may not answer them
  raise-cap  --run <id> --to <tokens>  raise the token cap of a V2 run this token started, up to 300M
                                (needs launch): one that waits for its budget goes on, with its work
  launch  --workflow <id> --input <text>|@<file>|- [--repo <repo>] [--owner-bot <bot>] [--idempotency-key <key>]
                                start a run of a selected workflow (needs launch), as the Workflows
                                page would: its sign-off steps still apply. One key starts at most
                                one run: the CLI makes a key and retries a failed send with it, and
                                a retry with the same key answers the first run
  create  <file>|-  [--idempotency-key <key>]
                                create a workflow from JSON {"name", "description", "definition"}
                                (needs create). It starts no run and cannot have an email, voice
                                memo or API trigger, secrets or explicit PDW write access. A separate
                                proposal-auto-approve grant can start it in the granted repository
  propose <file>|-              change a bot's routine, a model group or a provider's plan, from the same JSON as
                                intelligence workflow propose: applied at once when the token allows exactly
                                that (bot_routine_edit, model_group_edit or plan_edit), else refused
  proposal approve  --proposal <id>
                                approve a pending proposal in scope (needs proposal-approve;
                                workflow/schedule/secret/token changes also need
                                proposal-approve-privileged; never approves a proposal its own
                                agent or bot filed or edited, one with no filer on record (filed
                                through MCP or PDW, or without PASEO_AGENT_ID), or one that
                                declares secret slots)
  proposal reject   --proposal <id> --why <text>|@<file>|-
                                reject a pending proposal in scope with a recorded reason
                                (needs proposal-reject)
  proposal edit     --proposal <id> [--summary <text>|@<file>|-] [--input <text>|@<file>|-]
                    [--repo <repo> | --clear-repo] [--proposed-state <file>|@<file>|-]
                                edit a pending proposal as a new revision, resetting any prior
                                approval (needs proposal-edit)
  proposal withdraw --proposal <id> --why <text>|@<file>|-
                                withdraw any pending proposal in scope with a recorded reason
                                (needs proposal-withdraw)
  revoke                        end the token now

A token covers both workflow runs and proposals, only for the actions and scope Zach grants:
approving a sign-off step, denying what a waiting run asked, replying to an ask, sending a live
run more input, launching selected workflows, creating new ones, and approving, rejecting,
editing, or withdrawing proposals in scope. A token never approves a pending proposal its own agent or
bot filed or edited, never approves proposals that create or change a workflow, schedule, secret,
or token unless Zach separately grants proposal-approve-privileged, never issues secrets,
approves tokens, or answers a run waiting on secrets or one whose ask is blocked by credential,
money, destructive or security: those stay with Zach in Intelligence. Text that looks like a secret is
stored encrypted as one, not sent as text, and the answer then says so.

The token comes from INTELLIGENCE_AGENT_TOKEN, --token-file <path>, --token <request id>, or the
only token saved in ~/.config/intelligence/agent-tokens. --run takes a prefix of the id. What you
send reaches the orchestrator as this agent's, with Zach's token, never as Zach's own words.

Every use but status and revoke says who made it, or is refused: your Paseo agent (PASEO_AGENT_ID),
else your Claude Code session (CLAUDE_CODE_SESSION_ID), else your Codex one (CODEX_THREAD_ID).`

// AgentTokenCLI runs `intelligence agent-token args...` and returns its exit code. sleep waits
// between claims (time.Sleep; tests pass their own).
func AgentTokenCLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client, sleep func(time.Duration)) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s\n", err, AgentTokenCLIUsage)
		return 2
	}
	if len(args) == 0 {
		return usage(errors.New("want request, claim, status, approve, deny, reply, input, cancel, launch, create, propose, proposal or revoke"))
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
	case workflow.AgentTokenApprove, workflow.AgentTokenDeny, "reply", workflow.AgentTokenInput, workflow.AgentTokenCancel, workflow.AgentTokenHand, workflow.AgentTokenRaiseCap:
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		runRef := fs.String("run", "", "")
		text := fs.String("text", "", "")
		why := fs.String("why", "", "")
		hold := fs.String("hold", "", "")
		to := fs.String("to", "", "")
		var outcome cancelFlags
		if cmd == workflow.AgentTokenCancel {
			outcome.flags(fs)
		}
		tokenFile := fs.String("token-file", "", "")
		tokenID := fs.String("token", "", "")
		if err := fs.Parse(rest); err != nil {
			return usage(err)
		}
		if fs.NArg() > 0 {
			return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
		}
		if *hold != "" && cmd != workflow.AgentTokenApprove {
			return usage(errors.New("--hold goes with approve"))
		}
		ref := strings.ToLower(strings.TrimSpace(*runRef))
		if ref == "" {
			return usage(fmt.Errorf("%s needs --run <id>", cmd))
		}
		tf := textFlags{stdin: stdin}
		if err := tf.resolve("--text", text); err != nil {
			return usage(err)
		}
		if err := tf.resolve("--why", why); err != nil {
			return usage(err)
		}
		body := *text
		if body == "" {
			body = *why
		}
		if (cmd == "reply" || cmd == workflow.AgentTokenInput) && strings.TrimSpace(body) == "" {
			return usage(fmt.Errorf("%s needs --text", cmd))
		}
		if named := cmd == workflow.AgentTokenHand || cmd == workflow.AgentTokenRaiseCap; named != (*to != "") || named && body != "" {
			return usage(errors.New("hand needs --run <id> --to <bot>, raise-cap --run <id> --to <tokens>, and nothing else takes --to"))
		} else if named {
			body = *to
		}
		if cmd == workflow.AgentTokenCancel {
			if err := tf.resolve("--dropped-because", &outcome.DroppedBecause); err != nil {
				return usage(err)
			}
			if err := outcome.checkCLI(); err != nil {
				return usage(err)
			}
			body = outcome.Reason(body)
		}
		for _, w := range tf.warnings {
			fmt.Fprintln(stderr, w)
		}
		token, _, err := c.token(*tokenFile, *tokenID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return c.print(c.do(http.MethodPost, "/api/agent-token/runs/"+ref+"/"+cmd, token, outcome.runActionBody(body, *hold, "")))
	case workflow.AgentTokenLaunch:
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		wf := fs.String("workflow", "", "")
		input := fs.String("input", "", "")
		repo := fs.String("repo", "", "")
		owner := fs.String("owner-bot", "", "")
		idem := fs.String("idempotency-key", "", "")
		tokenFile := fs.String("token-file", "", "")
		tokenID := fs.String("token", "", "")
		if err := fs.Parse(rest); err != nil {
			return usage(err)
		}
		if fs.NArg() > 0 {
			return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
		}
		id := strings.ToLower(strings.TrimSpace(*wf))
		if id == "" {
			return usage(errors.New("launch needs --workflow <id>"))
		}
		tf := textFlags{stdin: stdin}
		if err := tf.resolve("--input", input); err != nil {
			return usage(err)
		}
		if strings.TrimSpace(*input) == "" {
			return usage(errors.New("launch needs --input"))
		}
		for _, w := range tf.warnings {
			fmt.Fprintln(stderr, w)
		}
		token, _, err := c.token(*tokenFile, *tokenID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		key, err := idempotencyKeyOr(*idem)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		r := *repo
		if r != "" {
			r = repoOf(c.ctx, r, c.getenv("PWD"))
		}
		return c.print(c.retrying("/api/agent-token/workflows/"+id+"/runs", token, key, workflow.AgentTokenLaunchRequest{Input: *input, Repo: r, OwnerBot: *owner}))
	case workflow.AgentTokenCreate:
		if len(rest) == 0 || (strings.HasPrefix(rest[0], "-") && rest[0] != "-") {
			return usage(errors.New("create needs a JSON file, @<file> or - for standard input"))
		}
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		idem := fs.String("idempotency-key", "", "")
		tokenFile := fs.String("token-file", "", "")
		tokenID := fs.String("token", "", "")
		if err := fs.Parse(rest[1:]); err != nil {
			return usage(err)
		}
		var b []byte
		var err error
		switch src := strings.TrimPrefix(rest[0], "@"); src {
		case "-":
			b, err = io.ReadAll(io.LimitReader(stdin, 4<<20))
		default:
			b, err = os.ReadFile(src)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		var body json.RawMessage
		if err := json.Unmarshal(b, &body); err != nil {
			fmt.Fprintf(stderr, "create: the workflow is not JSON: %v\n", err)
			return 1
		}
		token, _, err := c.token(*tokenFile, *tokenID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		key, err := idempotencyKeyOr(*idem)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return c.print(c.retrying("/api/agent-token/workflows", token, key, body))
	case "propose":
		return c.proposeAlone(rest, stdin, usage)
	case "proposal":
		return c.proposal(rest, stdin, usage)
	}
	return usage(fmt.Errorf("unknown command %q", cmd))
}

// proposeAlone files the change in a JSON file with the token, and no host key.
func (c agentTokenClient) proposeAlone(args []string, stdin io.Reader, usage func(error) int) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") && args[0] != "-" {
		return usage(errors.New("propose needs a JSON file, @<file> or - for standard input"))
	}
	fs := flag.NewFlagSet("propose", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	tokenFile, tokenID := fs.String("token-file", "", ""), fs.String("token", "", "")
	if err := fs.Parse(args[1:]); err != nil {
		return usage(err)
	}
	var b []byte
	var err error
	if src := strings.TrimPrefix(args[0], "@"); src == "-" {
		b, err = io.ReadAll(io.LimitReader(stdin, 4<<20))
	} else {
		b, err = os.ReadFile(src)
	}
	if err == nil && !json.Valid(b) {
		err = errors.New("propose: the change is not JSON")
	}
	var token string
	if err == nil {
		token, _, err = c.token(*tokenFile, *tokenID)
	}
	if err != nil {
		fmt.Fprintln(c.stderr, err)
		return 1
	}
	return c.print(c.do(http.MethodPost, "/api/agent-token/proposals", token, json.RawMessage(b)))
}

func (c agentTokenClient) proposal(args []string, stdin io.Reader, usage func(error) int) int {
	if len(args) == 0 {
		return usage(errors.New("proposal needs approve, reject, edit or withdraw"))
	}
	sub, rest := strings.ToLower(strings.TrimSpace(args[0])), args[1:]
	switch sub {
	case "approve", "reject", "edit", "withdraw":
	default:
		return usage(fmt.Errorf("unknown proposal command %q: want approve, reject, edit or withdraw", sub))
	}
	fs := flag.NewFlagSet("proposal "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	propRef := fs.String("proposal", "", "")
	why := fs.String("why", "", "")
	summary := fs.String("summary", "", "")
	input := fs.String("input", "", "")
	repo := fs.String("repo", "", "")
	clearRepo := fs.Bool("clear-repo", false, "")
	proposedState := fs.String("proposed-state", "", "")
	tokenFile := fs.String("token-file", "", "")
	tokenID := fs.String("token", "", "")
	if err := fs.Parse(rest); err != nil {
		return usage(err)
	}
	if fs.NArg() > 0 {
		return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	ref := strings.ToLower(strings.TrimSpace(*propRef))
	if ref == "" {
		return usage(fmt.Errorf("proposal %s needs --proposal <id>", sub))
	}
	token, _, err := c.token(*tokenFile, *tokenID)
	if err != nil {
		fmt.Fprintln(c.stderr, err)
		return 1
	}
	tf := textFlags{stdin: stdin}
	switch sub {
	case "approve":
		return c.print(c.do(http.MethodPost, "/api/agent-token/proposals/"+ref+"/approve", token, struct{}{}))
	case "reject", "withdraw":
		if err := tf.resolve("--why", why); err != nil {
			return usage(err)
		}
		for _, w := range tf.warnings {
			fmt.Fprintln(c.stderr, w)
		}
		if strings.TrimSpace(*why) == "" {
			return usage(fmt.Errorf("proposal %s needs --why <text>|@<file>|-", sub))
		}
		return c.print(c.do(http.MethodPost, "/api/agent-token/proposals/"+ref+"/"+sub, token, map[string]string{"reason": *why}))
	case "edit":
		req := map[string]any{}
		if visited["summary"] {
			if err := tf.resolve("--summary", summary); err != nil {
				return usage(err)
			}
			req["summary"] = *summary
		}
		if visited["input"] {
			if err := tf.resolve("--input", input); err != nil {
				return usage(err)
			}
			req["input"] = *input
		}
		if *clearRepo {
			req["repo"] = ""
		} else if visited["repo"] {
			r := *repo
			if r != "" {
				r = repoOf(c.ctx, r, c.getenv("PWD"))
			}
			req["repo"] = r
		}
		if visited["proposed-state"] {
			raw := *proposedState
			if err := tf.resolve("--proposed-state", &raw); err != nil {
				return usage(err)
			}
			var st json.RawMessage
			if err := json.Unmarshal([]byte(raw), &st); err != nil {
				fmt.Fprintf(c.stderr, "proposal edit: --proposed-state is not JSON: %v\n", err)
				return 1
			}
			req["proposedState"] = st
		}
		for _, w := range tf.warnings {
			fmt.Fprintln(c.stderr, w)
		}
		if len(req) == 0 {
			return usage(errors.New("proposal edit needs at least one of --summary, --input, --repo, --clear-repo or --proposed-state"))
		}
		return c.print(c.do(http.MethodPost, "/api/agent-token/proposals/"+ref+"/edit", token, req))
	}
	return 1
}

type agentTokenClient struct {
	ctx            context.Context
	getenv         func(string) string
	stdout, stderr io.Writer
	client         *http.Client
	sleep          func(time.Duration)
	approval       string // an agent approval token shown beside the host's key (AgentTokenHeader)
	provenTurn     string // the bot's turn it runs in, and
	turnKey        string // the key that proves it (workflow.BotTurnKeyHeader); "" when the host has none
	botTurn        string // the bot's turn it runs in, shown with this host's key beside a token (HostKeyHeader)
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
	return c.doKeyed(method, path, auth, "", body)
}

// retrying POSTs body to path with the token and Idempotency-Key key, sending it again (same key)
// up to three times when it did not get through or the server failed, so a launch or creation
// whose answer was lost is never made twice.
func (c agentTokenClient) retrying(path, token, key string, body any) agentTokenAnswer {
	var a agentTokenAnswer
	for attempt := range 3 {
		if attempt > 0 {
			c.sleep(time.Duration(attempt) * 2 * time.Second)
		}
		a = c.doKeyed(http.MethodPost, path, token, key, body)
		if a.err == nil && a.status < 500 {
			return a
		}
	}
	return a
}

// idempotencyKeyOr is key, or a fresh random one when key is empty.
func idempotencyKeyOr(key string) (string, error) {
	if key = strings.TrimSpace(key); key != "" {
		return workflow.CleanIdempotencyKey(key)
	}
	return workflow.RandomSecret("iapt-launch-")
}

func (c agentTokenClient) doKeyed(method, path, auth, idem string, body any) agentTokenAnswer {
	server, key, err := hostConfig(c.getenv)
	if err != nil {
		return agentTokenAnswer{err: err}
	}
	// Only a token's use, and asking for one, may name a session outside Paseo: a bot's turn has its own agent.
	agent := strings.TrimSpace(c.getenv("PASEO_AGENT_ID"))
	if auth != "" || c.approval != "" || path == "/api/agent-tokens" {
		agent = caller.FromEnv(c.getenv)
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
	if auth != "" { // through an agent socket there is none: the host adds its own
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	req.Header.Set("User-Agent", caller.UserAgent)
	if agent != "" {
		req.Header.Set(workflow.AgentHeader, agent)
	}
	if c.approval != "" {
		req.Header.Set(workflow.AgentTokenHeader, c.approval)
	}
	if c.turnKey != "" {
		req.Header.Set(workflow.BotTurnHeader, c.provenTurn)
		req.Header.Set(workflow.BotTurnKeyHeader, c.turnKey)
	}
	if c.botTurn != "" {
		req.Header.Set(workflow.HostKeyHeader, key)
		req.Header.Set(workflow.BotTurnHeader, c.botTurn)
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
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
	var wfs, launchRepos listFlag
	fs.Var(&wfs, "workflow", "")
	fs.Var(&launchRepos, "launch-repo", "")
	run := fs.String("run", "", "")
	one := map[string]*string{workflow.AgentTokenScopeBot: fs.String("bot", "", ""), workflow.AgentTokenScopeModelGroup: fs.String("model-group", "", ""), workflow.AgentTokenScopeProvider: fs.String("provider", "", "")}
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
	sc, value, workflows, err := settingsScopeOf(*scope, one, *repo != "" || len(wfs) > 0 || *run != "")
	if err == nil && value == "" {
		sc, value, workflows, err = agentTokenScopeOf(c.ctx, *scope, *repo, wfs, *run, c.getenv("PWD"))
	}
	if err != nil {
		return usage(err)
	}
	*scope = sc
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
	a := c.do(http.MethodPost, "/api/agent-tokens", "", workflow.AgentTokenRequest{
		Scope: *scope, ScopeValue: value, Workflows: workflows, Actions: strings.Split(*actions, ","), TTL: *ttl, Reason: *reason,
		LaunchRepos: launchRepos.resolved(c.ctx, c.getenv("PWD")),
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

// settingsScopeOf is the scope that --bot, --model-group or --provider (one, by its scope) names, with an empty
// value when none is given. others says that another scope's flag is.
func settingsScopeOf(scope string, one map[string]*string, others bool) (string, string, []string, error) {
	sc, value := "", ""
	for s, v := range one {
		if *v == "" {
			continue
		}
		if value != "" || others || scope != "" && scope != s {
			return "", "", nil, errors.New("give one scope: only one of --repo, --workflow, --run, --bot, --model-group and --provider")
		}
		sc, value = s, *v
	}
	return sc, value, nil, nil
}

// agentTokenScopeOf is the scope a request's flags name: --scope as given, else inferred from the
// one of --repo (its repository, repoOf from pwd), --workflow (one: workflow; several: workflows)
// and --run given; with its value or workflow selection.
func agentTokenScopeOf(ctx context.Context, scope, repo string, wfs []string, run, pwd string) (string, string, []string, error) {
	given := 0
	for _, v := range []string{repo, strings.Join(wfs, ","), run} {
		if v != "" {
			given++
		}
	}
	if given > 1 {
		return "", "", nil, errors.New("give only one of --repo, --workflow and --run")
	}
	value := ""
	var workflows []string
	switch {
	case repo != "":
		value = repoOf(ctx, repo, pwd)
		if scope == "" {
			scope = workflow.AgentTokenScopeRepo
		}
	case len(wfs) == 1 && scope != workflow.AgentTokenScopeWorkflows:
		value = wfs[0]
		if scope == "" {
			scope = workflow.AgentTokenScopeWorkflow
		}
	case len(wfs) > 0:
		workflows = wfs
		if scope == "" {
			scope = workflow.AgentTokenScopeWorkflows
		}
	case run != "":
		value = run
		if scope == "" {
			scope = workflow.AgentTokenScopeRun
		}
	}
	if scope == "" {
		return "", "", nil, errors.New("request needs --scope (all for every run) or one of --repo, --workflow, --run, --bot, --model-group and --provider")
	}
	return scope, value, workflows, nil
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
		if err := json.Unmarshal(a.body, &out); err != nil || !strings.HasPrefix(out.Token, workflow.AgentTokenPrefix) {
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

// listFlag is a repeatable flag whose values may also be comma-separated.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }

func (l *listFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			*l = append(*l, part)
		}
	}
	return nil
}

// resolved is each repository as repoOf names it (., origin or a directory resolved here).
func (l listFlag) resolved(ctx context.Context, pwd string) []string {
	var out []string
	for _, r := range l {
		out = append(out, repoOf(ctx, r, pwd))
	}
	return out
}
