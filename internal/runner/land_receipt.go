package runner

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Land receipts (README, V2 workflow runs, Land service). A host can get one run_container_land
// more than once: the server sends a command again when a host's stream comes back before its
// result was acknowledged, and a host client that restarted remembers nothing of the commands it
// ran. A land must never run twice for one request, so the host keeps a receipt for each, in the
// run's directory beside run.json: never in its io or work directories, which the container can
// write. A delivery takes the request's lock (an flock, so a second host client waits too), then:
//
//   - no receipt: it records the start, has the container make the commit ready, records that it
//     pushes, pushes it itself (land_push.go), and records the result, which it reports;
//   - a finished receipt: it reports the recorded result again, running nothing and deriving no
//     token (a replay);
//   - a started receipt with no result (a host client that stopped mid-land): it rejoins the
//     land's tracked attempt (attempt.go) if that still runs, or takes the result it left, and
//     records that. It starts nothing in the container again either way. A commit made ready meanwhile is
//     pushed, for no push of it can have started. When the attempt died nothing was pushed: only the host
//     pushes, and the receipt says when it starts. A land that an older host started, whose container pushed,
//     or one that nothing can say of, is uncertain;
//   - a pushing receipt with no result: it waits until that push is over, and reports the land uncertain,
//     with the commit it may have pushed: the server settles it by the branch (workflow, land_settle.go).
//     While the push may still run nothing is recorded, and the host vouches for nothing;
//   - a receipt bound to another command, commit or container, or one it cannot read: uncertain
//     too, and nothing runs.
//
// The receipt keeps no credential and no command output beyond the result's own fields.

// LandReceipt is what binds a land result to what it was run for: the request, run, command and
// container generation, the repository, branch, the reviewed commit and its attestation.
type LandReceipt struct {
	RequestID  int64  `json:"requestId"`
	CommandID  string `json:"commandId"`
	RunID      string `json:"runId"`
	Container  string `json:"container,omitempty"`
	Generation int    `json:"generation"`
	Repo       string `json:"repo"`
	Branch     string `json:"branch,omitempty"`
	Sha        string `json:"sha"`
	Attested   string `json:"attested,omitempty"`
	// Replayed: this answer is the recorded one, for a delivery after the first.
	Replayed bool `json:"replayed,omitempty"`
	// Settled: no delivery of this land runs anything on this host from now on, and the answer accounts
	// for every one before it (an uncertain one by saying that it cannot). It is so when the answer is in
	// the finished receipt, taken under the request's lock, or when a first delivery ended before it kept
	// one: any later delivery runs nothing without its receipt.
	Settled bool `json:"settled,omitempty"`
}

// LandRequest is one run_container_land: land Sha (rechecking unless its rebased tree is
// Attested's) for land request RequestID, delivered as command CommandID. Generation and Repo,
// when given, are the container generation and repository the server granted it for: a host whose
// container is another refuses it.
type LandRequest struct {
	RunID      string
	Sha        string
	Attested   string
	RequestID  int64
	CommandID  string
	Generation *int
	Repo       string
	Approval   *LandApproval // the sign-off approval it lands on; nil: nothing to compare
	// Redelivery: the server sent this command before (its delivery attempt is past the first). A
	// host that has no receipt of it, no record of the run, or another container than the one it
	// was granted for cannot tell whether the earlier delivery pushed: it reports the land
	// uncertain, and never runs it or mints its token.
	Redelivery bool
}

// Receipt states.
const (
	// landChecking: nothing of the land runs in the run's container yet, so nothing was pushed: its
	// commit's checks may be running in the setup it brings (ownLandChecks). Delivered again, it starts anew.
	landChecking = "checking"
	landStarted  = "started"
	// landPushing: the host pushes, or did when its client stopped.
	landPushing  = "pushing"
	landFinished = "finished"
)

// landRecord is a receipt as the host keeps it.
type landRecord struct {
	Version    int         `json:"version"`
	Binding    LandReceipt `json:"binding"`
	State      string      `json:"state"`
	StartedAt  time.Time   `json:"startedAt"`
	FinishedAt *time.Time  `json:"finishedAt,omitempty"`
	Result     *LandResult `json:"result,omitempty"`
	// Branch is the branch the finished land ran on, bound here rather than read back from Result. In
	// landPushing it is the one pushed to ("" from a host client from before it was kept).
	Branch string `json:"branch,omitempty"`
	// Offer: the host pushes, and the container only makes the commit ready; false for a land that an older
	// host started. Try is the try that started last.
	Offer bool `json:"offer,omitempty"`
	Try   int  `json:"try,omitempty"`
	// While a retry is in progress. The finished receipt uses Result.Earlier.
	Earlier CheckHistory `json:"earlier,omitempty"`
	// Base and Landed are, in landPushing, what is pushed and what it is on.
	Base   string `json:"base,omitempty"`
	Landed string `json:"landed,omitempty"`
	// Proven: the host that wrote this goes on to another try only once the branch was read and did not have the
	// last one's commit, so every try before Try is known to have pushed nothing. False from a host client from
	// before that, which took git's rejection alone for it.
	Proven bool `json:"proven,omitempty"`
	// Digest seals the rest (landRecordDigest): a receipt that does not match it is damaged, and is
	// trusted no more than one that cannot be read.
	Digest string `json:"digest"`
}

// landRecordVersion is the receipt format this host writes and trusts.
const landRecordVersion = 2

