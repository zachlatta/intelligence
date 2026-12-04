package grimm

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
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// AgentPath is the route the CLI calls; AgentHeader names the calling agent (PASEO_AGENT_ID).
const (
	AgentPath   = "/api/grimm/agent"
	AgentHeader = "X-Paseo-Agent-Id"
)

// CLIUsage is `intelligence grimm`'s help.
const CLIUsage = `usage: intelligence grimm sql|schema|describe|ctl|bus <command> [...]

Grimm's agents run these on their host; each acts as the agent that runs it (PASEO_AGENT_ID).
A message, task, rule or query is the rest of the line, - for stdin, or --file PATH.

Read with SQL first: every read below is also a read-only SQL query over Intelligence's public
tables and views (workflows, runs, events, proposals, queue, hosts and repositories, Grimm
sessions, workers, bus, quota). Mutations stay the explicit ctl and bus commands.

  sql <query>|- [--limit N] [--json]     one read-only SQL query as this account (default 100 rows, at most 10000;
                                         5-second timeout; writes and other accounts' rows are refused). Quote the query.
  schema [--json]                        every public table and view, with its description
  describe <table> [--json]              one table's or view's columns and types
  ctl quota                              plan headroom and where the next hire goes
  ctl roster                             who is hired, their tasks, statuses and last replies
  ctl hire --role <role> [--name <name>] [--provider <provider|provider/model>] [--model <provider/model|model>] [--speed priority|ultrafast] [--budget N] <task>|-
                                         --budget N lets the new worker hire N sub-workers of its own
                                         --speed runs a codex worker at a faster codex tier (implies codex)
  ctl say <name> <message>|-             a follow-up to a worker (the manager, or a worker to its sub-workers)
  ctl peek [<name>] [--tree] [--lines N] the tail of a worker's activity; --tree: and each of its live sub-workers';
                                         no name: your whole live team (the manager's: every worker; a worker's: its subtree)
  ctl result <name>                      a worker's newest bus result (summary, artifacts, body), else its last reply
  ctl wait <name...> [--timeout S]       block until they finish (at most 10 minutes)
  ctl stop <name> [--tree]               interrupt a worker's turn (--tree: its sub-workers' too)
  ctl archive <name...|all>              archive finished workers and their sub-workers (files stay)
  ctl directive list | add <rule>|- | remove <n>
  ctl workflow catalog                   list saved workflows (name, trigger, host, steps)
  ctl workflow request --workflow <id|name> [--summary S] [--host H] [--replaces <proposal-id>] [--repo <path>] [--after <run-or-proposal-id>]... [--after-condition on_success|on_any_finish] [--secret-slot "<name>[: <purpose>]"]... [--multiline-secret-slot "<name>[: <purpose>]"]... <input>|-
                                         --host runs it on host H instead of the workflow's (--repo: its path on H); --after waits for upstream run/proposal(s); --secret-slot declares optional secret slots Zach may fill at launch (metadata only, never values)
  ctl workflow withdraw <proposal-id> --reason <why>
  ctl workflow list [--all] | status <proposal-or-run-id>
                                         --all lists everything waiting on the human across all sessions & workflows
  ctl needs-you                          list every pending proposal and waiting ask/sign-off/secret in this account (alias: ctl workflow needs-you)
  ctl workflow events <run> [--since <event-id>] [--limit N]
  ctl workflow peek <run> [--agent orchestrator|<id>] [--lines N]
  ctl workflow input <run> <text>|-      send guidance to a queued, starting, running or stalled linked run
  ctl workflow prefill <proposal|run> [--summary S] [--repo R] [--host H] [--recommend approve|send_back|answer|deny] [--note why] [<text>|-]
                                         suggest edits on any account pending proposal or draft an answer/recommendation for any waiting ask (human reviews & acts)
  ctl workflow track <run>               follow a run this session did not request, read-only: status, events, peek,
                                         prefill and [Grimm update]s (no approval needed; several sessions may track a run)
  ctl workflow untrack <run>             stop following a run (and steering it, if this session did)
  ctl workflow steer <run> [--reason R]  ask the human to let this session send input to and cancel a run (inline
                                         Approve/Deny card; approval hands the run over from any session steering it)
  ctl attach <proposal|run|link>... [--attach <id>] [--note why]
                                         attach inline action controls in chat for any account pending proposal, waiting ask, sign-off,
                                         secret, or this session's pending steer request (alias: ctl workflow attach)
  ctl workflow cancel <run> --why <reason>
  ctl workflow move <run> --host <H|auto>
                                         move a queued run that has not started to host H (one with its repository), or to auto:
                                         wherever the queue finds room; the same run and approval, never a second one
  ctl devbox propose [--repo <spec>]...  quote a burst devbox and post its Approve/Deny card in this chat
                                         (manager only; only the human approves or denies it, in the browser)
  bus read [--limit N] [--mine] [--unread]
                                         the shared message board (unread first, marks read)
  bus show <id>                          one bus message in full (#N from a wakeup)
  bus thread <id>                        a bus message and all its replies in chronological order
  bus post [--to <name|grimm|all>] [--reply <id>] [--kind chat|handoff|question|blocker|result] [--summary S] [--artifact PATH[@commit]]... <message>|-
                                         --reply <id> replies in a thread (--to defaults to the parent's sender)
                                         question and blocker wake grimm immediately; handoff needs --to <worker>; chat --to all wakes nobody
                                         to grimm: over 1500 characters needs --summary (at most 400); the full body is kept

It reaches the server with this host's key (HOST_SERVER and the key, as the host client has them).`

