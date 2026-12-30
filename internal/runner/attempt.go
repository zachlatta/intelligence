package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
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
	attemptKindGate        = "gate"
	attemptKindLand        = "land"
	attemptKindVerify      = "verify"
	attemptKindDirectCheck = "direct-check"

	attemptsDirName = "attempts"
	attemptMetaVer  = 1

	attemptArg0Launch = "intelligence-attempt-launch"
	attemptArg0Alive  = "intelligence-attempt-alive"
	attemptArg0Signal = "intelligence-attempt-signal"

	attemptPIDFile  = "pid"
	attemptExitFile = "exit"
	attemptLogFile  = "output.log"

	defaultAttemptPoll      = 100 * time.Millisecond
	defaultAttemptLiveness  = 10 * time.Second
	defaultAttemptStopGrace = 5 * time.Second
	defaultAttemptOrphanTTL = 24 * time.Hour
	attemptStartTimeout     = 10 * time.Second

	maxAttemptIntBytes    = 64      // pid and exit files hold a single decimal integer
	maxAttemptResultBytes = 4 << 20 // 4 MiB bound on result.json / land.json / verify.json
)

var commandIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidCommandID reports whether id is safe for per-command attempt paths and process markers:
// non-empty, at most 128 ASCII bytes, starting with an alphanumeric, limited to [A-Za-z0-9._-],
// and containing no ".." sequence.
func ValidCommandID(id string) bool {
	return commandIDRE.MatchString(id) && !strings.Contains(id, "..")
}

func validDirEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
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
	_, werr := git(ctx, env, repo, slices.Concat(noHooks, []string{"worktree", "add", "--detach", "--force", wt, sha})...)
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
		_, _ = git(cctx, env, repo, slices.Concat(noHooks, []string{"worktree", "remove", "--force", wt})...)
		_ = os.RemoveAll(scratchDir)
		_, _ = git(cctx, env, repo, slices.Concat(noHooks, []string{"worktree", "prune"})...)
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

// attemptAliveScript prints an explicit "alive" or "dead" sentinel on stdout and exits 0 only on
// positive evidence. It parses /proc/<pid>/stat with POSIX shell builtins (no sed/cut/grep forks)
// and treats any read, parse, fork, or tool failure while /proc/<pid> still exists as non-zero
// (attemptAliveUnknown) rather than dead.
const attemptAliveScript = `pid="$1"
marker="$2"
dead() { printf 'dead\n'; exit 0; }
case "$pid" in ''|*[!0-9]*) dead;; esac
[ "$pid" -gt 1 ] || dead
[ "$pid" != "$$" ] || dead
[ -d "/proc/$pid" ] || dead
IFS= read -r statline < "/proc/$pid/stat" 2>/dev/null || {
  [ ! -d "/proc/$pid" ] && dead
  exit 1
}
case "$statline" in
  *") "*) rest=${statline##*") "} ;;
  *) exit 1 ;;
esac
IFS=' '
set -f
set -- $rest
state="${1:-}"
pgrp="${3:-}"
[ -n "$state" ] && [ -n "$pgrp" ] || exit 1
case "$pgrp" in *[!0-9]*) exit 1;; esac
[ "$state" != "Z" ] || dead
[ "$pgrp" = "$pid" ] || dead
lines=$(tr '\000' '\n' < "/proc/$pid/cmdline" 2>/dev/null) || {
  [ ! -d "/proc/$pid" ] && dead
  exit 1
}
[ -n "$lines" ] || {
  [ ! -d "/proc/$pid" ] && dead
  exit 1
}
nl='
'
case "${nl}${lines}${nl}" in
  *"${nl}${marker}${nl}"*)
    if kill -0 "$pid" 2>/dev/null; then
      printf 'alive\n'
      exit 0
    fi
    [ ! -d "/proc/$pid" ] && dead
    exit 1
    ;;
  *)
    dead
    ;;
esac`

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
	// Services: a repair run's checks, with services of their own until the attempt is over (checkHold).
	Services bool `json:"services,omitempty"`
}

type attemptOutcome struct {
	ExitCode int
	Output   string
}

type aliveState int

const (
	attemptAliveUnknown aliveState = iota
	attemptAliveYes
	attemptAliveNo
)

type attemptState int

const (
	attemptStateNone attemptState = iota
	attemptStateRunning
	attemptStateFinished
	attemptStateDead
	attemptStateUnknown
)

