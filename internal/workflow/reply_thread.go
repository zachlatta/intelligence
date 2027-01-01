package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ReplyThread is the email thread a run started from a proposal replies in: the thread where the
// run that filed the proposal (a voice memo or email run) answered Zach. View
// workflow_run_reply_threads finds it.
type ReplyThread struct {
	OriginRun      string // the run that filed the proposal
	OriginWorkflow string // its workflow's name
	Channel        string // email
	ThreadID       string // Gmail thread of its latest email answer, checked answers first
	MessageID      string // that answer's message
}

// ReplyThreadOf is run's reply thread, or nil when it was not started from a proposal another run
// filed after answering in an email thread. It is read each time, not copied at approval: Zach can
// approve before the proposing run has recorded its answer.
func ReplyThreadOf(ctx context.Context, tx pgx.Tx, run string) (*ReplyThread, error) {
	var rt ReplyThread
	err := tx.QueryRow(ctx, `SELECT origin_run_id::text, origin_workflow, channel, thread_id, message_id
		FROM workflow_run_reply_threads WHERE run_id = $1`, run).Scan(&rt.OriginRun, &rt.OriginWorkflow, &rt.Channel, &rt.ThreadID, &rt.MessageID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rt, nil
}

// runVars is r's prompt variables with what is read from the database: its reply thread.
func (e *Engine) runVars(ctx context.Context, tx pgx.Tx, r run) (Vars, error) {
	v := r.vars()
	rt, err := ReplyThreadOf(ctx, tx, r.ID)
	if err != nil {
		return v, err
	}
	v.ReplyThread = rt
	v.GateReviews, err = heldToGateReviews(ctx, tx, r)
	return v, err
}

func (rt ReplyThread) readCommand() string {
	data, _ := json.Marshal(map[string]string{"thread_id": rt.ThreadID})
	return "pdw call zrl_bot_email_control__get_thread --data " + shellQuote(string(data))
}

// replyThreadSection tells the orchestrator where the request it works on was answered, and that
// the run ends with a reply there.
func replyThreadSection(rt ReplyThread) string {
	return fmt.Sprintf("Reply thread: this run was proposed by run %s (%s), which answered the request in email thread %s "+
		"(its answer was message %s, from the zrl-bot mailbox). Read the thread with %s. "+
		"When the work is done, the last step replies in that thread, not in a new email: in plain words, what is now live, "+
		"and anything Zach or the original requester still has to do. The last step's instructions say how. "+
		"If the run ends early (fail, or skip to the end), the worker that sends the answer replies there instead, saying plainly what happened and what is still needed. "+
		"Pass this to every worker that drafts or sends email.",
		rt.OriginRun, rt.OriginWorkflow, rt.ThreadID, rt.MessageID, rt.readCommand())
}

// replyThreadStepRule is the last step's instruction to reply in the reply thread and record it.
func replyThreadStepRule(run string, rt ReplyThread) string {
	return fmt.Sprintf("Reply in email thread %[1]s, where run %[2]s (%[3]s) answered the request this run came from (read it with %[4]s). "+
		"Send it from the zrl-bot mailbox with reply_to_message to the latest message in the thread, as the zrl-bot-email skill says, "+
		"to the same recipients as that earlier answer (Zach, and the original requester when it went to them), and check the delivered to list. "+
		"In HTML and plain words, say what is now live (if nothing landed, what was found or decided), then anything Zach or the original requester still has to do, "+
		"or \"Nothing needed from you.\" Use their words: no ids, workflow names, repository paths, host names or commit hashes. "+
		"This reply is the run's answer and takes the place of a new email with the same result: search the thread first and send it once. "+
		"Record it with intelligence workflow answer --run %[5]s --channel email --message-id <sent id> --thread-id %[1]s --checked.",
		rt.ThreadID, rt.OriginRun, rt.OriginWorkflow, rt.readCommand(), run)
}

// ProposalEmailRule reaches every email and voice memo workflow's orchestrator prompt
// (OrchestratorPrompt), saved ones included. Their proposal emails carried the proposal id, the
// workflow's name and id, the repository's path and host, as plain text with a bare URL.
const ProposalEmailRule = `When this run files a run proposal for Zach to approve (intelligence workflow propose, or propose_mutation with operation run), ` +
	`set "runId" to this run's id, so the run he approves knows this email thread and replies in it when it lands. ` +
	`Then email him about it, as the zrl-bot-email skill says: in the request's email thread, or a new email when there is none (a voice memo has no thread), and that email's thread is the one the approved run replies in. Make it HTML, with one plain sentence on what will change once he approves ` +
	`(what he or the requester will see or be able to do, in their words), then an Approve button linking the proposal's approvalURL: ` +
	`<a href="<approvalURL>" style="display:inline-block;background:#0969da;color:#ffffff;text-decoration:none;font-weight:600;padding:10px 18px;border-radius:6px">Approve</a>. ` +
	`Nothing more is needed. Never put proposal ids, workflow names (such as Factory Task), run ids, repository names or paths, host names or the task input in its subject or body: ` +
	`the review page shows them. The subject says the change in plain words. Record the sent email as this run's answer, with its --thread-id. Pass this rule to every worker.`

type proposalKey struct{}

type launchTokenKey struct{}

type retryOfKey struct{}

// withProposal marks ctx as approving run proposal id, so the run it starts is linked to it
// (linkOriginTx) before its orchestrator's prompt is written in the same transaction.
func withProposal(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, proposalKey{}, id)
}

// withLaunchToken marks ctx as launching a run with agent token id, so the run is linked to it
// (linkOriginTx).
func withLaunchToken(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, launchTokenKey{}, id)
}

// withRetryOf marks ctx as retrying failed run id, so the retry is linked to it (linkOriginTx)
// before its orchestrator's prompt is written in the same transaction.
func withRetryOf(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, retryOfKey{}, id)
}

// linkOriginTx records where r came from as soon as r exists: the proposal ctx approves
// (started_run_id), the agent token ctx launches it with (agent_token_id) or the failed run ctx
// retries (retried_from_run_id). A fixed-project run's
// orchestrator prompt is written before the approval or retry finishes, and it reads them
// (workflow_run_reply_threads) to find the thread its last step replies in.
func linkOriginTx(ctx context.Context, tx pgx.Tx, r run) error {
	if id, _ := ctx.Value(proposalKey{}).(string); id != "" {
		if _, err := tx.Exec(ctx, "UPDATE workflow_proposals SET started_run_id = $2 WHERE id = $1 AND account_id = $3 AND started_run_id IS NULL", id, r.ID, r.Account); err != nil {
			return err
		}
	}
	if id, _ := ctx.Value(launchTokenKey{}).(string); id != "" {
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET agent_token_id = $2 WHERE id = $1", r.ID, id); err != nil {
			return err
		}
	}
	if id, _ := ctx.Value(retryOfKey{}).(string); id != "" {
		if _, err := tx.Exec(ctx, "UPDATE workflow_runs SET retried_from_run_id = $2 WHERE id = $1 AND account_id = $3", r.ID, id, r.Account); err != nil {
			return err
		}
	}
	return nil
}
