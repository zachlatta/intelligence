package workflow

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// reportedReposShown is how many of a host's repositories a refusal names.
const reportedReposShown = 15

// repoQuerier lets the repository checks run in a transaction or straight on the pool.
type repoQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ReportedReposHint is text to append to a refusal of want on host: the repositories host reports
// (up to 15, the closest to want first), so the caller can pick the right path in one turn.
func ReportedReposHint(ctx context.Context, q repoQuerier, host, want string) (string, error) {
	dirs, err := repositories(ctx, q, host)
	if err != nil {
		return "", err
	}
	return reportedReposHint(want, dirs), nil
}

// reportedReposHint is ReportedReposHint for the host's reported dirs.
func reportedReposHint(want string, dirs []string) string {
	if len(dirs) == 0 {
		return "; the host has reported none yet"
	}
	shown, more := rankReportedRepos(want, dirs, reportedReposShown)
	s := "; it reports: " + strings.Join(shown, ", ")
	if more > 0 {
		s += fmt.Sprintf(" (and %d more)", more)
	}
	return s
}

// rankReportedRepos is up to limit of dirs, those whose last element is want's first, then those
// sharing it as a substring, then the rest, each group in name order, and how many it left out.
func rankReportedRepos(want string, dirs []string, limit int) ([]string, int) {
	key := ""
	if f := strings.Fields(want); len(f) > 0 {
		key = strings.ToLower(path.Base(strings.TrimRight(f[0], "/")))
	}
	if key == "." || key == "/" {
		key = ""
	}
	rank := func(dir string) int {
		if key == "" {
			return 2
		}
		base := strings.ToLower(path.Base(dir))
		switch {
		case base == key:
			return 0
		case strings.Contains(strings.ToLower(dir), key) || (base != "" && strings.Contains(strings.ToLower(want), base)):
			return 1
		}
		return 2
	}
	sorted := append([]string(nil), dirs...)
	sort.SliceStable(sorted, func(i, j int) bool {
		ri, rj := rank(sorted[i]), rank(sorted[j])
		if ri != rj {
			return ri < rj
		}
		return sorted[i] < sorted[j]
	})
	if len(sorted) <= limit {
		return sorted, 0
	}
	return sorted[:limit], len(sorted) - limit
}

// repoReported says whether host reports dir.
func repoReported(ctx context.Context, q repoQuerier, host, dir string) (bool, error) {
	var has bool
	err := q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM host_repositories WHERE host = $1 AND directory = $2)", host, dir).Scan(&has)
	return has, err
}

// RepoReportedFor says whether dir is a repository host reports, or, for host auto, one any of
// account's hosts reports.
func RepoReportedFor(ctx context.Context, q repoQuerier, account int64, host, dir string) (bool, error) {
	if host != HostAuto {
		return repoReported(ctx, q, host, dir)
	}
	var has bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM host_repositories hr JOIN host_keys k ON k.host = hr.host
		WHERE k.account_id = $1 AND hr.directory = $2)`, account, dir).Scan(&has)
	return has, err
}

// reportsNoRepositories says whether host reports no repositories at all. A host that normally
// reports dozens has not lost them: it is not ready yet (its Paseo daemon has just restarted, say),
// so start-time validation waits for it rather than failing the run (startCheckWait).
func reportsNoRepositories(ctx context.Context, q repoQuerier, host string) (bool, error) {
	var none bool
	err := q.QueryRow(ctx, "SELECT NOT EXISTS (SELECT 1 FROM host_repositories WHERE host = $1)", host).Scan(&none)
	return none, err
}
