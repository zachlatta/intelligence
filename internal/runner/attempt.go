package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Tracked container attempts for run_container_gate, run_container_land, and run_container_verify.
//
// Each command gets its own I/O directory (<runDir>/io/<kind>-<cmdID>, mounted at
// /run/intelligence/sock/<kind>-<cmdID>) and a private host-side record outside the container's
// mounts (<runDir>/attempts/<kind>-<cmdID>.json). The host launches the runner command inside the
// container detached in its own session/process group (via POSIX sh + setsid) so a host restart
// does not kill in-progress work with SIGPIPE or leave duplicate checks fighting over container
// resources. When the same command ID is redelivered after a restart, the host either reads the
// saved completion result or rejoins the live process group; when a new command ID arrives for the
// same kind, any stale prior attempt's process group is verified and terminated first.

const (
	attemptKindGate   = "gate"
	attemptKindLand   = "land"
	attemptKindVerify = "verify"

	attemptsDirName = "attempts"
	attemptMetaVer  = 1

	attemptArg0Launch = "intelligence-attempt-launch"
	attemptArg0Alive  = "intelligence-attempt-alive"
	attemptArg0Signal = "intelligence-attempt-signal"

	attemptPIDFile  = "pid"
	attemptExitFile = "exit"
	attemptLogFile  = "output.log"

	defaultAttemptPoll      = 100 * time.Millisecond
	defaultAttemptStopGrace = 5 * time.Second
	defaultAttemptOrphanTTL = 24 * time.Hour
	attemptStartTimeout     = 10 * time.Second
)

var commandIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidCommandID reports whether id is safe for per-command attempt paths and process markers:
// non-empty, at most 128 ASCII bytes, starting with an alphanumeric, limited to [A-Za-z0-9._-],
// and containing no ".." sequence.
func ValidCommandID(id string) bool {
	return commandIDRE.MatchString(id) && !strings.Contains(id, "..")
}

// makeScratchDir creates a unique private scratch directory beside base (<base>-*) and returns
// both the outer temp directory (to remove on cleanup) and a unique worktree path inside it whose
// basename matches the temp directory, preventing concurrent git worktree admin name collisions.
func makeScratchDir(base string) (dir, wt string, err error) {
	parent := filepath.Dir(base)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", "", err
	}
	dir, err = os.MkdirTemp(parent, filepath.Base(base)+"-*")
	if err != nil {
		return "", "", err
	}
	return dir, filepath.Join(dir, filepath.Base(dir)), nil
}

// lockWorktreeAdmin serializes short git worktree add/remove/prune operations on repo so a
// concurrent `git worktree prune` can never delete another invocation's in-progress worktree
// metadata before its checkout directory is created.
func lockWorktreeAdmin(ctx context.Context, env []string, repo string) func() {
	common, err := git(ctx, env, repo, "rev-parse", "--git-common-dir")
	if err != nil || common == "" {
		return func() {}
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(repo, common)
	}
	unlock, err := lockFile(ctx, filepath.Join(common, "intelligence-worktree.lock"))
	if err != nil {
		return func() {}
	}
	return unlock
}

// addScratchWorktree creates a unique detached worktree of sha beside scratch and returns its
// path and a cleanup function that removes only this invocation's worktree and temp directory.
func addScratchWorktree(ctx context.Context, env []string, repo, scratch, sha string) (wt string, cleanup func(), err error) {
	scratchDir, wt, err := makeScratchDir(scratch)
	if err != nil {
		return "", nil, err
	}
	unlock := lockWorktreeAdmin(ctx, env, repo)
	_, werr := git(ctx, env, repo, "worktree", "add", "--detach", "--force", wt, sha)
	unlock()
	if werr != nil {
		_ = os.RemoveAll(scratchDir)
		return "", nil, werr
	}
	cleanup = func() {
		// The context may be over: cleaning up still has to happen.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		rel := lockWorktreeAdmin(cctx, env, repo)
		defer rel()
		_, _ = git(cctx, env, repo, "worktree", "remove", "--force", wt)
		_ = os.RemoveAll(scratchDir)
		_, _ = git(cctx, env, repo, "worktree", "prune")
	}
	return wt, cleanup, nil
}

