package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// renameOvertaken gives the migrations of head, checked out in dir on base, later names when base has
// one as new as any of them, as the merge queue does (orderMigrations). It returns the commit to land:
// CheckLand takes it for the approved change when nothing but the names differs. On an error the
// checkout is at head.
func renameOvertaken(ctx context.Context, env []string, dir, base, head string, progress io.Writer) (string, []MigrationMove, error) {
	to, moves, err := orderMigrations(ctx, env, dir, base, head, time.Now())
	if err != nil {
		_, rerr := git(context.WithoutCancel(ctx), env, dir, slices.Concat(noHooks, []string{"reset", "--quiet", "--hard", head})...)
		return "", nil, errors.Join(fmt.Errorf("renaming the migrations that a newer one on the base branch overtook: %w", err), rerr)
	}
	if len(moves) > 0 {
		_, _ = fmt.Fprintf(progress, "The base branch has a migration as new as this run's, which must run last. Renamed: %s\n", movesText(moves))
	}
	return to, moves, nil
}

func movesText(moves []MigrationMove) string {
	var out []string
	for _, m := range moves {
		out = append(out, m.From+" to "+m.To)
	}
	return strings.Join(out, ", ")
}
