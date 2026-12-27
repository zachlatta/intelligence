package workflow

// Who may do what to the merge queue (README, Merge queue):
//
//   - the owner, in a browser: everything;
//   - the bot that owns a run: take that run's change out, and put it back;
//   - a bot the owner named in stop_bot_ids: stop and start the queue;
//   - a bot the owner named in reorder_bot_ids: put a change first.
//
// Both lists are empty until the owner fills them, and only the owner changes them or the mode, so no
// bot gives itself more. A bot acts from its turn (/api/bot-turns/{id}/queue/), with its agent session,
// which must allow input and cover the run or the repository.

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/runner"
)

// QueueActor is who acts on a queue: the account's owner, or a bot.
type QueueActor struct {
	Account  int64
	Username string // the owner's
	BotID    string // "" for the owner
	slug     string
	session  AgentToken // the bot's
}

func (a QueueActor) name() string {
	if a.BotID == "" {
		return "account:" + a.Username
	}
	return BotSessionAgentID(a.slug)
}

// QueueBot is the bot whose session t is.
func (e *Engine) QueueBot(ctx context.Context, t AgentToken) (QueueActor, error) {
	a := QueueActor{Account: t.Account, BotID: t.BotID, session: t}
	if t.BotID == "" {
		return a, forbidden("only the owner, or a bot in its own session, acts on the merge queue")
	}
	err := e.p.QueryRow(ctx, `SELECT slug FROM bots WHERE id = $1 AND account_id = $2 AND deleted_at IS NULL`, t.BotID, t.Account).Scan(&a.slug)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, forbidden("this session's bot is gone")
	}
	return a, err
}

// useQueueSession checks, with the session's row held, that a's bot may still act with it on repo's
// queue or, when runID is given, on that run's change in it; and records the use. The owner needs none.
func (e *Engine) useQueueSession(ctx context.Context, tx pgx.Tx, a QueueActor, repo, runID string) error {
	if a.BotID == "" {
		return nil
	}
	cur, err := e.lockAgentToken(ctx, tx, a.Account, a.session.ID)
	if err != nil {
		return err
	}
	if !agentTokenLive(cur, e.Now()) || cur.BotID != a.BotID {
		return ErrAgentTokenInvalid
	}
	if !cur.HasAction(AgentTokenInput) {
		return forbidden("this agent session does not allow input, which the merge queue needs (it allows %s)", strings.Join(cur.Actions, ", "))
	}
	var covers bool
	var run, wf any
	if runID != "" {
		var wfID, dir, url string
		if err := tx.QueryRow(ctx, `SELECT workflow_id::text, repo, coalesce(repo_url, '') FROM workflow_runs WHERE id = $1 AND account_id = $2`, runID, a.Account).Scan(&wfID, &dir, &url); err != nil {
			return err
		}
		covers, run, wf = agentTokenScopeMatches(cur, runID, wfID, dir, url), runID, wfID
	} else {
		// The whole queue: a session for one run or for another repository does not reach it.
		covers = cur.Scope == AgentTokenScopeAll || cur.Scope == AgentTokenScopeWorkflow || cur.Scope == AgentTokenScopeWorkflows
		if cur.Scope == AgentTokenScopeRepo {
			own, err := canonicalAgentTokenRepo(cur.ScopeValue)
			covers = err == nil && own == repo
		}
	}
	if !covers {
		return forbidden("this is outside the agent session's scope (%s)", AgentTokenScopeLabel(cur.Scope, cur.ScopeValue))
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET use_count = use_count + 1, last_used_at = $2 WHERE id = $1`, cur.ID, e.Now()); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO agent_approval_token_uses (token_id, account_id, run_id, workflow_id, action, agent_id, at, allowed, bot_turn_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8)`, cur.ID, cur.Account, run, wf, AgentTokenInput, a.name(), e.Now(), botTurnOf(ctx))
	return err
}

