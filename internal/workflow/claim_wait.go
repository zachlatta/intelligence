package workflow

// Asks about a claim another run holds while it waits on Zach (README, Workflows, Ask). On
// 2026-12-12, 13 Factory Task runs on one repository asked Zach between 21:08 and 22:36 UTC; in 11
// of them the ask's own "Blocked by" line said the repository's deploy claim was held by one other
// run, itself waiting on Zach. He saw 13 asks for one decision. When the holder landed, the land
// notice ("Another run landed on this repository's main") resumed the waiting runs by itself, and
// three whose asks he never answered finished fine. So an ask whose note or --why names such a
// claim, or the run holding it (its id or the id's first 8 characters), is refused: the asking run
// waits on that run instead. A different question for Zach still goes through, under a
// --blocked-by and a note and --why that do not name the claim.

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
)

// claimWaitStatuses are the statuses of a run waiting on Zach: an ask, or a V2 sign-off.
const claimWaitStatuses = "('" + Waiting + "','" + ParkedSignoff + "')"

// ClaimHolderAskRule is appended to every step (StepMessage), so saved workflows get it too.
const ClaimHolderAskRule = "If what blocks this run is a claim (such as a repository's deploy claim) held by another live run that is itself waiting on Zach, do not ask Zach about it: " +
	"he already has that run's question. Wait on that run (intelligence workflow status --run {{run}} --now '<what you wait for>' --waiting-on <its run id>) and end your turn; " +
	"when it lands, the land notice resumes this run. Intelligence refuses an ask whose note or --why names that claim or that run."

// claimHolderWait refuses r's ask when its note or --why names a claim held by another live run of
// r's account and repository that is waiting on Zach, or that run's id (in full or its first 8
// characters). A sign-off step's ask is Zach's decision on this run and is never refused here.
func claimHolderWait(ctx context.Context, tx pgx.Tx, r run, m Move) error {
	if strings.TrimSpace(r.Repo) == "" || (r.Step >= 0 && r.Step < len(r.Def.Steps) && r.Def.Steps[r.Step].Kind == KindSignoff) {
		return nil
	}
	text := strings.ToLower(m.Note + "\n" + m.Why)
	var origin string
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(origin_url), '') FROM host_repositories WHERE host = $1 AND directory = $2`,
		r.Host, r.Repo).Scan(&origin); err != nil {
		return err
	}
	own, _ := repoIdentity(r.Repo, r.Host, origin)
	rows, err := tx.Query(ctx, `SELECT h.id::text, coalesce(nullif(h.task_summary, ''), h.title), h.repo, h.host,
		coalesce((SELECT max(o.origin_url) FROM host_repositories o WHERE o.host = h.host AND o.directory = h.repo), ''),
		c.deliverable
		FROM workflow_run_claims c JOIN workflow_runs h ON h.id = c.run_id
		WHERE c.account_id = $1 AND c.run_id::text <> $2 AND h.repo <> '' AND h.status IN `+claimWaitStatuses+`
		ORDER BY c.claimed_at, c.deliverable LIMIT 500`, r.Account, r.ID)
	if err != nil {
		return err
	}
	type held struct{ id, summary, repo, host, origin, deliverable string }
	claims, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (held, error) {
		var c held
		return c, row.Scan(&c.id, &c.summary, &c.repo, &c.host, &c.origin, &c.deliverable)
	})
	if err != nil {
		return err
	}
	for _, c := range claims {
		if k, _ := repoIdentity(c.repo, c.host, c.origin); k != own {
			continue
		}
		if !namesWord(text, strings.ToLower(c.id[:min(8, len(c.id))])) && !namesWord(text, strings.ToLower(c.deliverable)) {
			continue
		}
		return bad("Not asked: run %s (%s) holds the claim on %s and is itself waiting on Zach, so this ask would only repeat its question to him. "+
			"Wait on that run instead: intelligence workflow status --run %s --now 'Waiting on run %s, which holds %s' --waiting-on %s, then end your turn. "+
			"When it lands, Intelligence's land notice (\"Another run landed on this repository's main\") resumes this run; if it ends without landing, its claim ends with it. "+
			"If you have a different question for Zach, ask it with --blocked-by %s (other with a --why) and a note and --why that do not name that claim or that run.",
			c.id, oneLine(c.summary), c.deliverable, r.ID, c.id, c.deliverable, c.id, strings.Join(BlockedByReasons, "|"))
	}
	return nil
}

// namesWord reports whether text contains word with no letter or digit right before or after it.
func namesWord(text, word string) bool {
	if word == "" {
		return false
	}
	for from := 0; ; {
		i := strings.Index(text[from:], word)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(word)
		if (start == 0 || !alnum(text[start-1])) && (end == len(text) || !alnum(text[end])) {
			return true
		}
		from = start + 1
	}
}

func alnum(b byte) bool { return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' }
