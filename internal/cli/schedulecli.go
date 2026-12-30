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
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// ScheduleCLIUsage is `intelligence schedule`'s help.
const ScheduleCLIUsage = `usage: intelligence schedule ls [--json]
       intelligence schedule show <id> [--json]
       intelligence schedule create --workflow <id or name> --name <name> --input <text>|@<file>|-
                                    (--cron '<expr>' [--tz <zone>] | --every <duration> | --at <RFC 3339>)
                                    [--host <host>|auto] [--repo <directory>]
                                    [--model-group <token> | --provider <p> --model <m> [--thinking <t>]]
                                    [--overlap skip|queue|allow] [--queue-priority scheduled|normal] [--catch-up <duration>]
                                    [--max-runs <n>] [--expires-at <RFC 3339> | --expires-in <duration>]
                                    [--source <text>] [--paused] [--runs-may-end]
       intelligence schedule update <id> [any create flag] (only what it names changes; a new
                                    --cron keeps the zone, and --tz alone moves a cron schedule)
       intelligence schedule update <id> --host <host>|auto|'' [--why <text>]
       intelligence schedule pause|resume|run|delete <id> [--why <text>] [--check <id>]
       intelligence schedule end <id> [--why <text>]     (only inside a V2 run the schedule started)

A workflow schedule starts a run of a workflow, with the same input each time, on a cadence: a
five-field cron expression in a time zone (default UTC), an interval of at least 1m, or once at an
instant. Each run is a normal workflow run: queued, placed (--host: by default, and with auto, the
connected host with the repository that has the most room; a named host is waited for) and alerted
like any other;
--repo names the repository of a workflow that finds its project. Intelligence fires them, so a
schedule outlives any one host.

--overlap says what a slot does while the schedule's last run is still going: skip it (default),
queue a run that waits for it, or allow a second run. --queue-priority sets whether runs go ahead
of resumed and normal runs (scheduled, default) or wait by normal age (normal, for background or
audit schedules). --catch-up: how late a slot may still run
after a restart (default 1h); later ones are recorded missed. --max-runs and --expires-at end it.

Its runs' orchestrators use the workflow's model unless the schedule names one: --model-group is a
model group's token (read model_groups), asked for its best model at each run; --provider and --model
are a fixed one. Either replaces the other; on update an empty value ('') clears one.

Made or changed with this host's key, a schedule waits for approval in a browser (/schedules)
before it fires. An approved schedule whose model alone or host alone changes keeps firing as approved
until the change is approved, so it misses no run: --host '' asks for no named host (the one with the
most room), and --why says why, on the list where changes of host are approved (/schedules).
pause, resume, run and delete request the owner's approval and print the review link.
If a bot filing asks for a check, repeat it with the returned --check <id>.
Nothing changes until approval. Repeat the command to find the same pending proposal.
create --paused stages a schedule. Approval leaves it paused until the owner resumes it.

A V2 run has no host key. It can do one thing to a schedule: end, for the schedule whose slot started
it, when that schedule was approved with --runs-may-end (--runs-may-end=false takes it back) and has
not changed since. No later slot starts a run; the run, the schedule and its firings stay, and the
request is kept in workflow_schedule_end_requests. Ending it again changes nothing. Inside a V2 run,
delete means end (instructions written for V1 say delete), and the other commands are refused.

ls and show read workflow_schedule_status and workflow_schedule_firings through /api/sql. It
reaches the server with this host's key (HOST_SERVER and the key, as the host client has them), so
it runs on any enrolled host, unattended.
`

var scheduleCLIUUID = uuidRe

