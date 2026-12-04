package devboxsecrets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// SandboxesDir is the entry, under a Dir, that holds each sandbox's login mirror
// (HOST_SANDBOX_AGENT_SOCK): copies of only the logins that sandbox's agents run on, in RAM like
// the leases. A sandbox mounts its mirror read-only at the Dir's own path, so the env a login's
// agent gets (LoginDir and the rest) holds inside it. Apply leaves the mirrors alone; wiping every
// lease empties them but keeps each mirror's directory, which a running container has mounted.
const SandboxesDir = "sandboxes"

var mirrorIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// MirrorDir makes (if missing) and returns sandbox id's login mirror.
func (d Dir) MirrorDir(id string) (string, error) {
	if !mirrorIDRe.MatchString(id) {
		return "", fmt.Errorf("invalid sandbox id %q", id)
	}
	if err := d.check(); err != nil {
		return "", err
	}
	root := filepath.Join(d.Path, SandboxesDir)
	if err := mkdirPrivate(root); err != nil {
		return "", err
	}
	m := filepath.Join(root, id)
	if err := mkdirPrivate(m); err != nil {
		return "", err
	}
	return m, nil
}

// checkMirror refuses a path that is not a mirror directory of d.
func (d Dir) checkMirror(mirror string) error {
	if filepath.Dir(filepath.Clean(mirror)) != filepath.Join(d.Path, SandboxesDir) || !mirrorIDRe.MatchString(filepath.Base(mirror)) {
		return fmt.Errorf("%s is not a sandbox login mirror of %s", mirror, d.Path)
	}
	st, err := os.Lstat(mirror)
	if err != nil {
		return err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return fmt.Errorf("%s is not a directory", mirror)
	}
	return nil
}

// MirrorLogin copies login directory rel ("<provider dir>/<login>", as LoginDir has it) into
// mirror, or refreshes the copy. A login with no lease here is refused.
func (d Dir) MirrorLogin(mirror, rel string) error {
	if err := d.checkMirror(mirror); err != nil {
		return err
	}
	pdir, name, ok := strings.Cut(rel, "/")
	if !ok || !isProviderDir(pdir) || name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || name[0] == '.' {
		return fmt.Errorf("%q is not a login directory", rel)
	}
	src := filepath.Join(d.Path, pdir, name)
	st, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("login %s: %w", rel, ErrNotLeased)
	}
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is not a directory", src)
	}
	if err := mkdirPrivate(filepath.Join(mirror, pdir)); err != nil {
		return err
	}
	return copyTree(src, filepath.Join(mirror, pdir, name))
}

// SyncMirror refreshes every login in mirror from the leases, and wipes those no longer leased.
func (d Dir) SyncMirror(mirror string) error {
	if err := d.checkMirror(mirror); err != nil {
		return err
	}
	pdirs, err := os.ReadDir(mirror)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range pdirs {
		ppath := filepath.Join(mirror, p.Name())
		if !p.IsDir() || !isProviderDir(p.Name()) {
			errs = append(errs, wipeTree(ppath))
			continue
		}
		logins, err := os.ReadDir(ppath)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, l := range logins {
			err := d.MirrorLogin(mirror, p.Name()+"/"+l.Name())
			if errors.Is(err, ErrNotLeased) {
				err = wipeTree(filepath.Join(ppath, l.Name()))
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// RemoveMirror wipes mirror and removes it (its sandbox is gone).
func (d Dir) RemoveMirror(mirror string) error {
	if err := d.checkMirror(mirror); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return wipeTree(mirror)
}

// copyTree makes dst hold exactly src: directories, regular files (written atomically) and
// symlinks (as links, never followed); anything dst has that src lacks is wiped.
func copyTree(src, dst string) error {
	if err := mkdirPrivate(dst); err != nil {
		return err
	}
	es, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, e := range es {
		n := e.Name()
		if strings.HasPrefix(n, ".") && strings.HasSuffix(n, ".tmp") {
			continue // a put in progress
		}
		keep[n] = true
		s, t := filepath.Join(src, n), filepath.Join(dst, n)
		st, err := os.Lstat(s)
		if err != nil {
			return err
		}
		cur, curErr := os.Lstat(t)
		switch {
		case st.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(s)
			if err != nil {
				return err
			}
			if curErr == nil {
				if old, err := os.Readlink(t); err == nil && old == target {
					continue
				}
				if err := wipeTree(t); err != nil {
					return err
				}
			}
			if err := os.Symlink(target, t); err != nil {
				return err
			}
		case st.IsDir():
			if curErr == nil && (!cur.IsDir() || cur.Mode()&os.ModeSymlink != 0) {
				if err := wipeTree(t); err != nil {
					return err
				}
			}
			if err := copyTree(s, t); err != nil {
				return err
			}
		case st.Mode().IsRegular():
			b, err := os.ReadFile(s)
			if err != nil {
				return err
			}
			if curErr == nil && cur.IsDir() {
				if err := wipeTree(t); err != nil {
					return err
				}
			}
			_, err = (Dir{Path: dst}).put(n, b)
			clear(b)
			if err != nil {
				return err
			}
		}
	}
	old, err := os.ReadDir(dst)
	if err != nil {
		return err
	}
	for _, e := range old {
		if !keep[e.Name()] {
			if err := wipeTree(filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// wipeMirrors empties every mirror under the Dir and keeps their directories.
func (d Dir) wipeMirrors() error {
	root := filepath.Join(d.Path, SandboxesDir)
	ms, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var errs []error
	for _, m := range ms {
		p := filepath.Join(root, m.Name())
		if !m.IsDir() {
			errs = append(errs, wipeTree(p))
			continue
		}
		es, err := os.ReadDir(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range es {
			errs = append(errs, wipeTree(filepath.Join(p, e.Name())))
		}
	}
	return errors.Join(errs...)
}
