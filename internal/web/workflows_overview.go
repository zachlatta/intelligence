package web

import (
	"context"
	"fmt"
	"math"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The top of /workflows: what needs a reply, then what is in progress. Both read through the
// account's role, like the rest of the page, so they show what the same SQL would.

// liveStatuses are the runs In progress lists: every run not ended and not waiting on a reply.
var liveStatuses = []string{workflow.WaitingDependency, workflow.DependencyBlocked, workflow.FindingProject, workflow.StartingOrchestrator, workflow.Running, workflow.Queued, workflow.Stalled}

// activeRunsLimit bounds In progress; the history table below still lists every run.
const activeRunsLimit = 200

// unansweredRun is a run that owed an answer and ended (failed or canceled) without one
// (workflow_runs_ended_unanswered): Needs you offers Retry for a failed one and Dismiss for each.
type unansweredRun struct {
	ID, Title, Workflow, Status, Error string
	NothingRan, WorkflowDeleted        bool
	FinishedAt                         *time.Time
}

// Label says plainly how it ended without an answer.
func (u unansweredRun) Label() string {
	switch {
	case u.Status == workflow.Canceled:
		return "Never answered: canceled"
	case u.NothingRan:
		return "Never answered: failed before it started"
	}
	return "Never answered: failed"
}

// CanRetry says whether Retry may start it again: only a failed run whose workflow still exists.
func (u unansweredRun) CanRetry() bool { return u.Status == workflow.Failed && !u.WorkflowDeleted }

// unansweredRunsLimit bounds the ended unanswered runs Needs you lists, newest first.
const unansweredRunsLimit = 50

// readUnansweredRuns reads the account's ended runs that owed an answer and got none.
func readUnansweredRuns(ctx context.Context, p *pgxpool.Pool) ([]unansweredRun, error) {
	rows, err := p.Query(ctx, `SELECT u.id::text, u.title, w.name, u.status, u.error, u.nothing_ran, w.deleted_at IS NOT NULL, u.finished_at
		FROM workflow_runs_ended_unanswered u JOIN workflows w ON w.id = u.workflow_id
		ORDER BY coalesce(u.finished_at, u.requested_at) DESC, u.id LIMIT $1`, unansweredRunsLimit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (unansweredRun, error) {
		var u unansweredRun
		err := row.Scan(&u.ID, &u.Title, &u.Workflow, &u.Status, &u.Error, &u.NothingRan, &u.WorkflowDeleted, &u.FinishedAt)
		return u, err
	})
}

// waitingRun is a run waiting on a reply, with how long it has waited and the start of its question.
type waitingRun struct {
	runRow
	Waited, Question string
	// AskLine is the first line of its ask; Prefill the reply an MCP client drafted for it, if any.
	AskLine, Prefill string
	// OwnPage says why it is answered on its own page, not in the bulk reply panel: it waits on
	// the human's sign-off or asks for secrets. "" when the bulk panel can send its reply.
	OwnPage string
	// DevboxTeardownAt is when the ephemeral devbox hosting this waiting run begins hard-cap
	// teardown (hard_expires_at minus wipe budget), or nil if the run is not on an active devbox.
	DevboxTeardownAt *time.Time
	DevboxTeardownIn string
	// FallbackNotice is non-empty when a bot-owned run fell back to Zach's Needs you list because
	// its bot has not answered (>12h wait, bot deleted, bot paused, or no active session).
	FallbackNotice  string
	EscalatedReason string
}

// Bulk says whether the bulk reply panel lists the run.
func (w waitingRun) Bulk() bool { return w.OwnPage == "" }

// bulkPrefilled counts the waiting runs the bulk reply panel can send a prefilled reply to. The
// Needs you list offers "Review N prefilled replies" from two.
func bulkPrefilled(runs []waitingRun) int {
	n := 0
	for _, r := range runs {
		if r.Bulk() && r.Prefill != "" {
			n++
		}
	}
	return n
}

// bulkReplyable counts the waiting runs the bulk reply panel lists.
func bulkReplyable(runs []waitingRun) int {
	n := 0
	for _, r := range runs {
		if r.Bulk() {
			n++
		}
	}
	return n
}

// askFirstLine skips the blank lines an ask's note may start with; the bulk panel shows the rest.
func askFirstLine(s string) string {
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return ""
}

// readWaitingRuns reads the runs waiting on Zach's reply, oldest ask first, each with the start
// of its note and the time since its latest ask (its last update when it has no ask event).
// Bot-owned runs that are currently handled by their bot are excluded and returned in botHandledIDs.
func readWaitingRuns(ctx context.Context, p *pgxpool.Pool, now time.Time) ([]waitingRun, []string, error) {
	rows, err := p.Query(ctx, runRowSelect+"WHERE r.status = ANY($1) ORDER BY r.created_at, r.id", []string{workflow.Waiting, workflow.ParkedSignoff})
	if err != nil {
		return nil, nil, err
	}
	runs, err := pgx.CollectRows(rows, scanRunRow)
	if err != nil || len(runs) == 0 {
		return nil, nil, err
	}
	ids := make([]string, len(runs))
	for i, r := range runs {
		ids[i] = r.ID
	}
	asked := map[string]time.Time{}
	rows, err = p.Query(ctx, `SELECT run_id::text, max(at) FROM workflow_run_events
		WHERE kind = 'ask' AND run_id = ANY($1::uuid[]) GROUP BY run_id`, ids)
	if err != nil {
		return nil, nil, err
	}
	var id string
	var at time.Time
	if _, err := pgx.ForEachRow(rows, []any{&id, &at}, func() error { asked[id] = at; return nil }); err != nil {
		return nil, nil, err
	}
	prefills := map[string]string{}
	rows, err = p.Query(ctx, `SELECT DISTINCT ON (run_id) run_id::text, reply_text FROM workflow_prefills
		WHERE active AND target_kind = 'ask' AND run_id = ANY($1::uuid[]) ORDER BY run_id, created_at DESC, id DESC`, ids)
	if err != nil {
		return nil, nil, err
	}
	var text string
	if _, err := pgx.ForEachRow(rows, []any{&id, &text}, func() error { prefills[id] = text; return nil }); err != nil {
		return nil, nil, err
	}
	secrets := map[string]bool{}
	rows, err = p.Query(ctx, `SELECT DISTINCT run_id::text FROM workflow_run_secrets WHERE status = 'pending' AND run_id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, nil, err
	}
	if _, err := pgx.ForEachRow(rows, []any{&id}, func() error { secrets[id] = true; return nil }); err != nil {
		return nil, nil, err
	}
	hosts := make([]string, 0, len(runs))
	seenHosts := map[string]bool{}
	for _, r := range runs {
		if r.Host != "" && !seenHosts[r.Host] {
			seenHosts[r.Host] = true
			hosts = append(hosts, r.Host)
		}
	}
	teardowns, err := readDevboxTeardowns(ctx, p, hosts)
	if err != nil {
		return nil, nil, err
	}
	var out []waitingRun
	var botHandledIDs []string
	for _, r := range runs {
		since, ok := asked[r.ID]
		if !ok {
			since = r.UpdatedAt
		}
		isSignoff := r.Status == workflow.ParkedSignoff || (r.Step >= 0 && r.Step < len(r.Steps) && (r.Steps[r.Step].Kind == workflow.KindSignoff || r.Steps[r.Step].RequireHumanSignoff))
		target, err := workflow.EvaluateRunWaitTarget(ctx, p, workflow.RunWaitParams{
			RunID:            r.ID,
			WorkflowID:       r.WorkflowID,
			Status:           r.Status,
			Repo:             r.Repo,
			RepoURL:          r.RepoURL,
			IsSignoff:        isSignoff,
			OwnerBotID:       r.OwnerBotID,
			OwnerBotSlug:     r.OwnerBotSlug,
			AskBlockedBy:     r.AskBlockedBy,
			EscalatedToOwner: r.EscalatedToOwner,
			HasPendingSecret: secrets[r.ID],
			WaitedSince:      since,
		}, now)
		if err != nil {
			return nil, nil, err
		}
		if !target.NeedsOwner {
			botHandledIDs = append(botHandledIDs, r.ID)
			continue
		}
		w := waitingRun{
			runRow:          r,
			Waited:          waitedFor(now.Sub(since)),
			Question:        noteExcerpt(r.Note, 280),
			AskLine:         noteExcerpt(askFirstLine(r.Note), 200),
			Prefill:         prefills[r.ID],
			FallbackNotice:  target.FallbackNotice,
			EscalatedReason: r.EscalatedReason,
		}
		if td, ok := teardowns[r.Host]; ok {
			t := td
			w.DevboxTeardownAt = &t
			w.DevboxTeardownIn = formatTeardownIn(td.Sub(now))
		}
		switch {
		case r.Status == workflow.ParkedSignoff || r.Step >= 0 && r.Step < len(r.Steps) && r.Steps[r.Step].RequireHumanSignoff:
			w.OwnPage = "waits on your sign-off"
		case secrets[r.ID]:
			w.OwnPage = "asks for secrets"
		}
		out = append(out, w)
	}
	return out, botHandledIDs, nil
}

// readDevboxTeardowns returns each active devbox's teardown start time (hard_expires_at minus its
// provider's wipe budget) for the given host names, readable via the account's read-only role.
func readDevboxTeardowns(ctx context.Context, p *pgxpool.Pool, hosts []string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if len(hosts) == 0 {
		return out, nil
	}
	rows, err := p.Query(ctx, `SELECT host_name, provider, hard_expires_at
		FROM devbox_instances
		WHERE host_name = ANY($1::text[]) AND state NOT IN ('deleted', 'failed')`, hosts)
	if err != nil {
		return nil, err
	}
	var host, provider string
	var hardExpiresAt time.Time
	_, err = pgx.ForEachRow(rows, []any{&host, &provider, &hardExpiresAt}, func() error {
		td := workflow.DevboxTeardownAt(provider, hardExpiresAt)
		if prev, ok := out[host]; !ok || td.After(prev) {
			out[host] = td
		}
		return nil
	})
	return out, err
}

func readDevboxTeardown(ctx context.Context, p *pgxpool.Pool, host string) (*time.Time, error) {
	if host == "" {
		return nil, nil
	}
	m, err := readDevboxTeardowns(ctx, p, []string{host})
	if err != nil {
		return nil, err
	}
	td, ok := m[host]
	if !ok {
		return nil, nil
	}
	return &td, nil
}

func formatTeardownIn(rem time.Duration) string {
	if rem <= 0 {
		return "imminent"
	}
	mins := max(int(math.Ceil(rem.Minutes())), 1)
	if mins < 60 {
		return fmt.Sprintf("in %dm", mins)
	}
	h, m := mins/60, mins%60
	if m == 0 {
		return fmt.Sprintf("in %dh", h)
	}
	return fmt.Sprintf("in %dh %dm", h, m)
}

// readActiveRuns caps In progress at activeRunsLimit runs, newest first, so a backlog cannot make
// the page unbounded; the history table's status tabs still reach every live run.
func readActiveRuns(ctx context.Context, p *pgxpool.Pool) ([]runRow, error) {
	rows, err := p.Query(ctx, runRowSelect+"WHERE r.status = ANY($1) ORDER BY r.created_at DESC, r.id DESC LIMIT $2", liveStatuses, activeRunsLimit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanRunRow)
}

// stepCount is how many live runs are at one place: a step's title, or a stage before or outside
// the steps (queued, finding the project, starting, stalled).
type stepCount struct {
	Label string
	Count int
}

// stepCounts counts runs by where they are: queued, finding the project and starting first,
// then the steps in the order they come in their workflows, and stalled runs last. Steps of the
// same title in different workflows count together.
func stepCounts(runs []runRow) []stepCount {
	type place struct {
		label      string
		rank, step int
	}
	where := func(r runRow) place {
		switch r.Status {
		case workflow.WaitingDependency:
			return place{"Waiting on dependency", -1, 0}
		case workflow.DependencyBlocked:
			return place{"Blocked on dependency", 5, 0}
		case workflow.Queued:
			return place{"Queued", 0, 0}
		case workflow.FindingProject:
			return place{"Finding the project", 1, 0}
		case workflow.StartingOrchestrator:
			return place{"Starting", 2, 0}
		case workflow.Stalled:
			return place{"Stalled", 4, 0}
		}
		if r.Step < len(r.Steps) {
			return place{r.Steps[r.Step].Title, 3, r.Step}
		}
		return place{"Finishing", 3, len(r.Steps)}
	}
	var places []place
	counts := map[string]int{}
	for _, r := range runs {
		p := where(r)
		if counts[p.label] == 0 {
			places = append(places, p)
		}
		counts[p.label]++
	}
	// a stable insertion sort: few places, and ties keep the order runs first showed them
	for i := 1; i < len(places); i++ {
		for j := i; j > 0 && (places[j].rank < places[j-1].rank ||
			places[j].rank == places[j-1].rank && places[j].step < places[j-1].step); j-- {
			places[j], places[j-1] = places[j-1], places[j]
		}
	}
	out := make([]stepCount, len(places))
	for i, p := range places {
		out[i] = stepCount{p.label, counts[p.label]}
	}
	return out
}

// stepMark is one step of a run's progress bar.
type stepMark struct {
	Title, State string // State: "done", "now" or ""
}

// StepMarks are r's steps for its progress bar: those before its step done, its step now.
// Runs not yet at a step (queued, finding the project, starting) have none done.
func (r runRow) StepMarks() []stepMark {
	at := -1
	switch r.Status {
	case workflow.Running, workflow.Waiting, workflow.ParkedSignoff, workflow.Stalled:
		at = r.Step
	}
	out := make([]stepMark, len(r.Steps))
	for i, s := range r.Steps {
		out[i].Title = s.Title
		switch {
		case i < at:
			out[i].State = "done"
		case i == at:
			out[i].State = "now"
		}
	}
	return out
}

// StepOf says which step r is at, “Step 2 of 7 · Meets the request”, or where it is before its
// steps (“Finding the project”, “2nd in line for host-1”).
func (r runRow) StepOf() string {
	switch r.Status {
	case workflow.Running, workflow.Waiting, workflow.ParkedSignoff, workflow.Stalled:
		if r.Step < len(r.Steps) {
			return fmt.Sprintf("Step %d of %d · %s", r.Step+1, len(r.Steps), r.Steps[r.Step].Title)
		}
	}
	w := r.Where()
	if w == "" {
		return ""
	}
	return strings.ToUpper(w[:1]) + w[1:]
}

// RepoName is the last part of r's project directory (“app” for /home/someone/dev/app).
func (r runRow) RepoName() string {
	if r.Repo == "" {
		return ""
	}
	return path.Base(strings.TrimRight(r.Repo, "/"))
}

var (
	mdLink   = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	mdMarker = regexp.MustCompile(`(?m)^\s*(#{1,6}|[-*+]|>)\s+`)
	mdInline = strings.NewReplacer("**", "", "__", "", "`", "")
)

// noteExcerpt is the start of a Markdown note as one line of plain text, at most n runes: link
// text without its address, no heading, bullet or emphasis marks, and an ellipsis when cut.
func noteExcerpt(note string, n int) string {
	s := mdLink.ReplaceAllString(note, "$1")
	s = mdMarker.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(mdInline.Replace(s)), " ")
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	cut := n - 1
	if runes[cut] != ' ' {
		if i := strings.LastIndex(string(runes[:cut]), " "); i > 0 {
			return strings.TrimSpace(string(runes[:cut])[:i]) + "…"
		}
	}
	return strings.TrimSpace(string(runes[:cut])) + "…"
}

// waitedFor is a wait in words: “under a minute”, “5m”, “1h 35m”, “1d 2h”.
func waitedFor(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
	}
	return fmt.Sprintf("%dd %dh", int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour))
}
