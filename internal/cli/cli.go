package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// CLIUsage is `intelligence workflow`'s help.
const CLIUsage = `usage: intelligence workflow <move> --run <id> [...]

The agents of a workflow run move it with these, on the run's host:

  answer    --run <id> --channel email --message-id <id> [--sent-at <RFC3339 or RFC5322>] [--thread-id <id>] [--checked]
  answer    --run <id> --steered-to <run id> [--reason <text>|@<file>|-] [--sent-at <handover time>]   another run took the request; its answer counts
  answer    --run <id> --not-needed <reason>|@<file>|-   no answer is due (not a request)
  project   --run <id> <directory>|none   the project finder's answer
  summarize --run <id> --summary <text>|@<file>|-   save a short task summary without moving the run
  status    --run <id> --now <sentence>|@<file>|- [--eta <RFC3339>] [--waiting-on <who>] [--paused]   report current activity without advancing;
                                       --paused (with --waiting-on) says the run has stopped for now, until it reports again without it, moves or is told to go on
  next      --run <id> [--summary <text>|@<file>|-] [--report <file>] [--recheck]
                                       this step is done; prints the next step (after the last, finishes the run).
                                       Leaving a V2 run's gate needs its mechanical checks and a review passing at the
                                       current commit; --recheck runs failed checks again at the same commit (a flaky failure).
                                       Leaving a V1 run's gate (next, skip or done) needs a passing review of its exact work, the
                                       commit in its worktree; with no commits of its own, the report named with --report
  review    --run <id> pass|fail [--gate <step id>] [--report <file>] [--summary <text>|@<file>|-]
                                       a gate's reviewer records its verdict on the run's current work, from its worktree with
                                       everything committed; refused for the orchestrator, any agent that worked on a build step
                                       and any agent one of those started. In a V1 run, --gate names the gate, also before the
                                       run reaches it, --report the report of a run with no commits of its own, and a fail
                                       sends the run back to its build step. At a land step (any run): the verdict of the
                                       review that land asked to run again
  review    --run <id> --train <release id> --request <id> pass|fail --summary <text>
                                       the verdict of the second review of this run's change that its release asked for, by a
                                       fresh sub-agent whose first message has that request. The summary is on the command line, not in a file
  land      --run <id> [--test '<command>']
                                       at the land step, before any push. In a V1 run's worktree, with everything
                                       committed: fetches, rebases, makes sure the repository's checks passed, compares the result with
                                       the commit the sign-off approved, and says that the merge queue has the change (do not
                                       push: a message says when it landed, or why not), to push, to have the review run again
                                       with the sign-off kept, or that the run went back to its sign-off step. It pushes
                                       nothing. It uploads the signed commits for the queue if the server lacks them. The checks: public ones always run. For the others it takes a recorded pass of the same files. After a
                                       rebase it runs them itself, on this machine. For the approved commit on an unmoved
                                       base with no recorded pass it refuses and starts none: record one with checks first.
                                       With required non-public checks, land ignores extra --test commands. Verify any
                                       additional AGENTS.md tests on the rebased result before pushing.
                                       One that declares no checks (.intelligence/gates.yaml, or make test in
                                       its AGENTS.md) needs --test, its normal test command: land runs it on the rebased
                                       commit and decides nothing until it has. A V2 run (no --test): the merge queue lands it, or else the land service lands the run's commit (one run of a repository
                                       at a time: rebase, recheck, compare, public checks, push); it says where it stands
  land      --run <id> --tag gateway-v<N>
                                       at the land step, in a V1 run's worktree: publish the one annotated release tag that
                                       this run's sign-off approved (ask --tag), at a commit that already landed. It checks
                                       the landing, CI, main, live and a dry run again, uses the approval up, pushes once
                                       without force and records what the remote has. It lands no branch, and a branch's
                                       approval does not count. With a push whose result is not known it only reads the remote
  land      --run <id> --train           only where a release host makes the merge queue's releases: hand it this signed change.
                                       Everywhere else land without --train does it, while the queue lands
  checks    [--test '<command>']        before a V1 run's sign-off, in its worktree, with everything committed: runs the
                                       repository's checks and records a pass there, for this commit's files with these
                                       commands. land takes that pass and does not run them again; it takes no approval, and
                                       no suite run by hand, for one. Use it in place of that suite. A failed or stopped run
                                       records nothing, nor one past a check's time limit, which includes its wait for the
                                       host's test slot. Tests whose pass is recorded do not run again. --test adds a required command
                                       alongside the declared checks. An identical required command runs once.
  back      --run <id> <step id> --why <text>|@<file>|-
  skip      --run <id> --why <text>|@<file>|- [--report <file>]
  ask       --run <id> --note <file>|- [--secret "<name>[: <purpose>]"]... [--multiline-secret "<name>[: <purpose>]"]...
            [--blocked-by destructive|credential|security|money|scope-change|other [--why <one line>|@<file>|-]]
            [--choice "<key>=<short text>"]...
                                       ask Zach (Markdown). At a sign-off step, ask from the run's worktree with everything
                                       committed: the approval is of that commit. Each --secret is a password field on the ask: Intelligence keeps
                                       the value encrypted, fetchable with the run's host key (never in events or
                                       transcripts); fetch it with intelligence secret env or get --to-file (multiline:
                                       a text area, for a PEM key). A credential ask (--blocked-by credential, or a note
                                       naming a password, token, code or key) always gets a Credential password field
                                       even without --secret. When an input pre-approved the run, an ask needs
                                       --blocked-by (a --secret counts as credential), shown to Zach above the note;
                                       without it the ask is refused: decide, record it, and continue.
                                       --choice, 2 to 6 times: when you offer answers to pick from (A, B or C), give each
                                       here too. Zach gets a button with its whole text (at most 80 characters), and a tap
                                       replies with exactly that text, so make it clear by itself; the note still says
                                       what each means. He can always type instead. Not at a sign-off step, nor with
                                       --for-step, --secret or --blocked-by credential
            [--for-step <later step id>] [--solo '<why>']
                                       --for-step: ask now for what a later step needs that only Zach can give (a token,
                                       a login, access, a paid account); the run keeps running and waits on it only if it
                                       reaches that step unanswered.
                                       --solo, at a sign-off step: the change goes in a train of its own in the
                                       merge queue, and why
            [--tag gateway-v<N> --target <commit> --reviewed-main <commit> --reviewed-live <commit> [--intervening <commit>]...]
                                       at a sign-off step, in a V1 run's worktree: ask to publish one release tag at a commit
                                       that already landed, and no change. Whole commit ids. --intervening names each commit
                                       of main after the landed one
  done      --run <id> [--summary <text>|@<file>|-]  finish the run now
  fail      --run <id> --why <text>|@<file>|- [--blocked-by credential]
                                       --blocked-by credential: a login is missing; on a burst devbox the run goes back,
                                       once, to its own host and carries on there instead of failing
  cancel    --run <id> (` + workflow.CancelOptions + `)   the human asked to stop this run
  suggest   --run <id> <group_token> [--exclude <provider/model>]  record a fresh suggestion without moving
  suggest   <group> [--host <host>] [--exclude <provider/model,...>] [--json]
                                       outside a run: a model from a model group (its token, such as
                                       s_tier_model, its name or its id) for an agent to launch, with its
                                       launch settings; ranks this host's candidates unless --host names another.
                                       Not inside a V2 run's container: there, use suggest --run <id> <group_token>
  claim     --run <id> <link or name>      claim a deliverable before building; refused, naming the run, when a live run holds it
  base-check --run <id>                  before a gate tests the diff, in the run's worktree: fetches origin and checks whether
                                       the branch conflicts with its base branch, lacks a rename of paths it changes, or is far
                                       behind; a stale branch at such a gate goes back to the build step for a rebase at once
                                       (next and skip carry the same check)
  landed    --run <id> --range <base>..<pushed>
                                       after this run pushed to the base branch itself, as land told it to or in a
                                       workflow with no land step (never for what the merge queue landed), in its worktree:
                                       tells the other live runs on the repository what landed, so their builders rebase now
  landed    --run <id> --by <run id> | --nothing '<why>'
                                       for commits this run made and did not push: the run that landed them (its landing
                                       must be recorded), or why nothing was to land. A run cannot finish while it has
                                       commits its base branch lacks and neither is said
  live-check --run <id> --done '<what was seen>' [--link <url>]
  live-check --run <id> --open '<what to check>' --owner <bot or person> --by <RFC3339 or duration>
                                       how the landed change does live: a run whose code landed finishes only after one of these
                                       (one that only pushed straight to its base branch, only if its workflow has a land step)
  live-check --close <check id> --result '<what was seen>' [--link <url>]
                                       close an open check, of any run, from any of the account's hosts. Open ones:
                                       intelligence sql 'SELECT * FROM workflow_live_checks_open ORDER BY due_at'
  steer     --run <id> --into <run id> --note <file>|- [--deliverable <link or name>]
                                       hand this request to the live run on the same deliverable; finishes this run

  input     --run <id> --text <text>|@<file>|-
                                       send any live run of this account more input, as an agent on this host: its
                                       orchestrator reads it (Markdown) as this agent's, never Zach's. --run takes a
                                       prefix of the id. Refused during a human sign-off, while the run waits on Zach's
                                       reply, for a finished run, and past 10 agent inputs per run per hour. Read the
                                       run first with read-only SQL (intelligence sql -h)
  input     --standing --expires <RFC3339 or duration> [--workflow <id>] [--repo <dir>] --text <text>|@<file>|-
                                       propose an account-level standing input that applies to matching runs created
                                       while it is active; takes effect only after the owner approves it in the browser

  saved-work --run <id> --out <file>   on the home host of a run that stopped on its way off a burst devbox: write the
                                       branch Intelligence keeps of it to a new git bundle

  propose <file.json>|- [--auto-approve] [--token <id>] [--token-file <path>] [--idempotency-key <key>] [--turn <id>]
                                      propose a workflow change or run; prints its approval URL, and a
                                      warning when the run names a burst devbox, which has no PDW or vault login
                                      It is applied at once (status applied) when an agent approval token (named, or in
                                      $INTELLIGENCE_AGENT_TOKEN) or, in a bot's turn, the bot's session covers it, and
                                      waits for the owner otherwise. --auto-approve refuses it instead of waiting;
                                      --auto-approve=false has the owner review it all the same. A retry with one key
                                      files it once
                                      Also a model group ({"operation": "model_group_update", "modelGroupId": "<id or
                                      token>", "modelGroup": {"name"?, "members"?}, "summary"}, _create or _delete) and
                                      a provider's plan ({"operation": "plan_update", "plan": {"provider", "enabled"}, "summary"})
  withdraw <id> --reason <text>|@<file>|-        withdraw your pending proposal with a reason
  answer-proposal --proposal <id> --question <id> --note <file>|- [--reopen]
                                      post a dispatched question's Markdown answer

Free-text flags (--summary, --why, --now, --reason, --not-needed, --nothing, --done, --open, --result, --text) take literal text, @<file>, or - for standard input.
Text with $, backticks or ! goes in single quotes or through - or @<file>, because double quotes let the shell eat $569.
It reaches the server with this host's key (HOST_SERVER and the key, as the host client has them).
To read runs, their events, steps and agents, use read-only SQL: intelligence sql -h.`

