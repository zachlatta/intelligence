package workflow

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
)

// Only call from the transaction accepting this command, after checking
// ownership and replay. Never use these observations to decide a gate.
type testAttempt struct {
	account                int64
	run, train, source, id string
	step                   int
	checks                 []runner.CheckEvidence
	requests               []int64
}

func (a *testAttempt) add(n int, outcomes []runner.GateOutcome) {
	for _, o := range outcomes {
		if len(a.checks) >= 256 {
			break
		}
		a.checks = append(a.checks, o.Evidence(n))
	}
}

func (a *testAttempt) save(ctx context.Context, tx pgx.Tx) {
	if (len(a.checks) == 0 && a.source != "land") || len(a.checks) > 256 {
		return
	}
	for _, c := range a.checks {
		if !c.Valid() || c.Try < 1 || c.Try > 32 {
			return
		}
	}
	// Isolate a failed diagnostic insert from the command's outcome.
	_ = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		if a.source == "train" {
			// A release can include V1 changes. Snapshot the V2 members
			// now, before requeueing can change their train IDs.
			var ids []int64
			err := sp.QueryRow(ctx, `SELECT array_agg(q.id ORDER BY q.id)
 FROM repo_land_requests q JOIN workflow_runs r ON r.id=q.run_id AND r.account_id=q.account_id
 WHERE q.account_id=$1 AND q.train_id=$2 AND q.id=ANY($3) AND r.runtime='container'`,
				a.account, a.train, a.requests).Scan(&ids)
			if err != nil || len(ids) == 0 {
				return err
			}
			a.requests = ids
		}
		_, err := sp.Exec(ctx, `INSERT INTO workflow_test_attempts(account_id,run_id,train_id,step,source,attempt,checks,train_requests)
 VALUES ($1,nullif($2,'')::uuid,nullif($3,'')::uuid,CASE WHEN $2<>'' THEN $4::integer END,$5,$6,$7,$8)
 ON CONFLICT DO NOTHING`, a.account, a.run, a.train, a.step, a.source, a.id, a.checks, a.requests)
		return err
	})
}

func saveLandTests(ctx context.Context, tx pgx.Tx, account int64, q landRequest, l *runner.LandResult) {
	if q.Command == "" { // Direct V1 pushes have no runner command.
		return
	}
	a := testAttempt{account: account, run: q.RunID, step: q.Step, source: "land", id: q.Command}
	if l != nil && l.Sha == q.Sha && q.Status != landUncertain && l.Protocol >= runner.LandProtocol && l.Attempts > 0 && l.Attempts <= runner.DefaultLandTries {
		// Older runners only sent the final checks. Preserve every known try,
		// including those that stopped before producing any check output.
		for n := 1; n <= l.Attempts; n++ {
			before := len(a.checks)
			// A final offer discarded on a moving base has diagnostics
			// in history only. Prefer final checks whenever available.
			if n == l.Attempts && (l.Outcome != runner.LandPushFailed || len(l.Checks) > 0 || l.RecheckSkipped != "") {
				a.add(n, l.Checks)
				if l.RecheckSkipped != "" {
					a.add(n, []runner.GateOutcome{{Name: "recheck", Result: runner.GateSkipped}})
				}
			} else {
				for _, c := range l.Earlier {
					if c.Try == n {
						a.checks = append(a.checks, c)
					}
				}
			}
			if before == len(a.checks) {
				a.add(n, []runner.GateOutcome{{Name: "runner", Result: "unknown"}})
			}
		}
	}
	// Without a trusted try count, leave checks NULL rather than inventing a first try.
	a.save(ctx, tx)
}

func saveTrainTests(ctx context.Context, tx pgx.Tx, account int64, train string, cmd fleet.Command, tr *runner.ContainerTrainResult) {
	var args runner.ContainerTrainArgs
	if json.Unmarshal(cmd.Args, &args) != nil || args.TrainID != train || len(args.Items) > runner.DefaultMaxBatch {
		return
	}
	a := testAttempt{account: account, train: train, source: "train", id: cmd.ID}
	// Only items actually included in the checked batch share its evidence.
	// Bind each one back to the server's dispatch, never a guest-supplied ID.
	if tr != nil && tr.Outcome != runner.TrainOutcomeUncertain && len(tr.Items) > 0 {
		for _, member := range args.Items {
			for _, it := range tr.Items {
				if it.RunID == member.RunID && it.RequestID == member.RequestID && it.HeadSHA == member.HeadSHA &&
					(it.Status == "applied" || it.Status == "pushed" || it.Status == "culprit") {
					a.requests = append(a.requests, member.RequestID)
					break
				}
			}
		}
		if len(a.requests) == 0 {
			return
		}
		a.add(1, tr.Checks)
		for i, c := range tr.Probes {
			if i >= 16 || c.Try != i+1 || !c.Valid() {
				break
			}
			c.Try++ // first probe is the base, subsequent probes are diagnostic prefixes
			a.checks = append(a.checks, c)
		}
	} else {
		for _, member := range args.Items {
			a.requests = append(a.requests, member.RequestID)
		}
	}
	if len(a.checks) == 0 {
		a.add(1, []runner.GateOutcome{{Name: "runner", Result: "unknown"}})
	}
	a.save(ctx, tx)
}
