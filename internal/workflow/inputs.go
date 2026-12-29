package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// An input is Zach's input to a run's orchestrator: his reply to its ask, or more input (an email in
// the run's thread or a note from its run page). workflow_run_input_deliveries links it to every
// message that carried it. A host whose Paseo daemon is down fails messages it is sent, so an
// input recorded then can fail to
// arrive (run 2c75da8c, 2026-11-19: the orchestrator asked the answered question again and the
// reply's instruction was lost). Such an input goes again, verbatim and once delivered never again,
// with the next message to the orchestrator: a watchdog continuation, Resume or more input; and
// an ask while a reply is undelivered gets the reply instead of going to Zach.
type input struct {
	Event int64
	At    time.Time
	Kind  string // reply, message or input; started: a follow-up's first prompt (stallUncertain)
	Text  string // the message first sent for it, verbatim
	// From is who sent it when not Zach himself (inputSender): an agent with his agent approval
	// token, an MCP client, an agent with a host's key or an API key. Redelivery keeps saying so.
	From string
	// New: no message was made for it yet, so the first that carries it is its original.
	New bool
}

// undeliveredInputs are run's inputs, oldest first, that no message carried: each carrier failed or
// expired, and none may still arrive. A carrier whose command row is gone counts as delivered.
// A run that continues an earlier orchestrator can also have inputs recorded with no message made
// for them (a standing input, while its first prompt was on its way): those from before the reply
// it is queued to resume with (resume_event_id); later ones follow it (deliverQueuedInputs).
func undeliveredInputs(ctx context.Context, tx pgx.Tx, runID string, now time.Time) ([]input, error) {
	rows, err := tx.Query(ctx, `SELECT e.id, e.at, e.kind,
  coalesce(c0.args->>'text', ''),
  (SELECT count(*) FROM workflow_run_input_deliveries d0 WHERE d0.command_id=o.command_id) = 1,
  o.event_id IS NULL, e.text, coalesce(k.name, ''), coalesce(e.mcp_token_id::text, ''), coalesce(e.actor_host, ''), coalesce(e.actor_agent_id, ''), coalesce(e.standing_input_id::text, ''), coalesce(e.agent_token_id::text, ''), `+inputCaller+`
 FROM workflow_run_events e
 LEFT JOIN workflow_run_input_deliveries o ON o.event_id=e.id AND o.via='original'
 LEFT JOIN commands c0 ON c0.id=o.command_id
 LEFT JOIN workflow_api_keys k ON k.id=e.api_key_id
 WHERE e.run_id=$1 AND (o.event_id IS NOT NULL OR (e.kind='input' AND EXISTS (SELECT 1 FROM workflow_runs r
   WHERE r.id=e.run_id AND r.continued_run_id IS NOT NULL AND (r.resume_event_id IS NULL OR e.id<r.resume_event_id))))
 AND NOT EXISTS (
  SELECT 1 FROM workflow_run_input_deliveries d LEFT JOIN commands c ON c.id=d.command_id
  WHERE d.event_id=e.id AND (d.command_id IS NULL OR c.status='succeeded'
   OR (c.status IN ('queued','sent','running') AND c.expires_at>$2)))
 ORDER BY e.id`, runID, now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (input, error) {
		var in input
		var cmdText, rawText string
		var alone bool
		var src inputSource
		if err := row.Scan(&in.Event, &in.At, &in.Kind, &cmdText, &alone, &in.New, &rawText, &src.apiKeyName, &src.mcpTokenID, &src.host, &src.agentID, &src.standingInputID, &src.agentTokenID, &src.callerKind, &src.callerID); err != nil {
			return in, err
		}
		in.From = inputSender(src)
		switch {
		case in.Kind == "input" && (cmdText == "" || !alone): // its message had other inputs too
			in.Text = formatInputHeading(src) + "\n\n" + rawText
		case cmdText == "":
			in.Text = rawText
		case alone: // whole, whatever its sender wrote in it
			in.Text = cmdText
		default:
			in.Text = ownText(cmdText)
		}
		return in, nil
	})
}

