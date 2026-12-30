package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The host's part in a land (README, V2 workflow runs, Land service).
//
// The push's login is made only once there is something to push, and never leaves the host's own process
// and the git it starts: no container gets it. What the run's container says it made ready (land_offer.go) is
// taken as data. The host copies the packed commits into a repository of its own, in the run's directory
// that no container sees, with no hook and no configuration but its own. There it decides again, against the
// base branch as the repository on record has it: the commit is on that base, it is the approved change,
// its environment file is one that was tried and shown, and there is an outcome of each check the
// commit declares.

const (
	landPushTimeout = 10 * time.Minute // of the push alone
	landReadTimeout = 10 * time.Minute // of all that comes before it

	// landRunnerName is this host's runner, beside a land's files, for a container whose own cannot leave
	// a push to the host.
	landRunnerName = "intelligence"
)

// landRemote is where the host reads and pushes r's repository, and the git for it in dir. A file repository
// (tests, local mirrors) is itself; an https one is reached through the gateway, whose token for this alone
// is derived here, and which only push lets push.
func (m *Manager) landRemote(ctx context.Context, r *run, dir string, push bool) (string, hostGit, error) {
	g := hostGit{dir: dir, home: dir}
	repo, _, err := CloneURL(r.st.Repo)
	if err != nil {
		return "", g, err
	}
	u, err := url.Parse(repo)
	if err != nil {
		return "", g, err
	}
	if u.Scheme == "file" {
		g.config = m.cfg.gitConfig
		return repo, g, nil
	}
	gw := strings.TrimRight(m.cfg.GatewayURL, "/")
	gu, err := url.Parse(gw)
	if err != nil || gu.Host == "" || (gu.Scheme != "https" && gu.Scheme != "http") {
		return "", g, errors.New("this host has no gateway URL to push through")
	}
	var t GatewayToken
	if push {
		t, err = m.api.deriveLandToken(ctx, r.currentRoot(), r.st.Container, LandTokenTTL)
	} else {
		t, err = m.api.deriveRoutes(ctx, r.currentRoot(), r.st.Container, []string{"git"}, LandTokenTTL)
	}
	if err != nil {
		return "", g, fmt.Errorf("the land token: %w", err)
	}
	auth := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("run:"+t.Token))
	g.config = append([][2]string{{"http." + gw + "/.extraHeader", auth}, {"http.proxy", ""}}, m.gatewayAddress(gu)...)
	g.config = append(g.config, m.cfg.gitConfig...)
	return gw + "/git/" + strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git") + ".git", g, nil
}

// gatewayAddress has git reach the gateway where the run containers do (HostConfig.Hosts).
func (m *Manager) gatewayAddress(gw *url.URL) [][2]string {
	port := gw.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[gw.Scheme]
	}
	var out [][2]string
	for _, h := range m.cfg.Hosts {
		if name, addr, ok := strings.Cut(h, ":"); ok && strings.EqualFold(name, gw.Hostname()) {
			if strings.Contains(addr, ":") {
				addr = "[" + strings.Trim(addr, "[]") + "]"
			}
			out = append(out, [2]string{"http.curloptResolve", name + ":" + port + ":" + addr})
		}
	}
	return out
}

// landTip is the branch a land goes to, want or the repository's default branch, and its commit now.
func landTip(ctx context.Context, g hostGit, remote, want string) (originTip, error) {
	args := []string{"ls-remote", "--symref", "--", remote, "HEAD"}
	if want != "" {
		args = append(args, "refs/heads/"+want)
	}
	out, err := g.run(ctx, "", args...)
	if err != nil {
		return originTip{}, err
	}
	if want == "" {
		return parseTip(out)
	}
	for line := range strings.SplitSeq(out, "\n") {
		if c, ref, _ := strings.Cut(line, "\t"); ref == "refs/heads/"+want && shaRE.MatchString(c) {
			return originTip{Branch: want, Commit: c}, nil
		}
	}
	return originTip{}, fmt.Errorf("the repository has no branch %s", want)
}

// takeOffer makes repo, a new repository of g's, from the packs a runner left in the directory out of
// ioDir.
func takeOffer(ctx context.Context, g hostGit, ioDir, out, repo string) error {
	if _, err := g.run(ctx, "", "init", "--quiet", "--bare", "--template=", repo); err != nil {
		return err
	}
	for _, name := range landOfferFiles {
		from, err := openGuest(ioDir, filepath.Join(out, name))
		if err != nil {
			return fmt.Errorf("the runner's %s: %w", name, err)
		}
		pack := filepath.Join(repo, "objects", "pack", "pack-"+name)
		err = copyPack(from, pack)
		_ = from.Close()
		if err != nil {
			return fmt.Errorf("the runner's %s: %w", name, err)
		}
		if _, err := g.run(ctx, "", "index-pack", pack); err != nil {
			return fmt.Errorf("the runner's %s: %w", name, err)
		}
	}
	return nil
}