var (
	errAttemptDied       = errors.New("the container attempt exited without recording its status")
	errAttemptSuperseded = errors.New("the container attempt was superseded by a newer command")
)

func attemptDirName(kind, cmdID string) string { return kind + "-" + cmdID }
func attemptMarker(kind, cmdID string) string  { return "intelligence-attempt:" + kind + ":" + cmdID }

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

func (m *Manager) attemptLiveness() time.Duration {
	if m.cfg.AttemptLiveness > 0 {
		return m.cfg.AttemptLiveness
	}
	return defaultAttemptLiveness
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

// openAttemptSubRootFrom opens dirName inside ioRoot while refusing symlinks and non-directories,
// verifying via O_NOFOLLOW|O_DIRECTORY + os.SameFile that the pinned *os.Root refers to the
// exact non-symlink directory entry.
func openAttemptSubRootFrom(ioRoot *os.Root, dirName string) (*os.Root, os.FileInfo, error) {
	if !validDirEntryName(dirName) {
		return nil, nil, errors.New("invalid attempt directory name")
	}
	// os.Root follows a link that stays in the root whatever flags it is given, so look first.
	was, err := ioRoot.Lstat(dirName)
	if err != nil {
		return nil, nil, err
	}
	if !was.IsDir() {
		return nil, nil, errors.New("not a directory")
	}
	dirFD, err := ioRoot.OpenFile(dirName, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, nil, err
	}
	fi1, err := dirFD.Stat()
	_ = dirFD.Close()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(was, fi1) {
		return nil, nil, errors.New("attempt directory was swapped")
	}
	// Append "/." so Go resolves dirName with O_DIRECTORY, preventing a concurrent RENAME_EXCHANGE
	// swap with a FIFO from blocking in openat.
	subRoot, err := ioRoot.OpenRoot(dirName + "/.")
	if err != nil {
		return nil, nil, err
	}
	fi2, err := subRoot.Stat(".")
	if err != nil || !os.SameFile(fi1, fi2) {
		_ = subRoot.Close()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, errors.New("attempt directory was swapped")
	}
	return subRoot, fi1, nil
}

func openAttemptSubRoot(ioDir, dirName string) (*os.Root, func(), error) {
	ioRoot, err := os.OpenRoot(ioDir)
	if err != nil {
		return nil, nil, err
	}
	subRoot, _, err := openAttemptSubRootFrom(ioRoot, dirName)
	if err != nil {
		_ = ioRoot.Close()
		return nil, nil, err
	}
	return subRoot, func() {
		_ = subRoot.Close()
		_ = ioRoot.Close()
	}, nil
}

// verifyAttemptDirUnchanged confirms dirName inside ioRoot is still the same non-symlink directory
// (matching dev/ino via os.SameFile) as want.
func verifyAttemptDirUnchanged(ioRoot *os.Root, dirName string, want os.FileInfo) error {
	dirFD, err := ioRoot.OpenFile(dirName, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = dirFD.Close() }()
	fi, err := dirFD.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(fi, want) {
		return errors.New("attempt directory was swapped")
	}
	return nil
}

// prepareAttemptDir safely removes any existing entry at dirName inside ioDir (unlinking a
// symlink without following it), creates a fresh 0700 directory via mkdirat, and returns both
// roots and the directory's FileInfo for pre-launch swap verification.
func prepareAttemptDir(ioDir, dirName string) (ioRoot, subRoot *os.Root, info os.FileInfo, err error) {
	if !validDirEntryName(dirName) {
		return nil, nil, nil, errors.New("invalid attempt directory name")
	}
	ioRoot, err = os.OpenRoot(ioDir)
	if err != nil {
		return nil, nil, nil, err
	}
	if fi, lerr := ioRoot.Lstat(dirName); lerr == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			_ = ioRoot.Remove(dirName)
		} else {
			_ = ioRoot.RemoveAll(dirName)
		}
	}
	if err = ioRoot.Mkdir(dirName, 0o700); err != nil {
		_ = ioRoot.Close()
		return nil, nil, nil, err
	}
	subRoot, info, err = openAttemptSubRootFrom(ioRoot, dirName)
	if err != nil {
		_ = ioRoot.RemoveAll(dirName)
		_ = ioRoot.Close()
		return nil, nil, nil, err
	}
	return ioRoot, subRoot, info, nil
}

