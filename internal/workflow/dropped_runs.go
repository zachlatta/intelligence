package workflow

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// A digest claims new runs in the same snapshot that resolves their handoffs.
// The page starts at the saved list instead, including older destinations.
const claimRuns = `
		INSERT INTO ended_run_digest_runs (run_id, account_id, day)
		SELECT r.id, r.account_id, $2::date FROM workflow_runs r
		WHERE r.account_id = $1 AND r.status IN ('failed', 'canceled')
		  AND NOT EXISTS (SELECT FROM ended_run_digest_runs d WHERE d.run_id = r.id)
		  AND NOT EXISTS (SELECT FROM told WHERE conversation_id = 'workflow-' || r.id::text)
		ON CONFLICT DO NOTHING RETURNING run_id`

const listedRuns = `
		SELECT run_id FROM ended_run_digest_runs WHERE account_id=$1 AND day=$2::date
		UNION SELECT unnest(dropped_run_ids) FROM ended_run_digests WHERE account_id=$1 AND day=$2::date`

type handoff struct {
	id, title  string
	at         time.Time
	finishedIn bool
}

type runEnd struct {
	id           string
	ended        time.Time
	covered      *time.Time // last failure notice or owner stop
	ownerStopped bool
	root         bool
	next         handoff
}

// runHandoffs reads all paths from the selected runs. UNION bounds the walk even
// when a loop has multiple exits or two branches lead to the same run.
func runHandoffs(ctx context.Context, q Querier, account int64, day, roots string) (map[string]runEnd, error) {
	rows, err := q.Query(ctx, `WITH RECURSIVE told AS (
		SELECT conversation_id, created_at AS at FROM notification_events WHERE account_id = $1 AND kind = 'workflow_failed'
		UNION ALL
		SELECT 'workflow-' || run_id::text, alert_sent_at FROM workflow_run_failure_alerts
		WHERE account_id = $1 AND alert_sent_at IS NOT NULL
	), roots AS (`+roots+`
	), chain AS (
		SELECT h.* FROM roots f JOIN workflow_run_handoffs h ON h.run_id = f.run_id
		UNION
		SELECT h.* FROM chain c JOIN workflow_run_handoffs h ON h.run_id = c.next_run_id
		WHERE h.account_id = $1 AND h.status IN ('failed', 'canceled')
	)
	SELECT c.run_id::text, c.ended_at, f.run_id IS NOT NULL, greatest(c.owner_canceled_at,t.at), c.owner_canceled_at IS NOT NULL,
		coalesce(n.id::text,''), coalesce(nullif(n.task_summary,''),n.title,''),
		coalesce(c.handed_at,c.ended_at), c.finished_in
	FROM chain c LEFT JOIN roots f ON f.run_id = c.run_id
	LEFT JOIN workflow_runs n ON n.id = c.next_run_id AND n.account_id = $1
	LEFT JOIN (SELECT conversation_id, max(at) AS at FROM told GROUP BY conversation_id) t
	  ON t.conversation_id = 'workflow-' || c.run_id::text
	ORDER BY c.handed_at DESC, n.id, c.finished_in DESC`, account, day)
	if err != nil {
		return nil, err
	}
	runs := map[string]runEnd{}
	links := map[string][]handoff{}
	parents := map[string][]string{}
	var r runEnd
	var h handoff
	_, err = pgx.ForEachRow(rows, []any{&r.id, &r.ended, &r.root, &r.covered, &r.ownerStopped, &h.id, &h.title, &h.at, &h.finishedIn}, func() error {
		runs[r.id] = r
		if h.id != "" {
			links[r.id] = append(links[r.id], h)
			parents[h.id] = append(parents[h.id], r.id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Work backwards from successes and live runs (the destinations outside
	// runs). Prefer a shortest path to one so the page never points back into
	// a loop with an exit. For equal paths, or no live path, take the newest.
	distance := map[string]int{}
	var queue []string
	for id := range parents {
		if _, ended := runs[id]; !ended {
			distance[id] = 0
			queue = append(queue, id)
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, p := range parents[queue[i]] {
			if _, seen := distance[p]; !seen {
				distance[p] = distance[queue[i]] + 1
				queue = append(queue, p)
			}
		}
	}
	for id, choices := range links {
		run := runs[id]
		run.next = choices[0]
		for _, choice := range choices {
			if d, ok := distance[choice.id]; ok && d+1 == distance[id] {
				run.next = choice
				break
			}
		}
		runs[id] = run
	}
	return runs, nil
}

// morningDrops starts each newly ended run independently. A destination with
// its own new work still counts even when a different path carried its source.
func morningDrops(ctx context.Context, tx pgx.Tx, account int64, day string) ([]string, error) {
	runs, err := runHandoffs(ctx, tx, account, day, claimRuns)
	if err != nil {
		return nil, err
	}
	drops := map[string]bool{}
	type cycle struct {
		members []runEnd
		handed  time.Time
	}
	cycles := map[string]cycle{}
	for _, start := range runs {
		if !start.root {
			continue
		}
		seen := map[string]int{}
		path := []runEnd{}
		var handed time.Time
		for r := start; r.id != ""; r = runs[r.next.id] {
			if i, loop := seen[r.id]; loop {
				// Each run has one chosen successor. The smallest member ID
				// identifies the same loop no matter where a feeder enters it.
				key := r.id
				ownerOnly := true
				for _, v := range path[i:] {
					key = min(key, v.id)
					ownerOnly = ownerOnly && v.ownerStopped
				}
				// The owner's stops don't give each other new work. Only a
				// handoff from outside this loop can outdate those stops.
				if ownerOnly {
					handed = time.Time{}
					for _, v := range path[:i] {
						if v.next.at.After(handed) {
							handed = v.next.at
						}
					}
				}
				if prev, ok := cycles[key]; !ok || handed.After(prev.handed) {
					cycles[key] = cycle{members: path[i:], handed: handed}
				}
				break
			}
			if r.next.id == "" {
				if r.covered == nil || r.covered.Before(handed) {
					drops[r.id] = true
				}
				break
			}
			seen[r.id] = len(path)
			path = append(path, r)
			// A new handoff into an older chain also needs a new answer.
			if r.next.at.After(handed) {
				handed = r.next.at
			}
		}
	}
	// A later handoff can make a previously covered member eligible.
	// Choose once, after every path into the loop has been considered.
	for _, c := range cycles {
		var last runEnd
		for _, v := range c.members {
			if v.covered != nil && !v.covered.Before(c.handed) {
				continue
			}
			if last.id == "" || v.ended.After(last.ended) || v.ended.Equal(last.ended) && v.id > last.id {
				last = v
			}
		}
		if last.id != "" {
			drops[last.id] = true
		}
	}
	ids := make([]string, 0, len(drops))
	for id := range drops {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}