// inputSource is who sent an input other than the human: an API key, an MCP token, or an agent
// on an enrolled host with the host's key. All empty: the human.
type inputSource struct {
	apiKeyName, mcpTokenID, host, agentID, standingInputID, agentTokenID string
	callerKind, callerID                                                 string // the event's caller, for one that none of the above names
}

// inputCaller is the callerKind and callerID of input event e.
const inputCaller = `CASE e.kind WHEN 'input' THEN coalesce(e.caller->>'kind', '') ELSE '' END, coalesce(e.caller->>'id', '')`

// caller names the event's caller when it is not Zach and none of its sender columns names it: a message a
// move carried (withCarriedSender), or one whose token or API key is deleted.
func (s inputSource) caller() string {
	switch s.callerKind {
	case audit.ActorUnknown:
		return "an unknown sender (not known to be from Zach)"
	case audit.ActorHostKey, audit.ActorMCP, audit.ActorAPIKey, audit.ActorAgentToken, audit.ActorBotTurn:
		return fmt.Sprintf("%s %q (not Zach directly)", strings.ReplaceAll(s.callerKind, "_", " "), s.callerID)
	}
	return ""
}

type carriedSenderKey struct{}

// withCarriedSender is ctx for recording a message that a move carries as an input of sender's.
func withCarriedSender(ctx context.Context, sender audit.Actor) context.Context {
	return context.WithValue(audit.WithActor(ctx, sender), carriedSenderKey{}, sender)
}

// inputSourceFrom is the sender ctx carries (WithAPIActor, WithMCPActor, WithHostActor, withCarriedSender).
func inputSourceFrom(ctx context.Context) inputSource {
	if a, ok := ctx.Value(carriedSenderKey{}).(audit.Actor); ok {
		return inputSource{callerKind: a.Kind, callerID: a.ID}
	}
	h := hostActorFrom(ctx)
	return inputSource{apiKeyName: apiActorFrom(ctx).KeyName, mcpTokenID: mcpActorFrom(ctx).TokenID, host: h.Host, agentID: actorAgentID(ctx),
		agentTokenID: agentTokenActorFrom(ctx).TokenID}
}

// inputSender names who sent an input from s when it was not Zach himself, or "" (Zach, or his
// standing input).
func inputSender(s inputSource) string {
	switch {
	case s.standingInputID != "":
		return ""
	case s.agentTokenID != "" && s.agentID != "":
		return fmt.Sprintf("agent %s with Zach's agent approval token %s (on his behalf, not Zach directly)", s.agentID, shortRef(s.agentTokenID))
	case s.agentTokenID != "":
		return fmt.Sprintf("an agent with Zach's agent approval token %s (on his behalf, not Zach directly)", shortRef(s.agentTokenID))
	case s.mcpTokenID != "":
		return fmt.Sprintf("MCP token %s (an MCP client, not Zach directly)", shortRef(s.mcpTokenID))
	case s.host != "" && s.agentID != "":
		return fmt.Sprintf("agent %s on host %q (an agent with the host's key, not Zach directly)", s.agentID, s.host)
	case s.host != "":
		return fmt.Sprintf("an agent on host %q (an agent with the host's key, not Zach directly)", s.host)
	case s.apiKeyName != "":
		return fmt.Sprintf("API key %q (not Zach directly)", s.apiKeyName)
	}
	return s.caller()
}

func formatInputHeading(s inputSource) string {
	switch {
	case s.standingInputID != "":
		return fmt.Sprintf("Standing input %s for this run:", shortRef(s.standingInputID))
	case s.agentTokenID != "" && s.agentID != "":
		return fmt.Sprintf("Additional input from agent %s with Zach's agent approval token %s (an agent Zach granted this token in Intelligence, not Zach directly) for this run:", s.agentID, shortRef(s.agentTokenID))
	case s.agentTokenID != "":
		return fmt.Sprintf("Additional input from an agent with Zach's agent approval token %s (an agent Zach granted this token in Intelligence, not Zach directly) for this run:", shortRef(s.agentTokenID))
	case s.mcpTokenID != "":
		return fmt.Sprintf("Additional input from MCP token %s (an MCP client, not the human directly) for this run:", shortRef(s.mcpTokenID))
	case s.host != "" && s.agentID != "":
		return fmt.Sprintf("Additional input from agent %s on host %q (an agent with the host's key, not the human directly) for this run:", s.agentID, s.host)
	case s.host != "":
		return fmt.Sprintf("Additional input from an agent on host %q (an agent with the host's key, not the human directly) for this run:", s.host)
	case s.apiKeyName != "":
		return fmt.Sprintf("Additional input from API key %q for this run:", s.apiKeyName)
	}
	if from := s.caller(); from != "" {
		return "Additional input from " + from + " for this run:"
	}
	return "Additional input for this run:"
}