// openRootRegularFile opens the regular file name directly inside root (openRootRegular), with its
// FileInfo.
func openRootRegularFile(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	if !validDirEntryName(name) {
		return nil, nil, errors.New("invalid attempt file name")
	}
	f, err := openRootRegular(root, name)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

func readRootFileBounded(root *os.Root, name string, limit int64) ([]byte, error) {
	f, _, err := openRootRegularFile(root, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readBounded(f, name, limit)
}

func readRootTailFile(root *os.Root, name string, maxBytes int64) string {
	f, fi, err := openRootRegularFile(root, name)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	if fi.Size() <= 0 {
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

func writeRootFileAtomic(root *os.Root, name string, b []byte, perm os.FileMode) error {
	if !validDirEntryName(name) {
		return errors.New("invalid attempt file name")
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp := ".tmp-" + hex.EncodeToString(nonce[:])
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}

func readAttemptIntIn(ioDir, dirName, fileName string) (int, error) {
	subRoot, closeRoot, err := openAttemptSubRoot(ioDir, dirName)
	if err != nil {
		return 0, err
	}
	defer closeRoot()
	b, err := readRootFileBounded(subRoot, fileName, maxAttemptIntBytes)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

func readAttemptOutcomeIn(ioDir, dirName string) (attemptOutcome, bool) {
	subRoot, closeRoot, err := openAttemptSubRoot(ioDir, dirName)
	if err != nil {
		return attemptOutcome{}, false
	}
	defer closeRoot()
	b, err := readRootFileBounded(subRoot, attemptExitFile, maxAttemptIntBytes)
	if err != nil {
		return attemptOutcome{}, false
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return attemptOutcome{}, false
	}
	return attemptOutcome{ExitCode: code, Output: readRootTailFile(subRoot, attemptLogFile, maxExecOutput)}, true
}

func attemptDirExistsNoFollow(ioDir, dirName string) bool {
	ioRoot, err := os.OpenRoot(ioDir)
	if err != nil {
		return false
	}
	defer func() { _ = ioRoot.Close() }()
	fi, err := ioRoot.Lstat(dirName)
	return err == nil && fi != nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir()
}

// removeAttemptToken removes LandTokenName inside ioDir/dirName only when dirName is a verified
// non-symlink directory inside ioDir. Never follows symlinks.
func removeAttemptToken(ioDir, dirName string) {
	subRoot, closeRoot, err := openAttemptSubRoot(ioDir, dirName)
	if err != nil {
		return
	}
	defer closeRoot()
	_ = subRoot.Remove(LandTokenName)
}

// removeAttemptDirSafe removes dirName inside ioDir without following symlinks. If dirName was
// replaced with a symlink, only the symlink itself is unlinked and its target is untouched.
func removeAttemptDirSafe(ioDir, dirName string, isLand bool) {
	if !validDirEntryName(dirName) {
		return
	}
	ioRoot, err := os.OpenRoot(ioDir)
	if err != nil {
		return
	}
	defer func() { _ = ioRoot.Close() }()
	fi, err := ioRoot.Lstat(dirName)
	if err != nil {
		return
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		_ = ioRoot.Remove(dirName)
		return
	}
	if isLand {
		if subRoot, _, err := openAttemptSubRootFrom(ioRoot, dirName); err == nil {
			_ = subRoot.Remove(LandTokenName)
			_ = subRoot.Close()
		}
	}
	_ = ioRoot.RemoveAll(dirName)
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

func (m *Manager) attemptAlive(ctx context.Context, container string, pid int, marker string) (aliveState, error) {
	if pid <= 1 {
		return attemptAliveNo, nil
	}
	res, err := m.cfg.Engine.Exec(ctx, container, m.cfg.User, WorkDir,
		[]string{"sh", "-c", attemptAliveScript, attemptArg0Alive, strconv.Itoa(pid), marker})
	if err != nil {
		return attemptAliveUnknown, err
	}
	if res.ExitCode != 0 {
		return attemptAliveUnknown, fmt.Errorf("liveness probe failed (exit %d): %s", res.ExitCode, lastLines(Redact(res.Output), 5))
	}
	switch strings.TrimSpace(res.Output) {
	case "alive":
		return attemptAliveYes, nil
	case "dead":
		return attemptAliveNo, nil
	default:
		return attemptAliveUnknown, fmt.Errorf("liveness probe returned unexpected output: %q", lastLines(Redact(res.Output), 5))
	}
}

func (m *Manager) signalAttempt(ctx context.Context, container string, pid int, marker, sig string) error {
	if pid <= 1 || (sig != "TERM" && sig != "KILL") {
		return nil
	}
	res, err := m.cfg.Engine.Exec(ctx, container, m.cfg.User, WorkDir,
		[]string{"sh", "-c", attemptSignalScript, attemptArg0Signal, strconv.Itoa(pid), marker, sig})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("signaling attempt failed (exit %d): %s", res.ExitCode, lastLines(Redact(res.Output), 5))
	}
	return nil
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("starting %s in the container failed (exit %d): %s", kind, res.ExitCode, lastLines(Redact(res.Output), 20))
	}
	return nil
}

// waitAttemptStarted waits briefly after launch for either the supervisor's pid or exit file to
// appear on disk before the per-kind lock is released.
func (m *Manager) waitAttemptStarted(ctx context.Context, ioDir, dirName string) error {
	deadline := time.Now().Add(attemptStartTimeout)
	poll := min(25*time.Millisecond, m.attemptPoll())
	for {
		if _, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
			return nil
		}
		if pid, err := readAttemptIntIn(ioDir, dirName, attemptPIDFile); err == nil && pid > 1 {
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
	if err := ctx.Err(); err != nil {
		return attemptStateUnknown, attemptMeta{}, attemptOutcome{}, err
	}
	meta, err := readAttemptMeta(attemptMetaPath(r, kind, cmdID))
	if err != nil || meta.Kind != kind || meta.CommandID != cmdID || meta.Container != r.st.Container || meta.Sha != sha {
		return attemptStateNone, attemptMeta{}, attemptOutcome{}, nil
	}
	ioDir := filepath.Join(r.dir, "io")
	dirName := attemptDirName(kind, cmdID)
	if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
		return attemptStateFinished, meta, outcome, nil
	}
	pid, perr := readAttemptIntIn(ioDir, dirName, attemptPIDFile)
	switch {
	case perr == nil && pid > 1:
		st, aerr := m.attemptAlive(ctx, r.st.Container, pid, attemptMarker(kind, cmdID))
		switch st {
		case attemptAliveYes:
			return attemptStateRunning, meta, attemptOutcome{}, nil
		case attemptAliveNo:
			if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
				return attemptStateFinished, meta, outcome, nil
			}
			return attemptStateDead, meta, attemptOutcome{}, nil
		case attemptAliveUnknown:
			if ctx.Err() != nil {
				return attemptStateUnknown, meta, attemptOutcome{}, ctx.Err()
			}
			if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
				return attemptStateFinished, meta, outcome, nil
			}
			if running, rerr := m.cfg.Engine.Running(ctx, r.st.Container); rerr == nil && !running {
				if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
					return attemptStateFinished, meta, outcome, nil
				}
				return attemptStateDead, meta, attemptOutcome{}, nil
			}
			return attemptStateUnknown, meta, attemptOutcome{}, aerr
		}
	case perr == nil:
		return attemptStateDead, meta, attemptOutcome{}, nil
	case errors.Is(perr, os.ErrNotExist):
		return attemptStateDead, meta, attemptOutcome{}, nil
	default:
		// Unreadable/tampered pid file (symlink, FIFO, directory, oversized): never assume dead.
		return attemptStateUnknown, meta, attemptOutcome{}, perr
	}
	return attemptStateDead, meta, attemptOutcome{}, nil
}

// waitAttempt waits until dirName/exit appears, ctx ends (leaving dirName intact on disk for rejoin),
// a newer command supersedes this attempt, or the container process is confirmed dead without
// writing its exit file. File polling runs on AttemptPoll (default 100ms) while container liveness
// probes run on the separate time-based AttemptLiveness cadence (default 10s). Transient liveness
// probe failures never mark a live attempt dead.
func (m *Manager) waitAttempt(ctx context.Context, r *run, meta attemptMeta, dirName string) (attemptOutcome, error) {
	poll := m.attemptPoll()
	liveness := m.attemptLiveness()
	nextProbe := m.now().Add(liveness)
	ioDir := filepath.Join(r.dir, "io")
	metaPath := attemptMetaPath(r, meta.Kind, meta.CommandID)
	marker := attemptMarker(meta.Kind, meta.CommandID)
	for {
		if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
			return outcome, nil
		}
		_, merr := os.Lstat(metaPath)
		if errors.Is(merr, os.ErrNotExist) || !attemptDirExistsNoFollow(ioDir, dirName) {
			if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
				return outcome, nil
			}
			return attemptOutcome{}, errAttemptSuperseded
		}
		if !m.now().Before(nextProbe) {
			pid, perr := readAttemptIntIn(ioDir, dirName, attemptPIDFile)
			if perr == nil && pid > 1 {
				st, _ := m.attemptAlive(ctx, r.st.Container, pid, marker)
				switch st {
				case attemptAliveNo:
					if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
						return outcome, nil
					}
					return attemptOutcome{}, errAttemptDied
				case attemptAliveUnknown:
					// Transient exec failure: only report death if Docker confirms container stopped.
					if ctx.Err() == nil {
						if running, rerr := m.cfg.Engine.Running(ctx, r.st.Container); rerr == nil && !running {
							if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
								return outcome, nil
							}
							return attemptOutcome{}, errAttemptDied
						}
					}
				case attemptAliveYes:
				}
			} else if errors.Is(perr, os.ErrNotExist) {
				if running, rerr := m.cfg.Engine.Running(ctx, r.st.Container); rerr == nil && !running {
					if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
						return outcome, nil
					}
					return attemptOutcome{}, errAttemptDied
				}
			}
			nextProbe = m.now().Add(liveness)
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