// attemptLaunchScript starts "$@" detached from docker exec's stdio inside its own session and
// process group (setsid when available), writing its PID/PGID to "$dir/pid", redirecting output
// to "$dir/output.log", forwarding TERM/INT to the runner child while waiting for it to exit,
// and atomically recording the exit status in "$dir/exit". Pure POSIX sh / BusyBox compatible.
const attemptLaunchScript = `set -eu
dir="$1"
marker="$2"
shift 2
mkdir -p "$dir"
inner='
dir="$1"
shift
printf "%s\n" "$$" > "$dir/pid.tmp" && mv -f "$dir/pid.tmp" "$dir/pid"
set +e
"$@" </dev/null >"$dir/output.log" 2>&1 &
child=$!
stopped=0
trap '\''if [ "$stopped" = 0 ]; then stopped=1; kill -TERM "$child" 2>/dev/null || true; fi'\'' TERM INT
rc=1
while :; do
  wait "$child"
  rc=$?
  kill -0 "$child" 2>/dev/null || break
done
printf "%s\n" "$rc" > "$dir/exit.tmp" && mv -f "$dir/exit.tmp" "$dir/exit"
exit "$rc"
'
if command -v setsid >/dev/null 2>&1; then
  setsid sh -c "$inner" "$marker" "$dir" "$@" </dev/null >/dev/null 2>&1 &
else
  sh -c "$inner" "$marker" "$dir" "$@" </dev/null >/dev/null 2>&1 &
fi`

// attemptAliveScript exits 0 only if pid (>1, not self) is a live non-zombie process group leader
// whose /proc/<pid>/cmdline contains the exact attempt marker.
const attemptAliveScript = `set -eu
pid="$1"
marker="$2"
case "$pid" in ''|*[!0-9]*) exit 1;; esac
[ "$pid" -gt 1 ] || exit 1
[ "$pid" != "$$" ] || exit 1
[ -r "/proc/$pid/stat" ] && [ -r "/proc/$pid/cmdline" ] || exit 1
rest=$(sed 's/.*) //' "/proc/$pid/stat")
state=$(printf '%s\n' "$rest" | cut -d' ' -f1)
pgrp=$(printf '%s\n' "$rest" | cut -d' ' -f3)
[ "$state" != "Z" ] || exit 1
[ "$pgrp" = "$pid" ] || exit 1
tr '\000' '\n' < "/proc/$pid/cmdline" | grep -Fx -- "$marker" >/dev/null 2>&1 || exit 1
kill -0 "$pid" 2>/dev/null`

// attemptSignalScript sends TERM or KILL to process group -<pgrp> only after verifying pid (>1,
// not self, not zombie, pgrp == pid, pgrp != caller's pgrp) matches the exact attempt marker in
// /proc/<pid>/cmdline. Never signals PID 1 or unrelated processes even if the container tampers
// with the pid file.
const attemptSignalScript = `set -eu
pid="$1"
marker="$2"
sig="$3"
case "$sig" in TERM|KILL) ;; *) exit 2;; esac
case "$pid" in ''|*[!0-9]*) exit 0;; esac
[ "$pid" -gt 1 ] || exit 0
[ "$pid" != "$$" ] || exit 0
[ -r "/proc/$pid/stat" ] && [ -r "/proc/$pid/cmdline" ] || exit 0
rest=$(sed 's/.*) //' "/proc/$pid/stat")
state=$(printf '%s\n' "$rest" | cut -d' ' -f1)
pgrp=$(printf '%s\n' "$rest" | cut -d' ' -f3)
my_pgrp=$(sed 's/.*) //' "/proc/$$/stat" | cut -d' ' -f3)
[ "$state" != "Z" ] || exit 0
[ "$pgrp" = "$pid" ] && [ "$pgrp" -gt 1 ] && [ "$pgrp" != "$my_pgrp" ] || exit 0
tr '\000' '\n' < "/proc/$pid/cmdline" | grep -Fx -- "$marker" >/dev/null 2>&1 || exit 0
kill "-$sig" "-$pgrp" 2>/dev/null || true`

type attemptMeta struct {
	Version   int       `json:"version"`
	Kind      string    `json:"kind"`
	CommandID string    `json:"commandId"`
	Container string    `json:"container"`
	Sha       string    `json:"sha"`
	StartedAt time.Time `json:"startedAt"`
}

type attemptOutcome struct {
	ExitCode int
	Output   string
}

type attemptState int

const (
	attemptStateNone attemptState = iota
	attemptStateRunning
	attemptStateFinished
	attemptStateDead
)

