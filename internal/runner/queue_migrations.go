package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// A migration directory has one ordering convention. Schema patterns also
// cover ordinary source files, which need isolation but should revert normally.
type migrationPolicy struct {
	roots, schema []string
	orderName     string
	live          string // the base branch's commit the live version runs, also searched for a new function's name
}

func (p migrationPolicy) root(file string) string {
	if len(p.roots) == 0 && (strings.HasPrefix(file, migrationsDir) || file == strings.TrimSuffix(migrationsDir, "/")) {
		return migrationsDir
	}
	for _, dir := range p.roots {
		if strings.HasPrefix(file, dir) || file == strings.TrimSuffix(dir, "/") {
			return dir
		}
	}
	return ""
}

func (p migrationPolicy) migration(file string) bool {
	if p.root(file) != "" {
		return true
	}
	// Never interpret SQL or a numbered script under a schema rule as
	// ordinary source when its migration convention has not been declared.
	name := path.Base(file)
	return matchesAny(p.schema, []string{file}) && (strings.EqualFold(path.Ext(name), ".sql") || name[0] >= '0' && name[0] <= '9')
}

const maxSQLFiles = 4096

func (p migrationPolicy) inventory(files []string) ([]string, error) {
	var found []string
	for _, f := range files {
		if p.migration(f) {
			if len(found) == maxSQLFiles {
				return nil, errors.New("migration file limit exceeded")
			}
			found = append(found, f)
		}
	}
	slices.Sort(found)
	return found, nil
}

func (p migrationPolicy) sensitive(files []string) bool {
	return matchesAny(p.schema, files) || slices.ContainsFunc(files, p.migration)
}

// Keep the built-in convention aligned with db.migrationOrder and
// preflight.checkMigrations. Other repositories opt into a narrower stem.
var orderedSQL = regexp.MustCompile("^[0-9]{8}T[0-9]{4}_[a-z0-9]+(_[a-z0-9]+)*[.]sql$")
var legacySQL = regexp.MustCompile("^00(0[1-9]|[1-4][0-9]|50)_[a-z0-9]+(_[a-z0-9]+)*[.]sql$")

func orderedMigration(convention, name string) bool {
	if !orderedSQL.MatchString(name) {
		return false
	}
	at, err := time.Parse(migrationTime, name[:len(migrationTime)])
	if err != nil || at.Year() < 2026 {
		return false
	}
	first := name[len(migrationTime)+1]
	return convention == "timestamp-legacy" || convention == "timestamp" && first >= 'a' && first <= 'z'
}

// The planner can reorder new files in the built-in directory. Custom
// directories must already be in order. Reject mixed roots because there
// is no declared execution order between them. Changes are sorted by inventory.
func (p migrationPolicy) order(root string, before, changes []string, assembled bool) string {
	if root == "" || len(changes) == 0 {
		return "unknown migration format or order"
	}
	convention := p.orderName
	if len(p.roots) == 0 {
		convention = "timestamp-legacy"
	}
	for _, f := range changes {
		if p.root(f) != root || !orderedMigration(convention, strings.TrimPrefix(f, root)) {
			return "unknown migration format or order"
		}
	}
	var newest string
	numbers := map[string]bool{}
	for _, f := range before {
		if _, ok := slices.BinarySearch(changes, f); ok {
			return "cannot edit, move or remove an applied migration"
		}
		name := strings.TrimPrefix(f, root)
		if convention == "timestamp-legacy" && legacySQL.MatchString(name) {
			if numbers[name[:4]] {
				return "duplicate legacy migration number"
			}
			numbers[name[:4]] = true
		} else if !orderedMigration(convention, name) {
			return "unknown migration order on the base"
		}
		newest = max(newest, f)
	}
	if (assembled || len(p.roots) != 0) && changes[0] <= newest {
		return "migration precedes an applied version"
	}
	return ""
}