func copyPack(from *os.File, to string) error {
	f, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(&cappedWriter{w: f, left: maxTryPack}, from)
	return errors.Join(err, f.Close())
}

// pushOffer checks what r's runner offers, in the directory out of its io directory, and pushes it. moved: the
// base branch is not where the commit is on any more, so nothing was pushed and the land may try again. record
// is called right before the push. An error is from before any push.
func (m *Manager) pushOffer(ctx context.Context, r *run, q LandRequest, setup ownLandSetup, offer LandResult, out string,
	record func(base, landed string) error) (res LandResult, moved bool, err error) {
	dir, err := os.MkdirTemp(landReceiptDir(r), "push-")
	if err != nil {
		return res, false, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	rctx, cancel := context.WithTimeout(ctx, landReadTimeout)
	defer cancel()
	remote, g, err := m.landRemote(rctx, r, dir, true)
	if err != nil {
		return res, false, err
	}
	tip, err := landTip(rctx, g, remote, r.st.Base)
	switch {
	case err != nil:
		return res, false, fmt.Errorf("reading the base branch: %w", err)
	case offer.Branch != tip.Branch:
		return res, false, fmt.Errorf("the commit is ready for %q, and this land is to %s", offer.Branch, tip.Branch)
	case offer.Base != tip.Commit:
		return LandResult{Base: tip.Commit, Branch: tip.Branch}, true, nil
	}
	repo := filepath.Join(dir, "land.git")
	if err := takeOffer(rctx, g, filepath.Join(r.dir, "io"), out, repo); err != nil {
		return res, false, err
	}
	g.dir = repo
	res, err = checkOffer(rctx, attributesOf(g.env(), tip.Commit), repo, q, setup, offer)
	if err != nil || res.Outcome != LandReady {
		return res, false, err
	}
	landed := res.Landed
	res.Outcome, res.Landed = "", ""
	files, renamed, deploy := res.Files, res.Renamed, res.Deploy
	res.Files, res.Renamed, res.Deploy, res.Range = 0, nil, nil, ""

	// Every process of the push holds the lock: the host's next client can tell that it is over.
	if g.lock, err = os.OpenFile(landPushLock(r, q.RequestID), os.O_RDWR|os.O_CREATE, 0o600); err != nil {
		return res, false, err
	}
	defer func() { _ = g.lock.Close() }()
	if err := waitFlock(rctx, g.lock, syscall.LOCK_EX); err != nil {
		return res, false, err
	}
	if err := ctx.Err(); err != nil {
		return res, false, err
	}
	if err := record(res.Base, landed); err != nil {
		return res, false, fmt.Errorf("recording the push: %w", err)
	}
	// Once it is sent it goes on when the host client is asked to stop, but not past the land's lease.
	pctx, cancelPush := context.WithTimeout(context.WithoutCancel(ctx), landPushTimeout)
	defer cancelPush()
	if at, ok := ctx.Deadline(); ok {
		var cancelAt context.CancelFunc
		pctx, cancelAt = context.WithDeadline(pctx, at)
		defer cancelAt()
	}
	answer, said, perr := g.output(pctx, "", pushArgs(remote, res.Branch, res.Base, landed)...)
	arrived := func() (bool, bool) {
		// Beside the push's own time, for that may be what ran out; never past the land's lease.
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), landFetchTimeout)
		defer cancel()
		if at, ok := ctx.Deadline(); ok {
			var cancelAt context.CancelFunc
			actx, cancelAt = context.WithDeadline(actx, at)
			defer cancelAt()
		}
		g.dir = dir
		return hostArrived(actx, g, remote, res.Branch, res.Base, landed)
	}
	if !res.pushEnded(res.Branch, landed, answer+said, perr, arrived) {
		return res, true, nil
	}
	if res.Pushed {
		res.Range, res.Files, res.Renamed, res.Deploy = res.Base+".."+landed, files, renamed, deploy
	}
	return res, false, nil
}