// sqlVerbs are the read-only SQL commands: top-level (`intelligence grimm sql`) or under ctl.
var sqlVerbs = map[string]bool{"sql": true, "schema": true, "describe": true}

// CLI runs `intelligence grimm args...` and returns its exit code.
func CLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client) int {
	call, err := ParseCLI(args, stdin)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(stdout, CLIUsage)
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "%v\n\n%s\n", err, CLIUsage)
		return 2
	}
	agent := getenv("PASEO_AGENT_ID")
	if agent == "" {
		fmt.Fprintln(stderr, "PASEO_AGENT_ID is not set: run this from inside a Grimm agent")
		return 1
	}
	server, key, err := workflow.HostConfig(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	timeout := time.Minute
	if call.Verb == "wait" {
		timeout = MaxWait + time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, _ := json.Marshal(call)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(server, "/")+AgentPath, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" { // through a sandbox's agent socket the host adds it
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set(AgentHeader, agent)
	resp, err := workflow.HostClient(getenv, client).Do(req)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var out struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &out) != nil || out.Message == "" {
		out.Message = strings.TrimSpace(string(b))
	}
	if resp.StatusCode/100 != 2 {
		fmt.Fprintf(stderr, "%s (%s)\n", out.Message, resp.Status)
		return 1
	}
	fmt.Fprintln(stdout, out.Message)
	return 0
}