var errAttemptDied = errors.New("the container attempt exited without recording its status")

func attemptDirName(kind, cmdID string) string { return kind + "-" + cmdID }
func attemptMarker(kind, cmdID string) string  { return "intelligence-attempt:" + kind + ":" + cmdID }

func attemptIODir(r *run, kind, cmdID string) string {
	return filepath.Join(r.dir, "io", attemptDirName(kind, cmdID))
}

func attemptContainerDir(kind, cmdID string) string {
	return filepath.Join(IODir, attemptDirName(kind, cmdID))
}

func attemptMetaPath(r *run, kind, cmdID string) string {
	return filepath.Join(r.dir, attemptsDirName, attemptDirName(kind, cmdID)+".json")
}

func attemptLockPath(r *run, kind string) string {
	return filepath.Join(r.dir, kind+".lock")
}

func (m *Manager) attemptPoll() time.Duration {
	if m.cfg.AttemptPoll > 0 {
		return m.cfg.AttemptPoll
	}
	return defaultAttemptPoll
}

func (m *Manager) attemptStopGrace() time.Duration {
	if m.cfg.AttemptStopGrace > 0 {
		return m.cfg.AttemptStopGrace
	}
	return defaultAttemptStopGrace
}

func (m *Manager) attemptOrphanTTL() time.Duration {
	if m.cfg.AttemptOrphanTTL > 0 {
		return m.cfg.AttemptOrphanTTL
	}
	return defaultAttemptOrphanTTL
}

func readAttemptMeta(path string) (attemptMeta, error) {
	var meta attemptMeta
	b, err := os.ReadFile(path)
	if err != nil {
		return meta, err
	}
	if err := json.Unmarshal(b, &meta); err != nil || meta.Version != attemptMetaVer ||
		!ValidCommandID(meta.CommandID) || meta.Kind == "" || meta.Container == "" {
		return meta, errors.New("invalid attempt metadata")
	}
	return meta, nil
}

func writeAttemptMeta(path string, meta attemptMeta) error {
	meta.Version = attemptMetaVer
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b, 0o600)
}

func readAttemptInt(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	return n, true
}

func readTailFile(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || fi.Size() <= 0 {
		return ""
	}
	if fi.Size() > maxBytes {
		if _, err := f.Seek(fi.Size()-maxBytes, io.SeekStart); err != nil {
			return ""
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return ""
	}
	return string(b)
}

func readAttemptOutcome(out string) (attemptOutcome, bool) {
	code, ok := readAttemptInt(filepath.Join(out, attemptExitFile))
	if !ok {
		return attemptOutcome{}, false
	}
	return attemptOutcome{ExitCode: code, Output: readTailFile(filepath.Join(out, attemptLogFile), maxExecOutput)}, true
}

func (m *Manager) attemptAlive(ctx context.Context, container string, pid int, marker string) (bool, error) {
	if pid <= 1 {
		return false, nil
	}
	res, err := m.cfg.Engine.Exec(ctx, container, m.cfg.User, WorkDir,
		[]string{"sh", "-c", attemptAliveScript, attemptArg0Alive, strconv.Itoa(pid), marker})
	if err != nil {
		return false, err
	}
	return res.ExitCode == 0, nil
}

func (m *Manager) signalAttempt(ctx context.Context, container string, pid int, marker, sig string) error {
	if pid <= 1 || (sig != "TERM" && sig != "KILL") {
		return nil
	}
	_, err := m.cfg.Engine.Exec(ctx, container, m.cfg.User, WorkDir,
		[]string{"sh", "-c", attemptSignalScript, attemptArg0Signal, strconv.Itoa(pid), marker, sig})
	return err
}

func (m *Manager) launchAttempt(ctx context.Context, r *run, kind, cmdID string, argv []string) error {
	launchArgv := make([]string, 0, 6+len(argv))
	launchArgv = append(launchArgv, "sh", "-c", attemptLaunchScript, attemptArg0Launch,
		attemptContainerDir(kind, cmdID), attemptMarker(kind, cmdID))
	launchArgv = append(launchArgv, argv...)
	res, err := m.cfg.Engine.Exec(ctx, r.st.Container, m.cfg.User, WorkDir, launchArgv)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("starting %s in the container failed (exit %d): %s", kind, res.ExitCode, lastLines(Redact(res.Output), 20))
	}
	return nil
}

