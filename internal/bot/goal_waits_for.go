package bot

import (
	"cmp"
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// What a paused goal waits for (`intelligence bot goal pause --waits-for`; goal_waits.go): one run, routine or time, which the
// server has seen to be there as the goal paused. The pause's event keeps it (bot_goal_events.decision).

// waitsMost is how far off a time may be. No goal is meant to sleep longer, and a later one is most likely a slip in the date,
// which would leave the goal paused with nobody the wiser.
const waitsMost = 31 * 24 * time.Hour

const (
	waitsForForm = "--waits-for is run:<id>, routine:<id> or time:<RFC 3339 time with its zone, or Z for UTC>"
	pauseWithout = "or pause without --waits-for, which wakes the bot that gave you the goal, if one did"
	// waitsForPrefix begins the decision of a paused event that has what the goal waits for: "waits_for run <id>".
	waitsForPrefix = "waits_for "
)

var idPrefixRe = regexp.MustCompile(`^[0-9a-f]{8}[0-9a-f-]{0,28}$`)

// waitsForTx checks waitsFor, as given by a turn of bot, and returns it in words: "run <id>", "routine <id>" or "<time>"; "" for
// none. What is not there is refused, with what to do instead. A run may end just as this looks: its bot hears of
// that as ever, and the giver is told of the pause within a day.
func waitsForTx(ctx context.Context, tx pgx.Tx, account int64, bot, waitsFor string, now time.Time) (string, error) {
	waitsFor = strings.TrimSpace(waitsFor)
	if waitsFor == "" {
		return "", nil
	}
	kind, ref, _ := strings.Cut(waitsFor, ":")
	kind, ref = strings.ToLower(strings.TrimSpace(kind)), strings.TrimSpace(ref)
	switch kind {
	case "time":
		at, err := time.Parse(time.RFC3339, ref)
		switch {
		case err != nil:
			return "", bad("%q is no time: %s. The goal is not paused.", clipText(ref, 80), waitsForForm)
		case !at.After(now):
			return "", conflict("%s has passed (it is %s): go on with the goal, give a later time, %s. The goal is not paused.", ref, now.UTC().Format(time.RFC3339), pauseWithout)
		case at.Sub(now) > waitsMost:
			return "", bad("%s is more than %d days off: give an earlier time to look again, %s. The goal is not paused.", ref, int(waitsMost.Hours()/24), pauseWithout)
		}
		return at.UTC().Format(time.RFC3339), nil
	case "run", "routine":
	default:
		return "", bad("%q is not understood: %s. The goal is not paused.", clipText(waitsFor, 80), waitsForForm)
	}
	ref = strings.ToLower(ref)
	if !idPrefixRe.MatchString(ref) {
		return "", bad("%q is no id of a %s (8 or more of its digits): %s. The goal is not paused.", clipText(ref, 80), kind, waitsForForm)
	}
	q := `SELECT id::text, status, true FROM workflow_runs WHERE account_id = $1 AND $2 <> '' AND id::text LIKE $3 || '%' LIMIT 2`
	if kind == "routine" {
		q = `SELECT id::text, status, next_at IS NOT NULL FROM bot_routines WHERE account_id = $1 AND bot_id = $2::uuid AND id::text LIKE $3 || '%' LIMIT 2`
	}
	rows, err := tx.Query(ctx, q, account, bot, ref)
	if err != nil {
		return "", err
	}
	type target struct {
		ID, Status string
		Due        bool
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[target])
	if err != nil {
		return "", err
	}
	if len(found) > 1 {
		return "", conflict("more than one %s begins with %s: give --waits-for the whole id. The goal is not paused.", kind, ref)
	}
	if len(found) == 0 {
		whose := "run of this account"
		if kind == "routine" {
			whose = "routine of yours"
		}
		return "", conflict("there is no %s %s: check the id, %s. The goal is not paused.", whose, ref, pauseWithout)
	}
	x := found[0]
	switch {
	case kind == "routine" && (x.Status != RoutineActive || !x.Due):
		return "", conflict("routine %s is %s and will not wake you: resume it or make another, %s. The goal is not paused.", x.ID, cmp.Or(x.Status, "not due"), pauseWithout)
	case kind == "run" && runEnd[x.Status] != "":
		return "", conflict("run %s %s already: look at its result and go on with the goal, %s. The goal is not paused.", x.ID, runEnd[x.Status], pauseWithout)
	case kind == "run" && x.Status == "stalled":
		return "", conflict("run %s has stalled and may never end: see to it first, %s. The goal is not paused.", x.ID, pauseWithout)
	}
	return kind + " " + x.ID, nil
}

// reasonAsksMore is the guard on a pause that says what it waits for: its reason has a word that says that the bot is stuck, asks
// something, or needs input, a decision, an approval or a person. That wakes the giver all the same. It is a list of words and no
// more: naming what the goal waits for already says that nothing is needed from anyone.
func reasonAsksMore(reason string) bool {
	return asksMore.MatchString(needsNone.ReplaceAllString(reason, " "))
}

var (
	// needsNone says that nothing is wrong or needed, and is taken out first. "No answer yet" does not say that.
	needsNone = regexp.MustCompile(`(?i)\b(not (stuck|blocked)|no (open )?questions?|needs no (help|input|answers?|decisions?|approval)|no (help|input|answers?|decisions?|approval) (is |are )?(needed|required))\b`)
	asksMore  = regexp.MustCompile(`(?i)\?(\s|$)|\b(stuck|blocked|hung|out of ideas|no (headway|way forward)|g[ai]ve up|can(no|['’])t` +
		`|please|let me know|tell me|questions?|help|input|answers?|reply|replies|confirmation|permission|go-ahead|decisions?|decides?|picks?|chooses?|approvals?|approves?|to sign off|\w+['’]s sign-off` +
		`|someone|somebody|the owner|log in)\b`)
)

// pauseToWait is told in the rounds of a goal that another bot gave.
const pauseToWait = "- If it only waits for a run, a routine of yours or a time, and needs nothing from anyone, pause it with " +
	"`intelligence bot goal pause <id> --waits-for run:<id>|routine:<id>|time:<RFC 3339>`: the bot that gave it is then not woken. That resumes nothing by itself: " +
	"have a routine of yours, or the turn that the end of your own run wakes, run `intelligence bot goal resume <id>`.\n"