func formatInputPrompt(s inputSource, text string) string {
	return formatInputHeading(s) + "\n\n" + text +
		"\n\nTake this into account as you continue the run. If the run is waiting on an answer, keep waiting for the reply."
}

// recordQueuedInput saves an input event for a run that does not have a live orchestrator yet.
// It is delivered once the orchestrator starts (or resumes) via deliverQueuedInputs.
func (e *Engine) recordQueuedInput(ctx context.Context, tx pgx.Tx, r run, text string) error {
	actor := apiActorFrom(ctx)
	var step *int
	if r.Orchestrator != "" && r.Step >= 0 {
		step = ptr(r.Step)
	}
	host := hostActorFrom(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text, api_key_id, mcp_token_id, actor_host, actor_agent_id, agent_token_id, caller)
		VALUES ($1, $2, $3, 'input', $4, $5, $6, $7, $8, $9, $10, $11)`,
		r.ID, r.Account, e.Now(), step, text, nullUUID(actor.KeyID), nullUUID(mcpActorFrom(ctx).TokenID), nullText(host.Host), nullText(actorAgentID(ctx)), nullUUID(agentTokenActorFrom(ctx).TokenID), audit.Caller(ctx)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID))
	return err
}

// deliverQueuedInputs sends any input events recorded before the orchestrator started (or while
// queued for resume) in chronological order as one send_message, or, when some have files, several one
// after the other, and records their delivery.
func (e *Engine) deliverQueuedInputs(ctx context.Context, tx pgx.Tx, r run, afterCommand *string) error {
	if r.Orchestrator == "" {
		return nil
	}
	items, err := e.queuedInputs(ctx, tx, r, nil)
	if err != nil {
		return err
	}
	for len(items) > 0 {
		// Those with files go by themselves: the files of several may be more than one message takes.
		n := 1
		for !attachment.Reference.MatchString(items[0].in.Text) && n < len(items) && !attachment.Reference.MatchString(items[n].in.Text) {
			n++
		}
		prompt, ins := queuedPrompt(items[:n])
		items = items[n:]
		args, _ := json.Marshal(hostclient.AgentArgs{AgentID: r.Orchestrator, AfterCommand: afterCommand, Text: prompt})
		c, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.SendMessageKind, args, replyTTL)
		if err != nil {
			return err
		}
		if err := e.carried(ctx, tx, r, ins, "redelivery", &c.ID); err != nil {
			return err
		}
		afterCommand = &c.ID
	}
	return nil
}

// Keep the event's original kind and redacted text. Its delivery prompt
// belongs to the recovery until the first message carries it.
func (e *Engine) queueQuotaMessage(ctx context.Context, tx pgx.Tx, r run, kind, recorded, prompt string) error {
	id, err := e.eventID(ctx, tx, r, kind, ptr(r.Step), nil, recorded)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_runs SET orchestrator_recovery=jsonb_set(orchestrator_recovery,
 '{pending}',coalesce(orchestrator_recovery->'pending','{}') || jsonb_build_object($2::bigint::text,$3::text)) WHERE id=$1`, r.ID, id, prompt)
	return err
}

// queuedItem is an input that no message carried yet, and who sent it.
type queuedItem struct {
	in  input
	src inputSource
}