// ParseCLI reads a command line into the call the server runs.
func ParseCLI(args []string, stdin io.Reader) (Call, error) {
	var c Call
	isHelp := func(a string) bool { return a == "-h" || a == "--help" }
	if (len(args) > 0 && isHelp(args[0])) || (len(args) > 1 && isHelp(args[1])) {
		return c, flag.ErrHelp
	}
	var group, verb string
	var rest []string
	switch {
	case len(args) > 0 && sqlVerbs[args[0]]:
		group, verb, rest = "ctl", args[0], args[1:]
	case len(args) < 2 || (args[0] != "ctl" && args[0] != "bus"):
		return c, errors.New("want sql, schema, describe, ctl or bus, then a command")
	default:
		group, verb, rest = args[0], args[1], args[2:]
	}
	var pos []string
	file, dash := "", false
	flags := map[string]*string{
		"--role":            &c.Role,
		"--name":            &c.Name,
		"--provider":        &c.Provider,
		"--model":           &c.Model,
		"--speed":           &c.ServiceTier,
		"--service-tier":    &c.ServiceTier,
		"--to":              &c.To,
		"--kind":            &c.Kind,
		"--file":            &file,
		"--workflow":        &c.Workflow,
		"--summary":         &c.Summary,
		"--host":            &c.Host,
		"--replaces":        &c.Replaces,
		"--reason":          &c.Reason,
		"--why":             &c.Reason,
		"--agent":           &c.Agent,
		"--note":            &c.Note,
		"--recommend":       &c.Recommend,
		"--after-condition": &c.AfterCondition,
	}
	var ignored string
	for _, f := range []string{"--from", "--state-dir"} {
		flags[f] = &ignored // kept from the standalone CLI: the server knows who and where
	}
	ints := map[string]*int{"--lines": &c.Lines, "--limit": &c.Lines, "--timeout": &c.Timeout, "--budget": &c.Budget}
	var since int64
	var replyTo int64
	var attachIDs []string
	var afterIDs []string
	var secretSlots []workflow.SecretRequest
	var artifacts []string
	var repos []string
	mine := false
	unread := false
	allFlag := false
	jsonFlag := false
	if group == "ctl" && verb == "--state-dir" && len(args) > 3 {
		verb, rest = args[3], args[4:]
	}
	if isHelp(verb) {
		return c, flag.ErrHelp
	}
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		name, val, hasVal := strings.Cut(a, "=")
		if name == "--attach" && strings.HasPrefix(a, "--") {
			if !hasVal {
				if i+1 >= len(rest) {
					return c, fmt.Errorf("%s needs a value", name)
				}
				i++
				val = rest[i]
			}
			attachIDs = append(attachIDs, val)
			continue
		}
		if name == "--artifact" && strings.HasPrefix(a, "--") {
			if !hasVal {
				if i+1 >= len(rest) {
					return c, fmt.Errorf("%s needs a value", name)
				}
				i++
				val = rest[i]
			}
			artifacts = append(artifacts, val)
			continue
		}
		if name == "--repo" && strings.HasPrefix(a, "--") {
			if !hasVal {
				if i+1 >= len(rest) {
					return c, fmt.Errorf("%s needs a value", name)
				}
				i++
				val = rest[i]
			}
			c.Repo = val
			repos = append(repos, val)
			continue
		}
		if name == "--after" && strings.HasPrefix(a, "--") {
			if !hasVal {
				if i+1 >= len(rest) {
					return c, fmt.Errorf("%s needs a value", name)
				}
				i++
				val = rest[i]
			}
			afterIDs = append(afterIDs, val)
			continue
		}
		if (name == "--reply" || name == "--reply-to") && strings.HasPrefix(a, "--") {
			if !hasVal {
				if i+1 >= len(rest) {
					return c, fmt.Errorf("%s needs a bus message id, such as 12", name)
				}
				i++
				val = rest[i]
			}
			n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(val), "#"), 10, 64)
			if err != nil || n <= 0 {
				return c, fmt.Errorf("%s needs a bus message id, such as 12", name)
			}
			replyTo = n
			continue
		}
		if (name == "--secret-slot" || name == "--multiline-secret-slot") && strings.HasPrefix(a, "--") {
			if !hasVal {
				if i+1 >= len(rest) {
					return c, fmt.Errorf("%s needs a value", name)
				}
				i++
				val = rest[i]
			}
			req, err := workflow.ParseSecretFlag(val)
			if err != nil {
				return c, err
			}
			if name == "--multiline-secret-slot" {
				req.Multiline = true
			}
			secretSlots = append(secretSlots, req)
			continue
		}
		if name == "--since" && strings.HasPrefix(a, "--") {
			if !hasVal {
				if i+1 >= len(rest) {
					return c, fmt.Errorf("%s needs a value", name)
				}
				i++
				val = rest[i]
			}
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil || n < 0 {
				return c, fmt.Errorf("%s needs a number", name)
			}
			since = n
			continue
		}
		if p, ok := flags[name]; ok && strings.HasPrefix(a, "--") {
			if !hasVal {
				if i+1 >= len(rest) {
					return c, fmt.Errorf("%s needs a value", name)
				}
				i++
				val = rest[i]
			}
			*p = val
			continue
		}
		if p, ok := ints[name]; ok && strings.HasPrefix(a, "--") {
			if !hasVal {
				if i+1 >= len(rest) {
					return c, fmt.Errorf("%s needs a number", name)
				}
				i++
				val = rest[i]
			}
			n, err := strconv.Atoi(val)
			if err != nil || n < 0 {
				return c, fmt.Errorf("%s needs a number", name)
			}
			*p = n
			continue
		}
		switch {
		case isHelp(a):
			return c, flag.ErrHelp
		case a == "--mine":
			mine = true
		case a == "--unread":
			unread = true
		case a == "--all":
			allFlag = true
		case a == "--tree":
			c.Tree = true
		case a == "--json":
			jsonFlag = true
		case a == "-":
			dash = true
		case strings.HasPrefix(a, "--"):
			return c, fmt.Errorf("unknown flag %s", a)
		default:
			pos = append(pos, a)
		}
	}
	c.Since = since
	c.All = allFlag
	c.After = afterIDs
	if len(secretSlots) > 0 && (group != "ctl" || verb != "workflow" || len(pos) == 0 || pos[0] != "request") {
		return c, errors.New("--secret-slot and --multiline-secret-slot are only valid on ctl workflow request")
	}
	c.SecretSlots = secretSlots
	if jsonFlag {
		if group != "ctl" || !sqlVerbs[verb] {
			return c, errors.New("--json is only valid on sql, schema and describe")
		}
		c.Format = "json"
	}
	readText := func(from int, maxBytes int64) (string, error) {
		switch {
		case file != "":
			b, err := os.ReadFile(file)
			return strings.TrimSpace(string(b)), err
		case dash:
			b, err := io.ReadAll(io.LimitReader(stdin, maxBytes))
			return strings.TrimSpace(string(b)), err
		case len(pos) > from:
			return strings.Join(pos[from:], " "), nil
		}
		return "", nil
	}
	text := func(from int) (string, error) {
		return readText(from, MaxText+1)
	}
	workflowText := func(from int) (string, error) {
		return readText(from, workflow.MaxAPITextBytes+1)
	}
	var err error
	switch group + " " + verb {
	case "ctl sql":
		c.Verb = verb
		if dash && len(pos) > 0 {
			return c, errors.New("sql takes the query as one quoted argument, or on stdin with - alone")
		}
		if c.Text, err = text(0); err == nil && strings.TrimSpace(c.Text) == "" {
			err = errors.New("sql needs a query: intelligence grimm sql \"SELECT ...\" (or - for stdin)")
		}
	case "ctl schema":
		c.Verb = verb
		if len(pos) != 0 {
			return c, errors.New("schema takes no arguments; describe <table> lists one relation's columns")
		}
	case "ctl describe":
		c.Verb = verb
		if len(pos) != 1 {
			return c, errors.New("describe needs one table or view name, such as grimm_workers")
		}
		c.Args = pos
	case "ctl quota", "ctl roster":
		c.Verb = verb
	case "ctl hire":
		c.Verb = verb
		if c.Text, err = text(0); err == nil && c.Text == "" {
			err = errors.New("hire needs a task")
		}
	case "ctl say":
		c.Verb = verb
		if len(pos) == 0 {
			return c, errors.New("say needs a worker's name")
		}
		c.Args = pos[:1]
		if c.Text, err = text(1); err == nil && c.Text == "" {
			err = errors.New("say needs a message")
		}
	case "ctl peek":
		c.Verb = verb
		if len(pos) > 1 {
			return c, errors.New("peek takes one worker's name, or none for your whole team")
		}
		c.Args = pos
	case "ctl result", "ctl stop":
		c.Verb = verb
		if len(pos) != 1 {
			return c, fmt.Errorf("%s needs one worker's name", verb)
		}
		c.Args = pos
	case "ctl archive":
		c.Verb = verb
		if len(pos) == 0 {
			return c, errors.New("archive needs at least one worker's name, or all")
		}
		c.Args = pos
	case "ctl wait":
		c.Verb, c.Args = verb, pos
	case "ctl directive":
		c.Verb = verb
		if len(pos) == 0 {
			pos = []string{"list"}
		}
		c.Args = pos[:1]
		switch pos[0] {
		case "list":
		case "add":
			if c.Text, err = text(1); err == nil && c.Text == "" {
				err = errors.New("directive add needs a rule")
			}
		case "remove":
			if len(pos) != 2 {
				return c, errors.New("directive remove <n>")
			}
			c.Args = pos
		default:
			return c, errors.New("directive list | add <rule> | remove <n>")
		}
	case "ctl needs-you":
		c.Verb = "workflow"
		c.Args = []string{"needs-you"}
	case "ctl attach":
		c.Verb = "attach"
		ids := make([]string, 0, len(attachIDs)+len(pos))
		ids = append(ids, attachIDs...)
		ids = append(ids, pos...)
		if len(ids) == 0 {
			return c, errors.New("attach needs at least one proposal or run id")
		}
		c.Args = ids
	case "ctl workflow":
		c.Verb = verb
		if len(pos) == 0 {
			pos = []string{"list"}
		}
		c.Args = pos[:1]
		switch pos[0] {
		case "catalog", "list", "needs-you":
		case "request":
			if strings.TrimSpace(c.Workflow) == "" {
				return c, errors.New("workflow request needs --workflow <id|name>")
			}
			if c.Text, err = workflowText(1); err == nil && c.Text == "" {
				err = errors.New("workflow request needs task input")
			}
		case "withdraw":
			if len(pos) != 2 {
				return c, errors.New("workflow withdraw <proposal-id> --reason <why>")
			}
			if strings.TrimSpace(c.Reason) == "" {
				return c, errors.New("workflow withdraw needs --reason <why>")
			}
			c.Args = pos
		case "status":
			if len(pos) != 2 {
				return c, errors.New("workflow status <proposal-or-run-id>")
			}
			c.Args = pos
		case "events":
			if len(pos) != 2 {
				return c, errors.New("workflow events <run> [--since <event-id>] [--limit N]")
			}
			c.Args = pos
		case "peek":
			if len(pos) != 2 {
				return c, errors.New("workflow peek <run> [--agent orchestrator|<id>] [--lines N]")
			}
			c.Args = pos
		case "input":
			if len(pos) < 2 {
				return c, errors.New("workflow input <run> <text>|-")
			}
			c.Args = pos[:2]
			if c.Text, err = workflowText(2); err == nil && c.Text == "" {
				err = errors.New("workflow input needs text")
			}
		case "prefill":
			if len(pos) < 2 {
				return c, errors.New("workflow prefill <proposal-or-run-id> [--summary S] [--repo R] [--host H] [--recommend R] [--note why] [<text>|-]")
			}
			c.Args = pos[:2]
			c.Text, err = workflowText(2)
		case "reply":
			if len(pos) < 2 {
				return c, errors.New("workflow reply <run> <text>|-")
			}
			c.Args = pos[:2]
			if c.Text, err = workflowText(2); err == nil && c.Text == "" {
				err = errors.New("workflow reply needs text")
			}
		case "attach":
			c.Verb = "attach"
			ids := make([]string, 0, len(attachIDs)+len(pos)-1)
			ids = append(ids, attachIDs...)
			ids = append(ids, pos[1:]...)
			if len(ids) == 0 {
				return c, errors.New("workflow attach needs at least one proposal or run id")
			}
			c.Args = ids
		case "track", "untrack":
			if len(pos) != 2 {
				return c, fmt.Errorf("workflow %s <run>", pos[0])
			}
			c.Args = pos
		case "steer":
			if len(pos) != 2 {
				return c, errors.New("workflow steer <run> [--reason <why>]")
			}
			c.Args = pos
		case "move":
			if len(pos) != 2 || strings.TrimSpace(c.Host) == "" {
				return c, errors.New("workflow move <run> --host <H|auto>")
			}
			c.Args = pos
		case "cancel":
			if len(pos) != 2 {
				return c, errors.New("workflow cancel <run> --why <reason>")
			}
			if strings.TrimSpace(c.Reason) == "" {
				return c, errors.New("workflow cancel needs --why <reason>")
			}
			c.Args = pos
		default:
			return c, errors.New("workflow catalog | request | withdraw | prefill | attach | list | status | events | peek | input | track | untrack | steer | cancel | move")
		}
	case "ctl devbox":
		c.Verb = verb
		if len(pos) == 0 {
			return c, errors.New("devbox propose")
		}
		switch pos[0] {
		case "propose":
			if len(pos) != 1 {
				return c, errors.New("devbox propose takes no arguments")
			}
			c.Repos = repos
		case "approve", "deny":
			// parsed so the server can say why not: only the human decides, in the browser
		default:
			return c, errors.New("devbox propose")
		}
		c.Args = pos
	case "bus read":
		c.Verb = "bus-read"
		c.Unread = unread
		if mine {
			c.Args = []string{"mine"}
		}
	case "bus show":
		c.Verb = "bus-show"
		if len(pos) != 1 {
			return c, errors.New("show needs one bus message id, such as 12")
		}
		c.Args = []string{strings.TrimPrefix(pos[0], "#")}
	case "bus thread":
		c.Verb = "bus-thread"
		if len(pos) != 1 {
			return c, errors.New("thread needs one bus message id, such as 12")
		}
		c.Args = []string{strings.TrimPrefix(pos[0], "#")}
	case "bus post":
		c.Verb = "bus-post"
		c.Artifacts = artifacts
		c.ReplyTo = replyTo
		if c.To == "" && c.ReplyTo == 0 {
			return c, errors.New("post needs --to (or --reply <id>)")
		}
		if c.Text, err = text(0); err == nil && c.Text == "" {
			err = errors.New("post needs a message")
		}
	default:
		return c, fmt.Errorf("unknown command %s %s", group, verb)
	}
	return c, err
}