// unprovenTries says that rec, of a land the host pushes that has no result yet, had a try before its last that
// may have pushed.
func (rec landRecord) unprovenTries() bool {
	return rec.State != landFinished && rec.Offer && rec.Try > 1 && !rec.Proven
}

// olderAnswer is what the result l of an older host, or of an older runner that pushed by itself, still proves
// after so many tries (0: it does not say). Whichever try landed, a landed commit is on the branch. That nothing was
// pushed holds for a first try alone. And the base of a later one may have an earlier one's commit, so it is not
// named: the server would take a branch still there for one that never got it (workflow, land_settle.go).
func olderAnswer(l LandResult) LandResult {
	first := l.Attempts == 1
	switch {
	case l.Outcome == LandLanded || l.Outcome == LandAlreadyLanded || first && l.Outcome != LandPushFailed:
		return l
	case l.Outcome == LandUncertain:
		l.Base, l.Candidate = "", ""
		return l
	}
	was := l
	l = LandResult{Outcome: LandUncertain, Sha: was.Sha, Protocol: LandProtocol, Branch: was.Branch, Attempts: was.Attempts, Earlier: was.Earlier,
		Detail: "an older version answered that nothing was pushed (" + was.Outcome + "), and did not read the branch after each push: " +
			"it may have pushed. " + was.Detail}
	if first {
		l.Base = was.Base
	}
	return l
}

// landRecordDigest is the SHA-256 of rec's canonical JSON without its digest.
func landRecordDigest(rec landRecord) string {
	rec.Digest = ""
	b, _ := json.Marshal(rec)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var landCommandRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// landReceiptDir is where r's receipts live: its run directory, which is never mounted.
func landReceiptDir(r *run) string { return filepath.Join(r.dir, "land") }

func landRecordPath(dir string, request int64) string {
	return filepath.Join(dir, strconv.FormatInt(request, 10)+".json")
}

// readLandRecord reads a receipt: os.ErrNotExist when there is none, another error when it is not
// one.
func readLandRecord(path string) (landRecord, error) {
	var rec landRecord
	b, err := os.ReadFile(path)
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return rec, fmt.Errorf("the receipt is not JSON: %w", err)
	}
	switch {
	case rec.Version != landRecordVersion:
		return rec, fmt.Errorf("the receipt has version %d", rec.Version)
	case rec.State != landChecking && rec.State != landStarted && rec.State != landPushing && rec.State != landFinished:
		return rec, fmt.Errorf("the receipt has state %q", rec.State)
	case rec.State == landFinished && (rec.Result == nil || rec.Result.Outcome == ""):
		return rec, errors.New("the finished receipt has no result")
	case rec.Binding.RequestID <= 0 || !shaRE.MatchString(rec.Binding.Sha):
		return rec, errors.New("the receipt binds no request")
	case rec.Digest == "" || rec.Digest != landRecordDigest(rec):
		return rec, errors.New("the receipt does not match its digest: it was damaged")
	}
	if rec.State == landFinished {
		as := rec
		if !rec.Proven && rec.Result.Outcome == LandPushFailed && rec.Result.Refused == "" {
			known := *rec.Result
			known.Refused = landMoved // an older host kept no proof: that is for olderAnswer, below
			as.Result = &known
		}
		if why := replayProblem(as); why != "" {
			return rec, errors.New("the receipt's result is not consistent: " + why)
		}
		if !rec.Proven {
			l := olderAnswer(*rec.Result)
			rec.Result = &l
		}
	}
	return rec, nil
}

// replayProblem says what in a finished receipt's result cannot be replayed as it is ("" none): a
// result for another commit or branch than the receipt binds, one the host would not report as it
// is, or one that contradicts itself.
func replayProblem(rec landRecord) string {
	res := *rec.Result
	switch {
	case res.Sha != rec.Binding.Sha:
		return "its result is for another commit"
	case res.Branch != rec.Branch:
		return "its result names another branch than the receipt"
	case res.Protocol != LandProtocol:
		return "its result is not a current one"
	}
	if c := checkLandResult(res); c.Outcome != res.Outcome || c.Pushed != res.Pushed {
		return "its result is not one the host reports as it is"
	}
	rb := rec.Binding
	rb.Branch = rec.Branch
	res.Receipt = &rb
	return LandEvidenceProblem(res)
}

// writeLandRecord writes rec, durably, through a temporary file renamed into place.
func writeLandRecord(path string, rec landRecord) error {
	rec.Version, rec.Proven = landRecordVersion, true
	if rec.Result != nil {
		kept := *rec.Result
		kept.Receipt = nil
		// The checks' outcomes, not their output: no command log is kept beyond the result's text.
		kept.Checks = nil
		for _, c := range rec.Result.Checks {
			c.Output = ""
			kept.Checks = append(kept.Checks, c)
		}
		rec.Result = &kept
		rec.Branch = kept.Branch
	}
	rec.Digest = landRecordDigest(rec)
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeReceiptFile(path, b)
}