func (e *Engine) queuedInputs(ctx context.Context, tx pgx.Tx, r run, lost []input) ([]queuedItem, error) {
	// For a continued run, undeliveredInputs can already include queued
	// inputs. A quota wake carries those first, exactly once.
	carried := make([]int64, len(lost))
	for i, in := range lost {
		carried[i] = in.Event
	}
	var pending map[int64]string
	if r.quotaHeld() {
		pending = r.Recovery.Pending
	}
	rows, err := tx.Query(ctx, `SELECT e.id, e.at, e.kind, coalesce($4::jsonb->>e.id::text,e.text),
		NOT EXISTS (SELECT 1 FROM workflow_run_input_deliveries d WHERE d.event_id=e.id),
		coalesce(k.name, ''), coalesce(e.mcp_token_id::text, ''),
		coalesce(e.actor_host, ''), coalesce(e.actor_agent_id, ''), coalesce(e.standing_input_id::text, ''),
		coalesce(e.agent_token_id::text, ''), `+inputCaller+`
		FROM workflow_run_events e
		LEFT JOIN workflow_api_keys k ON k.id=e.api_key_id
		WHERE e.run_id=$1 AND (e.kind='input' OR $4::jsonb ? e.id::text) AND e.id <> ALL($5::bigint[])
		  AND NOT EXISTS (SELECT 1 FROM workflow_run_input_deliveries d LEFT JOIN commands c ON c.id=d.command_id
		    WHERE d.event_id=e.id AND ($2 OR d.command_id IS NULL OR c.status='succeeded'
		      OR (c.status IN ('queued','sent','running') AND c.expires_at>$3)))
		ORDER BY e.id`, r.ID, r.ContinuedRun == "", e.Now(), pending, carried)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (queuedItem, error) {
		var q queuedItem
		err := row.Scan(&q.in.Event, &q.in.At, &q.in.Kind, &q.in.Text, &q.in.New, &q.src.apiKeyName, &q.src.mcpTokenID, &q.src.host, &q.src.agentID, &q.src.standingInputID, &q.src.agentTokenID, &q.src.callerKind, &q.src.callerID)
		return q, err
	})
}

// queuedPrompt is one message with items, "" with none, and the inputs that it carries.
func queuedPrompt(items []queuedItem) (string, []input) {
	if len(items) == 0 {
		return "", nil
	}
	ins := make([]input, len(items))
	for i, q := range items {
		ins[i] = q.in
	}
	if len(items) == 1 {
		return formatInputPrompt(items[0].src, items[0].in.Text), ins
	}
	var b strings.Builder
	for i, q := range items {
		if i > 0 {
			b.WriteString("\n\n---\n\n")
		}
		b.WriteString(formatInputHeading(q.src))
		b.WriteString("\n\n")
		b.WriteString(q.in.Text)
	}
	b.WriteString("\n\nTake all of the above additional input into account (oldest first) as you continue the run. If the run is waiting on an answer, keep waiting for the reply.")
	return b.String(), ins
}

// bufferedMessage is the newest message buffered in r's resume prompt (MessageTx), nil without one.
// The command that carries the prompt is its original delivery, as a queued reply's is
// (resume_event_id). One event stands for all the prompt has: redelivery sends the command's text.
func bufferedMessage(ctx context.Context, tx pgx.Tx, r run) (*int64, error) {
	if r.ResumePrompt == "" {
		return nil, nil
	}
	var event *int64
	err := tx.QueryRow(ctx, `SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id=$1 AND e.kind='message'
 AND NOT EXISTS (SELECT 1 FROM workflow_run_input_deliveries d WHERE d.event_id=e.id)`, r.ID).Scan(&event)
	return event, err
}

