package workflow

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Zach's pre-approval. A run's input can carry a standing instruction from him not to ask unless
// truly blocked (an input event such as: “Zach pre-approves landing and deploying this
// task as briefed. Ask Zach only if you're absolutely blocked: ...”). A run on 2026-12-03
// had two such inputs and still asked three times whether to do what it recommended; about 8 h 26
// min of its 21 h went to waiting for his yes. So an ask on such a run must name what blocks it
// (--blocked-by), or it is refused and the run carries on with its own recommendation.
//
// The pre-approval is read from the run's input events when it asks, not stored as a flag when
// the input is recorded: inputs arrive by several paths (the run page, the API, MCP, queued for
// an orchestrator not yet started), the events are already the record, and reading them at ask
// time covers runs whose input came before this change with no migration or backfill. Only input
// events count, not the run's first input: a task can quote such wording without granting it (as
// the task that made this did). And of those only Zach's own, and standing inputs he approved.

// BlockedByReasons are the reasons an ask may give, under a pre-approval, for still asking.
var BlockedByReasons = []string{"destructive", "credential", "security", "money", "scope-change", "other"}

// blockedByMeaning is what each reason but other says to Zach. ownerOnlyReasonIn finds the reason of an
// open ask by this text, so after a rewording it must know the old words too, while such asks are open.
var blockedByMeaning = map[string]string{
	"destructive":  "something irreversible or destructive beyond the brief",
	"credential":   "a missing credential or secret",
	"security":     "a real security risk",
	"money":        "spending money",
	"scope-change": "a material change from the brief",
}

// maxBlockedWhy bounds other's reason: one line, shown to Zach above the question.
const maxBlockedWhy = 300

// PreApprovalAskRule is appended to every step (StepMessage), so saved workflows get it too.
const PreApprovalAskRule = "If Zach pre-approved this run or told it not to stop to ask unless truly blocked, ask only with --blocked-by destructive|credential|security|money|scope-change|other (other with --why '<one line>' that Zach sees); " +
	"otherwise do not ask: take your recommendation, record it in the run summary and the final report as \"decided under Zach's pre-approval\", and continue (Intelligence refuses such an ask without a reason)."

var preApprovalPatterns = []*regexp.Regexp{
	// “Zach pre-approves landing”, “I pre-approve the deploy”, “Zach has preapproved this”.
	regexp.MustCompile(`(?i)\b(zach|i|we)\s+(has\s+|have\s+)?pre-?approv(e|es|ed)\b`),
	// “pre-approved by Zach”, “Zach's pre-approval”, “my pre-approval”.
	regexp.MustCompile(`(?i)\bpre-?approved\s+by\s+zach\b|\b(zach['’]s|my)\s+pre-?approval\b`),
	// “Don't stop to ask unless”, “do not ask me except”.
	regexp.MustCompile(`(?i)\b(don['’]?t|do\s+not|never)\s+(stop\s+to\s+)?ask(\s+(zach|me|him))?\s+(unless|except)\b`),
	// “Don't ask me for anything you don't strictly need”.
	regexp.MustCompile(`(?i)\b(don['’]?t|do\s+not|never)\s+ask(\s+(zach|me|him))?\s+for\s+anything\s+you\s+(don['’]?t|do\s+not)\s+(absolutely\s+|strictly\s+|truly\s+)?need\b`),
	// “Ask Zach only if you're absolutely blocked”.
	regexp.MustCompile(`(?i)\bask\s+(zach|me|him)\s+only\s+(if|when)\b`),
}

