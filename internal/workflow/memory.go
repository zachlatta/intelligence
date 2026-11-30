package workflow

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// finderMemory is what a run reserves while its finder chooses the project.
const finderMemory = int64(1 << 30)

// memoryEstimate is what a run reserves and, in words for its queue reason, where that came from
// (workflow_runs.estimated_memory_source).
type memoryEstimate struct {
	Bytes  int64
	Source string
}

// The sources of an estimate: a finder's reservation, then a selected project's in the order
// repositoryMemory tries them (another host's is "from <host> history"), and the default it
// falls back to.
const (
	sourceFinder     = "while its finder chooses the project"
	sourceHost       = "from this host's history"
	sourceWorkflow   = "from this workflow's other repositories"
	sourceRepository = "from this repository's other workflows"
	sourceDefault    = "default: no history"
	defaultMemory    = int64(4 << 30)
)

// repositoryKey is SQL for a repository's identity across hosts: its directory's name, lower-cased
// and without ".git". Hosts keep the same repository at different paths (a Mac's user directory,
// a Linux host's), and the server knows only the path.
func repositoryKey(col string) string {
	return `lower(regexp_replace(regexp_replace(rtrim(` + col + `, '/'), '^.*/', ''), '\.git$', ''))`
}

// Unknown projects reserve finderMemory until their finder selects a repository. A selected
// project's estimate is continuous p85 over fourteen days capped by the median of the five most
// recent succeeded runs in that group once at least five runs exist, floored at 1 GiB, without a
// multiplier.
// Prefer its workflow/repository's last fourteen days on this host, then ninety-day history.
// A host with neither takes the same workflow and repository's estimate from another host (the
// repository matched by repositoryKey; the host with the most runs, then the larger estimate),
// recent then older, so a new host does not start every repository at the 4 GiB fallback.
// Then a new project takes its workflow's cross-repository estimate on this host before the
// repository's cross-workflow estimate (each recent then older), and only then the 4 GiB fallback.
// Persist the estimate with the run so retries and reservations use exactly what admission charged;
// only queued selected runs refresh it, in StartQueued, so a RAM fix unblocks them.
func repositoryMemory(ctx context.Context, tx pgx.Tx, account int64, host, workflowID, repo string, selected bool) (memoryEstimate, error) {
	if !selected {
		// Only the finder runs until the project is chosen, and admission checks the project's
		// own estimate again then.
		return memoryEstimate{finderMemory, sourceFinder}, nil
	}
	var est memoryEstimate
	err := tx.QueryRow(ctx, `SELECT estimated_memory_bytes, source FROM (
		SELECT 1 AS rank, 0::bigint AS runs, estimated_memory_bytes, $6::text AS source FROM workflow_memory_estimate
			WHERE account_id=$1 AND host=$2 AND workflow_id::text=$5 AND repo=$3
		UNION ALL SELECT 2, 0, estimated_memory_bytes, $6::text FROM workflow_memory_estimate_history
			WHERE account_id=$1 AND host=$2 AND workflow_id::text=$5 AND repo=$3
		UNION ALL SELECT 3, observed_runs, estimated_memory_bytes, 'from ' || host || ' history' FROM workflow_memory_estimate
			WHERE account_id=$1 AND host<>$2 AND workflow_id::text=$5 AND $3<>'' AND `+repositoryKey("repo")+`=`+repositoryKey("$3")+`
		UNION ALL SELECT 4, observed_runs, estimated_memory_bytes, 'from ' || host || ' history' FROM workflow_memory_estimate_history
			WHERE account_id=$1 AND host<>$2 AND workflow_id::text=$5 AND $3<>'' AND `+repositoryKey("repo")+`=`+repositoryKey("$3")+`
		UNION ALL SELECT 5, 0, estimated_memory_bytes, $7::text FROM workflow_memory_estimate
			WHERE account_id=$1 AND host=$2 AND workflow_id::text=$5 AND repo IS NULL
		UNION ALL SELECT 6, 0, estimated_memory_bytes, $7::text FROM workflow_memory_estimate_history
			WHERE account_id=$1 AND host=$2 AND workflow_id::text=$5 AND repo IS NULL
		UNION ALL SELECT 7, 0, estimated_memory_bytes, $8::text FROM workflow_memory_estimate
			WHERE account_id=$1 AND host=$2 AND workflow_id IS NULL AND repo=$3
		UNION ALL SELECT 8, 0, estimated_memory_bytes, $8::text FROM workflow_memory_estimate_history
			WHERE account_id=$1 AND host=$2 AND workflow_id IS NULL AND repo=$3
		UNION ALL SELECT 9, 0, $4::bigint, $9::text
	) e ORDER BY rank, runs DESC, estimated_memory_bytes DESC, source LIMIT 1`,
		account, host, repo, defaultMemory, workflowID, sourceHost, sourceWorkflow, sourceRepository, sourceDefault).Scan(&est.Bytes, &est.Source)
	return est, err
}