func (e *Engine) recordInput(ctx context.Context, tx pgx.Tx, r run, kind string, step *int, eventText, commandID string) error {
	var event int64
	actor := apiActorFrom(ctx)
	host := hostActorFrom(ctx)
	if err := tx.QueryRow(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text, api_key_id, mcp_token_id, actor_host, actor_agent_id, agent_token_id, caller)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING id`, r.ID, r.Account, e.Now(), kind, step, eventText, nullUUID(actor.KeyID), nullUUID(mcpActorFrom(ctx).TokenID), nullText(host.Host), nullText(actorAgentID(ctx)), nullUUID(agentTokenActorFrom(ctx).TokenID), audit.Caller(ctx)).Scan(&event); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(r.ID)); err != nil {
		return err
	}
	return e.carried(ctx, tx, r, []input{{Event: event}}, "original", &commandID)
}

// carried records that ins went to the orchestrator via command (nil: it has them already, as in an
// ask's answer). An input's first carrier is its original, whatever carried it.
func (e *Engine) carried(ctx context.Context, tx pgx.Tx, r run, ins []input, via string, command *string) error {
	for _, in := range ins {
		via := via
		if in.New {
			via = "original"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO workflow_run_input_deliveries (run_id, account_id, event_id, via, command_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6)`, r.ID, r.Account, in.Event, via, command, e.Now()); err != nil {
			return err
		}
	}
	return nil
}

// redelivery is what the orchestrator reads before anything else in a message carrying ins again.
func redelivery(ins []input) string {
	if len(ins) == 0 {
		return ""
	}
	var b strings.Builder
	whose := "Zach's input below"
	unsent := true
	for _, in := range ins {
		if in.From != "" {
			whose = "The input below (each part says who sent it)"
		}
		unsent = unsent && in.New
	}
	if unsent {
		b.WriteString(whose + " was recorded for this run and not sent to you until now. Here it is verbatim, oldest first. Act on it before anything else.\n\n")
	} else {
		b.WriteString(whose + " may not have reached you: it was recorded while your host could not deliver it, and its message failed or timed out. Here it is verbatim, oldest first. Act on it before anything else, but check first: if you already did what it asks (a timed-out message may still have arrived), do not do it again.\n\n")
	}
	for _, in := range ins {
		at := in.At.UTC().Format(time.RFC3339)
		switch {
		case in.Kind == "reply" && in.From == "":
			fmt.Fprintf(&b, "--- Zach's reply to your note (your open ask), recorded %s. It answers that question. Do not ask it again. ---\n", at)
		case in.Kind == "reply":
			fmt.Fprintf(&b, "--- Reply to your note (your open ask) from %s, recorded %s. It answers that question. Do not ask it again. ---\n", in.From, at)
		case in.Kind == "started":
			fmt.Fprintf(&b, "--- The follow-up this run is for, recorded %s ---\n", at)
		case in.From != "":
			fmt.Fprintf(&b, "--- More input for this run from %s, recorded %s ---\n", in.From, at)
		default:
			fmt.Fprintf(&b, "--- More input for this run, recorded %s ---\n", at)
		}
		b.WriteString(strings.TrimSpace(in.Text))
		b.WriteString("\n--- end ---\n\n")
	}
	return b.String()
}

// redelivered ends the inputs that withRedelivery puts before a message.
const redelivered = "--- end ---\n\nNow the message for you:\n\n"

// ownText is a message's text without the inputs it carried again, which are redelivered as theirs.
func ownText(text string) string {
	if _, own, ok := strings.Cut(text, redelivered); ok {
		return own
	}
	return text
}

func withRedelivery(ins []input, text string) string {
	if len(ins) == 0 {
		return text
	}
	return strings.TrimSuffix(redelivery(ins), "--- end ---\n\n") + redelivered + text
}

func answeredAsk(ins []input) bool {
	for _, in := range ins {
		if in.Kind == "reply" {
			return true
		}
	}
	return false
}

const answeredAskMessage = "Not asked: Zach already answered your question, and his reply may not have reached you. Act on it; the run is still running. Do not end your turn: carry on in this turn as his reply says.\n\n"

// answeredAskMessageFor is answeredAskMessage for ins, naming who answered when it was not Zach
// himself (an agent with his agent approval token, for one).
func answeredAskMessageFor(ins []input) string {
	for _, in := range ins {
		if in.Kind == "reply" && in.From != "" {
			return "Not asked: your question was already answered by " + in.From + ", and that reply may not have reached you. Act on it; the run is still running. Do not end your turn: carry on in this turn as that reply says.\n\n"
		}
	}
	return answeredAskMessage
}