// waitAttemptStarted waits briefly after launch for either the supervisor's pid or exit file to
// appear on disk before the per-kind lock is released.
func (m *Manager) waitAttemptStarted(ctx context.Context, out string) error {
	deadline := time.Now().Add(attemptStartTimeout)
	poll := min(25*time.Millisecond, m.attemptPoll())
	for {
		if _, ok := readAttemptInt(filepath.Join(out, attemptExitFile)); ok {
			return nil
		}
		if pid, ok := readAttemptInt(filepath.Join(out, attemptPIDFile)); ok && pid > 1 {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("the container attempt did not record its pid in time")
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (m *Manager) inspectAttempt(ctx context.Context, r *run, kind, cmdID, sha string) (attemptState, attemptMeta, attemptOutcome, error) {
	meta, err := readAttemptMeta(attemptMetaPath(r, kind, cmdID))
	if err != nil || meta.Kind != kind || meta.CommandID != cmdID || meta.Container != r.st.Container || meta.Sha != sha {
		return attemptStateNone, attemptMeta{}, attemptOutcome{}, nil
	}
	out := attemptIODir(r, kind, cmdID)
	if outcome, ok := readAttemptOutcome(out); ok {
		return attemptStateFinished, meta, outcome, nil
	}
	if pid, ok := readAttemptInt(filepath.Join(out, attemptPIDFile)); ok && pid > 1 {
		alive, err := m.attemptAlive(ctx, r.st.Container, pid, attemptMarker(kind, cmdID))
		if err != nil {
			return attemptStateNone, meta, attemptOutcome{}, err
		}
		if alive {
			return attemptStateRunning, meta, attemptOutcome{}, nil
		}
		// Re-check exit in case the process exited right as liveness was queried.
		if outcome, ok := readAttemptOutcome(out); ok {
			return attemptStateFinished, meta, outcome, nil
		}
	}
	return attemptStateDead, meta, attemptOutcome{}, nil
}

// waitAttempt waits until out/exit appears, ctx ends (leaving out intact on disk for rejoin),
// or the container process exits abnormally without writing out/exit.
func (m *Manager) waitAttempt(ctx context.Context, r *run, meta attemptMeta, out string) (attemptOutcome, error) {
	poll := m.attemptPoll()
	const livenessTicks = 10
	ticks := 0
	marker := attemptMarker(meta.Kind, meta.CommandID)
	for {
		if outcome, ok := readAttemptOutcome(out); ok {
			return outcome, nil
		}
		if ticks++; ticks%livenessTicks == 0 {
			if pid, ok := readAttemptInt(filepath.Join(out, attemptPIDFile)); ok && pid > 1 {
				alive, err := m.attemptAlive(ctx, r.st.Container, pid, marker)
				if err == nil && !alive {
					if outcome, ok := readAttemptOutcome(out); ok {
						return outcome, nil
					}
					return attemptOutcome{}, errAttemptDied
				}
			} else if running, err := m.cfg.Engine.Running(ctx, r.st.Container); err == nil && !running {
				if outcome, ok := readAttemptOutcome(out); ok {
					return outcome, nil
				}
				return attemptOutcome{}, errAttemptDied
			}
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return attemptOutcome{}, ctx.Err()
		case <-t.C:
		}
	}
}

func (m *Manager) terminateAttempt(ctx context.Context, r *run, kind, cmdID, priorOut string) error {
	if _, ok := readAttemptOutcome(priorOut); !ok && ValidCommandID(cmdID) {
		if pid, ok := readAttemptInt(filepath.Join(priorOut, attemptPIDFile)); ok && pid > 1 {
			marker := attemptMarker(kind, cmdID)
			alive, err := m.attemptAlive(ctx, r.st.Container, pid, marker)
			if err == nil && alive {
				_ = m.signalAttempt(ctx, r.st.Container, pid, marker, "TERM")
				graceEnd := time.Now().Add(m.attemptStopGrace())
				poll := m.attemptPoll()
				for alive && time.Now().Before(graceEnd) {
					if _, ok := readAttemptOutcome(priorOut); ok {
						alive = false
						break
					}
					t := time.NewTimer(poll)
					select {
					case <-ctx.Done():
						t.Stop()
						return ctx.Err()
					case <-t.C:
					}
					if a, aerr := m.attemptAlive(ctx, r.st.Container, pid, marker); aerr == nil && !a {
						alive = false
					}
				}
				if alive {
					_ = m.signalAttempt(ctx, r.st.Container, pid, marker, "KILL")
					killEnd := time.Now().Add(5 * time.Second)
					for alive && time.Now().Before(killEnd) {
						if _, ok := readAttemptOutcome(priorOut); ok {
							break
						}
						t := time.NewTimer(poll)
						select {
						case <-ctx.Done():
							t.Stop()
							return ctx.Err()
						case <-t.C:
						}
						if a, aerr := m.attemptAlive(ctx, r.st.Container, pid, marker); aerr == nil && !a {
							break
						}
					}
				}
			}
		}
	}
	if kind == attemptKindLand {
		_ = os.Remove(filepath.Join(priorOut, LandTokenName))
	}
	_ = os.RemoveAll(priorOut)
	if ValidCommandID(cmdID) {
		_ = os.Remove(attemptMetaPath(r, kind, cmdID))
	}
	return nil
}

// stopPriorAttempts finds any leftover attempt for the same run and operation kind with a
// different command ID, terminates its process group cleanly, and removes its I/O and metadata.
func (m *Manager) stopPriorAttempts(ctx context.Context, r *run, kind, keepCmdID string) error {
	prefix := kind + "-"
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		if id == "" || id == keepCmdID || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if entries, err := os.ReadDir(filepath.Join(r.dir, attemptsDirName)); err == nil {
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".json") {
				add(strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json"))
			}
		}
	}
	if entries, err := os.ReadDir(filepath.Join(r.dir, "io")); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), prefix) {
				add(strings.TrimPrefix(e.Name(), prefix))
			}
		}
	}
	for _, otherID := range ids {
		priorOut := filepath.Join(r.dir, "io", prefix+otherID)
		if err := m.terminateAttempt(ctx, r, kind, otherID, priorOut); err != nil {
			return err
		}
	}
	return nil
}