// terminateAttempt stops a prior attempt's process group cleanly and removes its state ONLY once
// death is confirmed. On probe/signal failures or if the process survives SIGKILL, it returns an
// error and keeps the prior attempt's record and I/O dir intact so nothing starts alongside it.
func (m *Manager) terminateAttempt(ctx context.Context, r *run, kind, cmdID, dirName string) error {
	ioDir := filepath.Join(r.dir, "io")
	isLand := kind == attemptKindLand
	clean := func() {
		removeAttemptDirSafe(ioDir, dirName, isLand)
		if ValidCommandID(cmdID) {
			_ = os.Remove(attemptMetaPath(r, kind, cmdID))
		}
	}
	if _, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
		clean()
		return nil
	}
	if !ValidCommandID(cmdID) {
		clean()
		return nil
	}
	pid, perr := readAttemptIntIn(ioDir, dirName, attemptPIDFile)
	switch {
	case errors.Is(perr, os.ErrNotExist):
		clean()
		return nil
	case perr != nil:
		// If a tracked attempt's pid file is tampered/unreadable while the container is running,
		// fail closed rather than launching a duplicate alongside an unknown process.
		if _, merr := readAttemptMeta(attemptMetaPath(r, kind, cmdID)); merr == nil {
			if running, rerr := m.cfg.Engine.Running(ctx, r.st.Container); rerr != nil || running {
				return fmt.Errorf("reading prior %s attempt %s pid: %w", kind, cmdID, perr)
			}
		}
		clean()
		return nil
	case pid <= 1:
		// Never signal PID <= 1; not a valid tracked process group.
		clean()
		return nil
	}

	marker := attemptMarker(kind, cmdID)
	confirmedDead := func() (aliveState, error) {
		if _, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
			return attemptAliveNo, nil
		}
		st, err := m.attemptAlive(ctx, r.st.Container, pid, marker)
		if st == attemptAliveUnknown && ctx.Err() == nil {
			if running, rerr := m.cfg.Engine.Running(ctx, r.st.Container); rerr == nil && !running {
				return attemptAliveNo, nil
			}
		}
		return st, err
	}

	st, aerr := confirmedDead()
	switch st {
	case attemptAliveNo:
		clean()
		return nil
	case attemptAliveUnknown:
		return fmt.Errorf("checking prior %s attempt %s: %w", kind, cmdID, aerr)
	case attemptAliveYes:
	}

	if err := m.signalAttempt(ctx, r.st.Container, pid, marker, "TERM"); err != nil {
		return fmt.Errorf("sending SIGTERM to prior %s attempt %s: %w", kind, cmdID, err)
	}
	poll := m.attemptPoll()
	graceEnd := time.Now().Add(m.attemptStopGrace())
	for time.Now().Before(graceEnd) {
		if st, _ := confirmedDead(); st == attemptAliveNo {
			clean()
			return nil
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	if st, _ := confirmedDead(); st == attemptAliveNo {
		clean()
		return nil
	}

	if err := m.signalAttempt(ctx, r.st.Container, pid, marker, "KILL"); err != nil {
		return fmt.Errorf("sending SIGKILL to prior %s attempt %s: %w", kind, cmdID, err)
	}
	killWait := min(5*time.Second, max(m.attemptStopGrace(), 500*time.Millisecond))
	killEnd := time.Now().Add(killWait)
	for time.Now().Before(killEnd) {
		if st, _ := confirmedDead(); st == attemptAliveNo {
			clean()
			return nil
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	if st, _ := confirmedDead(); st == attemptAliveNo {
		clean()
		return nil
	}
	return fmt.Errorf("prior %s attempt %s did not exit after SIGKILL", kind, cmdID)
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
		if err := m.terminateAttempt(ctx, r, kind, otherID, prefix+otherID); err != nil {
			return err
		}
	}
	return nil
}

func cleanupAttempt(r *run, kind, cmdID string) {
	removeAttemptDirSafe(filepath.Join(r.dir, "io"), attemptDirName(kind, cmdID), kind == attemptKindLand)
	_ = os.Remove(attemptMetaPath(r, kind, cmdID))
}

// runTrackedAttempt executes or rejoins an idempotent tracked attempt (gate or verify) for cmdID, argv
// with vars and the environment of the checks of sha, which only a new attempt starts services for.
// When ctx is canceled or liveness is unknown, out and its metadata are preserved on disk so a
// restarted host can rejoin; otherwise the returned cleanup func removes them after the caller
// reads the result file.
func (m *Manager) runTrackedAttempt(ctx context.Context, r *run, kind, cmdID, sha string, vars, argv []string) (attemptOutcome, string, func(), error) {
	ioDir := filepath.Join(r.dir, "io")
	dirName := attemptDirName(kind, cmdID)
	out := filepath.Join(ioDir, dirName)
	cleanup := func() { cleanupAttempt(r, kind, cmdID) }
	over := func(outcome attemptOutcome) (attemptOutcome, string, func(), error) {
		r.awaitChecksOver(ctx, dirName)
		return outcome, out, cleanup, nil
	}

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
	if err != nil || st == attemptStateUnknown {
		if err == nil {
			err = errors.New("could not determine container attempt state")
		}
		return attemptOutcome{}, "", nil, err
	}
	switch st {
	case attemptStateFinished:
		release()
		return over(outcome)
	case attemptStateRunning:
		release()
		outcome, err := m.waitAttempt(ctx, r, meta, dirName)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, errAttemptSuperseded) {
				cleanup()
			}
			return attemptOutcome{}, "", nil, err
		}
		return over(outcome)
	case attemptStateDead:
		cleanup()
	case attemptStateNone:
		// Launch a new attempt below.
	case attemptStateUnknown:
		return attemptOutcome{}, "", nil, errors.New("could not determine container attempt state")
	}

	if err := m.stopPriorAttempts(ctx, r, kind, cmdID); err != nil {
		return attemptOutcome{}, "", nil, err
	}
	env, hold, err := m.checkEnvironmentFor(ctx, r, sha)
	if err != nil {
		return attemptOutcome{}, "", nil, err
	}
	following := false
	defer func() {
		if !following {
			m.endChecks(ctx, r, hold)
		}
	}()
	ioRoot, subRoot, dirInfo, err := prepareAttemptDir(ioDir, dirName)
	if err != nil {
		return attemptOutcome{}, "", nil, err
	}
	_ = subRoot.Close()
	if err := verifyAttemptDirUnchanged(ioRoot, dirName, dirInfo); err != nil {
		_ = ioRoot.Close()
		removeAttemptDirSafe(ioDir, dirName, false)
		return attemptOutcome{}, "", nil, err
	}
	_ = ioRoot.Close()

	meta = attemptMeta{Kind: kind, CommandID: cmdID, Container: r.st.Container, Sha: sha, StartedAt: m.now().UTC(), Services: hold != nil}
	if err := writeAttemptMeta(attemptMetaPath(r, kind, cmdID), meta); err != nil {
		removeAttemptDirSafe(ioDir, dirName, false)
		return attemptOutcome{}, "", nil, err
	}
	following = true
	m.followChecks(r, hold, meta)
	if err := m.launchAttempt(ctx, r, kind, cmdID, withVars(argv, slices.Concat(vars, env))); err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			cleanup()
		}
		return attemptOutcome{}, "", nil, err
	}
	if err := m.waitAttemptStarted(ctx, ioDir, dirName); err != nil {
		if ctx.Err() == nil {
			cleanup()
		}
		return attemptOutcome{}, "", nil, err
	}
	release()

	outcome, err = m.waitAttempt(ctx, r, meta, dirName)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, errAttemptSuperseded) {
			cleanup()
		}
		return attemptOutcome{}, "", nil, err
	}
	return over(outcome)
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
// while preserving active in-container attempts, attempts whose liveness probe failed/was unknown,
// and recently finished results awaiting redelivery. Uses root-confined non-following opens/Lstat
// so container-controlled symlinks or FIFOs can never escape io/ or hang Resume.
func (m *Manager) pruneRunAttempts(ctx context.Context, r *run, containerRunning bool) {
	now := m.now().UTC()
	ttl := m.attemptOrphanTTL()
	ioDir := filepath.Join(r.dir, "io")
	attDir := filepath.Join(r.dir, attemptsDirName)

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

	ioRoot, ioRootErr := os.OpenRoot(ioDir)
	if ioRootErr == nil {
		defer func() { _ = ioRoot.Close() }()
	}

	for k := range keys {
		dirName := k.kind + "-" + k.suffix
		metaPath := filepath.Join(attDir, dirName+".json")
		isLand := k.kind == attemptKindLand

		// If the io/ entry itself is a symlink (container tamper), unlink only the symlink.
		if ioRootErr == nil {
			if lfi, lerr := ioRoot.Lstat(dirName); lerr == nil && (lfi.Mode()&os.ModeSymlink != 0 || !lfi.IsDir()) {
				_ = ioRoot.Remove(dirName)
				_ = os.Remove(metaPath)
				continue
			}
		}

		meta, merr := readAttemptMeta(metaPath)
		wrongContainer := merr != nil || meta.Kind != k.kind || meta.CommandID != k.suffix || meta.Container != r.st.Container
		if wrongContainer {
			removeAttemptDirSafe(ioDir, dirName, isLand)
			_ = os.Remove(metaPath)
			continue
		}

		var subRoot *os.Root
		if ioRootErr == nil {
			sr, _, serr := openAttemptSubRootFrom(ioRoot, dirName)
			if serr == nil {
				subRoot = sr
			}
		}
		hasRegularExit := func() (os.FileInfo, bool) {
			if subRoot == nil {
				return nil, false
			}
			fi, err := subRoot.Lstat(attemptExitFile)
			if err != nil || !fi.Mode().IsRegular() {
				return nil, false
			}
			return fi, true
		}

		if fi, ok := hasRegularExit(); ok {
			if isLand {
				_ = subRoot.Remove(LandTokenName)
			}
			_ = subRoot.Close()
			if now.Sub(fi.ModTime()) > ttl {
				removeAttemptDirSafe(ioDir, dirName, isLand)
				_ = os.Remove(metaPath)
			}
			continue
		}

		if containerRunning {
			pid, perr := readAttemptIntIn(ioDir, dirName, attemptPIDFile)
			if perr == nil && pid > 1 {
				st, _ := m.attemptAlive(ctx, r.st.Container, pid, attemptMarker(k.kind, k.suffix))
				if st != attemptAliveNo {
					// Live OR unknown liveness: never delete state or land token.
					if subRoot != nil {
						_ = subRoot.Close()
					}
					continue
				}
				if _, ok := hasRegularExit(); ok {
					if isLand && subRoot != nil {
						_ = subRoot.Remove(LandTokenName)
					}
					if subRoot != nil {
						_ = subRoot.Close()
					}
					continue
				}
			} else if perr != nil && !errors.Is(perr, os.ErrNotExist) {
				// Non-regular/tampered pid file (e.g. FIFO/symlink): never block and never delete blindly.
				if subRoot != nil {
					_ = subRoot.Close()
				}
				continue
			}
		}

		if subRoot != nil {
			_ = subRoot.Close()
		}
		removeAttemptDirSafe(ioDir, dirName, isLand)
		_ = os.Remove(metaPath)
	}
}

// scrubLandTokens removes LandTokenName inside each verified non-symlink land-* directory under
// dir/io without following symlinks.
func scrubLandTokens(dir string) {
	ioDir := filepath.Join(dir, "io")
	entries, err := os.ReadDir(ioDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), attemptKindLand+"-") {
			removeAttemptToken(ioDir, e.Name())
		}
	}
}
