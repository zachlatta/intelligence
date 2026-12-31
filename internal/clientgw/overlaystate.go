package clientgw

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// stateDirs are the directories in agy's app data directory where T3 Code reads what a swarm is
// doing. It reads them in its own profile and follows no link there, so they are real in the
// profile and the overlay links to them. worktrees is not one: Git worktrees hold its absolute path.
var stateDirs = []string{"brain", "conversations"}

// stateLockWait is how long a start waits for another that works on the same directories.
const stateLockWait = 3 * time.Second

// stateDir is one of stateDirs on both sides.
type stateDir struct {
	over, prof string
	// linked: the overlay's side is the link to prof already.
	linked bool
	// leftover: prof is a link that names itself, from a move that was killed (moveState).
	leftover bool
	do       stateStep
}

type stateStep int

const (
	stateKeep stateStep = iota // nothing to do: linkExcept makes the link if it is missing
	stateMake                  // on neither side: make it in the profile
	stateMove                  // a real directory in the overlay only: move it to the profile
)

// shareState puts stateDirs in src, the profile's app data directory, with links to them in app,
// the overlay's. It makes missing ones, and moves ones agy made in the overlay unless an agy uses
// the overlay or the profile. It never merges or overwrites: if either directory is anything else,
// neither is touched. Whatever it leaves alone is a note, since agy can start without it.
func (o *Overlay) shareState(app, src string) {
	if err := o.tryShareState(app, src); err != nil {
		o.Notes = append(o.Notes, fmt.Sprintf("T3 Code may not see what agy's swarms do: %v", err))
	}
}

func (o *Overlay) tryShareState(app, src string) error {
	// the overlay's lock is for starts of one overlay, the profile's for overlays of one profile
	for _, dir := range []string{app, src} {
		unlock, err := lockDir(dir)
		if err != nil {
			return err
		}
		defer unlock()
	}
	var dirs []stateDir
	var errs []error
	for _, n := range stateDirs {
		d, err := readStateDir(filepath.Join(app, n), filepath.Join(src, n))
		dirs, errs = append(dirs, d), append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	var inUse error
	if slices.ContainsFunc(dirs, func(d stateDir) bool { return d.do == stateMove }) {
		inUse = agyUsing(o.Path, o.Source)
	}
	for _, d := range dirs {
		switch {
		case d.do == stateMake:
			errs = append(errs, makeState(d))
		case d.do == stateMove && inUse == nil:
			errs = append(errs, moveState(d))
		}
	}
	if inUse != nil {
		errs = append(errs, fmt.Errorf("%s stays in the overlay until a later start: %w", app, inUse))
	}
	return errors.Join(errs...)
}

// lockDir makes dir (0700) if it is missing and takes its lock, which ends with the process at the
// latest. A dir that is a link or a file is refused.
func lockDir(dir string) (unlock func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if st, err := os.Lstat(dir); err != nil {
		return nil, err
	} else if !st.IsDir() {
		return nil, fmt.Errorf("%s is a link, not a directory", dir)
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(stateLockWait); ; time.Sleep(10 * time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return func() { _ = f.Close() }, nil
		case !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR):
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", dir, err)
		case time.Now().After(deadline):
			_ = f.Close()
			return nil, fmt.Errorf("another start holds the lock on %s", dir)
		}
	}
}

// readStateDir is what to do about one directory; an error for a state shareState leaves alone.
func readStateDir(over, prof string) (stateDir, error) {
	d := stateDir{over: over, prof: prof}
	inProf, err := lstatMode(prof)
	if err != nil {
		return d, err
	}
	if inProf.link {
		if target, err := os.Readlink(prof); err == nil && target == prof {
			d.leftover, inProf = true, side{}
		}
	}
	inOver, err := lstatMode(over)
	if err != nil {
		return d, err
	}
	switch {
	case inProf.exists && !inProf.dir:
		return d, fmt.Errorf("%s is not a real directory", prof)
	case inOver.link:
		if !linksTo(over, prof) {
			return d, fmt.Errorf("%s is a link, but not to %s", over, prof)
		}
		d.linked = true
	case inOver.exists && !inOver.dir:
		return d, fmt.Errorf("%s is not a directory", over)
	case inOver.dir && inProf.dir:
		return d, fmt.Errorf("both %s and %s are real directories: compare them by hand", over, prof)
	case inOver.dir:
		d.do = stateMove
		return d, nil
	}
	if !inProf.exists {
		d.do = stateMake
	}
	return d, nil
}

// side is what is at one path, the path itself and not where a link goes.
type side struct{ exists, dir, link bool }

func lstatMode(path string) (side, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return side{}, nil
	}
	if err != nil {
		return side{}, err
	}
	return side{exists: true, dir: st.IsDir(), link: st.Mode()&fs.ModeSymlink != 0}, nil
}

// linksTo says whether the link at path goes to dir, which may be missing.
func linksTo(path, dir string) bool {
	if sameFile(path, dir) {
		return true
	}
	target, err := os.Readlink(path)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(realPath(filepath.Dir(path)), target)
	}
	inParent := func(p string) string { return filepath.Join(realPath(filepath.Dir(p)), filepath.Base(p)) }
	return inParent(target) == inParent(dir)
}