func cleanupAttempt(r *run, kind, cmdID string) {
	out := attemptIODir(r, kind, cmdID)
	if kind == attemptKindLand {
		_ = os.Remove(filepath.Join(out, LandTokenName))
	}
	_ = os.RemoveAll(out)
	_ = os.Remove(attemptMetaPath(r, kind, cmdID))
}

// runTrackedAttempt executes or rejoins an idempotent tracked attempt (gate or verify) for cmdID.
// When ctx is canceled, out and its metadata are preserved on disk so a restarted host can rejoin;
// otherwise the returned cleanup func removes them after the caller reads the result file.
func (m *Manager) runTrackedAttempt(ctx context.Context, r *run, kind, cmdID, sha string, argv []string) (attemptOutcome, string, func(), error) {
	out := attemptIODir(r, kind, cmdID)
	cleanup := func() { cleanupAttempt(r, kind, cmdID) }

	unlock, err := lockFile(ctx, attemptLockPath(r, kind))
	if err != nil {
		return attemptOutcome{}, "", nil, err
	}
	locked := true
	release := func() {
		if locked {
			locked = false
			unlock()
		}
	}
	defer release()

	st, meta, outcome, err := m.inspectAttempt(ctx, r, kind, cmdID, sha)
	if err != nil {
		return attemptOutcome{}, "", nil, err
	}
	switch st {
	case attemptStateFinished:
		release()
		return outcome, out, cleanup, nil
	case attemptStateRunning:
		release()
		outcome, err := m.waitAttempt(ctx, r, meta, out)
		if err != nil {
			if ctx.Err() == nil {
				cleanup()
			}
			return attemptOutcome{}, "", nil, err
		}
		return outcome, out, cleanup, nil
	case attemptStateDead:
		cleanup()
	case attemptStateNone:
		// Launch a new attempt below.
	}

	if err := m.stopPriorAttempts(ctx, r, kind, cmdID); err != nil {
		return attemptOutcome{}, "", nil, err
	}
	_ = os.RemoveAll(out)
	if err := os.MkdirAll(out, 0o700); err != nil {
		return attemptOutcome{}, "", nil, err
	}
	meta = attemptMeta{Kind: kind, CommandID: cmdID, Container: r.st.Container, Sha: sha, StartedAt: m.now().UTC()}
	if err := writeAttemptMeta(attemptMetaPath(r, kind, cmdID), meta); err != nil {
		_ = os.RemoveAll(out)
		return attemptOutcome{}, "", nil, err
	}
	if err := m.launchAttempt(ctx, r, kind, cmdID, argv); err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			cleanup()
		}
		return attemptOutcome{}, "", nil, err
	}
	if err := m.waitAttemptStarted(ctx, out); err != nil {
		if ctx.Err() == nil {
			cleanup()
		}
		return attemptOutcome{}, "", nil, err
	}
	release()

	outcome, err = m.waitAttempt(ctx, r, meta, out)
	if err != nil {
		if ctx.Err() == nil {
			cleanup()
		}
		return attemptOutcome{}, "", nil, err
	}
	return outcome, out, cleanup, nil
}