// CLI runs `intelligence workflow args...` and returns its exit code.
func CLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client) int {
	if len(args) > 0 && args[0] == handOverCommand { // ask starts it (merge_queue_cli.go)
		return handOverCLI(ctx, args[1:], getenv, stderr, client)
	}
	if len(args) > 0 && args[0] == "checks" {
		return checksCLI(ctx, args[1:], getenv, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "saved-work" {
		return savedWorkCLI(ctx, args[1:], getenv, stdout, stderr, client)
	}
	var body []byte
	var path string
	var warnings []string
	var err error
	rawOut := false
	var asked *workflow.SignoffChange // a V1 run's ask: the change it shows, for the merge queue
	if len(args) > 0 && args[0] == "suggest" && !hasRunFlag(args[1:]) {
		path, body, rawOut, err = parseGroupSuggestCLI(args[1:])
		if err == nil && agentSock(getenv) != "" {
			// The run's agent socket serves only that run's own routes (README, Run containers).
			var req workflow.ModelRequest
			_ = json.Unmarshal(body, &req)
			token := strings.Trim(req.Group, "{} ")
			if !workflow.GroupToken.MatchString("{{" + token + "}}") {
				token = "<group_token>"
			}
			err = fmt.Errorf("inside a run's container, ask with the run's id: intelligence workflow suggest --run <run id> %s", token)
		}
	} else if len(args) > 0 && args[0] == "answer" {
		path, body, warnings, err = parseAnswerCLI(args[1:], stdin)
	} else if len(args) > 0 && args[0] == "live-check" {
		path, body, warnings, err = parseLiveCheckCLI(args[1:], stdin, func(run string) *workflow.FinishReport {
			return repoFinish(ctx, run, false, getenv, client)
		})
	} else if len(args) > 0 && args[0] == "input" {
		path, body, warnings, err = parseInputCLI(args[1:], stdin)
		if err == nil && agentSock(getenv) != "" {
			fmt.Fprintln(stderr, "intelligence workflow input does not work inside a run's container: its agent socket serves only the run's own moves (to tell your own orchestrator something, use status or ask)")
			return 1
		}
	} else if len(args) > 0 && args[0] == "answer-proposal" {
		path, body, err = parseAnswerProposalCLI(args[1:], stdin)
	} else if len(args) > 0 && args[0] == "propose" {
		return proposeCLI(ctx, args[1:], getenv, stdin, stdout, stderr, client)
	} else if len(args) > 0 && args[0] == "withdraw" {
		path, body, warnings, err = parseWithdrawCLI(args, stdin)
	} else {
		var m moveRequest
		var run string
		m, run, warnings, err = parseCLI(args, stdin)
		if err == nil && m.Tag != nil {
			tags := newTagLander(getenv, stdout, stderr, client)
			if m.Move == "land" {
				return tags.land(ctx, run, m.Tag.Name)
			}
			if aerr := tags.ask(ctx, m.Tag); aerr != nil {
				fmt.Fprintf(stderr, "Not asked: %v\n", aerr)
				return 1
			}
		}
		if err == nil && (m.Move == "next" || m.Move == "skip") {
			// PWD: the shell's directory, the orchestrator's worktree
			m.Preflight = repoPreflight(ctx, getenv("PWD"))
		}
		if err == nil && (m.Move == "next" || m.Move == "skip" || m.Move == "base-check") {
			m.Base = repoBaseCheck(ctx, getenv("PWD"))
			if m.Base == nil && m.Move == "base-check" {
				err = errors.New("base-check runs in the run's worktree: a git checkout whose origin has its base branch")
			}
		}
		if err == nil && (m.Move == "done" || m.Move == "next" || m.Move == "skip" || m.Move == "steer" || m.By != "" || m.Nothing != "") {
			m.Finish = repoFinish(ctx, run, m.Move == "next" || m.Move == "skip", getenv, client)
		}
		if err == nil && m.Landed != nil {
			m.Landed, err = repoLandReport(ctx, getenv("PWD"), m.Landed)
		}
		if err == nil && m.Tag == nil && (m.Move == "ask" || m.Move == "review" || m.Move == "skip" || m.Train) {
			m.Change = repoChange(ctx, getenv("PWD"))
			if m.Move == "ask" && m.ForStep == "" && agentSock(getenv) == "" {
				asked = m.Change
			}
		}
		if err == nil && (m.Move == "next" || m.Move == "skip" || m.Move == "done" || m.Move == "review") {
			if agentSock(getenv) == "" { // a V2 run's host reads its commit itself
				var head *workflow.SignoffChange
				m.Work, head, err = readGateWork(ctx, getenv("PWD"), m.Report)
				if m.Move == "next" {
					m.Change = head // the commit a V1 gate passed, for a release (workflow/release_evidence.go)
				}
			} else if m.Report != "" {
				err = errors.New("--report is for a V1 run: a V2 run's review is of its commit")
			}
		}
		if err == nil && m.Test != "" && agentSock(getenv) != "" {
			err = errors.New("--test is for a V1 run: the land service runs the checks a V2 run's repository declares")
		}
		if err == nil && m.Move == "land" && !m.Train && agentSock(getenv) == "" {
			// A V2 run's land service checks its commit itself.
			var cerr error
			if m.Check, cerr = repoLandCheck(ctx, run, m.Test, getenv, stderr, client); cerr != nil {
				fmt.Fprintf(stderr, "Not checked: %v\n", cerr)
				return 1
			}
		}
		body, _ = json.Marshal(m)
		path = "/api/workflow-runs/" + run + "/moves"
		if m.Move == "suggest" {
			path = "/api/workflow-runs/" + run + "/suggestions"
			body, _ = json.Marshal(struct {
				Token   string   `json:"token"`
				Exclude []string `json:"exclude"`
			}{m.Token, strings.FieldsFunc(m.Exclude, func(r rune) bool { return r == ',' })})
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "%v\n\n%s\n", err, CLIUsage)
		return 2
	}
	for _, w := range warnings {
		fmt.Fprintln(stderr, w)
	}
	server, key, err := hostConfig(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+path, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	setHostKey(req, key)
	if agent := strings.TrimSpace(getenv("PASEO_AGENT_ID")); agent != "" {
		req.Header.Set(workflow.AgentHeader, agent)
	}
	resp, err := HostClient(getenv, client).Do(req)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		Message  string `json:"message"`
		Warning  string `json:"warning"`
		HandOver string `json:"handOver"` // the run, when this was its ask for a sign-off
	}
	if json.Unmarshal(b, &out) != nil || out.Message == "" {
		out.Message = strings.TrimSpace(string(b))
	}
	if resp.StatusCode/100 != 2 {
		fmt.Fprintf(stderr, "%s (%s)\n", out.Message, resp.Status)
		return 1
	}
	if out.Warning != "" {
		fmt.Fprintln(stderr, "Warning: "+out.Warning)
	}
	if rawOut {
		fmt.Fprintln(stdout, strings.TrimSpace(string(b)))
		return 0
	}
	fmt.Fprintln(stdout, out.Message)
	if asked != nil && uuidRe.MatchString(out.HandOver) {
		// The ask is made and answered: whatever comes of this, there is nothing for the agent to do.
		if exe, err := os.Executable(); err == nil {
			_ = startHandOver(exe, getenv, out.HandOver, *asked)
		}
	}
	return 0
}

// hasRunFlag reports whether args name a run with --run (or -run).
func hasRunFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if strings.HasPrefix(a, "-") && name == "run" {
			return true
		}
	}
	return false
}

