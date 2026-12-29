package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The merge queue's planner (README, Merge queue). A host puts a repository's signed changes together
// in trains, in a copy of the repository of its own: each change's commits rebased on the ones before
// it, compared with what was signed, its migrations put in order, and taken back again to see that it
// can be. It pushes nothing. Shadow planning never runs the repository's code.
// A release also exercises its pinned rebuild instructions in disposable worktrees.
//
// A run's checkout is never touched, and neither is the repository's own checkout on the host.

// MaxChangeBundle bounds a signed change's commits as they are handed over.
const MaxChangeBundle = 50 << 20

// planTrains is how many trains a plan puts together: the current one and the next, on top of it.
const planTrains = 2

// DefaultMaxBatch caps how many non-solo changes share a single train, keeping
// O(B^2) conflict and O(log B) bisect cost flat while amortizing release work.
const DefaultMaxBatch = 6

// Where the plan puts a change.
const (
	PlanTrain     = "train"     // in one of the trains
	PlanLater     = "later"     // it waits for a train after the next
	PlanConflict  = "conflict"  // its rebase conflicts in Files, with main or the changes of With
	PlanChanged   = "changed"   // rebased, it is not the signed change
	PlanEdited    = "edited"    // the commits that came are not the signed ones
	PlanNoCommits = "no_bundle" // its commits did not come, or not whole
	PlanSchema    = "schema"    // its migrations are out of order or place, or cannot be read
	PlanOnMain    = "on_main"   // main has all of it
	PlanReview    = "review"    // main moved under it so that its review runs again before it lands (PlanOptions.reviewFirst)
)

// PlanItem is a signed change: the approved commit, main's commit it was on and its PatchIDs (as
// signoff_changes keeps them), and the bundle its commits come in.
type PlanItem struct {
	ReviewDigest string   `json:"reviewDigest,omitempty"`
	RunID        string   `json:"runId"`
	Sha          string   `json:"sha"`
	Base         string   `json:"base,omitempty"`
	Patch        []string `json:"patch,omitempty"`
	Bundle       string   `json:"bundle"`
	Bytes        int64    `json:"bytes"`
	SHA256       string   `json:"sha256"`
	SoloWhy      string   `json:"soloWhy,omitempty"` // its owner asked for a train of its own
	// ReviewedOn is main's commit that its repeated review at the land step passed on, "" with none.
	ReviewedOn string `json:"reviewedOn,omitempty"`
}

// PlanRequest is a repository's queue in order. SinceBase, when set, is the base of the last plan of
// these same items: with main still there, there is nothing to plan.
type PlanRequest struct {
	Remote    string     `json:"remote"`
	Branch    string     `json:"branch"`
	SinceBase string     `json:"sinceBase,omitempty"`
	Items     []PlanItem `json:"items"`
}

// PlanOutcome is where a change is in the plan, and why.
type PlanOutcome struct {
	RunID        string          `json:"runId"`
	Sha          string          `json:"sha"`
	State        string          `json:"state"`
	Why          string          `json:"why,omitempty"`
	Files        []string        `json:"files,omitempty"`
	With         []string        `json:"with,omitempty"` // conflict: the runs whose changes in the train it conflicts with
	Base         string          `json:"base,omitempty"` // train: the commit before its own in the train, and its last
	Tip          string          `json:"tip,omitempty"`
	Commits      int             `json:"commits,omitempty"`
	SoloWhy      string          `json:"soloWhy,omitempty"`
	SecondReview bool            `json:"secondReview,omitempty"`
	ReviewWhy    string          `json:"reviewWhy,omitempty"`
	Migrations   []MigrationMove `json:"migrations,omitempty"`
}

type PlannedTrain struct {
	Base    string        `json:"base"`
	Tip     string        `json:"tip"`
	SoloWhy string        `json:"soloWhy,omitempty"`
	Items   []PlanOutcome `json:"items"`
}