func isAttemptPrefix(name string) (kind, suffix string, ok bool) {
	for _, k := range []string{attemptKindGate, attemptKindLand, attemptKindVerify} {
		if strings.HasPrefix(name, k+"-") {
			return k, strings.TrimPrefix(name, k+"-"), true
		}
	}
	return "", "", false
}

// pruneRunAttempts removes stale orphaned attempt directories and metadata on startup (Resume)
// while preserving active in-container attempts and recently finished results awaiting redelivery.
// For any already-finished land attempt, LandTokenName is deleted immediately.
func (m *Manager) pruneRunAttempts(ctx context.Context, r *run, containerRunning bool) {
	now := m.now().UTC()
	ttl := m.attemptOrphanTTL()
	ioDir := filepath.Join(r.dir, "io")
	attDir := filepath.Join(r.dir, attemptsDirName)

	// Collect all attempt (kind, suffix) entries from both io/ and attempts/.
	type key struct{ kind, suffix string }
	keys := map[key]bool{}
	if entries, err := os.ReadDir(ioDir); err == nil {
		for _, e := range entries {
			if k, suf, ok := isAttemptPrefix(e.Name()); ok {
				keys[key{k, suf}] = true
			}
		}
	}
	if entries, err := os.ReadDir(attDir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				if k, suf, ok := isAttemptPrefix(strings.TrimSuffix(e.Name(), ".json")); ok {
					keys[key{k, suf}] = true
				}
			}
		}
	}

	for k := range keys {
		out := filepath.Join(ioDir, k.kind+"-"+k.suffix)
		metaPath := filepath.Join(attDir, k.kind+"-"+k.suffix+".json")
		meta, merr := readAttemptMeta(metaPath)
		wrongContainer := merr != nil || meta.Kind != k.kind || meta.CommandID != k.suffix || meta.Container != r.st.Container
		if wrongContainer {
			if k.kind == attemptKindLand {
				_ = os.Remove(filepath.Join(out, LandTokenName))
			}
			_ = os.RemoveAll(out)
			_ = os.Remove(metaPath)
			continue
		}
		exitPath := filepath.Join(out, attemptExitFile)
		if fi, err := os.Stat(exitPath); err == nil {
			if k.kind == attemptKindLand {
				_ = os.Remove(filepath.Join(out, LandTokenName))
			}
			if now.Sub(fi.ModTime()) > ttl {
				_ = os.RemoveAll(out)
				_ = os.Remove(metaPath)
			}
			continue
		}
		// No exit file yet: if the container is running and the process is alive, keep it for rejoin.
		if containerRunning {
			if pid, ok := readAttemptInt(filepath.Join(out, attemptPIDFile)); ok && pid > 1 {
				if alive, err := m.attemptAlive(ctx, r.st.Container, pid, attemptMarker(k.kind, k.suffix)); err == nil && alive {
					continue
				}
				if _, err := os.Stat(exitPath); err == nil {
					if k.kind == attemptKindLand {
						_ = os.Remove(filepath.Join(out, LandTokenName))
					}
					continue
				}
			}
		}
		// Dead without exit (or container stopped): clean up the orphan and any leftover land token.
		if k.kind == attemptKindLand {
			_ = os.Remove(filepath.Join(out, LandTokenName))
		}
		_ = os.RemoveAll(out)
		_ = os.Remove(metaPath)
	}
}

// scrubLandTokens removes any LandTokenName files under dir/io (for teardown / stopped containers).
func scrubLandTokens(dir string) {
	ioDir := filepath.Join(dir, "io")
	entries, err := os.ReadDir(ioDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), attemptKindLand+"-") {
			_ = os.Remove(filepath.Join(ioDir, e.Name(), LandTokenName))
		}
	}
}
