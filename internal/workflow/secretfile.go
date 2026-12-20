package workflow

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/zachlatta/intelligence/internal/runner"
)

// SecretCLIOptions adjusts SecretCLIWith; the zero value is what `intelligence secret` runs with.
type SecretCLIOptions struct {
	// RAMBacked reports whether dir is on a RAM-backed filesystem (tmpfs or ramfs), as a run
	// container's secret directory must be. Default: statfs on Linux; elsewhere it cannot say.
	RAMBacked func(dir string) (bool, error)
}

func (o SecretCLIOptions) ramBacked(dir string) (bool, error) {
	if o.RAMBacked != nil {
		return o.RAMBacked(dir)
	}
	return isRAMBacked(dir)
}

// inRunContainer reports whether the CLI runs in a V2 run container: it has an agent socket.
func inRunContainer(getenv func(string) string) bool { return agentSock(getenv) != "" }

// configuredSecretDir is the run container's secret directory as its environment names it
// (runner.EnvSecretDir, default runner.SecretDir), unchecked.
func configuredSecretDir(getenv func(string) string) string {
	if d := strings.TrimSpace(getenv(runner.EnvSecretDir)); d != "" {
		return d
	}
	return runner.SecretDir
}

// privateSecretDir is the run container's secret directory, made 0700 when it is missing, and
// checked: an absolute path, not in a git checkout (a checkpoint copies its untracked files), HOME,
// the work volume (both outlive the container) or the io directory (the host shares it), a real
// directory (not a symlink) of this user's, 0700, and in memory (a tmpfs, gone with the
// container). It returns its real path. Nothing is fetched until it passes.
func privateSecretDir(getenv func(string) string, opts SecretCLIOptions) (string, error) {
	dir := configuredSecretDir(getenv)
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("the run's secret directory %q (%s) must be an absolute path", dir, runner.EnvSecretDir)
	}
	dir = filepath.Clean(dir)
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return "", fmt.Errorf("the run's secret directory %s: its parent is missing or unreadable: %w", dir, err)
	}
	real := filepath.Join(parent, filepath.Base(dir))
	if err := unsafeSecretPlace(getenv, real); err != nil {
		return "", fmt.Errorf("refusing the secret directory %s: %w", dir, err)
	}
	fi, err := os.Lstat(real)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(real, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("making the run's secret directory %s: %w", dir, err)
		}
		fi, err = os.Lstat(real)
	}
	if err != nil {
		return "", err
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return "", fmt.Errorf("refusing the secret directory %s: it is a symlink", dir)
	case !fi.IsDir():
		return "", fmt.Errorf("refusing the secret directory %s: it is not a directory", dir)
	case fi.Mode().Perm() != 0o700:
		return "", fmt.Errorf("refusing the secret directory %s: it must be 0700 (this user's alone), not %#o", dir, fi.Mode().Perm())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return "", fmt.Errorf("refusing the secret directory %s: it is not this user's", dir)
	}
	if ram, err := opts.ramBacked(real); err != nil || !ram {
		why := "it is on a disk"
		if err != nil {
			why = err.Error()
		}
		return "", fmt.Errorf("refusing the secret directory %s: it must be in memory (a tmpfs), so a file there ends with the container (%s)", dir, why)
	}
	return real, nil
}

// unsafeSecretPlace says why p (a real path) is no place for a secret file in a run container, or
// nil: in a git checkout, HOME, the io directory or the work volume, or holding one of them.
func unsafeSecretPlace(getenv func(string) string, p string) error {
	for d := p; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return fmt.Errorf("it is in the git checkout %s, whose untracked files a checkpoint copies", d)
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	sockDir := ""
	if s := agentSock(getenv); s != "" {
		sockDir = filepath.Dir(s)
	}
	for _, place := range []struct{ root, what string }{
		{getenv("HOME"), "HOME (%s), which outlives the container"},
		{or(getenv(runner.EnvIO), runner.IODir), "the io directory (%s), which the host shares"},
		{sockDir, "the io directory (%s), which the host shares"},
		{or(getenv(runner.EnvWork), runner.WorkDir), "the run's work volume (%s), which outlives the container"},
	} {
		if strings.TrimSpace(place.root) == "" || !filepath.IsAbs(place.root) {
			continue
		}
		root := filepath.Clean(place.root)
		if r, err := filepath.EvalSymlinks(root); err == nil {
			root = r
		}
		if within(p, root) || within(root, p) {
			return fmt.Errorf("it is in or holds "+place.what, root)
		}
	}
	return nil
}

func or(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// within reports whether p is root or under it.
func within(p, root string) bool {
	return p == root || root == "/" || strings.HasPrefix(p, root+string(filepath.Separator))
}

// secretFileTarget is where `get --to-file` writes. On a host (V1) it is the path as given. In a run
// container it must be a file name, or a path directly in the run's secret directory, which is
// checked (privateSecretDir); anything else is refused, all before the secret is fetched.
func secretFileTarget(getenv func(string) string, opts SecretCLIOptions, toFile string) (string, error) {
	if !inRunContainer(getenv) {
		return toFile, nil
	}
	dir := filepath.Clean(configuredSecretDir(getenv))
	name := toFile
	if strings.ContainsRune(toFile, '/') {
		c := filepath.Clean(toFile)
		if !filepath.IsAbs(c) || filepath.Dir(c) != dir {
			name = ""
		} else {
			name = filepath.Base(c)
		}
	}
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("refusing --to-file %q: in a run container a secret file goes only in the run's private directory %s "+
			"(in memory, outside the checkout, HOME and the io directory, and gone with the container): use --to-file <file name>", toFile, dir)
	}
	real, err := privateSecretDir(getenv, opts)
	if err != nil {
		return "", err
	}
	return filepath.Join(real, name), nil
}

// writeSecretFile replaces path with a new 0600 file holding v: written to a temporary file beside
// it and renamed over it, so an existing file is never written through (a hard link elsewhere keeps
// its content) and a failure leaves the old file and no partial one. A symlink or anything else
// but a regular file at path is refused.
func writeSecretFile(path, v string) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".intelligence-secret-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if err = f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = io.WriteString(f, v); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if fi, lerr := os.Lstat(path); lerr == nil && !fi.Mode().IsRegular() {
		return notRegular(path)
	}
	return os.Rename(tmp, path)
}

func notRegular(path string) error {
	return fmt.Errorf("%s is not a regular file; not writing a secret to it", path)
}
