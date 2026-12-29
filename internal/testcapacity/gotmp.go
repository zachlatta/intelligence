package testcapacity

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// limitedEnv is what scripts/test-cpus printed: set only on a machine with many CPUs and little
// memory. scripts/with-test-capacity sets it, and the command below does not see it.
const limitedEnv = "INTELLIGENCE_TEST_CPUS"

const (
	goTempPrefix = "igt-"
	goTempMarker = ".intelligence-gotmp"
	// goTempAge is far longer than any suite may run, so an older directory is in no use.
	goTempAge = 24 * time.Hour
)

var preferredGoTempBase = "/var/tmp"

var goTempName = regexp.MustCompile("^" + goTempPrefix + "[A-Z2-7]{6}$")

// goSetting is a Go setting from the environment or, when it is not there, from go env -w.
func goSetting(ctx context.Context, getenv func(string) string, name string) string {
	if value := getenv(name); value != "" {
		return value
	}
	out, _ := exec.CommandContext(ctx, "go", "env", name).Output()
	return strings.TrimSpace(string(out))
}

// diskDirs are where Go's temporary files may go instead of the system's directory, best first.
func diskDirs(getenv func(string) string) []string {
	cache := getenv("XDG_CACHE_HOME")
	if !filepath.IsAbs(cache) {
		cache = ""
		if home := getenv("HOME"); filepath.IsAbs(home) {
			// Preserve any symlink/.. components for the filesystem to resolve.
			cache = strings.TrimRight(home, "/") + "/.cache"
		}
	}
	if cache == "" {
		return []string{preferredGoTempBase}
	}
	return []string{preferredGoTempBase, cache}
}

// goTempDir makes a GOTMPDIR on the first executable disk. It returns "" when none is
// needed: the caller has one (set), or Go's default, tmp, is on disk itself. A suite's builds write
// gigabytes there, which in memory are lost to everything else on the machine.
func goTempDir(set, tmp string, dirs []string, inMemory func(string) bool) (string, error) {
	if set != "" || !inMemory(tmp) {
		return "", nil
	}
	sweepGoTemps(dirs, time.Now(), os.Geteuid())
	err := fmt.Errorf("no executable disk directory in %s", strings.Join(dirs, ", "))
	for _, dir := range dirs {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			err = mkErr
			continue
		}
		// Join would collapse link/.. before following link. Keep ordinary
		// paths short, including symlinks to longer cache paths.
		if strings.Contains(dir+"/", "/../") {
			resolved, resolveErr := filepath.EvalSymlinks(dir)
			if resolveErr != nil {
				err = resolveErr
				continue
			}
			dir = resolved
		}
		if inMemory(dir) || noExec(dir) {
			continue
		}
		// t.TempDir uses GOTMPDIR too. Six base32 characters leave room for Unix
		// socket names even with a 17-byte cache path (28 bytes total).
		for range 10 {
			made := filepath.Join(dir, goTempPrefix+rand.Text()[:6])
			err = os.Mkdir(made, 0o700)
			if os.IsExist(err) {
				continue
			}
			if err != nil {
				break
			}
			if err = os.WriteFile(filepath.Join(made, goTempMarker), nil, 0o600); err != nil {
				_ = os.RemoveAll(made)
				break
			}
			return made, nil
		}
	}
	return "", err
}

// Sweep both locations even when the first works. Keep the shared directory
// open so alias detection and removal refer to the same directories throughout.
func sweepGoTemps(dirs []string, now time.Time, uid int) {
	var shared os.FileInfo
	for i, dir := range dirs {
		root, err := os.OpenRoot(dir)
		if err != nil {
			continue
		}
		defer func() { _ = root.Close() }()
		info, err := root.Stat(".")
		if err != nil {
			continue
		}
		if i == 0 {
			shared = info
		} else if shared != nil && os.SameFile(shared, info) {
			continue
		}
		removeOldGoTemps(root, now, uid, i > 0)
	}
}

// removeOldGoTemps removes from root what commands that were killed (SIGKILL) left there more than
// goTempAge ago. Only the cache can contain unmarked legacy directories.
func removeOldGoTemps(root *os.Root, now time.Time, uid int, cache bool) {
	f, err := root.Open(".")
	if err != nil {
		return
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return
	}
	for _, name := range names {
		legacy := cache && legacyGoTempName(name)
		if !legacy && !goTempName.MatchString(name) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || !ownedBy(info, uid) || now.Sub(info.ModTime()) <= goTempAge {
			continue
		}
		if !legacy {
			marker, err := root.Lstat(filepath.Join(name, goTempMarker))
			if err != nil || !marker.Mode().IsRegular() || !ownedBy(marker, uid) {
				continue
			}
		}
		_ = root.RemoveAll(name)
	}
}

// Older wrappers used os.MkdirTemp, which appends a decimal uint32.
func legacyGoTempName(name string) bool {
	suffix, ok := strings.CutPrefix(name, "intelligence-gotmp-")
	if !ok {
		return false
	}
	n, err := strconv.ParseUint(suffix, 10, 32)
	return err == nil && strconv.FormatUint(n, 10) == suffix
}

func ownedBy(info os.FileInfo, uid int) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == uid
}

// removeGoTemp removes what goTempDir made. After a stop, a compiler that outlived go may write there
// for a moment more, so it tries again.
func removeGoTemp(dir string, stderr io.Writer) {
	var err error
	for range 20 {
		if err = os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintf(stderr, "cannot remove Go's temporary files: %v\n", err)
}