// queueRefusal records that a's bot was refused with err, if it was, and returns err.
func (e *Engine) queueRefusal(ctx context.Context, a QueueActor, runID string, err error) error {
	var no *Refusal
	if err == nil || a.BotID == "" || !errors.As(err, &no) && !errors.Is(err, ErrNotFound) {
		return err
	}
	var run, wf any
	if uuidRe.MatchString(runID) {
		var wfID string
		if e.p.QueryRow(ctx, `SELECT workflow_id::text FROM workflow_runs WHERE id = $1 AND account_id = $2`, runID, a.Account).Scan(&wfID) == nil {
			run, wf = runID, wfID
		}
	}
	return e.recordAgentTokenRefusal(ctx, a.session, AgentTokenInput, a.name(), run, wf, "", err, "no such change or repository in a merge queue")
}

var (
	queueRepoRe = regexp.MustCompile(`^[a-z0-9.-]+/[a-z0-9-]{1,39}/[a-z0-9._-]{1,100}$`)
	botSlugRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	sha256Re    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

const maxQueueWhy = 300

// queueWhy is a reason fit to keep: one line of a bounded length.
func queueWhy(s string) (string, error) {
	s = oneLine(strings.TrimSpace(s))
	if err := agenttext.Validate(s); err != nil {
		return "", bad("%s", err)
	}
	if len(s) > maxQueueWhy {
		return "", bad("give the reason in one line of at most %d characters", maxQueueWhy)
	}
	return s, nil
}

// changeQueue makes a change to k's queue in one transaction with its record, then a pass over the line.
func (e *Engine) changeQueue(ctx context.Context, k queueRepo, a QueueActor, action, event, runID, text string, change func(tx pgx.Tx, s queueSettings) error) error {
	err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		if err := k.lock(ctx, tx); err != nil {
			return err
		}
		s, err := readQueueSettings(ctx, tx, k)
		if err != nil {
			return err
		}
		if err := e.useQueueSession(ctx, tx, a, k.repo, runID); err != nil {
			return err
		}
		if err := change(tx, s); err != nil {
			return err
		}
		if err := e.queueEvent(ctx, tx, k, event, a.name(), runID, "", text); err != nil {
			return err
		}
		summary := map[string]any{"by": a.name()}
		if action == "merge_queue.resolve_lease" {
			summary["resolution"] = text
		}
		if a.BotID != "" {
			summary["bot_id"] = a.BotID
		}
		if runID != "" {
			summary["run_id"] = runID
		}
		return audit.RecordTx(ctx, tx, audit.Entry{CreatedAt: e.Now(), AccountID: audit.AccountID(k.account), Action: action, ObjectType: "merge_queue", ObjectID: k.repo, Summary: summary})
	})
	if err != nil {
		return err
	}
	e.reconcileQueueBestEffort(ctx, k)
	return nil
}

// StopQueue stops repo's queue, or starts it again: no new train is planned while it is stopped.
func (e *Engine) StopQueue(ctx context.Context, a QueueActor, repo string, stop bool, why string) error {
	return e.queueRefusal(ctx, a, "", e.stopQueue(ctx, a, repo, stop, why))
}

func (e *Engine) stopQueue(ctx context.Context, a QueueActor, repo string, stop bool, why string) error {
	if !queueRepoRe.MatchString(repo) {
		return ErrNotFound
	}
	why, err := queueWhy(why)
	if err != nil {
		return err
	}
	event, action := "started", "merge_queue.start"
	if stop {
		event, action = "stopped", "merge_queue.stop"
	}
	return e.changeQueue(ctx, queueRepo{a.Account, repo}, a, action, event, "", why, func(tx pgx.Tx, s queueSettings) error {
		if a.BotID != "" && !slices.Contains(s.stopBots, a.BotID) {
			return forbidden("the owner has not named %s among the bots that may stop this queue", a.slug)
		}
		if !stop {
			_, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET stopped = false, stopped_reason = '', stopped_by = '', stopped_at = NULL WHERE account_id = $1 AND repo = $2`, a.Account, repo)
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET stopped = true, stopped_reason = $3, stopped_by = $4, stopped_at = $5 WHERE account_id = $1 AND repo = $2`,
			a.Account, repo, why, a.name(), e.Now())
		return err
	})
}