// writeReceiptFile writes b to path (0600), durably, through a temporary file renamed into place.
func writeReceiptFile(path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// lockFile takes an exclusive flock on path, waiting for it until ctx ends. The lock is the open
// file's: a second host client (or goroutine) opening the same path waits, and a holder that dies
// releases it.
func lockFile(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := waitFlock(ctx, f, syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// waitFlock takes an flock on f, shared or exclusive (how), waiting for it until ctx ends.
func waitFlock(ctx context.Context, f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return err
		}
		t := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Land lands q.Sha. `intelligence runner land`, in the container, rebases it on the base branch, rechecks
// unless the tree is attested's and runs the public checks on the rebased range; then the host checks
// what it made and pushes it (pushOffer), with a login no container gets. A base branch that moved
// meanwhile has both done again. It pushes at most once per request, under the request's receipt
// (above). Like Gate, it does not hold the run's lock.
//
// Its error is only for a request it cannot even take (malformed). Every other outcome is a
// result bound to q by its Receipt: LandNotRun when nothing ran, LandUncertain when a push may have
// happened and nothing proves it.
func (m *Manager) Land(ctx context.Context, q LandRequest) (LandResult, error) {
	if !runIDRE.MatchString(q.RunID) || !shaRE.MatchString(q.Sha) || (q.Attested != "" && !shaRE.MatchString(q.Attested)) ||
		q.RequestID <= 0 || !landCommandRE.MatchString(q.CommandID) {
		return LandResult{}, errors.New("a land needs a run, a commit's id, a request and its command")
	}
	b := LandReceipt{RequestID: q.RequestID, CommandID: q.CommandID, RunID: q.RunID, Repo: q.Repo, Sha: q.Sha, Attested: q.Attested}
	if q.Generation != nil {
		b.Generation = *q.Generation
	}
	notRun := func(why string) LandResult {
		rb := b
		return LandResult{Outcome: LandNotRun, Sha: q.Sha, Protocol: LandProtocol, Detail: why, Receipt: &rb}
	}
	// before is notRun before there is a receipt. Of a first delivery it is settled: one after it finds no
	// receipt, and runs nothing.
	before := func(why string) LandResult {
		res := notRun(why)
		res.Receipt.Settled = !q.Redelivery
		return res
	}
	// lost is a redelivery's answer when the host no longer has what the first delivery left: it
	// may have pushed, and nothing here can say.
	lost := func(why string, inFlight bool) LandResult {
		rb := b
		return LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol, InFlight: inFlight, Receipt: &rb,
			Detail: "this land was delivered before, and " + why + ": an earlier delivery may have pushed, and nothing ran again"}
	}
	r := m.get(q.RunID)
	if r == nil {
		if q.Redelivery {
			return lost("the host has no record of the run any more", false), nil
		}
		return before("the run has no container on this host: nothing ran"), nil
	}
	if r.st.Repo == "" {
		if q.Redelivery {
			return lost("the run's record on this host has no repository", false), nil
		}
		return before(ErrNoCheckout.Error() + ": nothing ran"), nil
	}
	b.Container, b.Repo = r.st.Container, r.st.Repo
	if q.Generation == nil {
		b.Generation = r.st.Generation
	}
	switch {
	case q.Redelivery && q.Generation != nil && *q.Generation != r.st.Generation:
		return lost(fmt.Sprintf("this host now runs the run's container generation %d, not %d", r.st.Generation, *q.Generation), false), nil
	case q.Redelivery && q.Repo != "" && q.Repo != r.st.Repo:
		return lost("this host's container is now of another repository", false), nil
	case q.Generation != nil && *q.Generation != r.st.Generation:
		return before(fmt.Sprintf("the land was granted for the run's container generation %d, and this host runs generation %d: nothing ran",
			*q.Generation, r.st.Generation)), nil
	case q.Repo != "" && q.Repo != r.st.Repo:
		return before("the land was granted for another repository than this container's: nothing ran"), nil
	}
	dir := landReceiptDir(r)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		if q.Redelivery {
			return lost("the host cannot reach its receipts ("+err.Error()+")", true), nil
		}
		return before("the host could not keep the land's receipt: " + err.Error()), nil
	}
	unlock, err := lockFile(ctx, filepath.Join(dir, strconv.FormatInt(q.RequestID, 10)+".lock"))
	if err != nil {
		// Another delivery of this land holds the lock still: it may be landing now.
		res := LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol, InFlight: true, Receipt: &b,
			Detail: "another delivery of this land was still running on this host when this one ran out of time: it may push"}
		return res, nil
	}
	defer unlock()
	path := landRecordPath(dir, q.RequestID)
	ioDir := filepath.Join(r.dir, "io")
	dirName := attemptDirName(attemptKindLand, q.CommandID)
	out := filepath.Join(ioDir, dirName)
	legacyDirName := fmt.Sprintf("land-%d-%s", q.RequestID, q.Sha)
	offered, try := true, 1
	var earlier CheckHistory
	finish := func(started time.Time, res LandResult) LandResult {
		if res.Outcome == LandUncertain {
			res.Branch = cmp.Or(res.Branch, r.st.Base) // else the server would ask the default branch for it
		}
		if res.Outcome == LandNotRun {
			res.Attempts = cmp.Or(res.Attempts, try) // that it was the first is proof without a settled receipt, too
		}
		if offered {
			// With host pushes the guest runs just one try per invocation.
			res.Earlier = earlier
		}
		rb := b
		if res.Branch != "" {
			rb.Branch = res.Branch
		}
		res.Receipt = &rb
		at := time.Now().UTC()
		if err := writeLandRecord(path, landRecord{Binding: b, State: landFinished, StartedAt: started, FinishedAt: &at, Result: &res}); err != nil {
			m.cfg.Logf("runner: run %s: keeping land request %d's receipt: %v", q.RunID, q.RequestID, err)
		} else {
			rb.Settled = true // a receipt that is still checking starts the land anew
		}
		return res
	}
	var setup ownLandSetup // of the land this delivery starts
	record := func(started time.Time, state string) error {
		return writeLandRecord(path, landRecord{Binding: b, State: state, StartedAt: started, Offer: true, Try: try, Earlier: earlier})
	}
	// died is how a land ended whose attempt in the container is over with no answer, or with one that is none.
	died := func(started time.Time, why string) LandResult {
		if offered {
			return finish(started, notRun(why+": only the host pushes, and it had not started to, so nothing was pushed"))
		}
		return finish(started, LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol,
			Detail: why + ": the land may have pushed before it stopped, and nothing ran again"})
	}
	var runTry func(started time.Time, older bool) (LandResult, error)
	finishOutcome := func(started time.Time, outcome attemptOutcome, replayed bool) (LandResult, error) {
		removeAttemptToken(ioDir, dirName)
		l, lerr := ReadLandResult(out)
		if !offered && lerr == nil && l.Attempts != 1 {
			l = olderAnswer(l)
		}
		if offered && lerr == nil && outcome.ExitCode == 0 && l.Sha == q.Sha {
			var res LandResult
			var err error
			moved, settled, failed := false, false, ""
			switch l.Outcome {
			case LandReady, LandAlreadyLanded:
				settled = true
				res, moved, err = m.landOffered(ctx, r, q, &setup, l, dirName, func(branch, base, landed string) error {
					return writeLandRecord(path, landRecord{Binding: b, State: landPushing, StartedAt: started, Offer: true, Try: try,
						Branch: branch, Base: base, Landed: landed, Earlier: earlier})
				})
			case LandChecksFailed, LandPublicFailed:
				var rerr error
				if res, moved, rerr = m.landMoved(ctx, r, l); rerr != nil {
					m.cfg.Logf("runner: run %s: whether the base branch moved under land request %d's checks: %v", q.RunID, q.RequestID, rerr)
					err = ctx.Err() // else the failure stands
				}
				settled, failed = moved || err != nil, failedMeanwhile(Redact(l.Detail))
			case LandLanded, LandUncertain, LandPushFailed:
				cleanupAttempt(r, attemptKindLand, q.CommandID)
				r.awaitChecksOver(ctx, dirName)
				return finish(started, notRun("the runner reported a push, and only the host pushes: nothing was pushed")), nil
			}
			if settled {
				if err != nil && errors.Is(ctx.Err(), context.Canceled) {
					return LandResult{}, ctx.Err() // before any push: what the runner left stays for the next delivery
				}
				again := moved && try < DefaultLandTries
				// A moved base can leave only the new tip in res. Take the
				// diagnostics from this try before recording the next one.
				if moved && (again || len(res.Checks) == 0) {
					earlier = earlier.withLandTry(try, l)
				}
				if again {
					try++
					// Nothing of the land runs or was pushed until the next try starts.
					if err := record(started, landChecking); err != nil {
						return finish(started, notRun("the host could not record the land's next try: "+err.Error())), nil
					}
				}
				cleanupAttempt(r, attemptKindLand, q.CommandID)
				r.awaitChecksOver(ctx, dirName)
				if err != nil {
					return finish(started, notRun(redactOutput(err.Error()))), nil
				}
				if again {
					if err := sleepFor(ctx, m.landBackoff(try-1)); err != nil {
						if errors.Is(err, context.Canceled) {
							return LandResult{}, err // the next delivery goes on from the receipt
						}
						return finish(started, notRun("the land ran out of time before its next try: "+err.Error())), nil
					}
					return runTry(started, false)
				}
				res.Sha, res.Attempts = q.Sha, try
				if res.Protocol = LandProtocol; moved {
					res.gaveUp(res.Branch, DefaultLandTries, failed)
				}
				return finish(started, checkLandResult(res)), nil
			}
			l.Attempts = try
		}
		cleanupAttempt(r, attemptKindLand, q.CommandID)
		r.awaitChecksOver(ctx, dirName)
		uncertain := func(why string) LandResult {
			res := died(started, why)
			if replayed && res.Receipt != nil {
				res.Receipt.Replayed = true
			}
			return res
		}
		if outcome.ExitCode != 0 {
			if lerr == nil && l.Outcome == LandNotRun && l.Protocol >= LandProtocol && l.Sha == q.Sha {
				res := finish(started, notRun("the runner stopped before any push: "+Redact(l.Detail)))
				if replayed && res.Receipt != nil {
					res.Receipt.Replayed = true
				}
				return res, nil
			}
			return uncertain(fmt.Sprintf("the runner could not land (exit %d): %s", outcome.ExitCode, lastLines(Redact(outcome.Output), 20))), nil
		}
		if lerr != nil {
			return uncertain("the runner left no land result (" + lerr.Error() + ")"), nil
		}
		if l.Sha != q.Sha {
			return uncertain(fmt.Sprintf("the runner reported landing %s, not %s", short(l.Sha), short(q.Sha))), nil
		}
		took := checkLandResult(l)
		if offered && took.Outcome == LandUncertain {
			return died(started, "the runner's result contradicts itself"), nil
		}
		res := finish(started, setup.explain(took))
		if replayed && res.Receipt != nil {
			res.Receipt.Replayed = true
		}
		return res, nil
	}
	// checkLandMaybeInFlight performs a fresh liveness probe after a launch/wait error and returns
	// true unless death is positively confirmed. Unknown or live state keeps InFlight=true and
	// preserves the attempt dir/token so we never release the land lease early or kill live work.
	checkLandMaybeInFlight := func(started time.Time, werr error, replayed bool, verb string) (LandResult, error) {
		if errors.Is(ctx.Err(), context.Canceled) {
			return LandResult{}, ctx.Err()
		}
		if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
			return finishOutcome(started, outcome, replayed)
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		inFlight := true
		pid, perr := readAttemptIntIn(ioDir, dirName, attemptPIDFile)
		if perr == nil && pid > 1 {
			st, _ := m.attemptAlive(cctx, r.st.Container, pid, attemptMarker(attemptKindLand, q.CommandID))
			switch st {
			case attemptAliveNo:
				if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
					return finishOutcome(started, outcome, replayed)
				}
				inFlight = false
			case attemptAliveUnknown:
				if running, rerr := m.cfg.Engine.Running(cctx, r.st.Container); rerr == nil && !running {
					if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
						return finishOutcome(started, outcome, replayed)
					}
					inFlight = false
				}
			case attemptAliveYes:
			}
		} else {
			if running, rerr := m.cfg.Engine.Running(cctx, r.st.Container); rerr == nil && !running {
				if outcome, ok := readAttemptOutcomeIn(ioDir, dirName); ok {
					return finishOutcome(started, outcome, replayed)
				}
				inFlight = false
			}
		}
		if !inFlight {
			cleanupAttempt(r, attemptKindLand, q.CommandID)
			return died(started, verb+" ("+Redact(werr.Error())+")"), nil
		}
		res := LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol, InFlight: true,
			Detail: verb + " (" + Redact(werr.Error()) + "): the land may have pushed before it stopped, and nothing ran again"}
		return finish(started, res), nil
	}
	// runTry has the container make the commit ready, and the host push it. older: with this host's runner, for
	// a container whose own knows no such land.
	runTry = func(started time.Time, older bool) (LandResult, error) {
		if err := record(started, landStarted); err != nil {
			res := notRun("the host could not record the land's start: " + err.Error())
			res.Attempts = try
			res.Earlier = earlier
			return res, nil
		}
		unlockKind, err := lockFile(ctx, attemptLockPath(r, attemptKindLand))
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return LandResult{}, ctx.Err()
			}
			return finish(started, notRun("the container's land lock: "+err.Error())), nil
		}
		kindLocked := true
		releaseKind := func() {
			if kindLocked {
				kindLocked = false
				unlockKind()
			}
		}
		defer releaseKind()
		if err := m.stopPriorAttempts(ctx, r, attemptKindLand, q.CommandID); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return LandResult{}, ctx.Err()
			}
			return finish(started, notRun("stopping a prior land attempt: "+Redact(err.Error()))), nil
		}
		var env []string
		var hold *checkHold
		if setup.own { // its checks ran elsewhere: what the runner still builds is the base branch's, in the run's setup
			env = r.checkEnv()
		} else if env, hold, err = m.checkEnvironmentFor(ctx, r, q.Sha); err != nil {
			return finish(started, notRun("the environment of the land's checks: "+redactOutput(err.Error()))), nil
		}
		following := false
		defer func() {
			if !following {
				m.endChecks(ctx, r, hold)
			}
		}()
		var approvalBytes []byte
		if q.Approval != nil {
			var err error
			approvalBytes, err = json.Marshal(q.Approval)
			if err != nil {
				return finish(started, notRun("the land's approval: "+err.Error())), nil
			}
		}
		var checkedBytes []byte
		if setup.checked != nil {
			if checkedBytes, err = json.Marshal(setup.checked); err != nil {
				return finish(started, notRun("the land's checks: "+err.Error())), nil
			}
		}
		ioRoot, subRoot, dirInfo, err := prepareAttemptDir(ioDir, dirName)
		if err != nil {
			return finish(started, notRun("the land's out directory: "+err.Error())), nil
		}
		closeRoots := func() {
			_ = subRoot.Close()
			_ = ioRoot.Close()
		}
		meta := attemptMeta{Kind: attemptKindLand, CommandID: q.CommandID, Container: r.st.Container, Sha: q.Sha, StartedAt: m.now().UTC(), Services: hold != nil}
		if err := writeAttemptMeta(attemptMetaPath(r, attemptKindLand, q.CommandID), meta); err != nil {
			closeRoots()
			removeAttemptDirSafe(ioDir, dirName, true)
			return finish(started, notRun("the land's attempt metadata: "+err.Error())), nil
		}
		runner := "intelligence"
		if older {
			runner = filepath.Join(attemptContainerDir(attemptKindLand, q.CommandID), landRunnerName)
			if err := m.giveRunner(subRoot); err != nil {
				closeRoots()
				cleanupAttempt(r, attemptKindLand, q.CommandID)
				return finish(started, notRun("the land's runner: "+err.Error())), nil
			}
		}
		if len(approvalBytes) > 0 {
			if err := writeRootFileAtomic(subRoot, LandApprovalName, approvalBytes, 0o600); err != nil {
				closeRoots()
				cleanupAttempt(r, attemptKindLand, q.CommandID)
				return finish(started, notRun("the land's approval: "+err.Error())), nil
			}
		}
		if len(checkedBytes) > 0 {
			if err := writeRootFileAtomic(subRoot, LandChecksName, checkedBytes, 0o600); err != nil {
				closeRoots()
				cleanupAttempt(r, attemptKindLand, q.CommandID)
				return finish(started, notRun("the land's checks: "+err.Error())), nil
			}
		}
		if err := verifyAttemptDirUnchanged(ioRoot, dirName, dirInfo); err != nil {
			closeRoots()
			cleanupAttempt(r, attemptKindLand, q.CommandID)
			return finish(started, notRun("the land's out directory was tampered with: "+err.Error())), nil
		}
		closeRoots()
		argv := []string{runner, "runner", "land", "--sha", q.Sha, "--push", "host"}
		var vars []string
		if setup.tried != "" {
			vars = append(vars, LandEnvironmentEnv+"="+setup.tried)
		}
		if setup.shown != "" {
			vars = append(vars, LandSignoffEnv+"="+setup.shown)
		}
		if len(checkedBytes) > 0 {
			vars = append(vars, LandChecksEnv+"="+fileSum(checkedBytes))
		}
		if dl, ok := ctx.Deadline(); ok {
			vars = append(vars, LandDeadlineEnv+"="+strconv.FormatInt(dl.Unix(), 10))
		}
		if q.Attested != "" {
			argv = append(argv, "--attested", q.Attested)
		}
		argv = append(argv, "--out", attemptContainerDir(attemptKindLand, q.CommandID))
		following = true
		m.followChecks(r, hold, meta)
		if err := m.launchAttempt(ctx, r, attemptKindLand, q.CommandID, withVars(argv, append(vars, env...))); err != nil {
			return checkLandMaybeInFlight(started, err, false, "running the land in the container failed")
		}
		if err := m.waitAttemptStarted(ctx, ioDir, dirName); err != nil {
			return checkLandMaybeInFlight(started, err, false, "running the land in the container failed")
		}
		releaseKind()
		outcome, err := m.waitAttempt(ctx, r, meta, dirName)
		if err != nil {
			return checkLandMaybeInFlight(started, err, false, "running the land in the container failed")
		}
		if !older && m.cfg.Binary != "" && outcome.ExitCode == 2 && strings.Contains(outcome.Output, "usage: intelligence runner land") {
			// A container started before hosts pushed keeps that runner: this host's own makes the commit ready there.
			if err := record(started, landChecking); err != nil {
				return finish(started, notRun("the host could not record the land's next try: "+err.Error())), nil
			}
			cleanupAttempt(r, attemptKindLand, q.CommandID)
			r.awaitChecksOver(ctx, dirName)
			return runTry(started, true)
		}
		return finishOutcome(started, outcome, false)
	}
	rec, rerr := readLandRecord(path)
	if rerr == nil && rec.Binding == b {
		earlier = rec.Earlier
	}
	anew := rerr == nil && rec.Binding == b && rec.State == landChecking && !rec.unprovenTries()
	switch {
	case anew:
		try = max(rec.Try, 1)
	case rerr != nil && !errors.Is(rerr, os.ErrNotExist):
		// A receipt it cannot read: a land may have run under it. Nothing runs again.
		res := LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol, Receipt: &b,
			Detail: "the host's receipt of this land cannot be read (" + rerr.Error() + "): a delivery may have pushed, and nothing ran again"}
		return res, nil
	case rerr == nil && rec.Binding != b:
		res := LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol, Receipt: &b,
			Detail: fmt.Sprintf("the host's receipt of land request %d is bound to another command, commit or container: a delivery may have pushed, and nothing ran again",
				q.RequestID)}
		return res, nil
	case rerr == nil && rec.State == landFinished && rec.Result != nil:
		res := *rec.Result
		rb := b
		if res.Outcome == LandUncertain {
			res.Branch = cmp.Or(res.Branch, r.st.Base) // as finish has it, which an older host did not
		}
		rb.Branch, rb.Replayed, rb.Settled = res.Branch, true, true // the branch the receipt binds
		res.Receipt = &rb
		return res, nil
	case rerr == nil && rec.State == landPushing:
		// The host client stopped while it pushed. Its git may still be at it, and holds the lock until it ends.
		inFlight := false
		if unlockPush, err := lockFile(ctx, landPushLock(r, q.RequestID)); err != nil {
			inFlight = true
		} else {
			unlockPush()
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return LandResult{}, ctx.Err()
		}
		res := LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol, InFlight: inFlight, Branch: cmp.Or(rec.Branch, r.st.Base), Attempts: rec.Try,
			Detail: fmt.Sprintf("an earlier delivery of this land was pushing %s when its host client stopped, and never recorded how that ended: "+
				"it may have pushed, and nothing ran again", short(rec.Landed))}
		if res.Base = rec.Base; shaRE.MatchString(rec.Base) && shaRE.MatchString(rec.Landed) && rec.Landed != rec.Base {
			res.Candidate = rec.Landed // every try before this one is known not to have arrived (pushEnded)
		}
		if rec.unprovenTries() {
			res = olderAnswer(res)
			res.Detail += ". So may a try before that one, which the older host client took for refused without reading the branch"
		}
		if inFlight {
			// Not the last word: a later delivery waits for that push again.
			rb := b
			rb.Branch = res.Branch
			res.Receipt, res.Earlier = &rb, earlier
			return res, nil
		}
		cleanupAttempt(r, attemptKindLand, q.CommandID)
		return finish(rec.StartedAt, res), nil
	case rerr == nil && rec.unprovenTries():
		// Nothing goes on from here, for an earlier try may have pushed. What the last one left in the container
		// cannot push: it is stopped, or the next land stops it.
		if err := m.terminateAttempt(ctx, r, attemptKindLand, q.CommandID, dirName); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return LandResult{}, ctx.Err()
			}
			m.cfg.Logf("runner: run %s: stopping land request %d in the container: %v", q.RunID, q.RequestID, err)
		}
		return finish(rec.StartedAt, LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol, Attempts: rec.Try,
			Detail: fmt.Sprintf("an older host client stopped at try %d of this land, and had gone on from the try before without reading the branch: "+
				"that one may have pushed, and nothing ran again", rec.Try)}), nil
	case rerr == nil:
		offered, try = rec.Offer, max(rec.Try, 1)
		// Started and never finished: check whether the tracked attempt in the container already
		// completed or is still running so a host restart rejoins it without minting a new token
		// or running a duplicate land.
		st, meta, outcome, ierr := m.inspectAttempt(ctx, r, attemptKindLand, q.CommandID, q.Sha)
		if ierr != nil || st == attemptStateUnknown {
			if errors.Is(ctx.Err(), context.Canceled) {
				return LandResult{}, ctx.Err()
			}
			why := "could not verify whether the land is still running"
			if ierr != nil {
				why = Redact(ierr.Error())
			}
			res := LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol, InFlight: true,
				Detail: "rejoining the land in the container failed (" + why + "): the land may have pushed and may still be running. Nothing ran again"}
			return finish(rec.StartedAt, res), nil
		}
		switch st {
		case attemptStateFinished:
			return finishOutcome(rec.StartedAt, outcome, q.Redelivery)
		case attemptStateRunning:
			outcome, werr := m.waitAttempt(ctx, r, meta, dirName)
			if werr == nil {
				return finishOutcome(rec.StartedAt, outcome, q.Redelivery)
			}
			return checkLandMaybeInFlight(rec.StartedAt, werr, q.Redelivery, "rejoining the land in the container failed")
		case attemptStateDead:
			cleanupAttempt(r, attemptKindLand, q.CommandID)
			return died(rec.StartedAt, fmt.Sprintf("an earlier delivery of this land started on this host at %s and exited without recording its outcome",
				rec.StartedAt.UTC().Format(time.RFC3339))), nil
		case attemptStateNone, attemptStateUnknown:
			// Older host or untracked delivery: leave no credential behind, run nothing.
			removeAttemptToken(ioDir, dirName)
			removeAttemptToken(ioDir, legacyDirName)
			cleanupAttempt(r, attemptKindLand, q.CommandID)
			if offered { // the host client stopped before the container had it
				return died(rec.StartedAt, fmt.Sprintf("an earlier delivery of this land started on this host at %s and left nothing in the container",
					rec.StartedAt.UTC().Format(time.RFC3339))), nil
			}
			res := LandResult{Outcome: LandUncertain, Sha: q.Sha, Protocol: LandProtocol, InFlight: true,
				Detail: fmt.Sprintf("an earlier delivery of this land started on this host at %s and its outcome was never recorded: "+
					"it may have pushed, and may still be running. Nothing ran again", rec.StartedAt.UTC().Format(time.RFC3339))}
			return finish(rec.StartedAt, res), nil
		}
	}
	if q.Redelivery && !anew {
		// No receipt, yet the server sent it before: the first delivery's receipt is gone (or it
		// never reached this host, which nothing here can tell apart). Record that, run nothing.
		removeAttemptToken(ioDir, dirName)
		removeAttemptToken(ioDir, legacyDirName)
		now := time.Now().UTC()
		return finish(now, lost("this host has no receipt of it", true)), nil
	}
	started := time.Now().UTC()
	if err := record(started, landChecking); err != nil {
		res := notRun("the host could not record the land's start: " + err.Error())
		res.Attempts = try
		res.Earlier = earlier
		return res, nil
	}
	// Whether the environment file it lands passed a try, and was shown at the sign-off: the server's
	// record, not the container's word. Asked before there is a token or a service, so a refusal leaves none.
	setup, err = m.ownLandChecks(ctx, r, q)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return LandResult{}, ctx.Err()
		}
		return finish(started, notRun(redactOutput(err.Error()))), nil
	}
	setup.asked = true
	return runTry(started, false)
}

