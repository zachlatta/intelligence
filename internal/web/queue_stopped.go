package web

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// What /queue says of a release that stopped after it was sent and still holds its lease, and of one that
// the owner cleared (README, Releases). A reading that is missing, too old or of another commit says
// nothing, and shows as not known.

// queueStopColumns are what queueStop is read from, in its order, for a row of repo_merge_trains. The
// minute after the push's end is Engine.ResolveStuckTrain's.
const queueStopColumns = `coalesce((SELECT h.id::text FROM repo_land_leases h WHERE h.id = repo_merge_trains.release_lease AND h.released_at IS NULL AND release_phase = 'stopped'), ''),
			(SELECT min(q.finished_at) FROM repo_land_requests q WHERE q.train_id = repo_merge_trains.id AND q.status = 'failed' AND q.detail = repo_merge_trains.why),
			greatest(release_until, (SELECT c.expires_at FROM commands c WHERE c.id = repo_merge_trains.command_id)) + interval '1 minute',
			coalesce(release_samples, '{}'),
			coalesce((SELECT s.detail FROM repo_merge_train_steps s WHERE s.train_id = repo_merge_trains.id AND s.kind = 'cleared' ORDER BY s.id DESC LIMIT 1), '')`

type queueStop struct {
	Lease     string                  // that it still holds; "" when it is not stopped
	StoppedAt *time.Time              // nil: not recorded
	SendOver  *time.Time              // no push of it is taken after this; nil: nothing says
	Read      map[string]queueReading // by name, as in release_samples
	Cleared   string                  // who cleared it, what was seen and why; "" when nobody did
	now       time.Time
}

// Waits says that a release stopped after it was sent and is not cleared: nothing watches it any more.
func (q queueRepoView) Waits() bool {
	return slices.ContainsFunc(q.Releases, func(r queueReleaseView) bool { return r.Phase == "stopped" })
}

type queueReading struct {
	Head, Result string
	At           time.Time
}

// queueFact is one thing the owner needs to know before they clear a release, and when it was read.
type queueFact struct {
	Name, Says, Note string
	Jobs             []string
	At               time.Time
}

// reading is the answer to name since the release stopped, and whether it still says anything.
func (r queueReleaseView) reading(name string) (queueReading, bool) {
	s := r.Read[workflow.StoppedNow+name]
	return s, s.Head != "" && slices.Contains([]string{"pass", "fail", "waiting"}, s.Result) &&
		!s.At.After(r.now) && r.now.Sub(s.At) <= workflow.StoppedLookStands
}

// BranchTip is the branch's commit now, "" unless it is also known whether that has the release.
func (r queueReleaseView) BranchTip() string {
	at, known := r.reading("current")
	has, answered := r.reading("contains")
	if !known || !answered || at.Result != "pass" || has.Head != at.Head || has.Result == "waiting" {
		return ""
	}
	return at.Head
}

func (r queueReleaseView) Facts() []queueFact { return []queueFact{r.branch(), r.ci(), r.sending()} }

func (r queueReleaseView) branch() queueFact {
	at, known := r.reading("current")
	has, _ := r.reading("contains")
	f := queueFact{Name: "The branch", Says: "Not known.", At: at.At}
	switch {
	case !known || at.Result != "pass":
	case r.BranchTip() == "":
		f.Says = "It is at " + short(at.Head) + ". Whether it has the release is not known."
	case has.Result == "pass":
		f.Says = "It is at " + short(at.Head) + ", and has the release."
	default:
		f.Says = "It is at " + short(at.Head) + ", and does not have the release."
	}
	return f
}

func (r queueReleaseView) ci() queueFact {
	f := queueFact{Name: "CI on the release's commit", Says: "Not known.", Note: "GitHub's answer can be 90 seconds older."}
	jobs, notGreen := 0, false
	for _, key := range slices.Sorted(maps.Keys(r.Read)) {
		job, ok := strings.CutPrefix(key, workflow.StoppedNow+"ci:")
		if !ok {
			continue
		}
		jobs++
		s, known := r.reading("ci:" + job)
		if f.At.IsZero() || s.At.Before(f.At) {
			f.At = s.At
		}
		word := "not known"
		if known && s.Head == r.Tip {
			notGreen = notGreen || s.Result != "pass"
			word = map[string]string{"pass": "", "fail": "failed", "waiting": "has not passed: it still runs, was canceled or never ran"}[s.Result]
		}
		if word != "" {
			f.Jobs = append(f.Jobs, job+": "+word)
		}
	}
	switch {
	case jobs > 0 && len(f.Jobs) == 0:
		f.Says = "Every job it needs is green."
	case notGreen:
		f.Says = "Not green."
	case len(f.Jobs) < jobs:
		f.Says = "Not known for every job."
	}
	return f
}

func (r queueReleaseView) sending() queueFact {
	f := queueFact{Name: "Can anything still send it", At: r.now}
	switch {
	case r.SendOver == nil:
		f.Says = "Not known. Nothing says when its push was over."
	case r.now.Before(*r.SendOver):
		f.Says = "Yes, its push may still be under way."
	default:
		f.Says = "No. The time in which its push could be taken is over."
	}
	return f
}

// CannotClear says why the owner cannot clear it as things are, "" when they can. The server looks again
// at the press, whatever this says.
func (r queueReleaseView) CannotClear(q queueRepoView) string {
	needs := func(codes ...string) bool {
		return slices.ContainsFunc(q.Status.Needs, func(n workflow.ReleaseNeed) bool { return slices.Contains(codes, n.Code) })
	}
	switch {
	case !q.Stopped:
		return "Stop the queue first."
	case needs("server_setup"):
		return "This server is not set up for releases of this repository, so it does not read the branch and cannot clear this release. Restore the server's release settings first: Mode, below, says which are missing."
	case r.SendOver == nil || r.now.Before(*r.SendOver):
		return "It cannot be cleared while something may still send it. Reload this page in a few minutes."
	case r.BranchTip() == "" && needs("no_host", "proxy"):
		return "It cannot be cleared while the server does not know what the branch has, and no release host can read it now. Mode, below, says what is missing. Bring a release host back, and reload this page a few minutes later."
	case r.BranchTip() == "":
		return "It cannot be cleared while the server does not know what the branch has. It reads the branch every few minutes, through a release host that is online. Reload this page then."
	}
	return ""
}
