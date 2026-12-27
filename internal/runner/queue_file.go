package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// QueueFile turns the merge queue on for a repository (README, Merge queue) and lists the paths whose
// changes go alone in a train. It is read at the base branch's commit, so a run cannot change the rule
// it is planned under. It is a file of its own, not lines of GatesFile or LandListFile, because clients
// from before the queue refuse those with a word they do not know.
const QueueFile = ".intelligence/queue.txt"

// Queue modes, from the lowest. The mode in effect is the lower of the file's and the account's setting.
const (
	QueueOff    = "off"
	QueueShadow = "shadow" // plan trains and show them; push nothing
	QueueLand   = "land"   // no server lands trains yet: it plans as shadow does
)

// LowerQueueMode is the lower of two modes; anything it does not know is off.
func LowerQueueMode(a, b string) string {
	order := []string{QueueOff, QueueShadow, QueueLand}
	return order[max(0, min(slices.Index(order, a), slices.Index(order, b)))]
}

// SoloPath is a path whose changes go alone in a train, and why.
type SoloPath struct{ Path, Why string }

type QueueConfig struct {
	Mode string
	Solo []SoloPath
}

// ParseQueueFile reads a QueueFile: `mode off|shadow|land` and `solo <path> # <reason>` lines. A path
// ending in / is a folder and all in it; * matches within one name.
func ParseQueueFile(src []byte) (QueueConfig, error) {
	c := QueueConfig{Mode: QueueOff}
	if len(src) > maxQueueConfig {
		return c, errors.New("configuration exceeds byte limit")
	}
	for i, line := range strings.Split(string(src), "\n") {
		said, why, _ := strings.Cut(line, "#")
		f := strings.Fields(said)
		if len(f) == 0 {
			continue
		}
		bad := func(why string) (QueueConfig, error) {
			return QueueConfig{Mode: QueueOff}, fmt.Errorf("%s line %d: %s", QueueFile, i+1, why)
		}
		if len(f) != 2 {
			return bad("want mode or solo, then one word")
		}
		switch f[0] {
		case "mode":
			if f[1] != QueueOff && f[1] != QueueShadow && f[1] != QueueLand {
				return bad(fmt.Sprintf("%q is not a mode: want off, shadow or land", f[1]))
			}
			c.Mode = f[1]
		case "solo":
			if !validRepoPattern(f[1]) {
				return bad(fmt.Sprintf("%q is not a path in the repository", f[1]))
			}
			if why = strings.TrimSpace(why); why == "" {
				return bad("a solo path needs its reason: solo <path> # <reason>")
			}
			c.Solo = append(c.Solo, SoloPath{Path: f[1], Why: why})
		default:
			return bad(fmt.Sprintf("%q: want mode or solo", f[0]))
		}
	}
	return c, nil
}

// soloWhy says why a change of paths goes alone, "" when it does not.
func (c QueueConfig) soloWhy(paths []string) string {
	for _, s := range c.Solo {
		for _, p := range paths {
			if (LandListEntry{Path: s.Path}).matches(p) {
				return s.Why + " (" + s.Path + ")"
			}
		}
	}
	return ""
}

// errNoQueueFile: the commit has no queue file.
var errNoQueueFile = errors.New("no " + QueueFile)

// queueConfigAt is the repository's queue file at commit base; with none, the queue is off and the error
// errNoQueueFile.
func queueConfigAt(ctx context.Context, env []string, repo, base string) (QueueConfig, error) {
	if _, err := git(ctx, env, repo, "cat-file", "-e", base+":"+QueueFile); err != nil {
		return QueueConfig{Mode: QueueOff}, errNoQueueFile
	}
	src, err := configBlob(ctx, env, repo, base+":"+QueueFile)
	if err != nil {
		return QueueConfig{Mode: QueueOff}, err
	}
	return ParseQueueFile(src)
}

const maxQueueConfig = 64 << 10

func configBlob(ctx context.Context, env []string, repo, object string) ([]byte, error) {
	src, err := boundedBlob(ctx, env, repo, object, maxQueueConfig, errors.New("configuration exceeds byte limit"))
	if err != nil {
		return nil, err
	}
	return []byte(src), nil
}

// WorktreeQueueMode is the queue file's mode on origin's default branch, as dir's checkout last fetched it.
func WorktreeQueueMode(ctx context.Context, env []string, dir string) string {
	c, err := queueConfigAt(ctx, env, dir, "refs/remotes/origin/"+originBranch(ctx, env, dir))
	if err != nil {
		return QueueOff
	}
	return c.Mode
}