// checkLandResult takes a runner's result as the host reports it. An older runner's (no Protocol)
// landed outcome did not say whether it pushed: it pushed only when it landed a commit other than
// its base, with the range between them; any other landed outcome of it is uncertain. A result
// whose fields do not fit its outcome is uncertain too, never landed.
func checkLandResult(l LandResult) LandResult {
	bad := func(why string) LandResult {
		return LandResult{Outcome: LandUncertain, Sha: l.Sha, Protocol: LandProtocol, Attempts: l.Attempts, Base: l.Base, Branch: l.Branch,
			Detail: "the runner's result is not a complete land (" + why + "): it may have pushed"}
	}
	if l.Protocol < LandProtocol {
		l.Protocol = LandProtocol
		if l.Outcome == LandLanded {
			if !shaRE.MatchString(l.Base) || !shaRE.MatchString(l.Landed) || l.Landed == l.Base || l.Range != l.Base+".."+l.Landed {
				return bad("an older runner's landed result with no range of its own")
			}
			l.Pushed = true
			if !l.Rechecked && l.RecheckSkipped == "" {
				// An older runner recorded no reason; say so rather than leave the receipt incomplete.
				l.RecheckSkipped = "an older runner did not record why it did not recheck"
			}
		}
	}
	if why := LandEvidenceProblem(l); why != "" {
		return bad(why)
	}
	switch l.Outcome {
	case LandLanded:
		switch {
		case !l.Pushed:
			return bad("landed without a push")
		case !shaRE.MatchString(l.Base) || !shaRE.MatchString(l.Landed) || l.Landed == l.Base:
			return bad("no landed commit apart from its base")
		case l.Range != l.Base+".."+l.Landed:
			return bad("its range is not base..landed")
		}
	case LandAlreadyLanded:
		if l.Pushed || l.Landed != l.Sha || l.Range != "" || !shaRE.MatchString(l.Base) {
			return bad("a no-op that claims a push or a range")
		}
	case LandConflict, LandChecksFailed, LandPublicFailed, LandPushFailed, LandEquivalent, LandReviewNeeded, LandPatchChanged, LandUncertain, LandNotRun:
		if l.Pushed {
			return bad(l.Outcome + " with a push")
		}
		l.Landed, l.Deploy = "", nil
	default:
		return bad("unknown outcome " + strconv.Quote(l.Outcome))
	}
	return l
}