// ScheduleCLI is `intelligence schedule`: workflow schedules, read with SQL and changed through
// /api/workflow-schedules with this host's key.
func ScheduleCLI(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, client *http.Client) int {
	usage := func(err error) int {
		fmt.Fprintf(stderr, "%v\n\n%s", err, ScheduleCLIUsage)
		return 2
	}
	if len(args) == 0 {
		return usage(errors.New("want ls, show, create, update, pause, resume, run, delete or end"))
	}
	cmd, rest := args[0], args[1:]
	needID := func() (string, []string, error) {
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			return "", nil, fmt.Errorf("%s needs a schedule id", cmd)
		}
		if !scheduleCLIUUID.MatchString(rest[0]) {
			return "", nil, fmt.Errorf("%q is not a schedule id (a UUID: intelligence schedule ls lists them)", rest[0])
		}
		return rest[0], rest[1:], nil
	}
	switch cmd {
	case "ls", "list":
		format := "--table"
		if len(rest) == 1 && rest[0] == "--json" {
			format = "--json"
		} else if len(rest) > 0 {
			return usage(errors.New("ls takes only --json"))
		}
		return SQLCLI(ctx, "sql", []string{format, scheduleListSQL}, getenv, stdin, stdout, stderr, client)
	case "show":
		id, more, err := needID()
		if err != nil {
			return usage(err)
		}
		format := "--table"
		if len(more) == 1 && more[0] == "--json" {
			format = "--json"
		} else if len(more) > 0 {
			return usage(errors.New("show takes only --json"))
		}
		if code := SQLCLI(ctx, "sql", []string{format, strings.ReplaceAll(scheduleShowSQL, "$ID", id)}, getenv, stdin, stdout, stderr, client); code != 0 {
			return code
		}
		fmt.Fprintln(stdout)
		return SQLCLI(ctx, "sql", []string{format, strings.ReplaceAll(scheduleFiringsSQL, "$ID", id)}, getenv, stdin, stdout, stderr, client)
	case "end":
		id, more, err := needID()
		if err != nil {
			return usage(err)
		}
		fs := flag.NewFlagSet("intelligence schedule end", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		why := fs.String("why", "", "")
		if err := fs.Parse(more); err != nil {
			return usage(err)
		}
		if fs.NArg() > 0 {
			return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
		}
		return endOwnSchedule(ctx, id, *why, getenv, stdout, stderr, client)
	case "pause", "resume", "run", "delete":
		id, more, err := needID()
		if err != nil {
			return usage(err)
		}
		if agentSock(getenv) != "" {
			if len(more) > 0 {
				return usage(fmt.Errorf("%s takes only a schedule id inside a V2 run", cmd))
			}
			if cmd == "delete" {
				fmt.Fprintln(stderr, "A V2 run cannot delete a schedule; ending it instead, which keeps its history.")
				return endOwnSchedule(ctx, id, "", getenv, stdout, stderr, client)
			}
			fmt.Fprintf(stderr, "Nothing changed: a V2 run cannot %s a schedule. To end the schedule that started this run, run: intelligence schedule end %s\n", cmd, id)
			return 1
		}
		fs := flag.NewFlagSet("intelligence schedule "+cmd, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		why := fs.String("why", "", "")
		check := fs.String("check", "", "")
		if err := fs.Parse(more); err != nil {
			return usage(err)
		}
		if fs.NArg() > 0 {
			return usage(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
		}
		request := map[string]struct{ operation, summary string }{
			"pause":  {"schedule_pause", "Pause this schedule"},
			"resume": {"schedule_resume", "Resume this schedule"},
			"run":    {"schedule_run", "Run this schedule now"},
			"delete": {"schedule_delete", "Delete this schedule"},
		}[cmd]
		body := map[string]string{"operation": request.operation, "scheduleId": id, "summary": request.summary, "reason": *why}
		raw, code := scheduleRequest(ctx, http.MethodPost, "/api/workflow-proposals", withCheck(body, *check), getenv, stderr, client)
		if code != 0 {
			return code
		}
		var out struct{ ApprovalURL, Status string }
		if json.Unmarshal(raw, &out) != nil || out.ApprovalURL == "" || out.Status != "pending" {
			fmt.Fprintln(stderr, "The server did not confirm a pending proposal.")
			return 1
		}
		fmt.Fprintf(stdout, "Nothing changed yet. Waiting for the owner's decision on %s for schedule %s. Review at %s\n", cmd, id, out.ApprovalURL)
		return 0
	case "create", "update":
		var id string
		flagArgs := rest
		if cmd == "update" {
			var err error
			if id, flagArgs, err = needID(); err != nil {
				return usage(err)
			}
		}
		body, err := scheduleFlags(cmd, flagArgs, stdin)
		if err != nil {
			return usage(err)
		}
		if wf, ok := body["workflowId"].(string); ok && !scheduleCLIUUID.MatchString(wf) {
			resolved, code := resolveWorkflowName(ctx, wf, getenv, stdin, stderr, client)
			if code != 0 {
				return code
			}
			body["workflowId"] = resolved
		}
		if cmd == "update" {
			if _, code := scheduleRequest(ctx, http.MethodPut, "/api/workflow-schedules/"+url.PathEscape(id), body, getenv, stderr, client); code != 0 {
				return code
			}
			if modelOnly(body) {
				fmt.Fprintf(stdout, "asked to change the model of schedule %s; approve it in a browser (/schedules/%s). An approved schedule keeps firing with its current model until then\n", id, id)
				return 0
			}
			if hostOnly(body) {
				fmt.Fprintf(stdout, "asked to change the host of schedule %s; approve it in a browser (/schedules#machine-changes). An approved schedule keeps firing where it does until then\n", id)
				return 0
			}
			fmt.Fprintf(stdout, "updated schedule %s (a change made with a host key waits for approval in a browser)\n", id)
			return 0
		}
		raw, code := scheduleRequest(ctx, http.MethodPost, "/api/workflow-schedules", body, getenv, stderr, client)
		if code != 0 {
			return code
		}
		var out struct {
			ID         string     `json:"id"`
			Status     string     `json:"status"`
			NextFireAt *time.Time `json:"nextFireAt"`
		}
		_ = json.Unmarshal(raw, &out)
		switch {
		case out.Status == "pending_approval":
			fmt.Fprintf(stdout, "made schedule %s; approve it in a browser (/schedules/%s) before it fires\n", out.ID, out.ID)
		case out.NextFireAt != nil:
			fmt.Fprintf(stdout, "made schedule %s (%s); next run %s\n", out.ID, out.Status, out.NextFireAt.UTC().Format(time.RFC3339))
		default:
			fmt.Fprintf(stdout, "made schedule %s (%s)\n", out.ID, out.Status)
		}
		return 0
	}
	return usage(fmt.Errorf("unknown command %q", cmd))
}

// endOwnSchedule asks the server, through a V2 run container's agent socket, to end schedule id,
// which must be the one that started this run. Exit 0 only when the schedule has ended.
func endOwnSchedule(ctx context.Context, id, why string, getenv func(string) string, stdout, stderr io.Writer, client *http.Client) int {
	if agentSock(getenv) == "" {
		fmt.Fprintln(stderr, "end works only inside a V2 run that the schedule started. Here, use: intelligence schedule pause or delete")
		return 1
	}
	run := getenv(runner.EnvRunID)
	if !uuidRe.MatchString(run) {
		fmt.Fprintln(stderr, runner.EnvRunID+" does not name this container's run. The schedule was not ended.")
		return 1
	}
	raw, code := scheduleRequest(ctx, http.MethodPost, "/api/workflow-runs/"+run+"/schedule/end", map[string]any{"scheduleId": id, "why": why}, getenv, stderr, client)
	if code != 0 {
		fmt.Fprintf(stderr, "Schedule %s is not known to have ended. After a connection or server error, running this again is safe.\n", id)
		return code
	}
	var out struct {
		Outcome string `json:"outcome"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || (out.Outcome != "ended" && out.Outcome != "already_ended") {
		fmt.Fprintf(stderr, "The server's answer was not understood, so schedule %s is not known to have ended. Running this again is safe.\n", id)
		return 1
	}
	fmt.Fprintln(stdout, out.Message)
	return 0
}

// modelOnly says an update's body changes only the model.
func modelOnly(body map[string]any) bool {
	for k := range body {
		if k != "modelGroup" && k != "provider" && k != "model" && k != "thinking" {
			return false
		}
	}
	return len(body) > 0
}

// hostOnly says an update's body changes only the host.
func hostOnly(body map[string]any) bool {
	_, host := body["host"]
	_, why := body["why"]
	return host && (len(body) == 1 || why && len(body) == 2)
}

const scheduleListSQL = `SELECT id, name, status, workflow_name AS workflow,
  CASE WHEN cron <> '' THEN cron || ' ' || coalesce(nullif(timezone, ''), 'UTC') WHEN every_seconds IS NOT NULL THEN 'every ' || every_seconds || 's' ELSE 'once ' || run_at END AS cadence,
  coalesce(nullif(host, ''), '(most room)') AS host,
  CASE WHEN pending_host IS NOT NULL THEN coalesce(nullif(pending_host->>'host', ''), '(most room)') END AS host_waiting_for_approval, repo,
  coalesce(nullif(orchestrator_model_group, ''), nullif(orchestrator_provider || '/' || orchestrator_model, '/'), '(workflow''s)') AS model,
  CASE WHEN pending_model IS NOT NULL THEN coalesce(nullif(pending_model->>'modelGroup', ''), nullif((pending_model->>'provider') || '/' || (pending_model->>'model'), '/'), '(workflow''s)') END AS model_waiting_for_approval,
  queue_priority, next_fire_at, last_outcome, last_run_status, started, skipped, missed, refused
FROM workflow_schedule_status ORDER BY status, next_fire_at NULLS LAST, name`

const scheduleShowSQL = `SELECT s.*, w.name AS workflow_name FROM workflow_schedules s JOIN workflows w ON w.id = s.workflow_id WHERE s.id = '$ID'`

const scheduleFiringsSQL = `SELECT slot, kind, outcome, run_id, reason, created_at FROM workflow_schedule_firings
WHERE schedule_id = '$ID' ORDER BY created_at DESC, id DESC LIMIT 30`

// scheduleFlags is a create's spec or an update's patch: for an update only the flags given.
func scheduleFlags(cmd string, args []string, stdin io.Reader) (map[string]any, error) {
	fs := flag.NewFlagSet("intelligence schedule "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	for _, name := range []string{"workflow", "name", "input", "cron", "tz", "every", "at", "host", "repo", "model-group", "provider", "model",
		"thinking", "overlap", "queue-priority", "catch-up", "max-runs", "expires-at", "expires-in", "source", "why"} {
		fs.String(name, "", "")
	}
	paused := fs.Bool("paused", false, "")
	mayEnd := fs.Bool("runs-may-end", false, "")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	set, strs := map[string]bool{}, map[string]string{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	fs.VisitAll(func(f *flag.Flag) { strs[f.Name] = f.Value.String() })
	body := map[string]any{}
	keys := map[string]string{"workflow": "workflowId", "name": "name", "cron": "cron", "tz": "timezone", "every": "every",
		"host": "host", "repo": "repo", "model-group": "modelGroup", "provider": "provider", "model": "model", "thinking": "thinking", "overlap": "overlap",
		"queue-priority": "queuePriority", "catch-up": "catchUp", "source": "source", "why": "why"}
	for flagName, key := range keys {
		if set[flagName] {
			body[key] = strings.TrimSpace(strs[flagName])
		}
	}
	if set["input"] {
		used := false
		text, err := readTextFlag("--input", strs["input"], stdin, &used)
		if err != nil {
			return nil, err
		}
		body["input"] = text
	}
	if set["at"] {
		if _, err := time.Parse(time.RFC3339, strs["at"]); err != nil {
			return nil, fmt.Errorf("--at %q: want RFC 3339, such as 2027-01-31T09:00:00-05:00", strs["at"])
		}
		body["at"] = strs["at"]
	}
	if set["max-runs"] {
		n, err := strconv.Atoi(strs["max-runs"])
		if err != nil || n < 0 {
			return nil, fmt.Errorf("--max-runs %q: want a whole number (0 clears it on update)", strs["max-runs"])
		}
		body["maxRuns"] = n
	}
	switch {
	case set["expires-at"] && set["expires-in"]:
		return nil, errors.New("--expires-at and --expires-in: pick one")
	case set["expires-at"]:
		if v := strs["expires-at"]; v != "" {
			if _, err := time.Parse(time.RFC3339, v); err != nil {
				return nil, fmt.Errorf("--expires-at %q: want RFC 3339", v)
			}
		}
		body["expiresAt"] = strs["expires-at"]
	case set["expires-in"]:
		d, err := time.ParseDuration(strs["expires-in"])
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("--expires-in %q: want a duration such as 72h", strs["expires-in"])
		}
		body["expiresAt"] = time.Now().Add(d).UTC().Format(time.RFC3339)
	}
	if set["runs-may-end"] {
		body["runsMayEnd"] = *mayEnd
	}
	if *paused {
		if cmd != "create" {
			return nil, errors.New("--paused is for create; use intelligence schedule pause")
		}
		body["paused"] = true
	}
	// On update, --tz alone moves a cron schedule to another zone (the server refuses it on any other).
	if set["tz"] && (set["every"] || set["at"] || cmd == "create" && !set["cron"]) {
		return nil, errors.New("--tz goes with --cron")
	}
	cadences := 0
	for _, c := range []string{"cron", "every", "at"} {
		if set[c] {
			cadences++
		}
	}
	if cadences > 1 {
		return nil, errors.New("give one cadence: --cron, --every or --at")
	}
	if cmd == "create" {
		for _, need := range []string{"workflow", "name", "input"} {
			if !set[need] || strings.TrimSpace(strs[need]) == "" {
				return nil, fmt.Errorf("create needs --%s", need)
			}
		}
		if cadences == 0 {
			return nil, errors.New("create needs a cadence: --cron, --every or --at")
		}
	} else if len(body) == 0 {
		return nil, errors.New("update needs at least one change")
	}
	if set["why"] && (cmd == "create" || !hostOnly(body)) {
		return nil, errors.New("--why goes with an update of only --host")
	}
	return body, nil
}

// resolveWorkflowName is the id of the account's workflow named name.
func resolveWorkflowName(ctx context.Context, name string, getenv func(string) string, stdin io.Reader, stderr io.Writer, client *http.Client) (string, int) {
	var out bytes.Buffer
	q := "SELECT id FROM workflows WHERE deleted_at IS NULL AND name = '" + strings.ReplaceAll(name, "'", "''") + "' ORDER BY created_at"
	if code := SQLCLI(ctx, "sql", []string{"--json", q}, getenv, stdin, &out, stderr, client); code != 0 {
		return "", code
	}
	var res sqlAnswer
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		fmt.Fprintf(stderr, "reading workflows: %v\n", err)
		return "", 1
	}
	switch len(res.Rows) {
	case 0:
		fmt.Fprintf(stderr, "no workflow named %q: give its id, or its exact name (intelligence sql 'SELECT id, name FROM workflows WHERE deleted_at IS NULL')\n", name)
		return "", 1
	case 1:
		if id, ok := res.Rows[0][0].(string); ok {
			return id, 0
		}
	}
	fmt.Fprintf(stderr, "%d workflows are named %q: give the id of the one you mean\n", len(res.Rows), name)
	return "", 1
}

// scheduleRequest sends one JSON request to the server with this host's key; it returns the body
// of a 2xx answer, or prints the server's refusal and returns exit code 1.
func scheduleRequest(ctx context.Context, method, path string, body any, getenv func(string) string, stderr io.Writer, client *http.Client) ([]byte, int) {
	server, key, err := hostConfig(getenv)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return nil, 1
	}
	b, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(server, "/")+path, bytes.NewReader(b))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return nil, 1
	}
	req.Header.Set("Content-Type", "application/json")
	setHostKey(req, key)
	if agent := caller.FromEnv(getenv); agent != "" {
		req.Header.Set(workflow.AgentHeader, agent)
	}
	res, err := HostClient(getenv, client).Do(req)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return nil, 1
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode/100 != 2 {
		fmt.Fprintf(stderr, "%s: %s\n", res.Status, strings.TrimSpace(string(raw)))
		return nil, 1
	}
	return raw, 0
}
