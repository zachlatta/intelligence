package paseo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"time"
)

// Reconciled is what ReconcileWorkspaces found, and did when not only checking.
type Reconciled struct {
	Added   int    // workspaces only in workspaces.json, added to workspaces.v2.json
	Updated int    // workspaces changed later in workspaces.json than in workspaces.v2.json
	Wrote   bool   // workspaces.v2.json was rewritten
	Backup  string // where the v2 file was copied first, when it was rewritten
}

// Changed reports whether the v2 registry lacks a change workspaces.json has.
func (r Reconciled) Changed() bool { return r.Added+r.Updated > 0 }

// ReconcileWorkspaces merges into the daemon's workspaces.v2.json what only workspaces.json has.
//
// Paseo 0.22 keeps its workspace registry in projects/workspaces.v2.json: its first start copies
// workspaces.json there once, and from then on it never reads workspaces.json again. A daemon
// rolled back to 0.21 or earlier reads and writes only workspaces.json, so on the return to 0.22
// every workspace made or changed during the rollback (the workflow runs' included) disappears.
// Run this with the daemon stopped, after the rollback and before the return: a workspace only in
// workspaces.json is added, and one changed later there (updatedAt) takes those fields over its v2
// record's. Nothing is removed, workspaces.json is never written, and the v2 file is copied aside
// before it is replaced. With no v2 file there is nothing to do: 0.22 migrates workspaces.json
// itself. With check, it only reports, and runs beside a live daemon.
//
// Paseo 0.23 moves the registry into paseo.db and reads neither file again, so on such a home this
// is ErrWorkspacesMoved, with check too: a change to the files would never be seen.
func ReconcileWorkspaces(home string, check bool) (Reconciled, error) {
	var out Reconciled
	if err := checkRegistryInFiles(home); err != nil {
		return out, err
	}
	dir := filepath.Join(home, "projects")
	v2Path, legacyPath := filepath.Join(dir, "workspaces.v2.json"), filepath.Join(dir, "workspaces.json")
	v2, v2Mode, err := readWorkspaceRecords(v2Path)
	if err != nil || v2 == nil {
		return out, err
	}
	legacy, _, err := readWorkspaceRecords(legacyPath)
	if err != nil || legacy == nil {
		return out, err
	}
	index := make(map[string]int, len(v2))
	for i, r := range v2 {
		index[recordID(r)] = i
	}
	for _, r := range legacy {
		i, ok := index[recordID(r)]
		if !ok {
			index[recordID(r)] = len(v2)
			v2 = append(v2, r)
			out.Added++
			continue
		}
		if !recordTime(r).After(recordTime(v2[i])) {
			continue
		}
		merged := maps.Clone(v2[i])
		maps.Copy(merged, r)
		v2[i] = merged
		out.Updated++
	}
	if check || !out.Changed() {
		return out, nil
	}
	if running, pid := daemonRunning(home); running {
		return out, fmt.Errorf("the Paseo daemon (pid %d) is running from %s: stop it first, as it rewrites its registry", pid, home)
	}
	b, err := json.Marshal(v2)
	if err != nil {
		return out, err
	}
	original, err := os.ReadFile(v2Path)
	if err != nil {
		return out, err
	}
	out.Backup = v2Path + ".before-reconcile-" + time.Now().UTC().Format("20060102T150405Z")
	if err := writeAtomic(out.Backup, original, v2Mode); err != nil {
		return out, err
	}
	if err := writeAtomic(v2Path, b, v2Mode); err != nil {
		return out, err
	}
	out.Wrote = true
	return out, nil
}

// ErrWorkspacesMoved: this Paseo home keeps its workspaces in paseo.db.
var ErrWorkspacesMoved = errors.New("this home's workspaces are in paseo.db: Paseo 0.23 or later moved them there and no longer reads " +
	"workspaces.v2.json or workspaces.json, so there is nothing to reconcile and nothing was changed; " +
	"an older Paseo sees its workspaces again only from a copy of the home made before the move")

// checkRegistryInFiles refuses a home whose workspace registry Paseo has moved into paseo.db, or
// whose database cannot be read to tell. The marker file Paseo leaves beside the renamed files
// counts too: with it and another paseo.db, 0.23 refuses to start rather than read the files.
func checkRegistryInFiles(home string) error {
	marker := filepath.Join(home, "projects", "workspaces.v2.json.sqlite-migrated")
	if _, err := os.Lstat(marker); err == nil {
		return ErrWorkspacesMoved
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	moved := false
	_, err := readDatabase(home, func(ctx context.Context, db *sql.DB) (err error) {
		moved, err = storeMoved(ctx, db, "workspace_registry_meta")
		return err
	})
	if err != nil {
		return fmt.Errorf("cannot tell whether Paseo has moved its workspaces into its database: %w", err)
	}
	if moved {
		return ErrWorkspacesMoved
	}
	return nil
}

// readWorkspaceRecords reads a registry file and its permissions: nil with no error when there is
// none. Every record keeps all its fields, the ones this package does not know included.
func readWorkspaceRecords(path string) ([]map[string]json.RawMessage, fs.FileMode, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	records := []map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &records); err != nil {
		return nil, 0, fmt.Errorf("%s is not a workspace registry: %w", path, err)
	}
	for _, r := range records {
		if recordID(r) == "" {
			return nil, 0, fmt.Errorf("%s has a workspace with no workspaceId", path)
		}
	}
	return records, info.Mode().Perm(), nil
}

func recordID(r map[string]json.RawMessage) string {
	var id string
	_ = json.Unmarshal(r["workspaceId"], &id)
	return id
}

// recordTime is a record's updatedAt, or the zero time when it has none.
func recordTime(r map[string]json.RawMessage) time.Time {
	var s string
	_ = json.Unmarshal(r["updatedAt"], &s)
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// daemonRunning reports whether home's paseo.pid names a running process.
func daemonRunning(home string) (bool, int) {
	b, err := os.ReadFile(filepath.Join(home, "paseo.pid"))
	if err != nil {
		return false, 0
	}
	var lock struct {
		PID int `json:"pid"`
	}
	if json.Unmarshal(b, &lock) != nil {
		return false, 0
	}
	return processRunning(lock.PID), lock.PID
}

func writeAtomic(path string, b []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".reconcile-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
