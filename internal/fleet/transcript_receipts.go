package fleet

import (
	"context"
	"encoding/json"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

var (
	transcriptSHA = regexp.MustCompile(`^[0-9a-f]{64}$`)
	lowerUUIDRe   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// RecordContainerTranscriptsTx upserts valid agent session file receipts from a succeeded
// run_container_checkpoint or run_container_remove command (or a failed scoped abandoned
// run_container_remove that preserved partial transcript evidence) into run_agent_transcripts
// inside tx. Repeated replies for the same command and older replies after a newer checkpoint or
// a committed removal (including a retired generation's removal on a move or host loss) never
// overwrite the recorded row or change its copied_at.
func RecordContainerTranscriptsTx(ctx context.Context, tx pgx.Tx, c Command, res hostclient.CommandResult, at time.Time) error {
	if res.RunContainer == nil {
		return nil
	}
	var args struct {
		RunID     string `json:"runId"`
		Abandoned bool   `json:"abandoned"`
	}
	if err := json.Unmarshal(c.Args, &args); err != nil || !lowerUUIDRe.MatchString(args.RunID) {
		return nil
	}
	allowFailed := c.Status == hostclient.CommandFailed && c.Kind == hostclient.RunContainerRemoveKind && args.Abandoned
	if c.Status != hostclient.CommandSucceeded && !allowFailed {
		return nil
	}
	var files []runner.TranscriptFile
	switch {
	case c.Kind == hostclient.RunContainerCheckpointKind && res.RunContainer.Checkpoint != nil:
		files = res.RunContainer.Checkpoint.Transcripts
	case c.Kind == hostclient.RunContainerRemoveKind && res.RunContainer.Remove != nil:
		if res.RunContainer.Remove.Uncertain {
			return nil
		}
		files = res.RunContainer.Remove.Transcripts
	}
	if len(files) == 0 {
		return nil
	}
	seen := map[string]bool{}
	valid := make([]runner.TranscriptFile, 0, len(files))
	for _, f := range files {
		p := path.Clean(f.Path)
		if !transcriptSHA.MatchString(f.SHA256) || f.Bytes < 0 || seen[p] ||
			p != f.Path || p == "." || path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") {
			continue
		}
		agyRoot := strings.HasPrefix(p, runner.AntigravityTranscriptRoot+"/")
		switch f.Provider {
		case "claude", "codex":
			if agyRoot {
				continue
			}
		case "antigravity":
			// The path names the run and the session (run_agent_transcripts_antigravity_path).
			if !lowerUUIDRe.MatchString(f.SessionID) || p != runner.AntigravityTranscriptPath(args.RunID, f.SessionID) {
				continue
			}
		default:
			continue
		}
		seen[p] = true
		f.Path = p
		valid = append(valid, f)
	}
	if len(valid) == 0 {
		return nil
	}
	// Serialize transcript receipt writes per (run_id, host) before the upsert statement takes its
	// READ COMMITTED snapshot, so an overlapping older checkpoint waiting behind a removal sees
	// the removal's committed commands.status = 'succeeded' and never overwrites the final row.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('run_agent_transcripts:' || $1 || ':' || $2, 0))`,
		args.RunID, c.Host); err != nil {
		return err
	}
	// Lock rows in deterministic path order so concurrent overlapping deliveries never deadlock.
	slices.SortFunc(valid, func(a, b runner.TranscriptFile) int {
		return strings.Compare(a.Path, b.Path)
	})
	for _, f := range valid {
		if _, err := tx.Exec(ctx, `INSERT INTO run_agent_transcripts (run_id, account_id, host, path, provider, session_id, bytes, sha256,
			command_id, first_copied_at, copied_at)
			SELECT r.id, r.account_id, $2, $3, $4, $5, $6, $7, $8, $9, $9
			FROM workflow_runs r
			WHERE r.id = $1 AND r.runtime = 'container'
			  AND EXISTS (SELECT 1 FROM host_keys hk WHERE hk.host = $2 AND hk.account_id = r.account_id)
			ON CONFLICT (run_id, host, path) DO UPDATE SET
				provider = EXCLUDED.provider,
				session_id = EXCLUDED.session_id,
				bytes = EXCLUDED.bytes,
				sha256 = EXCLUDED.sha256,
				command_id = EXCLUDED.command_id,
				copied_at = EXCLUDED.copied_at
			WHERE run_agent_transcripts.command_id <> EXCLUDED.command_id
			  AND NOT EXISTS (
				SELECT 1 FROM commands prev
				WHERE prev.id::text = run_agent_transcripts.command_id
				  AND (
					prev.status = 'succeeded'
					OR (prev.status = 'failed' AND prev.kind = 'run_container_remove' AND prev.args->>'abandoned' = 'true')
				  )
				  AND (
					prev.created_at > $10
					OR (prev.created_at = $10 AND prev.kind = 'run_container_remove' AND $11 <> 'run_container_remove')
					OR ($11 = 'run_container_checkpoint' AND EXISTS (
						SELECT 1 FROM workflow_runs wr
						WHERE wr.id = run_agent_transcripts.run_id AND wr.archive_command = prev.id
					))
				  )
			  )`,
			args.RunID, c.Host, f.Path, f.Provider, f.SessionID, f.Bytes, f.SHA256, c.ID, at, c.CreatedAt, c.Kind); err != nil {
			return err
		}
	}
	return nil
}