// queueItem is the queue run runID's change is in, and the bot that owns the run.
func (e *Engine) queueItem(ctx context.Context, account int64, runID string) (k queueRepo, ownerBot string, err error) {
	if !uuidRe.MatchString(runID) {
		return k, "", ErrNotFound
	}
	k.account = account
	err = e.p.QueryRow(ctx, `SELECT i.repo, coalesce(r.owner_bot_id::text, '') FROM repo_queue_items i JOIN workflow_runs r ON r.id = i.run_id
		WHERE i.run_id = $1 AND i.account_id = $2 AND i.state <> 'left'`, runID, account).Scan(&k.repo, &ownerBot)
	if errors.Is(err, pgx.ErrNoRows) {
		return k, "", ErrNotFound
	}
	return k, ownerBot, err
}

// RemoveFromQueue takes run runID's change out of its queue, or with back puts it in again. The run and
// its sign-off are as they were.
func (e *Engine) RemoveFromQueue(ctx context.Context, a QueueActor, runID string, back bool, why string) error {
	return e.queueRefusal(ctx, a, runID, e.removeFromQueue(ctx, a, runID, back, why))
}

func (e *Engine) removeFromQueue(ctx context.Context, a QueueActor, runID string, back bool, why string) error {
	why, err := queueWhy(why)
	if err != nil {
		return err
	}
	k, owner, err := e.queueItem(ctx, a.Account, runID)
	if err != nil {
		return err
	}
	if a.BotID != "" && a.BotID != owner {
		return forbidden("only its own bot, or the owner, takes a run's change out of the queue")
	}
	event, action := "taken_out", "merge_queue.take_out"
	if back {
		event, action = "put_back", "merge_queue.put_back"
	}
	return e.changeQueue(ctx, k, a, action, event, runID, why, func(tx pgx.Tx, _ queueSettings) error {
		if back {
			_, err := tx.Exec(ctx, `UPDATE repo_queue_items SET removed_at = NULL, removed_by = '', removed_why = '' WHERE run_id = $1`, runID)
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE repo_queue_items SET removed_at = $2, removed_by = $3, removed_why = $4 WHERE run_id = $1`, runID, e.Now(), a.name(), why)
		return err
	})
}

// PutFirst puts run runID's change before every other in its queue.
func (e *Engine) PutFirst(ctx context.Context, a QueueActor, runID string) error {
	return e.queueRefusal(ctx, a, runID, e.putFirst(ctx, a, runID))
}

func (e *Engine) putFirst(ctx context.Context, a QueueActor, runID string) error {
	k, _, err := e.queueItem(ctx, a.Account, runID)
	if err != nil {
		return err
	}
	return e.changeQueue(ctx, k, a, "merge_queue.put_first", "put_first", runID, "", func(tx pgx.Tx, s queueSettings) error {
		if a.BotID != "" && !slices.Contains(s.reorderBots, a.BotID) {
			return forbidden("the owner has not named %s among the bots that may put a change first", a.slug)
		}
		_, err := tx.Exec(ctx, `UPDATE repo_queue_items SET prioritized_by = $4, prioritized_at = $5,
			priority_rank = (SELECT coalesce(min(priority_rank), 0) - 1 FROM repo_queue_items WHERE account_id = $2 AND repo = $3 AND state <> 'left')
			WHERE run_id = $1`, runID, k.account, k.repo, a.name(), e.Now())
		return err
	})
}

// QueueSettingsChange is what the owner sets for a repository's queue; nil leaves a field as it is.
type QueueSettingsChange struct {
	Repo            string            `json:"repo"`
	Mode            *string           `json:"mode,omitempty"`
	StopBotSlugs    *[]string         `json:"stopBotSlugs,omitempty"`
	ReorderBotSlugs *[]string         `json:"reorderBotSlugs,omitempty"`
	BotIDs          map[string]string `json:"botIds,omitempty" tstype:"Record<string, string>"`
	// Recovery is a separate owner decision. It never restarts the queue.
	ResolveLease   string `json:"resolveLease,omitempty"`
	ObservedTip    string `json:"observedTip,omitempty"`
	SendersDrained bool   `json:"sendersDrained,omitempty"`
	Resolution     string `json:"resolution,omitempty"`
}

// SetQueue saves the owner's choices for a queue. No bot may: the lists say what bots may do.
func (e *Engine) SetQueue(ctx context.Context, a QueueActor, c QueueSettingsChange) error {
	if a.BotID != "" {
		return forbidden("only the owner changes the merge queue's settings")
	}
	if !queueRepoRe.MatchString(c.Repo) {
		return ErrNotFound
	}
	if c.ResolveLease != "" || c.ObservedTip != "" || c.SendersDrained || c.Resolution != "" {
		return e.resolveLandLease(ctx, a, c)
	}
	if c.Mode == nil && c.StopBotSlugs == nil && c.ReorderBotSlugs == nil {
		return bad("nothing to change: send mode, stopBotSlugs or reorderBotSlugs")
	}
	if c.Mode != nil && !slices.Contains([]string{runner.QueueOff, runner.QueueShadow, runner.QueueLand}, *c.Mode) {
		return bad("mode is off, shadow or land")
	}
	said, _ := json.Marshal(c)
	return e.changeQueue(ctx, queueRepo{a.Account, c.Repo}, a, "merge_queue.settings", "settings", "", string(said), func(tx pgx.Tx, _ queueSettings) error {
		var ids [2][]string
		for i, l := range []*[]string{c.StopBotSlugs, c.ReorderBotSlugs} {
			if l == nil {
				continue
			}
			slices.Sort(*l)
			*l = slices.Compact(*l)
			ids[i] = []string{}
			for _, slug := range *l {
				if !botSlugRe.MatchString(slug) {
					return bad("invalid bot name")
				}
				var id string
				err := tx.QueryRow(ctx, `SELECT id::text FROM bots WHERE account_id=$1 AND slug=$2 AND deleted_at IS NULL FOR SHARE`, a.Account, slug).Scan(&id)
				if errors.Is(err, pgx.ErrNoRows) {
					return bad("there is no bot %q", truncate(slug, 60))
				}
				if err != nil {
					return err
				}
				// A form edits grants against the identities it displayed. A
				// standalone owner API request may explicitly name a new grant.
				if (c.Mode != nil || c.BotIDs != nil) && c.BotIDs[slug] != id {
					return conflict("Bot identities changed. Reload the queue settings before saving.")
				}
				ids[i] = append(ids[i], id)
			}
			if *l == nil {
				*l = []string{}
			}
		}
		_, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET mode = coalesce($3, mode), stop_bot_slugs = coalesce($4, stop_bot_slugs), reorder_bot_slugs = coalesce($5, reorder_bot_slugs),
			stop_bot_ids=coalesce($8,stop_bot_ids),reorder_bot_ids=coalesce($9,reorder_bot_ids), updated_by = $6, updated_at = $7 WHERE account_id = $1 AND repo = $2`, a.Account, c.Repo, c.Mode, c.StopBotSlugs, c.ReorderBotSlugs, a.name(), e.Now(), ids[0], ids[1])
		return err
	})
}

// recordSolo keeps why r's owner wants its change in a train of its own, from the ask it makes for its
// sign-off now: with none, an earlier ask's no longer counts. Any other ask leaves it as it was.
func (e *Engine) recordSolo(ctx context.Context, tx pgx.Tx, r run, m Move) error {
	if m.ForStep != "" || !onSignoffStep(r) {
		if m.Solo != "" {
			return bad("--solo goes with the ask at a sign-off step")
		}
		return nil
	}
	why, err := queueWhy(m.Solo)
	if err != nil {
		return err
	}
	if why == "" {
		_, err := tx.Exec(ctx, `UPDATE repo_queue_items SET solo_why = '' WHERE run_id = $1 AND solo_why <> ''`, r.ID)
		return err
	}
	var origin string
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(origin_url), '') FROM host_repositories WHERE host = $1 AND directory = $2`, r.Host, r.Repo).Scan(&origin); err != nil {
		return err
	}
	repo, _ := repoIdentity(r.Repo, r.Host, origin)
	_, err = tx.Exec(ctx, `INSERT INTO repo_queue_items (run_id, account_id, repo, solo_why, updated_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (run_id) DO UPDATE SET solo_why = $4`, r.ID, r.Account, repo, why, e.Now())
	return err
}
