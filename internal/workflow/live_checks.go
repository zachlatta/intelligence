package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Live checks (README, Workflows, Finishing). Tests say the code is right; a live check says the
// landed change works where it runs. A run whose code landed (requireLiveCheck says what counts)
// finishes only once it has recorded its check: done, with what was seen, or open, with what to check,
// who does it and by when. The open ones are rows someone still owes (workflow_live_checks_open), not a
// sentence in a closing note: whoever does it, on any of the account's hosts or in the browser, closes
// them with the result.

// LiveCheckRule is appended to the land step at runtime, so saved workflows get it too.
const LiveCheckRule = "Live check: once this run's code is on the base branch, by its own push or another run's, the run finishes only after recording how the live check went. " +
	"Done, with what was seen: intelligence workflow live-check --run {{run}} --done '<what you saw>' [--link <url>]. " +
	"Not done yet: intelligence workflow live-check --run {{run}} --open '<what to check>' --owner <bot or person> --by <time, or 24h or 3d>."

// LandedElsewhereRule is appended to a V1 run's land step: a V2 run's never speaks of landed, and its
// refusal does when it applies.
const LandedElsewhereRule = "Commits this run did not push: if another run landed them, name it: intelligence workflow landed --run {{run}} --by <run id>. " +
	"If nothing was to land after all, say why: intelligence workflow landed --run {{run}} --nothing '<why>'. The run cannot finish while it has commits the base branch lacks and neither is said."

// liveCheckNext reminds a run whose landing was just recorded.
func liveCheckNext(r run) string {
	return " Before the run finishes, record its live check: " + liveCheckHow(r)
}

func liveCheckHow(r run) string {
	return fmt.Sprintf("done, with what was seen: intelligence workflow live-check --run %s --done '<what you saw>' [--link <url>]; "+
		"or open: intelligence workflow live-check --run %s --open '<what to check>' --owner <bot or person> --by <time, or 24h or 3d>.", r.ID, r.ID)
}

// requireLiveCheck refuses the finish of a run whose code is on the base branch until it recorded a
// live check of what landed. Code is there when a landing is recorded, the run's own or that of the
// run it named; or, unless nothing was to land, when a V1 run's approved change is no longer missing.
// When only Git found commits of the run there (f.Landed: pushed directly, or in another form), they
// need a check if the run's own version of its workflow has a land step, or if a change was
// approved: a workflow with neither pushes notes or state, which has nothing live to look at. The
// check is from after the last recorded landing, and of every commit Git found: a later delivery
// needs its own. A V2 checkout learns that its commits landed only as it fetches, so the commits of its
// recorded lands, and those a named carrier landed, need not be in the check. The verified deploy of a
// V2 run's last land (verify.go) is a check of that land, done by the land service: it does while
// nothing else landed.
func requireLiveCheck(ctx context.Context, tx pgx.Tx, r run, f FinishReport, answer *landingAnswer) error {
	var recorded, changed, checked bool
	var finishedOn int64 // a failed release's delivery landed too, when the run finishes on it
	if d := finishedDelivery(ctx, r.ID); d != nil {
		finishedOn = d.Request
	}
	if err := tx.QueryRow(ctx, `WITH own AS (SELECT id, sha, landed_sha, finished_at FROM repo_land_requests WHERE run_id = $1 AND kind = 'land'
			AND (status = 'landed' AND pushed IS DISTINCT FROM false OR status = 'equivalent' OR id = $4)),
		last AS (SELECT * FROM own ORDER BY finished_at DESC NULLS LAST, id DESC LIMIT 1),
		l AS (SELECT greatest((SELECT max(at) FROM workflow_run_events WHERE run_id = $1 AND kind = 'landed'), (SELECT finished_at FROM last),
			(SELECT landed_at FROM workflow_run_landing_answers WHERE run_id = $1)) AS at),
		known AS (SELECT CASE WHEN $3 THEN ARRAY(SELECT sha FROM own UNION SELECT landed_sha FROM own
			UNION SELECT unnest(commits) FROM workflow_run_landing_answers WHERE run_id = $1 AND kind = 'landed_by') ELSE '{}' END AS commits)
		SELECT l.at IS NOT NULL,
			EXISTS (SELECT 1 FROM signoff_changes WHERE run_id = $1 AND approved_at IS NOT NULL AND cardinality(patch) > 0),
			EXISTS (SELECT 1 FROM workflow_run_live_checks c WHERE c.run_id = $1 AND (l.at IS NULL OR c.created_at >= l.at)
				AND c.commits || known.commits @> $2)
			OR EXISTS (SELECT 1 FROM repo_deploy_verifications v JOIN last ON last.id = v.land_request_id
				WHERE v.run_id = $1 AND v.status = 'verified' AND last.finished_at = l.at AND ARRAY[last.sha, last.landed_sha] @> $2)
		FROM l, known`, r.ID, append([]string{}, f.Landed...), r.Runtime == RuntimeContainer, finishedOn).Scan(&recorded, &changed, &checked); err != nil {
		return err
	}
	direct := len(f.Landed) > 0 && (changed || r.Def.Index(LandStepID) >= 0)
	landed := recorded || direct || changed && answer == nil && r.Runtime != RuntimeContainer
	if !landed || checked {
		return nil
	}
	return refuseDelivery(fmt.Sprintf("Not finished: this run's code landed, and nothing says how the live check of it went. The run stays at step %d. "+
		"Record it, then finish again: %s", r.Step+1, liveCheckHow(r)))
}

