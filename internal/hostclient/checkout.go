package hostclient

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// checkoutOf is what git says dir is: CheckoutOwn, CheckoutInside or CheckoutWorktree, or "" when
// git did not answer. It goes by git's own top folder and git directories, never by a folder's name:
// a linked worktree is one whose git directory is not its repository's common one. It then asks the
// same of the folder above each checkout, so a clone made inside a run's worktree is known as part
// of that worktree.
func checkoutOf(ctx context.Context, home, dir string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	in, answered := gitCheckout(ctx, home, dir)
	if !answered || in.top == "" {
		return ""
	}
	is := CheckoutInside
	if in.isTop {
		is = CheckoutOwn
	}
	for in.top != "" {
		if in.linked {
			return CheckoutWorktree
		}
		above := filepath.Dir(in.top)
		if above == in.top {
			break
		}
		if in, answered = gitCheckout(ctx, home, above); !answered {
			return ""
		}
	}
	return is
}

type checkout struct {
	top    string // its top folder, "" in no checkout
	isTop  bool   // the folder asked about is that top
	linked bool   // a linked worktree, not the repository's main one
}

// gitCheckout is the checkout around dir (a path with no symlinks), and whether git answered.
func gitCheckout(ctx context.Context, home, dir string) (checkout, bool) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-prefix", "--show-toplevel", "--absolute-git-dir", "--git-common-dir")
	cmd.Env = append(cleanHomeEnv(os.Environ(), home), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return checkout{}, ctx.Err() == nil && strings.Contains(stderr.String(), "not a git repository")
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != 4 { // a path with a newline in it
		return checkout{}, false
	}
	prefix, top, gitDir, common := lines[0], lines[1], lines[2], lines[3]
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	own, err := os.Stat(gitDir)
	if err != nil {
		return checkout{}, false
	}
	shared, err := os.Stat(common)
	if err != nil {
		return checkout{}, false
	}
	return checkout{top: top, isTop: prefix == "", linked: !os.SameFile(own, shared)}, true
}