// hostArrived reads whether remote's branch has commit, whose push was onto base. known is false when it
// cannot be read. The repository a push goes from has not every file, which a fetch into it would have to
// build on: the branch's commits alone go into a new one, in g's directory.
func hostArrived(ctx context.Context, g hostGit, remote, branch, base, commit string) (has, known bool) {
	tip, err := landTip(ctx, g, remote, branch)
	switch {
	case err != nil:
		return false, false
	case tip.Commit == commit:
		return true, true
	case tip.Commit == base:
		return false, true
	}
	repo := filepath.Join(g.dir, "branch.git")
	if _, err := g.run(ctx, "", "init", "--quiet", "--bare", "--template=", repo); err != nil {
		return false, false
	}
	g.dir = repo
	for _, kv := range promisorConfig(remote) {
		if _, err := g.run(ctx, "", "config", kv[0], kv[1]); err != nil {
			return false, false
		}
	}
	ref := "refs/heads/" + branch
	if _, err := g.run(ctx, "", "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "--filter=tree:0", "origin",
		"+"+ref+":"+ref); err != nil {
		return false, false
	}
	history, err := g.run(ctx, "", "rev-list", ref)
	if err != nil {
		return false, false
	}
	return slices.Contains(strings.Fields(history), commit), true
}

func landPushLock(r *run, request int64) string {
	return filepath.Join(landReceiptDir(r), strconv.FormatInt(request, 10)+".push.lock")
}

// checkOffer decides about the commits a runner offers, in repo, as the land in the container did: what it
// says is taken only for how the checks ended. The result is LandReady for one to push, with what it
// changes, or how the land ended with nothing pushed.
func checkOffer(ctx context.Context, env []string, repo string, q LandRequest, setup ownLandSetup, offer LandResult) (LandResult, error) {
	base, landed := offer.Base, offer.Landed
	res := LandResult{Outcome: LandReady, Sha: q.Sha, Protocol: LandProtocol, Base: base, Landed: landed, Branch: offer.Branch}
	stop := func(outcome, why string) (LandResult, error) {
		res.Outcome, res.Detail, res.Landed = outcome, why, ""
		return res, nil
	}
	for _, c := range []string{q.Sha, base, landed} {
		if !shaRE.MatchString(c) {
			return res, errors.New("the runner named no commit")
		}
		if !hasCommit(ctx, env, repo, c) {
			return res, fmt.Errorf("the runner left no commit %s", short(c))
		}
	}
	on := func(old, new string) bool {
		_, err := git(ctx, env, repo, "merge-base", "--is-ancestor", old, new)
		return err == nil
	}
	if offer.Outcome == LandAlreadyLanded {
		if !on(q.Sha, base) {
			return res, fmt.Errorf("%s does not have %s, as the runner says", offer.Branch, short(q.Sha))
		}
		return LandResult{Outcome: LandAlreadyLanded, Sha: q.Sha, Protocol: LandProtocol, Base: base, Landed: q.Sha, Branch: offer.Branch,
			Detail: fmt.Sprintf("%s already has %s (at %s): this land pushed nothing", offer.Branch, short(q.Sha), short(base))}, nil
	}
	if landed == base || !on(base, landed) {
		return res, fmt.Errorf("%s is not a commit on %s (%s)", short(landed), offer.Branch, short(base))
	}
	if err := wholeOffer(ctx, env, repo, base, landed, q.Sha, q.Approval); err != nil {
		return res, err
	}
	edited, same, err := notRebased(ctx, env, repo, q.Sha, base, landed, time.Now())
	if err != nil {
		return res, fmt.Errorf("comparing %s with %s: %w", short(landed), short(q.Sha), err)
	}
	if q.Approval != nil {
		c, err := CheckLand(ctx, env, repo, q.Approval.v2Query(landed, base))
		if err != nil {
			return res, fmt.Errorf("comparing %s with the approved commit: %w", short(landed), err)
		}
		if c.Changed == "" {
			c.Changed = edited
		}
		c.Branch, res.Check = offer.Branch, &c
		switch rule, why := c.Verdict(); rule {
		case LandRuleSignoff:
			return stop(LandPatchChanged, why)
		case LandRuleReview:
			return stop(LandReviewNeeded, why)
		}
	} else if edited != "" {
		return stop(LandNotRun, edited)
	}
	own, why, err := untriedEnvironment(ctx, env, repo, base, landed, q.Sha, setup.tried)
	if err == nil && why == "" {
		why, err = unshownEnvironment(ctx, env, repo, base, landed, setup.tried, setup.shown)
	}
	if err != nil {
		return res, fmt.Errorf("reading %s of %s: %w", EnvironmentFile, short(landed), err)
	}
	if why != "" {
		return stop(LandNotRun, why)
	}
	cfg, _, err := gatesConfigAt(ctx, env, repo, landed)
	if err != nil {
		return stop(LandChecksFailed, Redact(err.Error()))
	}
	required, public := landCheckKinds(cfg.gateChecks())
	said, want := &ownChecks{Checks: offer.Checks}, slices.Concat(required, public)
	if own {
		if why := setup.checked.missing(landed, base, required, public); why != "" {
			return stop(LandNotRun, why)
		}
		if said = setup.checked; said == nil {
			said = &ownChecks{}
		}
	}
	// Whether they ran again is what their outcomes show, and why they need not is the host's to say.
	switch ran := hasOutcomes(said.Checks, required); {
	case len(required) == 0:
		res.RecheckSkipped = "the repository declares no required checks"
	case ran == nil:
		res.Rechecked = true
	default:
		attested := q.Attested
		if !same {
			attested = "" // its checks passed on other files
		}
		need, why, err := recheckNeeded(ctx, env, repo, LandOptions{Sha: q.Sha, Attested: attested}, base, landed, cfg)
		if err != nil {
			return res, err
		}
		if need || own {
			return res, fmt.Errorf("the required checks of %s did not run: %w", short(landed), ran)
		}
		res.RecheckSkipped, want = why, public
	}
	if err := hasOutcomes(said.Checks, want); err != nil {
		return res, fmt.Errorf("the checks of %s: %w", short(landed), err)
	}
	if !checksPassed(said.Checks) {
		return res, fmt.Errorf("a required check of %s did not pass", short(landed))
	}
	for _, w := range want {
		if n := len(slices.DeleteFunc(slices.Clone(said.Checks), func(o GateOutcome) bool { return o.Name != w.Name })); n != 1 {
			return res, fmt.Errorf("the check %s has %d outcomes", w.Name, n)
		}
	}
	res.Checks, _ = said.outcomes(want) // one for each check declared, and no other
	if res.Files, res.Renamed, err = ChangeSummary(ctx, env, repo, base, landed); err != nil {
		return res, fmt.Errorf("reading what %s..%s changes: %w", short(base), short(landed), err)
	}
	res.Deploy = cfg.Deploy
	// What a push would be recorded as is judged before there is one.
	would := res
	would.Outcome, would.Pushed, would.Range, would.Attempts = LandLanded, true, base+".."+landed, 1
	if got := checkLandResult(would); got.Outcome != LandLanded {
		return res, fmt.Errorf("the land of %s could not be recorded: %s", short(landed), got.Detail)
	}
	return res, nil
}