// PreApproves reports whether text, an input to a run, grants Zach's pre-approval or tells the run
// not to stop to ask unless it is truly blocked.
func PreApproves(text string) bool {
	for _, re := range preApprovalPatterns {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// preApproved reports whether any of run's input events that are Zach's pre-approves it: what he sent
// himself, or a standing input he approved (one is recorded only once approved). Input that someone else sent
// says so in one of the sender columns. A bot's session acts with an agent approval token and its host's
// key, so its input has agent_token_id, actor_agent_id "bot:<slug>" and a caller that is no browser; the last
// two stay when a deleted token or API key leaves its own column empty.
func preApproved(ctx context.Context, tx pgx.Tx, runID string) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT text FROM workflow_run_events WHERE run_id=$1 AND kind='input' AND (standing_input_id IS NOT NULL OR (
		actor_host IS NULL AND mcp_token_id IS NULL AND api_key_id IS NULL AND agent_token_id IS NULL
		AND coalesce(actor_agent_id, '') = '' AND coalesce(caller->>'kind', 'browser') = 'browser')) ORDER BY id`, runID)
	if err != nil {
		return false, err
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	for _, t := range texts {
		if PreApproves(t) {
			return true, nil
		}
	}
	return false, nil
}

// BlockedByLine checks an ask's --blocked-by (and, for other, its --why) and returns the line
// shown to Zach above the question.
func BlockedByLine(by, why string) (string, error) {
	by = strings.ToLower(strings.TrimSpace(by))
	if by == "other" {
		why = strings.TrimSpace(why)
		switch {
		case why == "":
			return "", bad("--blocked-by other needs --why '<one line>': what blocks the run, shown to Zach.")
		case strings.ContainsAny(why, "\r\n") || utf8.RuneCountInString(why) > maxBlockedWhy:
			return "", bad("--why for --blocked-by other is one line, at most %d characters.", maxBlockedWhy)
		}
		return "**Blocked by:** other: " + why, nil
	}
	meaning, ok := blockedByMeaning[by]
	if !ok {
		return "", bad("--blocked-by is one of %s.", reasonList())
	}
	return blockedByText(by, meaning), nil
}

// blockedByText is the line for a reason of blockedByMeaning.
func blockedByText(by, meaning string) string {
	return fmt.Sprintf("**Blocked by:** %s (%s)", by, meaning)
}

func reasonList() string {
	return strings.Join(BlockedByReasons[:len(BlockedByReasons)-1], ", ") + " or " + BlockedByReasons[len(BlockedByReasons)-1]
}

// preApprovalRefusal is what an ask without a reason on a pre-approved run gets back.
func preApprovalRefusal() error {
	return bad("Not asked: Zach pre-approved this run and asked not to be stopped unless the run is truly blocked. "+
		"Do not ask: take your recommendation, record it in the run summary and the final report as \"decided under Zach's pre-approval\" (what you decided and why), and continue the step. "+
		"Ask only if something truly blocks the run, naming it with --blocked-by %s (other with --why '<one line>').", strings.Join(BlockedByReasons, "|"))
}

// askBlockedBy applies the pre-approval rule to an ask on r and returns the note to show Zach:
// m.Note, under a line naming what blocks the run when the ask gives one.
func askBlockedBy(ctx context.Context, tx pgx.Tx, r run, m Move) (string, error) {
	if err := claimHolderWait(ctx, tx, r, m); err != nil {
		return "", err
	}
	by := m.BlockedBy
	if strings.TrimSpace(by) == "" && len(m.Secrets) > 0 {
		by = "credential" // asking for a secret is asking for a missing credential
	}
	if strings.TrimSpace(by) != "" {
		line, err := BlockedByLine(by, m.Why)
		if err != nil {
			return "", err
		}
		return line + "\n\n" + m.Note, nil
	}
	ok := false
	if !stepRequiresHumanSignoff(r) { // only his browser approval moves that step on
		var err error
		if ok, err = preApproved(ctx, tx, r.ID); err != nil {
			return "", err
		}
	}
	if err := askOnDevbox(ctx, tx, r, m.Note, ok); err != nil {
		return "", err
	}
	if ok {
		return "", preApprovalRefusal()
	}
	return m.Note, nil
}