// parseGroupSuggestCLI reads `suggest <group> [--host <host>] [--exclude <routes>] [--json]`: a
// model from a group for an agent outside any run.
func parseGroupSuggestCLI(args []string) (string, []byte, bool, error) {
	fs := flag.NewFlagSet("intelligence workflow suggest", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	host := fs.String("host", "", "rank this host's candidates (default: this host)")
	exclude := fs.String("exclude", "", "comma-separated provider/model routes to skip")
	asJSON := fs.Bool("json", false, "print the whole choice as JSON")
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return "", nil, false, err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return "", nil, false, errors.New("suggest needs one model group: its token (s_tier_model), name or id; add --run <id> inside a run")
	}
	body, _ := json.Marshal(workflow.ModelRequest{Group: pos[0], Host: *host, Exclude: strings.FieldsFunc(*exclude, func(r rune) bool { return r == ',' })})
	return "/api/model-suggestions", body, *asJSON, nil
}

// parseInputCLI reads `input --run <id> --text <text>|@<file>|-`: more input for a run, from an
// agent on this host (POST /api/workflow-runs/{id}/input with the host's key). The run's
// orchestrator reads it as this agent's input, not the human's.
func parseInputCLI(args []string, stdin io.Reader) (string, []byte, []string, error) {
	fs := flag.NewFlagSet("intelligence workflow input", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	run := fs.String("run", "", "the run's id, or a prefix of it")
	text := fs.String("text", "", "the input: text, @<file> or - for standard input")
	standing := fs.Bool("standing", false, "propose an account-level standing input for future runs")
	expires := fs.String("expires", "", "when the standing input expires (RFC 3339 or duration such as 24h or 7d)")
	wf := fs.String("workflow", "", "optional workflow UUID scope for --standing")
	repo := fs.String("repo", "", "optional repository directory or name scope for --standing")
	if err := fs.Parse(args); err != nil {
		return "", nil, nil, err
	}
	if fs.NArg() != 0 {
		return "", nil, nil, fmt.Errorf("input takes no argument %q: the text goes in --text", fs.Arg(0))
	}
	if *text == "" {
		return "", nil, nil, errors.New("input needs --text <text>|@<file>|-")
	}
	flags := textFlags{stdin: stdin}
	if err := flags.resolve("--text", text); err != nil {
		return "", nil, nil, err
	}
	if strings.TrimSpace(*text) == "" {
		return "", nil, nil, errors.New("input needs text")
	}
	if *standing {
		if *run != "" {
			return "", nil, nil, errors.New("input --standing does not take --run")
		}
		if strings.TrimSpace(*expires) == "" {
			return "", nil, nil, errors.New("input --standing needs --expires <RFC 3339 or duration>")
		}
		if *wf != "" && !uuidRe.MatchString(strings.TrimSpace(*wf)) {
			return "", nil, nil, errors.New("--workflow must be a UUID")
		}
		body, _ := json.Marshal(map[string]string{
			"text":       *text,
			"expires":    strings.TrimSpace(*expires),
			"workflowId": strings.TrimSpace(*wf),
			"repo":       strings.TrimSpace(*repo),
		})
		return "/api/workflow-standing-inputs", body, flags.warnings, nil
	}
	if *expires != "" || *wf != "" || *repo != "" {
		return "", nil, nil, errors.New("--expires, --workflow and --repo require --standing")
	}
	if !runPrefixArgRe.MatchString(*run) {
		return "", nil, nil, errors.New("input needs --run <run id or a prefix of it>")
	}
	body, _ := json.Marshal(map[string]string{"text": *text})
	return "/api/workflow-runs/" + strings.ToLower(*run) + "/input", body, flags.warnings, nil
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var commitRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// runPrefixArgRe is a run id or a prefix of one, as `workflow input --run` takes it.
var runPrefixArgRe = regexp.MustCompile(`^[0-9A-Za-z-]{1,36}$`)

func parseAnswerProposalCLI(args []string, stdin io.Reader) (string, []byte, error) {
	fs := flag.NewFlagSet("answer-proposal", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	proposal := fs.String("proposal", "", "")
	question := fs.Int64("question", 0, "")
	reopen := fs.Bool("reopen", false, "return a rejected proposal to review with this answer")
	note := fs.String("note", "", "")
	if err := fs.Parse(args); err != nil {
		return "", nil, err
	}
	if fs.NArg() != 0 || !uuidRe.MatchString(*proposal) || *question <= 0 || *note == "" {
		return "", nil, errors.New("answer-proposal needs --proposal <UUID> --question <positive id> --note <file>|-")
	}
	source := stdin
	if *note != "-" {
		f, err := os.Open(*note)
		if err != nil {
			return "", nil, err
		}
		defer f.Close()
		source = f
	}
	text, err := io.ReadAll(io.LimitReader(source, 20001))
	if err != nil {
		return "", nil, err
	}
	if len(text) > 20000 || strings.TrimSpace(string(text)) == "" {
		return "", nil, errors.New("answer must contain 1 to 20000 bytes")
	}
	body, _ := json.Marshal(map[string]any{"questionId": *question, "text": string(text), "reopen": *reopen})
	return "/api/workflow-proposals/" + *proposal + "/comments/agent", body, nil
}

func parseWithdrawCLI(args []string, stdin io.Reader) (string, []byte, []string, error) {
	var id, reason string
	fs := flag.NewFlagSet("withdraw", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&reason, "reason", "", "")
	rest := args[1:]
	for {
		if err := fs.Parse(rest); err != nil {
			return "", nil, nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		if id != "" {
			return "", nil, nil, errors.New("withdraw takes one proposal id")
		}
		id = fs.Arg(0)
		rest = fs.Args()[1:]
	}
	if id == "" || strings.ContainsAny(id, "/?#") || strings.TrimSpace(reason) == "" {
		return "", nil, nil, errors.New("withdraw needs <id> --reason <text>|@<file>|-")
	}
	text := textFlags{stdin: stdin}
	if err := text.resolve("--reason", &reason); err != nil {
		return "", nil, nil, err
	}
	b, _ := json.Marshal(map[string]string{"reason": reason})
	return "/api/workflow-proposals/" + id + "/withdraw", b, text.warnings, nil
}

const maxTextFlagBytes = 1 << 20

// textTooLongError is a text past maxTextFlagBytes, for a caller whose own limit is smaller.
type textTooLongError struct{ msg string }

func (e *textTooLongError) Error() string { return e.msg }

// textFlags resolves a command's free-text flags (readTextFlag), allowing standard input for at
// most one of them, and collects a warning for each literal value that looks shell-mangled.
type textFlags struct {
	stdin     io.Reader
	stdinUsed bool
	warnings  []string
}

// resolve replaces *dst, the flag's raw value, with its text.
func (t *textFlags) resolve(flagName string, dst *string) error {
	raw := *dst
	val, err := readTextFlag(flagName, raw, t.stdin, &t.stdinUsed)
	if err != nil {
		return err
	}
	*dst = val
	if w := eatenDollarWarning(flagName, raw, val); w != "" {
		t.warnings = append(t.warnings, w)
	}
	return nil
}

// eatenDollarRe matches tokens like " ,331", "(,003", or leading ",500" left when a shell expands
// $1, $2, etc. in double quotes (e.g. "$2,331" -> ",331").
var eatenDollarRe = regexp.MustCompile(`(?:^|[\s(\[])(,\d{3}(?:,\d{3})*(?:\.\d+)?)(?:[^\d]|$)`)

func eatenDollarWarning(flagName, raw, resolved string) string {
	if raw == "" || raw == "-" || strings.HasPrefix(raw, "@") {
		return ""
	}
	if m := eatenDollarRe.FindStringSubmatch(resolved); len(m) > 1 {
		return fmt.Sprintf("warning: %s contains %q, which looks like a shell-expanded dollar amount; quote with single quotes or pass via %s - or @<file>", flagName, m[1], flagName)
	}
	return ""
}

// readTextFlag resolves a free-text flag value: "-" reads standard input, "@<file>" reads that
// file, and anything else is used verbatim. Trailing CR/LF from stdin or a file is stripped so
// heredocs and editor-saved files work cleanly with single-line flags such as --now.
func readTextFlag(flagName, raw string, stdin io.Reader, stdinUsed *bool) (string, error) {
	if raw == "" {
		return "", nil
	}
	var src io.Reader
	var label string
	switch {
	case raw == "-":
		if stdinUsed != nil {
			if *stdinUsed {
				return "", errors.New("only one flag can read from standard input (-)")
			}
			*stdinUsed = true
		}
		if stdin == nil {
			return "", fmt.Errorf("%s: standard input is not available", flagName)
		}
		src = stdin
		label = "standard input"
	case strings.HasPrefix(raw, "@"):
		path := raw[1:]
		if path == "" {
			return "", fmt.Errorf("%s: missing file path after @", flagName)
		}
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", flagName, err)
		}
		defer f.Close()
		src = f
		label = path
	default:
		return raw, nil
	}
	b, err := io.ReadAll(io.LimitReader(src, maxTextFlagBytes+1))
	if err != nil {
		return "", fmt.Errorf("%s: %w", flagName, err)
	}
	if len(b) > maxTextFlagBytes {
		return "", &textTooLongError{fmt.Sprintf("%s: %s exceeds %d bytes", flagName, label, maxTextFlagBytes)}
	}
	text := strings.TrimRight(string(b), "\r\n")
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%s: %s is empty", flagName, label)
	}
	return text, nil
}

type moveFields = workflow.Move
type moveRequest struct {
	moveFields
	cancelFlags
}

// parseCLI reads a move and its run from args; flags may come before or after the positional argument.
// It also returns warnings to print about free-text flag values that look shell-mangled.
func parseCLI(args []string, stdin io.Reader) (moveRequest, string, []string, error) {
	if len(args) == 0 {
		return moveRequest{}, "", nil, errors.New("which move?")
	}
	m := moveRequest{moveFields: workflow.Move{Move: args[0]}}
	fs := flag.NewFlagSet("intelligence workflow "+args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	run := fs.String("run", "", "the run's id")
	fs.StringVar(&m.Summary, "summary", "", "")
	fs.StringVar(&m.Now, "now", "", "")
	fs.StringVar(&m.WaitingOn, "waiting-on", "", "person or party holding up the run")
	fs.StringVar(&m.ETA, "eta", "", "")
	fs.BoolVar(&m.Paused, "paused", false, "status: the run has stopped for now")
	fs.StringVar(&m.Why, "why", "", "")
	if m.Move == "cancel" {
		m.cancelFlags.flags(fs)
	}
	fs.StringVar(&m.Exclude, "exclude", "", "comma-separated provider/model routes to skip")
	fs.StringVar(&m.Into, "into", "", "steer: the live run on the same deliverable")
	fs.StringVar(&m.Deliverable, "deliverable", "", "steer: what the two runs share")
	fs.StringVar(&m.BlockedBy, "blocked-by", "", "ask: what truly blocks the run, required when Zach pre-approved it")
	fs.StringVar(&m.ForStep, "for-step", "", "ask: a later step's id: ask now for what it needs; the run keeps running")
	fs.BoolVar(&m.Recheck, "recheck", false, "next: run a V2 gate's failed checks again at the same commit")
	fs.StringVar(&m.Solo, "solo", "", "ask at a sign-off step: why the change goes in a train of its own")
	if m.Move == "review" {
		fs.StringVar(&m.TrainID, "train", "", "review: the release whose second review this is")
		fs.StringVar(&m.Request, "request", "", "review: with --train, the request that asked for it")
	} else {
		fs.BoolVar(&m.Train, "train", false, "land: hand this exact change to a release host's merge queue")
	}
	fs.StringVar(&m.Gate, "gate", "", "review: the id of the gate it is for")
	fs.StringVar(&m.Report, "report", "", "next, skip, done, review: the report a run with no commits of its own is checked on")
	fs.StringVar(&m.Test, "test", "", "land: the test command of a repository that declares no checks")
	landedRange := fs.String("range", "", "landed: <base>..<pushed commit>")
	fs.StringVar(&m.By, "by", "", "landed: the run that landed this run's commits")
	fs.StringVar(&m.Nothing, "nothing", "", "landed: why nothing was to land")
	var tag workflow.ReleaseTag
	fs.StringVar(&tag.Name, "tag", "", "ask, land: the gateway release tag to publish, instead of a branch")
	fs.StringVar(&tag.Target, "target", "", "ask with --tag: the landed commit it names")
	fs.StringVar(&tag.Main, "reviewed-main", "", "ask with --tag: origin's main as reviewed")
	fs.StringVar(&tag.Live, "reviewed-live", "", "ask with --tag: the live commit as reviewed")
	fs.Func("intervening", "ask with --tag: a reviewed commit of main after the landed one; repeatable, or comma-separated", func(v string) error {
		tag.Intervening = append(tag.Intervening, strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })...)
		return nil
	})
	var secretFlags secretFlagSlice
	fs.Var(secretFlag{&secretFlags, false}, "secret", "ask: request a secret (\"Name: Purpose\" or JSON); repeatable")
	fs.Var(secretFlag{&secretFlags, true}, "multiline-secret", "ask: request a multi-line secret (a PEM key); repeatable")
	fs.Func("choice", "ask: an answer Zach can tap (\"A=Short text\"); 2 to 6 of them", func(raw string) error {
		key, text, ok := strings.Cut(raw, "=")
		if !ok {
			return errors.New("--choice needs a key and its text: --choice 'A=<short text>'")
		}
		m.Choices = append(m.Choices, workflow.Choice{Key: key, Text: text})
		return nil
	})
	note := fs.String("note", "", "")
	var pos []string
	rest := args[1:]
	for {
		if err := fs.Parse(rest); err != nil {
			return m, "", nil, err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if *run == "" {
		return m, "", nil, errors.New("--run is required")
	}
	text := textFlags{stdin: stdin}
	for _, f := range []struct {
		name string
		dst  *string
	}{{"--summary", &m.Summary}, {"--why", &m.Why}, {"--now", &m.Now}, {"--nothing", &m.Nothing}} {
		if err := text.resolve(f.name, f.dst); err != nil {
			return m, "", nil, err
		}
	}
	one := func(what string) (string, error) {
		if len(pos) != 1 {
			return "", fmt.Errorf("%s needs %s", m.Move, what)
		}
		return pos[0], nil
	}
	var err error
	switch m.Move {
	case "status":
		_, _, err = workflow.ActivityValues(m.moveFields)
	case "project":
		m.Directory, err = one("a directory, or none")
	case "back":
		m.Step, err = one("the step's id")
	case "suggest":
		m.Token, err = one("a model group’s token key, without braces")
	case "summarize":
		if strings.TrimSpace(m.Summary) == "" {
			err = errors.New("summarize needs --summary <text>|@<file>|-")
		}
	case "claim":
		m.Deliverable, err = one("the deliverable: its public link or folder, or a short name for the work item")
	case "review":
		m.Verdict, err = one("a verdict: pass or fail")
		if err == nil && m.Verdict != "pass" && m.Verdict != "fail" {
			err = fmt.Errorf("review's verdict is pass or fail, not %q", m.Verdict)
		}
		named := false
		fs.Visit(func(f *flag.Flag) { named = named || f.Name == "train" || f.Name == "request" })
		if err == nil && named && (!uuidRe.MatchString(m.TrainID) || !uuidRe.MatchString(m.Request)) { // an empty one is no gate's review
			err = errors.New("a release's second review needs --train and --request with their ids, as the message that asked for it has them")
		}
	case "ask", "steer":
		if m.Move == "steer" && m.Into == "" {
			err = errors.New("steer needs --into <run id>")
			break
		}
		switch *note {
		case "":
			err = fmt.Errorf("%s needs --note <file> (or - for standard input)", m.Move)
		case "-":
			if text.stdinUsed {
				err = errors.New("only one flag can read from standard input (-)")
				break
			}
			text.stdinUsed = true
			b, rerr := io.ReadAll(bufio.NewReader(stdin))
			m.Note, err = string(b), rerr
		default:
			b, rerr := os.ReadFile(*note)
			m.Note, err = string(b), rerr
		}
		if err == nil && m.Move == "ask" && m.BlockedBy != "" {
			_, err = workflow.BlockedByLine(m.BlockedBy, m.Why)
		}
	case "landed":
		m.By, m.Nothing = strings.TrimSpace(m.By), strings.TrimSpace(m.Nothing)
		if *landedRange == "" && (m.By != "") != (m.Nothing != "") {
			break
		}
		if m.By != "" || m.Nothing != "" {
			err = errors.New("landed takes one of --range, --by and --nothing")
			break
		}
		base, pushed, ok := strings.Cut(*landedRange, "..")
		if !ok || base == "" || pushed == "" || strings.Contains(pushed, "..") {
			err = errors.New("landed needs --range <base branch's commit before the push>..<the pushed commit>, --by <run id> or --nothing '<why>'")
			break
		}
		m.Landed = &workflow.LandReport{Base: base, Landed: pushed}
	case "cancel":
		if err = text.resolve("--dropped-because", &m.DroppedBecause); err == nil {
			err = m.checkCLI()
			m.Why = m.Reason(m.Why)
		}
	case "next", "skip", "done", "fail", "land", "base-check":
	default:
		err = fmt.Errorf("unknown move %q", m.Move)
	}
	if err == nil && len(secretFlags) > 0 {
		m.Secrets = make([]workflow.SecretRequest, 0, len(secretFlags))
		for _, raw := range secretFlags {
			sr, serr := parseSecretFlag(raw.value)
			if serr != nil {
				err = serr
				break
			}
			sr.Multiline = sr.Multiline || raw.multiline
			m.Secrets = append(m.Secrets, sr)
		}
		if err == nil {
			m.Secrets, err = workflow.ValidateSecretRequests(m.Move, m.Secrets)
		}
	}
	if err == nil {
		m.Tag, err = tagFlags(fs, m.moveFields, tag)
	}
	if err == nil {
		m.Choices, err = workflow.ValidateChoices(m.moveFields)
	}
	if err == nil && m.Paused && m.Move != "status" {
		err = errors.New("--paused goes with status")
	}
	if err == nil && m.Paused && strings.TrimSpace(m.WaitingOn) == "" {
		err = errors.New("--paused needs --waiting-on '<who or what>', such as 'room on the host', or the id of the run it waits for")
	}
	if err == nil && m.Train && (m.Move != "land" || m.Test != "") {
		err = errors.New("--train requires land without --test")
	}
	if err == nil && m.Test != "" && m.Move != "land" {
		err = errors.New("--test goes with land")
	}
	if err == nil && m.Solo != "" && (m.Move != "ask" || m.ForStep != "") {
		err = errors.New("--solo goes with ask at a sign-off step")
	}
	if err == nil && m.ForStep != "" && m.Move != "ask" {
		err = errors.New("--for-step goes with ask")
	}
	if err == nil && m.Recheck && m.Move != "next" {
		err = errors.New("--recheck goes with next")
	}
	if err == nil && m.Gate != "" && m.Move != "review" {
		err = errors.New("--gate goes with review")
	}
	if err == nil && m.Report != "" && m.Move != "next" && m.Move != "skip" && m.Move != "done" && m.Move != "review" {
		err = errors.New("--report goes with next, skip, done and review")
	}
	if err == nil && *landedRange != "" && m.Move != "landed" {
		err = errors.New("--range goes with landed")
	}
	if err == nil && (m.By != "" || m.Nothing != "") && m.Move != "landed" {
		err = errors.New("--by and --nothing go with landed")
	}
	if err == nil && len(pos) > 0 && m.Move != "project" && m.Move != "back" && m.Move != "suggest" && m.Move != "claim" && m.Move != "review" {
		err = fmt.Errorf("%s takes no argument %q", m.Move, pos[0])
	}
	return m, *run, text.warnings, err
}

// tagFlags is the release tag that fs names for m, nil for none.
func tagFlags(fs *flag.FlagSet, m workflow.Move, v workflow.ReleaseTag) (*workflow.ReleaseTag, error) {
	named, review := false, false
	fs.Visit(func(f *flag.Flag) {
		named = named || f.Name == "tag"
		review = review || f.Name == "target" || f.Name == "reviewed-main" || f.Name == "reviewed-live" || f.Name == "intervening"
	})
	switch {
	case !named && !review:
		return nil, nil
	case !named || (m.Move != "ask" && m.Move != "land"):
		return nil, errors.New("--tag goes with ask or land, and --target, --reviewed-main, --reviewed-live and --intervening go with ask --tag")
	case m.Train || m.Test != "" || m.ForStep != "" || m.Solo != "":
		return nil, errors.New("--tag publishes a release tag and lands no change: it takes no --train, --test, --for-step or --solo")
	case m.Move == "land" && review:
		return nil, errors.New("land --tag takes the commit and what was reviewed from the approval: give it only --run and --tag")
	case !runner.ValidGatewayTag(v.Name):
		return nil, fmt.Errorf("%q is not a gateway release tag: want gateway-v<N>", v.Name)
	}
	if m.Move == "ask" {
		if err := v.Valid(); err != nil {
			return nil, err
		}
	}
	return &v, nil
}

// secretFlagSlice keeps --secret and --multiline-secret in the order given: the ask shows them so.
type secretFlagSlice []struct {
	value     string
	multiline bool
}

type secretFlag struct {
	list      *secretFlagSlice
	multiline bool
}

func (s secretFlag) String() string { return "" }

func (s secretFlag) Set(v string) error {
	*s.list = append(*s.list, struct {
		value     string
		multiline bool
	}{v, s.multiline})
	return nil
}

// hostConfig is the server and this host's key, as the host client has them: HOST_SERVER and
// HOST_KEY_FILE from the environment, else from ~/.config/intelligence/host.env; the key in
// host.key. A host installed when hosts were called dev boxes has DEVBOX_ names, devbox.env and
// devbox.key instead.
//
// Inside a V2 run container with an agent socket (INTELLIGENCE_AGENT_SOCK) the socket wins: the server is
// agentSockServer, reached through HostClient, and the key is "" (the host adds it host-side).
func hostConfig(getenv func(string) string) (server, key string, err error) {
	if agentSock(getenv) != "" {
		return agentSockServer, "", nil
	}
	dir := filepath.Join(getenv("HOME"), ".config", "intelligence")
	file := map[string]string{}
	for _, name := range []string{"devbox.env", "host.env"} { // host.env wins
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && !strings.HasPrefix(k, "#") {
				file[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
	}
	get := func(k string) string {
		for _, name := range []string{"HOST_" + k, "DEVBOX_" + k} {
			if v := getenv(name); v != "" {
				return v
			}
		}
		for _, name := range []string{"HOST_" + k, "DEVBOX_" + k} {
			if v := file[name]; v != "" {
				return v
			}
		}
		return ""
	}
	server = get("SERVER")
	if server == "" {
		return "", "", errors.New("HOST_SERVER is not set, and " + filepath.Join(dir, "host.env") + " does not name it: is this a host?")
	}
	keyFile := get("KEY_FILE")
	if keyFile == "" {
		keyFile = filepath.Join(dir, "host.key")
		if _, err := os.Stat(keyFile); err != nil {
			keyFile = filepath.Join(dir, "devbox.key")
		}
	}
	b, err := os.ReadFile(keyFile)
	if err != nil {
		return "", "", fmt.Errorf("this host's key: %w", err)
	}
	return server, strings.TrimSpace(string(b)), nil
}

// HostConfig is the server and this host's key, as the host client has them (for other CLIs
// that reach the server as the host, such as `intelligence broker`).
func HostConfig(getenv func(string) string) (server, key string, err error) {
	return hostConfig(getenv)
}

// agentSockServer is the base URL of requests sent through the agent socket (its host is unused).
const agentSockServer = "http://intelligence-agent-sock"

func agentSock(getenv func(string) string) string {
	if sock := strings.TrimSpace(getenv(runner.EnvAgentSock)); sock != "" {
		return sock
	}
	return strings.TrimSpace(getenv("INTELLIGENCE_AGENT_SOCKET"))
}

// HostClient is the client to reach HostConfig's server with: client itself, or inside a run container
// with an agent socket, one that dials the socket.
func HostClient(getenv func(string) string, client *http.Client) *http.Client {
	sock := agentSock(getenv)
	if sock == "" {
		if client == nil {
			return http.DefaultClient
		}
		return client
	}
	c := &http.Client{}
	if client != nil {
		c.Timeout = client.Timeout
	}
	c.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}
	return c
}

// setHostKey authorizes req with key, the host's key; through the agent socket there is none.
func setHostKey(req *http.Request, key string) {
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
}

// parseAnswerCLI reads `intelligence workflow answer`: a sent answer (--channel, --message-id, ...),
// or a resolution: --steered-to <run> [--reason] or --not-needed <reason>.
// It also returns warnings to print about free-text flag values that look shell-mangled.
func parseAnswerCLI(args []string, stdin io.Reader) (string, []byte, []string, error) {
	fs := flag.NewFlagSet("answer", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	run := fs.String("run", "", "")
	var a workflow.Answer
	fs.StringVar(&a.Channel, "channel", "", "")
	fs.StringVar(&a.MessageID, "message-id", "", "")
	fs.StringVar(&a.ThreadID, "thread-id", "", "")
	sent := fs.String("sent-at", "", "")
	fs.BoolVar(&a.Checked, "checked", false, "")
	steeredTo := fs.String("steered-to", "", "")
	notNeeded := fs.String("not-needed", "", "")
	reason := fs.String("reason", "", "")
	if err := fs.Parse(args); err != nil {
		return "", nil, nil, err
	}
	if !uuidRe.MatchString(*run) || fs.NArg() != 0 {
		return "", nil, nil, errors.New("answer needs --run <UUID> and flags only")
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	var at time.Time
	var err error
	if *sent != "" {
		at, err = time.Parse(time.RFC3339Nano, *sent)
		if err != nil {
			at, err = mail.ParseDate(*sent)
		}
		if err != nil {
			return "", nil, nil, err
		}
	}
	if set["steered-to"] || set["not-needed"] {
		if set["steered-to"] == set["not-needed"] || set["channel"] || set["message-id"] || set["thread-id"] || set["checked"] || (set["not-needed"] && set["reason"]) {
			return "", nil, nil, errors.New("use one of: --steered-to <run> [--reason <text>|@<file>|-] [--sent-at <handover time>], --not-needed <reason>|@<file>|-, or a sent answer's flags")
		}
		text := textFlags{stdin: stdin}
		res := workflow.AnswerResolution{Kind: workflow.ResolutionSteered, SteeredTo: *steeredTo, Reason: *reason, At: at}
		reasonFlag := "--reason"
		if set["not-needed"] {
			res = workflow.AnswerResolution{Kind: workflow.ResolutionNotNeeded, Reason: *notNeeded, At: at}
			reasonFlag = "--not-needed"
		}
		if err = text.resolve(reasonFlag, &res.Reason); err != nil {
			return "", nil, nil, err
		}
		if err = res.Validate(*run); err != nil {
			return "", nil, nil, err
		}
		b, _ := json.Marshal(res)
		return "/api/workflow-runs/" + *run + "/answer-resolution", b, text.warnings, nil
	}
	if set["reason"] {
		return "", nil, nil, errors.New("--reason goes with --steered-to")
	}
	a.SentAt = at
	if err = a.Validate(); err != nil {
		return "", nil, nil, err
	}
	b, _ := json.Marshal(a)
	return "/api/workflow-runs/" + *run + "/answers", b, nil, nil
}

// parseLiveCheckCLI reads `intelligence workflow live-check`: a run's check (--run with --done or
// --open), or the result of an open one (--close).
func parseLiveCheckCLI(args []string, stdin io.Reader, read func(run string) *workflow.FinishReport) (string, []byte, []string, error) {
	fs := flag.NewFlagSet("intelligence workflow live-check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var c workflow.LiveCheck
	var res workflow.LiveCheckResult
	run, closeID := fs.String("run", "", ""), fs.String("close", "", "")
	fs.StringVar(&c.Done, "done", "", "")
	fs.StringVar(&c.Open, "open", "", "")
	fs.StringVar(&c.Owner, "owner", "", "")
	fs.StringVar(&c.By, "by", "", "")
	fs.StringVar(&c.Link, "link", "", "")
	fs.StringVar(&res.Result, "result", "", "")
	if err := fs.Parse(args); err != nil {
		return "", nil, nil, err
	}
	text := textFlags{stdin: stdin}
	for name, dst := range map[string]*string{"--done": &c.Done, "--open": &c.Open, "--result": &res.Result} {
		if err := text.resolve(name, dst); err != nil {
			return "", nil, nil, err
		}
	}
	usage := errors.New("live-check needs --run <id> --done '<what was seen>' [--link <url>], --run <id> --open '<what to check>' --owner <who> --by <when>, " +
		"or --close <check id> --result '<what was seen>' [--link <url>]")
	if fs.NArg() != 0 {
		return "", nil, nil, usage
	}
	if *closeID != "" {
		n, err := strconv.ParseInt(*closeID, 10, 64)
		if err != nil || n <= 0 || *run != "" || c.Done+c.Open+c.Owner+c.By != "" || strings.TrimSpace(res.Result) == "" {
			return "", nil, nil, usage
		}
		res.Link = c.Link
		b, _ := json.Marshal(res)
		return fmt.Sprintf("/api/live-checks/%d/close", n), b, text.warnings, nil
	}
	if !uuidRe.MatchString(*run) || res.Result != "" || (strings.TrimSpace(c.Done) == "") == (strings.TrimSpace(c.Open) == "") {
		return "", nil, nil, usage
	}
	c.Finish = read(*run)
	b, _ := json.Marshal(c)
	return "/api/workflow-runs/" + *run + "/live-checks", b, text.warnings, nil
}

// ParseSecretFlag parses a `--secret` / `--secret-slot` flag value ("<name>[: <purpose>]" or JSON
// object with name/purpose/username/multiline). Unknown JSON fields (including "value") are refused.
func ParseSecretFlag(raw string) (workflow.SecretRequest, error) {
	return parseSecretFlag(raw)
}

func parseSecretFlag(raw string) (workflow.SecretRequest, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return workflow.SecretRequest{}, errors.New("--secret needs a name (e.g. \"Stripe API key: Read invoices\") or JSON object")
	}
	if strings.HasPrefix(s, "{") {
		var req workflow.SecretRequest
		dec := json.NewDecoder(strings.NewReader(s))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			return workflow.SecretRequest{}, fmt.Errorf("invalid --secret JSON: %w", err)
		}
		return req, nil
	}
	name, purpose, _ := strings.Cut(s, ":")
	return workflow.SecretRequest{
		Name:    strings.TrimSpace(name),
		Purpose: strings.TrimSpace(purpose),
	}, nil
}
