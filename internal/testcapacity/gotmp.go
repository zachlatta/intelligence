package testcapacity

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// limitedEnv is what scripts/test-cpus printed: set only on a machine with many CPUs and little
// memory. scripts/with-test-capacity sets it, and the command below does not see it.
const limitedEnv = "INTELLIGENCE_TEST_CPUS"

const (
	goTempPrefix = "intelligence-gotmp-"
	// goTempAge is far longer than any suite may run, so an older directory is in no use.
	goTempAge = 24 * time.Hour
)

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
			cache = filepath.Join(home, ".cache")
		}
	}
	if cache == "" {
		return []string{"/var/tmp"}
	}
	return []string{cache, "/var/tmp"}
}

// goTempDir makes a GOTMPDIR in the first of dirs that is on disk. It returns "" when none is
// needed: the caller has one (set), or Go's default, tmp, is on disk itself. A suite's builds write
// gigabytes there, which in memory are lost to everything else on the machine.
func goTempDir(set, tmp string, dirs []string, inMemory func(string) bool) (string, error) {
	if set != "" || !inMemory(tmp) {
		return "", nil
	}
	err := fmt.Errorf("%s is in memory too", strings.Join(dirs, ", "))
	for _, dir := range dirs {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			err = mkErr
			continue
		}
		if inMemory(dir) {
			continue
		}
		removeOldGoTemps(dir, time.Now())
		made, mkErr := os.MkdirTemp(dir, goTempPrefix)
		if mkErr == nil {
			return made, nil
		}
		err = mkErr
	}
	return "", err
}

// removeOldGoTemps removes from dir what commands that were killed (SIGKILL) left there more than
// goTempAge ago. What it cannot remove, another user's for one, stays.
func removeOldGoTemps(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), goTempPrefix) {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > goTempAge {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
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
