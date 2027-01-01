package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Check only an already stopped tree. A guest controls its Git config and
// files. Never run its Git on the host, mount a credential, or copy output
// to the audit trail. Missing refs and non-repository files are unknown.
func inspectBoxWork(ctx context.Context, d Docker, dir, image string) string {
	const unknown = "unknown work"
	if !imageRE.MatchString(image) {
		return unknown
	}
	bin := d.Command
	if bin == "" {
		bin = "docker"
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--memory=512m", "--pids-limit=64", "--cpus=1", "--mount", "type=bind,source="+dir+",target=/work,readonly",
		"--entrypoint=/bin/sh", image, "-c", boxCheckScript)
	b, err := outputEnd(cmd)
	if err != nil {
		return unknown
	}
	var flags []string
	for _, flag := range []string{"unpushed", "dirty", "untracked", "ignored", "unknown"} {
		if slices.Contains(strings.Fields(b), flag) {
			flags = append(flags, flag)
		}
	}
	if len(flags) == 0 {
		return unknown
	}
	return strings.Join(flags, ", ") + " work"
}

const boxCheckScript = `
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0 GIT_OPTIONAL_LOCKS=0
check_git() {
 git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.untrackedCache=false -c protocol.allow=never "$@"
}
for tree in /work/* /work/.[!.]* /work/..?*; do
 [ -e "$tree" ] || continue
 if [ ! -d "$tree/.git" ]; then echo unknown; continue; fi
 (
 cd "$tree" || exit 1
 check_git status --porcelain --ignored --untracked-files=all --ignore-submodules=none | while IFS= read -r item; do
 case "$item" in
 '?? '*) echo untracked ;;
 '!! '*) echo ignored ;;
 *) echo dirty ;;
 esac
 done
 if check_git rev-list -1 HEAD --branches --tags --reflog --not --remotes | grep -q .; then echo unpushed; fi
 ) || echo unknown
done
echo unknown
`