// LandEvidenceProblem says what in a current-protocol land result contradicts itself ("" none):
// the host and the server both refuse to take such a result as a land, or as proof nothing was
// pushed. A land that ran tried at least once; only an uncertain one can still be in flight; a
// land did not both recheck and skip the recheck; a passing check exited 0; and a landed one
// rechecked with at least one required check, every one of which passed, or says why it did not
// recheck. Optional checks may fail, and a recheck may hold only optional ones.
func LandEvidenceProblem(l LandResult) string {
	switch {
	case l.Files < 0:
		return "a negative number of files"
	case l.Attempts < 0:
		return "a negative number of tries"
	case l.Branch != "" && !ValidBranch(l.Branch):
		return "an invalid branch name"
	case l.Outcome != LandLanded && (l.Pushed || l.Range != "" || l.Files != 0 || l.Deploy != nil):
		return "a " + l.Outcome + " result with a push, a range, files or a deploy"
	case l.Outcome != LandLanded && l.Outcome != LandAlreadyLanded && l.Landed != "":
		return "a " + l.Outcome + " result with a landed commit"
	case l.Outcome == LandPushFailed && l.Refused != landMoved && !remoteRefused(l.Refused):
		return "a failed push that nothing proves was refused"
	case l.Outcome != LandPushFailed && l.Refused != "":
		return "a " + l.Outcome + " result with a refused push"
	case l.Candidate != "" && l.Outcome != LandUncertain:
		return "a " + l.Outcome + " result with a commit it may have pushed"
	case l.Candidate != "" && (!shaRE.MatchString(l.Candidate) || !shaRE.MatchString(l.Base) || l.Candidate == l.Base):
		return "a commit it may have pushed that is none, or has no base"
	}
	for _, c := range l.Checks {
		switch {
		case c.Name == "":
			return "a check outcome with no name"
		case c.Result != GatePass && c.Result != GateFail && c.Result != GateTimeout && c.Result != GateSkipped && c.Result != GateError:
			return fmt.Sprintf("check %q has an unknown result %q", c.Name, c.Result)
		}
	}
	if l.InFlight && l.Outcome != LandUncertain {
		return "a finished " + l.Outcome + " result says it may still be in flight"
	}
	switch l.Outcome {
	case LandLanded, LandAlreadyLanded, LandConflict, LandChecksFailed, LandPublicFailed, LandPushFailed, LandEquivalent, LandReviewNeeded, LandPatchChanged:
		if l.Attempts < 1 {
			return "no attempt"
		}
	}
	if l.Check == nil && (l.Outcome == LandReviewNeeded || l.Outcome == LandPatchChanged) {
		return "a " + l.Outcome + " result with no comparison"
	}
	if l.Check != nil {
		if want, _ := l.Check.Verdict(); (l.Outcome == LandReviewNeeded && want != LandRuleReview) || (l.Outcome == LandPatchChanged && want != LandRuleSignoff) ||
			(l.Outcome == LandLanded && want != LandRuleLand) {
			return "a " + l.Outcome + " result whose comparison says " + want
		}
	}
	if l.Receipt != nil && l.Receipt.Branch != l.Branch {
		return "its receipt names another branch than its result"
	}
	if l.Rechecked && l.RecheckSkipped != "" {
		return "it both rechecked and skipped the recheck"
	}
	for _, c := range l.Checks {
		if c.Result == GatePass && c.ExitCode != 0 {
			return fmt.Sprintf("check %q passed with exit code %d", c.Name, c.ExitCode)
		}
	}
	if l.Outcome != LandLanded {
		return ""
	}
	if !l.Rechecked && l.RecheckSkipped == "" {
		return "no recheck, and no reason it skipped one"
	}
	ran := 0
	for _, c := range l.Checks {
		if c.Required && c.Result != GatePass {
			return fmt.Sprintf("required check %q is %s", c.Name, c.Result)
		}
		if c.Result != GateSkipped {
			ran++
		}
	}
	// A recheck runs the repository's non-public checks, which may all be optional: it needs their
	// outcomes, not a required one.
	if l.Rechecked && ran == 0 {
		return "it rechecked with no check's outcome"
	}
	return ""
}