type PlanStep struct {
	Kind   string `json:"kind"` // fetch, commits, assemble, migrations, take_back
	Train  int    `json:"train,omitempty"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type PlanResult struct {
	Mode              string         `json:"mode"` // the queue file's, on main
	ConfigError       string         `json:"configError,omitempty"`
	Base              string         `json:"base"`
	NoFile            bool           `json:"noFile,omitempty"` // main has no queue file, which leaves the mode off
	Unchanged         bool           `json:"unchanged,omitempty"`
	Trains            []PlannedTrain `json:"trains,omitempty"`
	Out               []PlanOutcome  `json:"out,omitempty"`
	Steps             []PlanStep     `json:"steps,omitempty"`
	ReleaseRules      *ReleaseRules  `json:"releaseRules,omitempty"`
	ReleaseRulesError string         `json:"releaseRulesError,omitempty"`
}

// Answers says how r is no answer to q, nil when it is one: each change of q placed once, at its signed
// commit and in a state a plan gives, and each train's commits following from the one before. A server
// keeps nothing of a plan that is not.
func (r PlanResult) Answers(q PlanRequest) error {
	if !shaRE.MatchString(r.Base) {
		return errors.New("the plan names no commit of the base branch")
	}
	if r.Unchanged || r.Mode == QueueOff {
		switch {
		case len(r.Trains)+len(r.Out) > 0:
			return errors.New("a plan with nothing planned places changes")
		case r.Unchanged && (q.SinceBase == "" || q.SinceBase != r.Base):
			return errors.New("the plan says that nothing changed since a plan it was not asked about")
		}
		return nil
	}
	if r.Mode != QueueShadow && r.Mode != QueueLand || r.NoFile {
		return errors.New("the plan names no mode")
	}
	asked := map[string]string{}
	for _, it := range q.Items {
		asked[it.RunID] = it.Sha
	}
	placed := func(o PlanOutcome) error {
		sha, ok := asked[o.RunID]
		switch {
		case !ok:
			return errors.New("the plan places a change it was not asked about, or one twice")
		case o.Sha != sha:
			return fmt.Errorf("the plan has another commit for change %s than the signed one", short(o.RunID))
		}
		delete(asked, o.RunID)
		return nil
	}
	if len(r.Trains) > planTrains {
		return fmt.Errorf("the plan has %d trains", len(r.Trains))
	}
	at := r.Base
	for i, t := range r.Trains {
		if t.Base != at || len(t.Items) == 0 {
			return fmt.Errorf("train %d does not follow from what is before it", i+1)
		}
		for _, o := range t.Items {
			if err := placed(o); err != nil {
				return err
			}
			if o.State != PlanTrain || o.Base != at || !shaRE.MatchString(o.Tip) || o.Tip == at || o.Commits < 1 {
				return fmt.Errorf("change %s does not follow from the one before it in train %d", short(o.RunID), i+1)
			}
			at = o.Tip
		}
		if t.Tip != at {
			return fmt.Errorf("train %d does not end at its last change", i+1)
		}
	}
	for _, o := range r.Out {
		if err := placed(o); err != nil {
			return err
		}
		if !slices.Contains([]string{PlanLater, PlanConflict, PlanChanged, PlanEdited, PlanNoCommits, PlanSchema, PlanOnMain}, o.State) {
			return errors.New("the plan leaves a change out in a state no plan has")
		}
		for _, w := range o.With {
			if !slices.ContainsFunc(q.Items, func(it PlanItem) bool { return it.RunID == w }) {
				return errors.New("the plan names a conflict with a change it was not asked about")
			}
		}
	}
	if len(asked) > 0 {
		return fmt.Errorf("the plan leaves %d of the changes unanswered", len(asked))
	}
	return nil
}

// RebaseResult is a change put on top of another commit: its new last commit, or the files it
// conflicts in. A Head equal to the commit it went on means nothing of it was left.
type RebaseResult struct {
	Head      string
	Conflicts []string
}

// Rebaser puts commit's own commits on top of onto in the worktree dir.
type Rebaser func(ctx context.Context, env []string, dir, commit, onto string) (RebaseResult, error)

type PlanOptions struct {
	Dir      string   // where the host keeps its copies of repositories for the queue
	Env      []string // Git's: fetching main uses the host's own login, as any fetch there does
	Now      func() time.Time
	Bundle   func(ctx context.Context, id string) (string, error) // brings a bundle, as a file
	Rebase   Rebaser                                              // nil: rebaseChange
	MaxBatch int                                                  // non-solo changes per train; <= 0 uses DefaultMaxBatch

	fetch          func(context.Context, string, string) error
	isolation      TrainIsolation
	migrationOrder string
	migrations     []string // literal migration directories on the pinned base
	schema         []string // additional paths requiring isolated compatibility checks on release
	release        bool     // only TrainHost.Assemble, independent of the repository's requested mode
	reviewFirst    bool     // a change that needs its review again stays out: nobody reviews an assembled container release

	takeBack func(ctx context.Context, env []string, repo, tip, from, to string) ([]string, error) // tests; nil: revertConflicts
}

func queueRepoDir(dir, remote string) string {
	sum := sha256.Sum256([]byte(remote))
	return filepath.Join(dir, hex.EncodeToString(sum[:8])+".git")
}

// PlanQueue plans q's trains. The error is for a plan that could not be made: nothing is known then
// about any change.
func PlanQueue(ctx context.Context, q PlanRequest, o PlanOptions) (PlanResult, error) {
	var res PlanResult
	if q.Branch != "" && !ValidBranch(q.Branch) || q.Remote == "" || strings.HasPrefix(q.Remote, "-") || !filepath.IsAbs(o.Dir) {
		return res, errors.New("a plan needs a repository, its branch and a directory")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Rebase == nil {
		o.Rebase = rebaseChange
	}
	if o.takeBack == nil {
		o.takeBack = revertConflicts
	}
	repo := queueRepoDir(o.Dir, q.Remote)
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return res, err
	}
	unlock, err := lockFile(ctx, strings.TrimSuffix(repo, ".git")+".lock")
	if err != nil {
		return res, err
	}
	defer unlock()
	netEnv := withEnv(o.Env, "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	if _, err := os.Stat(repo); errors.Is(err, os.ErrNotExist) {
		if _, err := git(ctx, netEnv, o.Dir, "init", "-q", "--bare", repo); err != nil {
			return res, err
		}
		for k, v := range map[string]string{"gc.autoDetach": "false", "gc.pruneExpire": "3.days.ago"} {
			if _, err := git(ctx, netEnv, repo, "config", k, v); err != nil {
				return res, err
			}
		}
	} else if err != nil {
		return res, err
	}
	if q.Branch == "" {
		out, err := git(ctx, netEnv, repo, "ls-remote", "--symref", "--", q.Remote, "HEAD")
		if err != nil {
			return res, err
		}
		tip, err := parseTip(out)
		if err != nil {
			return res, err
		}
		q.Branch = tip.Branch
	}
	base := "refs/remotes/origin/" + q.Branch
	if o.fetch != nil {
		if err := o.fetch(ctx, repo, base); err != nil {
			return res, err
		}
	} else if _, err := git(ctx, netEnv, repo, "fetch", "-q", "--no-tags", "--", q.Remote, "+refs/heads/"+q.Branch+":"+base); err != nil {
		return res, fmt.Errorf("fetching %s: %w", q.Branch, err)
	}
	if res.Base, err = git(ctx, netEnv, repo, "rev-parse", "--verify", base+"^{commit}"); err != nil {
		return res, err
	}
	if q.SinceBase == res.Base {
		res.Unchanged = true
		return res, nil
	}
	// From here on no login and no configuration of the host's is needed, nor its hooks and filters.
	env := asPushed(queueIdentity(withEnv(netEnv, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_EDITOR=true", "GIT_SEQUENCE_EDITOR=true")))
	if _, rerr := git(ctx, env, repo, "cat-file", "-e", res.Base+":"+ReleaseFile); rerr == nil {
		if raw, berr := configBlob(ctx, env, repo, res.Base+":"+ReleaseFile); berr != nil {
			res.ReleaseRulesError = berr.Error()
		} else if parsed, perr := ParseReleaseRules(raw); perr != nil {
			res.ReleaseRulesError = perr.Error()
		} else {
			res.ReleaseRules = &parsed
		}
	}
	cfg, err := queueConfigAt(ctx, env, repo, res.Base)
	res.Mode = cfg.Mode
	if res.NoFile = errors.Is(err, errNoQueueFile); err != nil && !res.NoFile {
		res.ConfigError = err.Error()
	}
	if cfg.Mode == QueueOff {
		return res, nil
	}
	res.Steps = append(res.Steps, PlanStep{Kind: "fetch", OK: true, Detail: fmt.Sprintf("%s is at %s", q.Branch, short(res.Base))})
	p := &planner{o: o, q: q, cfg: cfg, env: env, repo: repo, base: res.Base, work: strings.TrimSuffix(repo, ".git") + ".work",
		tried: map[string]assembled{}, res: &res}
	if err := p.openWork(ctx); err != nil {
		return res, err
	}
	defer p.closeWork(ctx)
	if err := p.plan(ctx); err != nil {
		return res, err
	}
	_, _ = git(ctx, env, repo, "gc", "--auto", "-q")
	return res, nil
}

// Git keeps the original authors on rebase. Supply the service identity
// for the committer and for new commits such as merges and reverts.
func queueIdentity(env []string) []string {
	return withEnv(env, "GIT_AUTHOR_NAME=Intelligence", "GIT_AUTHOR_EMAIL=intelligence@local",
		"GIT_COMMITTER_NAME=Intelligence", "GIT_COMMITTER_EMAIL=intelligence@local")
}

type planner struct {
	o                PlanOptions
	q                PlanRequest
	cfg              QueueConfig
	env              []string
	repo, work, base string
	list             LandList
	tried            map[string]assembled // by the commit a change went on, and its own
	res              *PlanResult
}

// waiting is a change whose commits came whole and are the signed ones.
type waiting struct {
	PlanItem
	base  string // main's commit it is on
	files []string
	solo  string
}

// assembled is a change put on a commit: where it stands there.
type assembled struct{ out PlanOutcome }

func (p *planner) openWork(ctx context.Context) error {
	p.closeWork(ctx) // one left by a host client that stopped
	if _, err := git(ctx, p.env, p.repo, "worktree", "add", "-q", "--detach", "--force", p.work, p.base); err != nil {
		return err
	}
	var err error
	p.list, err = landListAt(ctx, p.env, p.repo, p.base)
	return err
}

func (p *planner) closeWork(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	_ = os.RemoveAll(p.work)
	_, _ = git(ctx, p.env, p.repo, "worktree", "prune")
}

func (p *planner) step(kind string, train int, ok bool, format string, args ...any) {
	p.res.Steps = append(p.res.Steps, PlanStep{Kind: kind, Train: train, OK: ok, Detail: fmt.Sprintf(format, args...)})
}

func (p *planner) plan(ctx context.Context) error {
	var line []waiting
	came := 0 // whole and as signed, kept out or not
	for _, it := range p.q.Items {
		w, out, err := p.receive(ctx, it)
		if err != nil {
			return err
		}
		if out == nil || out.State != PlanNoCommits && out.State != PlanEdited {
			came++
		}
		if out != nil {
			p.res.Out = append(p.res.Out, *out)
			continue
		}
		line = append(line, w)
	}
	detail := fmt.Sprintf("%d of %d signed changes came whole, as they were signed", came, len(p.q.Items))
	if kept := came - len(line); kept > 0 {
		detail += fmt.Sprintf("; %d of them %s out for a reason shown with %s", kept, count(kept, "stays", "stay"), count(kept, "it", "each"))
	}
	p.step("commits", 0, came == len(p.q.Items), "%s", detail)
	onto := p.base
	for len(p.res.Trains) < planTrains && len(line) > 0 {
		batch := line[:1]
		if line[0].solo == "" {
			batch = nil
			for _, w := range line {
				if w.solo == "" {
					batch = append(batch, w)
				}
			}
		}
		n := len(p.res.Trains) + 1
		cars, out, err := p.assemble(ctx, onto, batch)
		if err != nil {
			return err
		}
		stuck, files, err := p.cannotTakeBack(ctx, cars)
		if err != nil {
			return err
		}
		if stuck != "" {
			why := errUnsafeInverse.Error()
			if len(files) != 0 {
				why = "taking it back from a train with the others conflicts in " + listed(files, 5)
			}
			if len(cars) == 1 {
				// Even alone it cannot be safely undone. Reconsider the
				// remaining changes against the unchanged base.
				p.res.Out = append(p.res.Out, PlanOutcome{RunID: stuck, Sha: cars[0].Sha, State: PlanChanged, Why: why})
				line = slices.DeleteFunc(line, func(w waiting) bool { return w.RunID == stuck })
				p.step("take_back", n, false, "excluded %s: %s", short(stuck), why)
				continue
			}
			for i := range line {
				if line[i].RunID == stuck {
					line[i].solo = why
				}
			}
			p.step("take_back", n, false, "change %s goes alone: %s", short(stuck), why)
			continue
		}
		p.res.Out = append(p.res.Out, out...)
		gone := map[string]bool{}
		for _, o := range append(slices.Clone(out), cars...) {
			gone[o.RunID] = true
		}
		line = slices.DeleteFunc(slices.Clone(line), func(w waiting) bool { return gone[w.RunID] })
		if len(cars) == 0 {
			continue
		}
		t := PlannedTrain{Base: onto, Tip: cars[len(cars)-1].Tip, Items: cars, SoloWhy: cars[0].SoloWhy}
		onto = t.Tip
		p.res.Trains = append(p.res.Trains, t)
		p.step("assemble", n, len(out) == 0, "%d %s on %s, up to %s; %d left out", len(cars), count(len(cars), "change", "changes"), short(t.Base), short(t.Tip), len(out))
		var moved []string
		for _, c := range cars {
			for _, m := range c.Migrations {
				moved = append(moved, m.From+" → "+m.To)
			}
		}
		if len(moved) > 0 {
			p.step("migrations", n, true, "after main's newest: %s", listed(moved, 10))
		}
		p.step("take_back", n, true, "each change comes out of the train again without a conflict")
	}
	for _, w := range line {
		why := "it waits for a train after the next one"
		if w.solo != "" {
			why += ", which it will have to itself"
		}
		p.res.Out = append(p.res.Out, PlanOutcome{RunID: w.RunID, Sha: w.Sha, State: PlanLater, Why: why, SoloWhy: w.solo})
	}
	return nil
}

func count(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// receive brings it's commits and checks that they are the signed ones. A non-nil outcome is why it
// cannot go in a train.
func (p *planner) receive(ctx context.Context, it PlanItem) (waiting, *PlanOutcome, error) {
	w := waiting{PlanItem: it}
	out := func(state, format string, args ...any) (waiting, *PlanOutcome, error) {
		return w, &PlanOutcome{RunID: it.RunID, Sha: it.Sha, State: state, Why: fmt.Sprintf(format, args...)}, nil
	}
	if !shaRE.MatchString(it.Sha) || it.Bundle == "" {
		return out(PlanNoCommits, "its commits were not handed over: ask for the sign-off again from the run's worktree")
	}
	file, err := p.o.Bundle(ctx, it.Bundle)
	if err != nil {
		if ctx.Err() != nil {
			return w, nil, ctx.Err()
		}
		if p.o.release {
			// Transport failure says nothing about the signed bytes.
			return w, nil, errors.New("release bundle unavailable")
		}
		return out(PlanNoCommits, "its commits could not be fetched: %s", Redact(err.Error()))
	}
	if why, err := wholeFile(file, it.Bytes, it.SHA256); err != nil {
		// The host could not read the file it was given: nothing is known of the change.
		if p.o.release {
			return w, nil, errors.New("release bundle unreadable")
		}
		return w, nil, fmt.Errorf("reading the commits of %s: %w", short(it.RunID), err)
	} else if why != "" {
		return out(PlanNoCommits, "its commits did not come whole: %s", why)
	}
	heads, why, err := bundleHeads(file)
	if err != nil {
		return w, nil, fmt.Errorf("reading the commits of %s: %w", short(it.RunID), err)
	}
	if why != "" {
		return out(PlanNoCommits, "its commits did not come whole: %s", why)
	}
	if !slices.ContainsFunc(heads, func(l string) bool { return strings.HasPrefix(l, it.Sha+" ") }) {
		return out(PlanEdited, "the commits handed over do not end at the signed one, %s: a change edited after its sign-off needs a new one", short(it.Sha))
	}
	if _, err := git(ctx, p.env, p.repo, "-c", "transfer.fsckObjects=true", "bundle", "unbundle", file); err != nil {
		if !badBundle(ctx, err) {
			return w, nil, fmt.Errorf("storing the commits of %s: %w", short(it.RunID), err)
		}
		return out(PlanNoCommits, "its commits could not be read: %s", err)
	}
	if w.base, err = git(ctx, p.env, p.repo, "merge-base", p.base, it.Sha); err != nil {
		if !gitSaysNo(ctx, err) {
			return w, nil, err
		}
		return out(PlanChanged, "the signed commit %s shares no history with %s", short(it.Sha), p.q.Branch)
	}
	if w.files, err = changedPaths(ctx, p.env, p.repo, w.base, it.Sha); err != nil {
		return w, nil, err
	}
	if it.ReviewDigest != "" && len(w.files) > 0 {
		if why := verifyReview(ctx, p.env, p.repo, p.base, it.Sha, it.Base, it.ReviewDigest); why != "" {
			return out(PlanEdited, "%s", why)
		}
	}
	if p.o.release && slices.Contains(w.files, EnvironmentFile) {
		return out(PlanChanged, "%s", EnvironmentLandReason)
	}
	if p.o.release && slices.ContainsFunc(w.files, IsWorkflowFile) {
		return out(PlanChanged, "%s", WorkflowLandReason)
	}
	// Bound expanded migrations before asking Git for the signed patch.
	policy := migrationPolicy{roots: p.o.migrations, schema: p.o.schema, orderName: p.o.migrationOrder, live: p.base}
	refuse, alone, err := policy.screen(ctx, p.env, p.repo, w.base, it.Sha, w.files, false)
	if err != nil {
		return w, nil, err
	}
	if refuse != "" {
		return out(PlanSchema, "%s", refuse)
	}
	if len(it.Patch) > 0 {
		signedOn := it.Base
		known := shaRE.MatchString(signedOn)
		if known {
			if _, err := git(ctx, p.env, p.repo, "rev-parse", "--verify", "--quiet", signedOn+"^{commit}"); err != nil {
				if !gitSaysNo(ctx, err) {
					return w, nil, err
				}
				known = false
			}
		}
		if known {
			if _, err := git(ctx, p.env, p.repo, "merge-base", "--is-ancestor", signedOn, it.Sha); err != nil {
				if !gitSaysNo(ctx, err) {
					return w, nil, err
				}
				known = false
			}
		}
		if !known {
			return out(PlanEdited, "the signed commit is not on the commit of %s it was signed on", p.q.Branch)
		}
		now, err := PatchIDs(ctx, p.env, p.repo, signedOn, it.Sha)
		if err != nil {
			return w, nil, err
		}
		if why := patchDiffers(it.Patch, now); why != "" {
			return out(PlanEdited, "it is not the change that was signed: %s", why)
		}
	}
	if len(w.files) == 0 {
		return out(PlanOnMain, "%s has all of it", p.q.Branch)
	}
	switch paths := p.cfg.soloWhy(w.files); {
	case it.SoloWhy != "":
		w.solo = "its owner asked: " + it.SoloWhy
	case alone != "":
		w.solo = alone
	case len(p.o.migrations) > 0 && policy.sensitive(w.files):
		w.solo = "schema compatibility check"
	case paths != "":
		w.solo = paths
	}
	return w, nil, nil
}

// wholeFile says how file is not the one of size bytes whose checksum is sum, "" when it is. An error
// is the host's: it could not read the file.
func wholeFile(file string, size int64, sum string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	switch {
	case err != nil:
		return "", err
	case n != size:
		return fmt.Sprintf("%d bytes, not %d", n, size), nil
	case hex.EncodeToString(h.Sum(nil)) != sum:
		return "another checksum", nil
	}
	return "", nil
}

// maxBundleHeader bounds the lines a bundle starts with: its version, prerequisites and heads.
const maxBundleHeader = 64 << 10

// bundleHeads reads the heads a Git bundle names ("<commit> <ref>"), without Git. A header that is not
// a bundle's is why the commits did not come whole; an error is the host's, which could not read it.
func bundleHeads(file string) (heads []string, why string, err error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxBundleHeader))
	if err != nil {
		return nil, "", err
	}
	header, _, ok := bytes.Cut(b, []byte("\n\n"))
	lines := strings.Split(string(header), "\n")
	if !ok || lines[0] != "# v2 git bundle" && lines[0] != "# v3 git bundle" {
		return nil, "it is not a Git bundle", nil
	}
	for _, l := range lines[1:] {
		oid, _, named := strings.Cut(l, " ")
		switch {
		case strings.HasPrefix(l, "@") && lines[0] == "# v3 git bundle", strings.HasPrefix(l, "-"):
		case named && shaRE.MatchString(oid):
			heads = append(heads, l)
		default:
			return nil, "its bundle names no commit on one of its lines", nil
		}
	}
	return heads, "", nil
}

// gitSaysNo says that git ran and answered no (exit status 1), as merge-base and rev-parse --quiet do.
// Anything else, a disk or process error on the host among them, is no answer at all.
func gitSaysNo(ctx context.Context, err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1 && ctx.Err() == nil
}

// bundleFaults are what Git says of a bundle whose own bytes are wrong. Any other failure to store one
// is the host's: its disk, its memory, its process.
var bundleFaults = []string{"bad object", "fsck", "pack has ", "pack signature", "pack version", "premature end of pack",
	"unresolved deltas", "lacks these prerequisite", "invalid object", "corrupt", "inflate", "not a bundle"}

func badBundle(ctx context.Context, err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() <= 0 || ctx.Err() != nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, host := range []string{"no space left", "disk quota", "read-only file system", "not a directory", "permission denied",
		"cannot allocate memory", "out of memory", "too many open files", "input/output error", "unable to create", "unable to write"} {
		if strings.Contains(msg, host) {
			return false
		}
	}
	return slices.ContainsFunc(bundleFaults, func(f string) bool { return strings.Contains(msg, f) })
}

func (p *planner) maxBatch() int {
	if p.o.MaxBatch > 0 {
		return p.o.MaxBatch
	}
	return DefaultMaxBatch
}

// assemble puts batch on onto, one change after the other: those that fit, and why the others do not.
func (p *planner) assemble(ctx context.Context, onto string, batch []waiting) (cars, out []PlanOutcome, err error) {
	touched := map[string][]string{} // file -> the runs in the train that change it
	limit := p.maxBatch()
	for _, w := range batch {
		if len(cars) >= limit {
			break
		}
		key := onto + " " + w.Sha + w.ReviewedOn
		a, ok := p.tried[key]
		if !ok {
			if a.out, err = p.couple(ctx, onto, w); err != nil {
				return nil, nil, err
			}
			p.tried[key] = a
		}
		o := a.out
		o.RunID = w.RunID // another run's of the same commit may have been tried
		o.SoloWhy = w.solo
		if o.State != PlanTrain {
			if o.State == PlanConflict {
				o.With, o.Why = conflictWith(o.Files, touched, p.q.Branch)
			}
			out = append(out, o)
			continue
		}
		for _, f := range w.files {
			touched[f] = append(touched[f], w.RunID)
		}
		cars = append(cars, o)
		onto = o.Tip
	}
	return cars, out, nil
}

// conflictWith is the runs of the train a conflict in files is with, and what to say of it.
func conflictWith(files []string, touched map[string][]string, branch string) ([]string, string) {
	var with []string
	for _, f := range files {
		for _, r := range touched[f] {
			if !slices.Contains(with, r) {
				with = append(with, r)
			}
		}
	}
	if len(with) == 0 {
		return nil, "it conflicts with " + branch + " in " + listed(files, 10)
	}
	var ids []string
	for _, r := range with {
		ids = append(ids, r[:min(8, len(r))])
	}
	return with, "it conflicts in " + listed(files, 10) + " with what comes before it in the train (" + listed(ids, 5) + ")"
}

// couple puts w on onto and compares it with what was signed.
func (p *planner) couple(ctx context.Context, onto string, w waiting) (PlanOutcome, error) {
	o := PlanOutcome{RunID: w.RunID, Sha: w.Sha, State: PlanTrain, Base: onto}
	refuse := func(state, why string) (PlanOutcome, error) {
		return PlanOutcome{RunID: w.RunID, Sha: w.Sha, State: state, Why: why, Files: o.Files}, nil
	}
	r, err := p.o.Rebase(ctx, p.env, p.work, w.Sha, onto)
	if err != nil {
		if len(p.o.migrations) > 0 && changeBuildFailed(err) {
			return refuse(PlanChanged, "cannot rebuild the change's generated files")
		}
		return o, fmt.Errorf("putting %s on %s: %w", short(w.Sha), short(onto), err)
	}
	if len(r.Conflicts) > 0 {
		o.Files = clipPaths(r.Conflicts)
		return refuse(PlanConflict, "")
	}
	rebased, err := changedPaths(ctx, p.env, p.repo, onto, r.Head)
	if err != nil {
		return o, err
	}
	if len(rebased) == 0 {
		return refuse(PlanOnMain, p.q.Branch+", or the train before it, has all of it from other commits")
	}
	// Rebuilding can introduce files. Bound those too before renameIn reads
	// the worktree, then verify the final range after any renames.
	policy := migrationPolicy{roots: p.o.migrations, schema: p.o.schema, orderName: p.o.migrationOrder, live: p.base}
	if r.Head != w.Sha && policy.sensitive(rebased) {
		if why, _, err := policy.screen(ctx, p.env, p.repo, onto, r.Head, rebased, false); err != nil {
			return o, err
		} else if why != "" {
			return refuse(PlanSchema, why)
		}
	}
	o.Tip = r.Head
	if policy.renames() {
		if o.Tip, o.Migrations, err = orderMigrations(ctx, p.env, p.work, onto, r.Head, p.o.Now()); err != nil {
			return o, err
		}
	}
	if o.Tip != r.Head {
		rebased, err = changedPaths(ctx, p.env, p.repo, onto, o.Tip)
		if err != nil {
			return o, err
		}
	}
	if why, alone, err := policy.screen(ctx, p.env, p.repo, onto, o.Tip, rebased, true); err != nil {
		return o, err
	} else if why != "" {
		return refuse(PlanSchema, why)
	} else if alone != "" && w.solo == "" {
		return refuse(PlanSchema, "on the base branch as it is now it needs a train of its own: "+alone)
	}
	c, err := CheckLand(ctx, p.env, p.repo, LandQuery{exactNames: !policy.renames(), Approved: w.Sha, Head: o.Tip, Base: onto, ReviewedOn: w.ReviewedOn, Repo: path.Base(strings.TrimSuffix(strings.TrimRight(p.q.Remote, "/"), ".git"))})
	if err != nil {
		return o, err
	}
	switch verdict, why := c.Verdict(); verdict {
	case LandRuleSignoff:
		return refuse(PlanChanged, why)
	case LandRuleReview:
		switch {
		case !p.o.reviewFirst:
			o.SecondReview, o.ReviewWhy = true, why
		case onto == p.base:
			return refuse(PlanReview, why)
		default:
			// It is a change of this train that it meets, which may yet stay out.
			return refuse(PlanLater, "it waits for what comes before it to land: "+why)
		}
	}
	n, err := git(ctx, p.env, p.repo, "rev-list", "--count", onto+".."+o.Tip)
	if err != nil {
		return o, err
	}
	_, err = fmt.Sscan(n, &o.Commits)
	return o, err
}

// Release plans use the same whole-range inverse as recovery. Shadow
// planning retains its conflict estimate and never executes a build.
func (p *planner) cannotTakeBack(ctx context.Context, cars []PlanOutcome) (string, []string, error) {
	if len(cars) == 0 || len(cars) == 1 && len(p.o.migrations) == 0 {
		return "", nil, nil
	}
	tip := cars[len(cars)-1].Tip
	for _, c := range cars {
		if len(p.o.migrations) > 0 {
			_, conflicts, err := inverseRange(ctx, p.env, p.repo, p.o.Dir, p.base, tip, c.Base, c.Tip, migrationPolicy{roots: p.o.migrations, schema: p.o.schema, orderName: p.o.migrationOrder}, p.o.isolation)
			if errors.Is(err, errUnsafeInverse) || changeBuildFailed(err) {
				return c.RunID, nil, nil
			}
			if err != nil {
				return "", nil, err
			}
			if len(conflicts) > 0 {
				return c.RunID, conflicts, nil
			}
			continue
		}
		files, err := p.o.takeBack(ctx, p.env, p.repo, tip, c.Base, c.Tip)
		if err != nil {
			return "", nil, err
		}
		files = slices.DeleteFunc(files, func(f string) bool { return (migrationPolicy{}).migration(f) || !p.list.counted(f) })
		if len(files) > 0 {
			return c.RunID, files, nil
		}
	}
	return "", nil, nil
}

// revertConflicts is the files that taking from..to back out of tip conflicts in: the merge
// `git revert` makes, with to as the common ancestor.
func revertConflicts(ctx context.Context, env []string, repo, tip, from, to string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", "--merge-base="+to, tip, from)
	cmd.Dir, cmd.Env = repo, env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		names := strings.FieldsFunc(out.String(), func(r rune) bool { return r == 0 })
		if len(names) < 2 { // the tree, then the files
			return nil, errors.New("git merge-tree named no conflicted file")
		}
		return names[1:], nil
	}
	if err != nil {
		return nil, fmt.Errorf("taking a change back: %w: %s", err, strings.TrimSpace(errb.String()))
	}
	return nil, nil
}

// rebaseChange is the planner's Rebaser: git rebase, or a merge for a branch with merges of its own, as
// LandWorktree does it. A built file both sides changed is a conflict like any other here.
func rebaseChange(ctx context.Context, env []string, dir, commit, onto string) (RebaseResult, error) {
	for _, args := range [][]string{{"checkout", "-q", "--detach", "--force", commit}, {"clean", "-ffdxq"}} {
		if _, err := git(ctx, env, dir, args...); err != nil {
			return RebaseResult{}, err
		}
	}
	how := []string{"rebase", "-q", "--no-autosquash", onto}
	merges, err := git(ctx, env, dir, "rev-list", "--merges", "--max-count=1", onto+".."+commit)
	if err != nil {
		return RebaseResult{}, err
	}
	if merges != "" {
		// Onto the train, not into the change: the train's own line stays the first parent.
		if _, err := git(ctx, env, dir, "checkout", "-q", "--detach", "--force", onto); err != nil {
			return RebaseResult{}, err
		}
		how = []string{"merge", "-q", "--no-edit", "--no-ff", commit}
	}
	if out, rerr := gitOutput(ctx, env, dir, append([]string{"-c", "core.hooksPath=/dev/null"}, how...)...); rerr != nil {
		files, _ := gitPaths(ctx, env, dir, "diff", "-z", "--name-only", "--diff-filter=U")
		_, _ = git(context.WithoutCancel(ctx), env, dir, how[0], "--abort")
		if len(files) == 0 {
			return RebaseResult{}, fmt.Errorf("the %s did not run: %s", how[0], lastLines(cleanOutput(out), 10))
		}
		return RebaseResult{Conflicts: files}, nil
	}
	head, err := git(ctx, env, dir, "rev-parse", "HEAD")
	return RebaseResult{Head: head}, err
}

// renameIn replaces the migrations' old names in those of files that dir has.
func renameIn(dir string, files []string, moves []MigrationMove) error {
	for _, f := range files {
		at := filepath.Join(dir, f)
		for _, m := range moves {
			if f == migrationsDir+m.From {
				at = filepath.Join(dir, migrationsDir+m.To)
			}
		}
		st, err := os.Lstat(at)
		if err != nil || !st.Mode().IsRegular() {
			continue // deleted, or no file
		}
		was, err := os.ReadFile(at)
		if err != nil {
			return err
		}
		now := renamedText(was, moves)
		if !bytes.Equal(was, now) {
			if err := os.WriteFile(at, now, st.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}

// renamedText is b with the migrations' new names in the place of their old ones.
func renamedText(b []byte, moves []MigrationMove) []byte {
	for _, m := range moves {
		b = bytes.ReplaceAll(b, []byte(strings.TrimSuffix(m.From, ".sql")), []byte(strings.TrimSuffix(m.To, ".sql")))
	}
	return b
}

// ChangeBundle is the commits base..head of the checkout dir as a Git bundle, of at most limit bytes.
func ChangeBundle(ctx context.Context, env []string, dir, base, head string, limit int64) ([]byte, error) {
	if !shaRE.MatchString(base) || !shaRE.MatchString(head) || base == head {
		return nil, errors.New("a bundle needs a change's first and last commit")
	}
	b, err := bundleOf(ctx, env, dir, base, "HEAD", limit)
	if err != nil {
		return nil, err
	}
	if now, err := git(ctx, env, dir, "rev-parse", "HEAD"); err != nil || now != head {
		return nil, errors.New("the checkout moved while its commits were read")
	}
	return b, nil
}

// SignedBundle is ChangeBundle for a commit that the checkout has and may have left since, as a land that rebased
// it did. It touches neither HEAD nor a branch.
func SignedBundle(ctx context.Context, env []string, dir, base, head string, limit int64) ([]byte, error) {
	if !shaRE.MatchString(base) || !shaRE.MatchString(head) || base == head {
		return nil, errors.New("a bundle needs a change's first and last commit")
	}
	if _, err := git(ctx, env, dir, "rev-parse", "--verify", "--quiet", head+"^{commit}"); err != nil {
		return nil, fmt.Errorf("the checkout does not have the signed commit %s any more", short(head))
	}
	ref := "refs/intelligence/signed/" + head // a bundle carries a name for its last commit
	if _, err := git(ctx, env, dir, "update-ref", ref, head); err != nil {
		return nil, err
	}
	defer func() { _, _ = git(context.WithoutCancel(ctx), env, dir, "update-ref", "-d", ref) }()
	return bundleOf(ctx, env, dir, base, ref, limit)
}

// bundleOf is the commits base..rev as a Git bundle.
func bundleOf(ctx context.Context, env []string, dir, base, rev string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // ends git when the limit stops the read
	cmd := exec.CommandContext(ctx, "git", "bundle", "create", "-q", "-", rev, "^"+base)
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	b, rerr := io.ReadAll(io.LimitReader(out, limit+1))
	if int64(len(b)) > limit {
		cancel()
		_ = cmd.Wait()
		return nil, fmt.Errorf("the change is over the limit of %d MiB", limit>>20)
	}
	if err := cmd.Wait(); err != nil || rerr != nil {
		return nil, fmt.Errorf("git bundle: %w", errors.Join(err, rerr))
	}
	return b, nil
}
