package web

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/runner"
)

// The run socket supplies the binding. A guest can report observations only,
// never a check, verdict, run, step, time or another generation's result.
func (a *app) testAttempt(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		run := r.PathValue("id")
		cred, ok := a.runRoot(w, r, host, run, r.Header.Get(runner.ContainerHeader))
		if !ok {
			return
		}
		if cred.AccountID != acct.ID {
			runCredentialError(w, runcreds.ErrWrongRun)
			return
		}
		var in runner.TestObservation
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWorkflow))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || !uuidPattern.MatchString(in.Attempt) ||
			(in.Exit != "" && (in.Report == nil || in.Exit != runner.GatePass && in.Exit != runner.GateFail)) ||
			(in.Report != nil && !in.Report.Valid(runner.MaxReportedTests)) {
			http.Error(w, "invalid test report", http.StatusBadRequest)
			return
		}
		ctx := r.Context()
		err := pgx.BeginFunc(ctx, a.cfg.DB, func(tx pgx.Tx) error {
			var step int
			err := tx.QueryRow(ctx, `SELECT r.step FROM workflow_runs r JOIN containers c ON c.run_id=r.id AND c.current AND c.account_id=r.account_id
 WHERE r.account_id=$1 AND r.id=$2 AND r.host=$3 AND r.runtime='container' AND r.finished_at IS NULL
 AND c.host=$3 AND c.container_id=$4 AND c.generation=$5 AND c.status='ready' FOR UPDATE OF r,c`, acct.ID, run, host, cred.ContainerID, cred.Generation).Scan(&step)
			if err != nil {
				return err
			}
			if in.Report == nil {
				tag, err := tx.Exec(ctx, `INSERT INTO workflow_test_attempts(account_id,run_id,source,attempt,step,generation)
 SELECT $1,$2,'agent',$3,$4,$5 WHERE (SELECT count(*) FROM workflow_test_attempts WHERE run_id=$2 AND source='agent')<256
 ON CONFLICT (run_id,source,attempt) DO NOTHING`, acct.ID, run, in.Attempt, step, cred.Generation)
				if err != nil || tag.RowsAffected() == 1 {
					return err
				}
				var same bool
				return tx.QueryRow(ctx, `SELECT true FROM workflow_test_attempts WHERE run_id=$1 AND source='agent' AND attempt=$2 AND generation=$3 AND step=$4 AND checks IS NULL`, run, in.Attempt, cred.Generation, step).Scan(&same)
			}
			if in.Exit == "" {
				in.Exit = "unknown"
			}
			checks := []runner.CheckEvidence{{Try: 1, Check: "go", Verdict: in.Exit, TestReport: *in.Report}}
			tag, err := tx.Exec(ctx, `UPDATE workflow_test_attempts SET checks=$4
 WHERE run_id=$1 AND source='agent' AND attempt=$2 AND generation=$3 AND checks IS NULL`, run, in.Attempt, cred.Generation, checks)
			if err == nil && tag.RowsAffected() == 0 {
				var same bool
				return tx.QueryRow(ctx, `SELECT true FROM workflow_test_attempts WHERE run_id=$1 AND source='agent' AND attempt=$2 AND generation=$3 AND checks=$4`, run, in.Attempt, cred.Generation, checks).Scan(&same)
			}
			return err
		})
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "stale or conflicting attempt", http.StatusConflict)
			return
		}
		if err != nil {
			workflowError(w, err)
			return
		}
		writeJSON(w, map[string]bool{"recorded": true})
	}
}