// LiveCheck is a run's live check as it records it: Done (the outcome), or Open (what to check)
// with its Owner and By, an RFC 3339 time or a duration.
type LiveCheck struct {
	Done  string `json:"done,omitempty"`
	Open  string `json:"open,omitempty"`
	Owner string `json:"owner,omitempty"`
	By    string `json:"by,omitempty"`
	Link  string `json:"link,omitempty"` // done: where the result can be seen
	// Finish is what the CLI read of a V1 run's commits: the check is of those the base branch has.
	Finish *FinishReport `json:"finish,omitempty"`
}

type LiveCheckResult struct {
	Result string `json:"result"`
	Link   string `json:"link,omitempty"`
}

const maxLiveCheckText = 4000

func (c *LiveCheckResult) validate() error {
	c.Result, c.Link = strings.TrimSpace(c.Result), strings.TrimSpace(c.Link)
	if c.Result == "" || len(c.Result) > maxLiveCheckText {
		return bad("say what was seen, in at most %d bytes", maxLiveCheckText)
	}
	if c.Link != "" {
		u, err := url.Parse(c.Link)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(c.Link) > 2000 {
			return bad("the link must be an http or https address")
		}
	}
	return nil
}

// RecordLiveCheck records run id's live check, from an agent on its host. An identical open check
// that is still open is not added twice.
func (e *Engine) RecordLiveCheck(ctx context.Context, host, id string, c LiveCheck) (string, error) {
	if !uuidRe.MatchString(id) {
		return "", ErrNotFound
	}
	c.Open, c.Owner = strings.TrimSpace(c.Open), strings.TrimSpace(c.Owner)
	res := LiveCheckResult{Result: c.Done, Link: c.Link}
	var due time.Time
	if c.Open == "" {
		if c.Owner != "" || c.By != "" {
			return "", bad("owner and by go with an open check: say what to check")
		}
		if err := res.validate(); err != nil {
			return "", err
		}
	} else {
		var err error
		switch {
		case strings.TrimSpace(c.Done) != "" || c.Link != "":
			return "", bad("a check is done or open, not both")
		case len(c.Open) > maxLiveCheckText || c.Owner == "" || len(c.Owner) > 200:
			return "", bad("an open check needs what to check, an owner (the bot or person who does it) and by when")
		}
		if due, err = ParseStandingExpiry(c.By, e.Now()); err != nil {
			return "", bad("by must be a time in the next 30 days: RFC 3339, or a duration such as 24h or 3d")
		}
	}
	var msg string
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := scanRun(tx.QueryRow(ctx, runSelect+"WHERE r.id = $1 AND r.host = $2 FOR UPDATE OF r", id, host))
		if err != nil {
			return err
		}
		commits := []string{}
		if landed := runnerReportFrom(ctx).Landed; r.Runtime == RuntimeContainer && landed != "" {
			commits = append(commits, landed)
		} else if r.Runtime != RuntimeContainer && c.Finish != nil && c.Finish.problem() == "" {
			commits = append(commits, c.Finish.Landed...)
		}
		if c.Open == "" {
			if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_live_checks (account_id, run_id, created_at, result, link, closed_at, closed_by, commits)
				VALUES ($1, $2, $3, $4, $5, $3, $6, $7)`, r.Account, r.ID, e.Now(), res.Result, res.Link, liveCheckCloser(ctx), commits); err != nil {
				return err
			}
			msg = "Live check recorded as done."
			return e.event(ctx, tx, r, "live_check", ptr(r.Step), nil, "Done: "+res.Result)
		}
		var check int64
		err = tx.QueryRow(ctx, `UPDATE workflow_run_live_checks SET due_at = $4, created_at = $5, commits = $6
			WHERE run_id = $1 AND what = $2 AND owner = $3 AND closed_at IS NULL RETURNING id`, r.ID, c.Open, c.Owner, due, e.Now(), commits).Scan(&check)
		if errors.Is(err, pgx.ErrNoRows) {
			if err := tx.QueryRow(ctx, `INSERT INTO workflow_run_live_checks (account_id, run_id, what, owner, due_at, created_at, commits)
				VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`, r.Account, r.ID, c.Open, c.Owner, due, e.Now(), commits).Scan(&check); err != nil {
				return err
			}
			err = e.event(ctx, tx, r, "live_check", ptr(r.Step), nil, fmt.Sprintf("Open: %s (%s, by %s)", c.Open, c.Owner, due.UTC().Format(time.RFC3339)))
		}
		msg = fmt.Sprintf("Live check %d is open for %s until %s. Whoever does it closes it with: intelligence workflow live-check --close %d "+
			"--result '<what was seen>' [--link <url>].", check, c.Owner, due.UTC().Format(time.RFC3339), check)
		return err
	})
	return msg, err
}

// CloseLiveCheck closes account's open check id with its result. Any agent on the account's hosts
// may, or its signed-in owner: the owner of a check is a name, not a login, and who closed it is
// kept. An identical repeat is accepted; a closed check is never rewritten.
func (e *Engine) CloseLiveCheck(ctx context.Context, account, id int64, res LiveCheckResult) (string, error) {
	if err := res.validate(); err != nil {
		return "", err
	}
	msg := fmt.Sprintf("Live check %d is closed.", id)
	return msg, pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var runID, result, link string
		var closed bool
		err := tx.QueryRow(ctx, `SELECT run_id::text, closed_at IS NOT NULL, result, link FROM workflow_run_live_checks
			WHERE id = $1 AND account_id = $2 FOR UPDATE`, id, account).Scan(&runID, &closed, &result, &link)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if closed {
			if result == res.Result && link == res.Link {
				return nil
			}
			return conflict("Live check %d is already closed, with: %s", id, result)
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_run_live_checks SET result = $2, link = $3, closed_at = $4, closed_by = $5 WHERE id = $1`,
			id, res.Result, res.Link, e.Now(), liveCheckCloser(ctx)); err != nil {
			return err
		}
		return e.event(ctx, tx, run{ID: runID, Account: account}, "live_check", nil, nil, "Closed: "+res.Result)
	})
}

// liveCheckCloser is who ctx acts for, as closed_by keeps it.
func liveCheckCloser(ctx context.Context) string {
	h := hostActorFrom(ctx)
	switch {
	case h.Host == "":
		return "the signed-in owner"
	case h.AgentID == "":
		return "an agent on " + h.Host
	}
	return "agent " + h.AgentID + " on " + h.Host
}

// parseLiveCheckCLI reads `intelligence workflow live-check`: a run's check (--run with --done or
// --open), or the result of an open one (--close).
func parseLiveCheckCLI(args []string, stdin io.Reader, read func(run string) *FinishReport) (string, []byte, []string, error) {
	fs := flag.NewFlagSet("intelligence workflow live-check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var c LiveCheck
	var res LiveCheckResult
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