// landOffered is pushOffer for a land in progress. A host client that took the land over from another does not
// have setup yet.
func (m *Manager) landOffered(ctx context.Context, r *run, q LandRequest, setup *ownLandSetup, offer LandResult, out string,
	record func(base, landed string) error) (LandResult, bool, error) {
	if m.cfg.landPush != nil {
		return m.cfg.landPush(ctx, q, offer)
	}
	if !setup.asked {
		s, err := m.ownLandChecks(ctx, r, q)
		if err != nil {
			return LandResult{}, false, err
		}
		*setup, setup.asked = s, true
	}
	return m.pushOffer(ctx, r, q, *setup, offer, out, record)
}

// landMoved is the base branch of a land whose checks failed on base, as the repository on record has it now, and
// whether it is somewhere else: the failure may be about that, and is no answer about the change
// (land_restart.go).
func (m *Manager) landMoved(ctx context.Context, r *run, failed LandResult) (LandResult, bool, error) {
	dir, err := os.MkdirTemp(landReceiptDir(r), "read-")
	if err != nil {
		return failed, false, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ctx, cancel := context.WithTimeout(ctx, landFetchTimeout)
	defer cancel()
	remote, g, err := m.landRemote(ctx, r, dir, false)
	if err != nil {
		return failed, false, err
	}
	tip, err := landTip(ctx, g, remote, r.st.Base)
	if err != nil || tip.Commit == failed.Base {
		return failed, false, err
	}
	return LandResult{Base: tip.Commit, Branch: tip.Branch}, true, nil
}

func (m *Manager) landBackoff(try int) time.Duration {
	if m.cfg.landWait != nil {
		return m.cfg.landWait(try)
	}
	return landBackoff(try)
}

func sleepFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return ctx.Err()
	}
}

// giveRunner puts this host's runner in the directory of a land.
func (m *Manager) giveRunner(dir *os.Root) error {
	from, err := os.Open(m.cfg.Binary)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	f, err := dir.OpenFile(landRunnerName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, from)
	return errors.Join(err, f.Close())
}