// makeState makes d in the profile and links it from the overlay. If an agy that already runs makes
// its own in the overlay just then, the profile's goes again, for a later start to move that one.
func makeState(d stateDir) error {
	if d.leftover {
		if err := os.Remove(d.prof); err != nil {
			return err
		}
	}
	if err := os.Mkdir(d.prof, 0o700); err != nil || d.linked {
		return err
	}
	if err := os.Symlink(d.prof, d.over); err != nil {
		return errors.Join(err, os.Remove(d.prof)) // removes an empty directory only
	}
	return nil
}

// moveState moves d from the overlay to the profile and leaves a link in its place. The link is
// made in the profile first, where it names itself, and then changes places with the directory in
// one step: no moment has the directory missing for an agy, and a start killed before that step
// leaves a link the next one knows (stateDir.leftover).
func moveState(d stateDir) error {
	if !d.leftover {
		if err := os.Symlink(d.prof, d.prof); err != nil {
			return err
		}
	}
	if err := exchange(d.over, d.prof); err != nil {
		return errors.Join(fmt.Errorf("%s cannot change places with %s in one step, so it stays (move it by hand while no agy runs): %w", d.over, d.prof, err),
			os.Remove(d.prof))
	}
	// the overlay is closed to others, and the profile may not be
	st, err := os.Lstat(d.prof)
	if err != nil {
		return err
	}
	if perm := st.Mode().Perm(); perm&0o077 != 0 {
		return os.Chmod(d.prof, perm&0o700)
	}
	return nil
}

// agyProc is what the kernel shows of a process, where it shows it.
type agyProc struct {
	pid int
	// comm is the kernel's name for it.
	comm string
	// args and env are empty where the kernel does not show them.
	args, env []string
	// cwd is its working directory and open its open files, "" and none where they are not known.
	cwd  string
	open []string
}

// isAgy says whether p is agy, by what it was started as or the kernel's name for it.
func (p agyProc) isAgy() bool {
	return providerOf(p.comm) == "antigravity" || len(p.args) > 0 && providerOf(filepath.Base(p.args[0])) == "antigravity"
}

// agyUsing is an error when an agy uses either Gemini directory (overlay, profile), or when that
// cannot be told. A start of the shim that is not agy yet does not count: it has opened nothing,
// and finds the directories by the same paths after a move.
func agyUsing(dirs ...string) error {
	procs, err := agyProcs()
	if err != nil {
		return fmt.Errorf("cannot tell whether an agy uses it: %w", err)
	}
	for _, p := range procs {
		if why := p.uses(dirs); why != "" {
			return fmt.Errorf("an agy uses it (pid %d: %s)", p.pid, why)
		}
	}
	return nil
}

// uses is how p uses one of dirs, "" for not at all. agy's Gemini directory is its --gemini-dir,
// else GEMINI_HOME, else ~/.gemini.
func (p agyProc) uses(dirs []string) string {
	gem, _, _ := flagValue(p.args, geminiDirFlags)
	how := "--gemini-dir"
	if gem == "" {
		gem, how = envValue(p.env, "GEMINI_HOME"), "GEMINI_HOME"
	}
	if home := envValue(p.env, "HOME"); gem == "" && home != "" {
		gem, how = filepath.Join(home, ".gemini"), "HOME"
	}
	if gem != "" && !filepath.IsAbs(gem) && p.cwd != "" {
		gem = filepath.Join(p.cwd, gem)
	}
	if !filepath.IsAbs(gem) {
		return "its directory is not known"
	}
	for _, d := range dirs {
		if sameFile(gem, d) || filepath.Clean(gem) == filepath.Clean(d) {
			return how
		}
		real := realPath(d) + string(filepath.Separator)
		for _, f := range append([]string{p.cwd}, p.open...) {
			if strings.HasPrefix(f+string(filepath.Separator), real) {
				return "it has " + f + " open"
			}
		}
	}
	return ""
}

func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// realPath is path with its links resolved, or path itself when it does not resolve.
func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}

// parseProcArgs2 is the arguments and environment in macOS's KERN_PROCARGS2: argc, the program's
// path, NULs up to the first argument, then each argument and variable ended by a NUL.
func parseProcArgs2(raw []byte) (args, env []string, ok bool) {
	if len(raw) < 4 {
		return nil, nil, false
	}
	argc := int(int32(binary.NativeEndian.Uint32(raw)))
	_, rest, found := strings.Cut(string(raw[4:]), "\x00")
	if !found || argc < 1 {
		return nil, nil, false
	}
	parts := strings.Split(strings.TrimLeft(rest, "\x00"), "\x00")
	if len(parts) <= argc {
		return nil, nil, false
	}
	for _, kv := range parts[argc:] {
		if kv == "" {
			break // the kernel's own strings follow the environment
		}
		env = append(env, kv)
	}
	return parts[:argc], env, true
}