func (p migrationPolicy) screen(ctx context.Context, env []string, repo, base, head string, files []string, assembled bool) (breaks, keeps string, err error) {
	changes, err := p.inventory(files)
	if err != nil {
		return err.Error(), "", nil
	}
	if len(changes) == 0 {
		return "", "", nil
	}
	root := p.root(changes[0])
	if root == "" {
		return "unknown migration format or order", "", nil
	}
	before, err := gitPaths(ctx, env, repo, "--literal-pathspecs", "ls-tree", "-rz", "--name-only", base, "--", strings.TrimSuffix(root, "/"))
	if err != nil {
		return "", "", err
	}
	if why := p.order(root, before, changes, assembled); why != "" {
		return why, "", nil
	}
	remaining := maxSQLChange
	var sources []string
	for _, f := range changes {
		entry, err := git(ctx, env, repo, "--literal-pathspecs", "ls-tree", head, "--", f)
		if err != nil {
			return "", "", err
		}
		if !strings.HasPrefix(entry, "100644 blob ") && !strings.HasPrefix(entry, "100755 blob ") {
			return "migration must be a new regular file", "", nil
		}
		body, err := migrationBlob(ctx, env, repo, head+":"+f, remaining)
		if errors.Is(err, errSQLBytes) {
			return errSQLBytes.Error(), "", nil
		}
		if err != nil {
			return "", "", err
		}
		remaining -= len(body)
		sources = append(sources, body)
	}
	breaks, keeps, functions := readMigrations(sources)
	if breaks == "" {
		if breaks, err = p.liveCalls(ctx, env, repo, base, functions); err != nil {
			return "", "", err
		}
	}
	if breaks != "" {
		breaks = sqlDiagnostic("the live version cannot be sure to run on its migration: " + breaks)
	}
	if keeps != "" {
		keeps = sqlDiagnostic("taking its code back does not bring back the rows its migration removes (" + keeps + ")")
	}
	return breaks, keeps, nil
}

var errSQLBytes = errors.New("expanded SQL byte limit exceeded")

// plainFunctionName is a name a search of the tree can find whole.
var plainFunctionName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// liveCalls says which of functions the live version may call: one whose name base, or the live
// commit, has anywhere, in any case. A constant-returning overload of it could answer those calls.
// A name it cannot search for whole is refused too.
func (p migrationPolicy) liveCalls(ctx context.Context, env []string, repo, base string, functions []string) (string, error) {
	for _, f := range functions {
		name := possibleLocalName(f)
		if !plainFunctionName.MatchString(name) {
			return "a new function with a name it cannot search for (" + displaySQLName(f) + ")", nil
		}
		for _, at := range slices.Compact([]string{base, p.live}) {
			if at == "" {
				continue
			}
			found, err := treeHas(ctx, env, repo, at, name)
			if err != nil {
				return "", fmt.Errorf("looking for %s in the live version: %w", name, err)
			}
			if found {
				return "a new function may overload one the live version calls (" + displaySQLName(f) + ")", nil
			}
		}
	}
	return "", nil
}

// treeHas says whether a file of commit at, text or not, has word, in any case. Git exits 1 both when
// nothing does and when it could not read a file, and tells only the second on stderr.
func treeHas(ctx context.Context, env []string, repo, at, word string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "grep", "-a", "-i", "-w", "-F", "-q", "-e", word, at, "--")
	var stderr bytes.Buffer
	cmd.Dir, cmd.Env, cmd.Stderr = repo, env, &stderr
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && stderr.Len() == 0 && ctx.Err() == nil {
		return false, nil
	}
	msg := strings.TrimSpace(stderr.String())
	return false, fmt.Errorf("git grep: %w: %s", err, Redact(msg[:min(len(msg), 2000)]))
}

// Limit stdout before allocating the expanded object. A truncated prefix
// is never returned to the lexer, even if it ends on a statement boundary.
func migrationBlob(ctx context.Context, env []string, dir, object string, remaining int) (string, error) {
	return boundedBlob(ctx, env, dir, object, min(maxSQLBlob, remaining), errSQLBytes)
}

func boundedBlob(ctx context.Context, env []string, dir, object string, limit int, overflow error) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "cat-file", "blob", object)
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	b, readErr := io.ReadAll(io.LimitReader(out, int64(limit)+1))
	if readErr != nil || len(b) > limit {
		cancel()
		_ = cmd.Wait()
		if readErr != nil {
			return "", readErr
		}
		return "", overflow
	}
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	return string(b), nil
}
