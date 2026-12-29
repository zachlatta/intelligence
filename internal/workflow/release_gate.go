package workflow

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// Whether the merge queue may land (README, Merge queue). Everything that acts on a release asks here.
// A server is set up for releases by BindReleases; that alone changes nothing. The mode is land only
// while the setting and the repository's file both say so, the queue is not stopped, and the owner
// confirmed this very setup, on /queue with their password. The confirmation is sealed with the
// server's key, so no SQL, migration, file or older server makes one.

type ReleaseGate string

const (
	ReleasesOff      ReleaseGate = "off" // every run lands as if no release host were set up
	ReleasesLand     ReleaseGate = "land"
	ReleasesDraining ReleaseGate = "draining" // off, but a release that was sent is still followed. Nothing new starts
)

// sharedLeaseWait is how long an ordinary land waits for what the queue's release host has to say, or for
// another worktree's reservation, before it goes on without the shared lease. It waits as long as it takes
// for a push, a deploy or a watch that goes on.
const sharedLeaseWait = 10 * time.Minute

type ReleaseHost struct {
	Name   string
	Signer *fleet.TrainSigner
}

// ReleaseSettings is the server's own word on where releases go. The owner confirms Binding and Policy of
// it: a change of the App, the branch, a host's key or the rules ends their confirmation, while Members and
// Walled do not.
type ReleaseSettings struct {
	Account int64
	Repo    string // github.com/<owner>/<name>, lower case
	Branch  string
	AppID   string // the release App's id, which is no secret
	Rules   runner.ReleaseRules
	Hosts   []ReleaseHost                 // in order of preference
	Members map[string]*fleet.TrainSigner // by host with runs: it may say how a run's checkout stands
	// Walled: the checks can reach nothing of their host's user. Plain checks (runner.PlainTrainChecks) are
	// not, and then only some runs' changes are taken (admits).
	Walled bool
}

// Binding names this setup, as the secret broker names its own (secretbroker.ReleaseBinding).
func (s ReleaseSettings) Binding() string {
	keys := map[string]ed25519.PublicKey{}
	for _, h := range s.Hosts {
		if h.Signer != nil && len(h.Signer.Key) == ed25519.PrivateKeySize {
			keys[h.Name] = ed25519.PublicKey(h.Signer.Key[ed25519.PrivateKeySize-ed25519.PublicKeySize:])
		}
	}
	return secretbroker.ReleaseBinding(s.AppID, s.Account, s.Repo, s.Branch, keys)
}

// Policy is a checksum of the rules. Any change of them, also one that only makes them stricter, ends the
// owner's confirmation.
func (s ReleaseSettings) Policy() string { return runner.TrainDigest(s.Rules) }

// BindReleases sets the engine up for releases of one repository. Call it once per repository,
// with Version set and before any request or background work. lifetime ends the work of releases.
func (e *Engine) BindReleases(lifetime context.Context, s ReleaseSettings) error {
	k := queueRepo{s.Account, s.Repo}
	switch {
	case lifetime == nil || s.Account <= 0 || !queueRepoRe.MatchString(s.Repo) || s.AppID == "" || s.Branch != s.Rules.Branch || len(s.Hosts) == 0:
		return errors.New("the release settings are not complete")
	case e.trains != nil && e.hasBinding(k):
		return errors.New("releases are set up already")
	}
	all := make([]trainBinding, 0, len(s.Hosts))
	for _, h := range s.Hosts {
		b := trainBinding{host: runner.TrainHost{Name: h.Name, Remote: s.Repo, Rules: s.Rules}, signer: h.Signer}
		if slices.ContainsFunc(all, func(o trainBinding) bool { return o.host.Name == h.Name }) {
			return fmt.Errorf("release host %s is named twice", h.Name)
		}
		if h.Signer == nil || len(h.Signer.Key) != ed25519.PrivateKeySize || !(trainAuthority{host: b.host, signer: b.signer}).bound(k, e.Version) {
			return fmt.Errorf("the signer of release host %s does not fit the release settings", h.Name)
		}
		all = append(all, b)
	}
	if e.trains == nil {
		e.trains = map[queueRepo]trainAuthority{}
	}
	e.trains[k] = trainAuthority{
		sampling: new(trainSampling), workers: new(sync.WaitGroup), lifetime: lifetime, since: e.Now(),
		host: all[0].host, signer: all[0].signer, others: all[1:], members: s.Members, binding: s.Binding(), policy: s.Policy(), walled: s.Walled,
	}
	return nil
}

func (e *Engine) hasBinding(k queueRepo) bool {
	_, ok := e.trains[k]
	return ok
}

// WaitReleases has no more work of releases start, and waits for what runs to end. End their lifetime and the hosts' streams first:
// a host's message can start more of it.
func (e *Engine) WaitReleases(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, a := range e.trains {
			if a.sampling != nil {
				a.sampling.close()
				a.sampling.passes.Wait()
			}
			if a.workers != nil {
				a.workers.Wait()
			}
		}
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ContainerReleaseBinding computes the deterministic binding digest for a DB-sealed V2 container
// release authority (zero RELEASE_* env vars).
func ContainerReleaseBinding(account int64, repo, branch, appID string) string {
	return runner.TrainDigest([]any{"v2 container release v1", account, repo, branch, appID})
}

// releasesBound says whether this server is set up for releases at all.
func (e *Engine) releasesBound() bool { return len(e.trains) > 0 || e.ContainerReleases }

// binding is k's legacy BindReleases setup, whatever the mode. What acts on a release asks
// releases (or authority) instead.
func (e *Engine) binding(k queueRepo) (trainAuthority, bool) {
	a, ok := e.trains[k]
	return a, ok
}

// containerAuthority dynamically constructs a walled V2 container release authority from k's
// persisted repo_queue_settings row when ContainerReleases is enabled and no legacy e.trains[k]
// binding exists.
func (e *Engine) containerAuthority(k queueRepo, s landSettings) trainAuthority {
	a := trainAuthority{
		container: true,
		walled:    true,
		host:      runner.TrainHost{Remote: k.repo},
	}
	if chk, ok := parseContainerRepoCheck(s.check); ok && chk.AppID != "" && chk.BranchName != "" {
		a.binding = ContainerReleaseBinding(k.account, k.repo, chk.BranchName, chk.AppID)
		a.branch = chk.BranchName
	}
	if s.observedRulesError == "" && len(s.observedRules) > 0 {
		if obs, err := runner.ParseReleaseRules(s.observedRules); err == nil {
			a.host.Rules = obs
			a.policy = runner.TrainDigest(obs)
			if a.branch == "" && obs.Branch != "" {
				a.branch = obs.Branch
			}
		}
	}
	if a.policy == "" && len(s.landRules) > 0 {
		if confirmed, err := runner.ParseReleaseRules(s.landRules); err == nil {
			a.host.Rules = confirmed
			a.policy = runner.TrainDigest(confirmed)
			if a.branch == "" && confirmed.Branch != "" {
				a.branch = confirmed.Branch
			}
		}
	}
	return a
}

// authority returns k's release authority: legacy e.trains[k] when configured (100% precedence),
// else a dynamically built walled container authority from repo_queue_settings when
// e.ContainerReleases is true.
func (e *Engine) authority(ctx context.Context, q rowQuerier, k queueRepo) (trainAuthority, bool, error) {
	if a, ok := e.binding(k); ok {
		return a, true, nil
	}
	if !e.ContainerReleases {
		return trainAuthority{}, false, nil
	}
	s, err := readLandSettings(ctx, q, k)
	if errors.Is(err, ErrNotFound) {
		return trainAuthority{}, false, nil
	}
	if err != nil {
		return trainAuthority{}, false, err
	}
	return e.containerAuthority(k, s), true, nil
}

// laneRepos are the repositories of k's account that are released through lane, k first.
func (e *Engine) laneRepos(k queueRepo, lane string) []string {
	repos := []string{k.repo}
	for other, a := range e.trains {
		if other.account == k.account && other != k && a.host.Rules.Lane == lane {
			repos = append(repos, other.repo)
		}
	}
	return repos
}

// ReleaseGate is the mode of repo's releases. ErrNotFound: this server is not set up for them.
func (e *Engine) ReleaseGate(ctx context.Context, account int64, repo string) (ReleaseGate, error) {
	k := queueRepo{account, repo}
	if _, ok := e.binding(k); ok {
		_, gate, err := e.releases(ctx, e.p, k)
		return gate, err
	}
	if !e.ContainerReleases {
		return ReleasesOff, ErrNotFound
	}
	s, err := readLandSettings(ctx, e.p, k)
	if err != nil {
		return ReleasesOff, err
	}
	_, gate := e.gateOf(k, e.containerAuthority(k, s), s)
	return gate, nil
}

// landConfirmation is what the owner's confirmation says, sealed in repo_queue_settings.land_seal.
type landConfirmation struct {
	Account     int64     `json:"account"`
	Repo        string    `json:"repo"`
	SessionID   string    `json:"sessionId"`
	ConfirmedAt time.Time `json:"confirmedAt"`
	Write       time.Time `json:"write"` // the updated_at of the write that has it
	Binding     string    `json:"binding"`
	Policy      string    `json:"policy"`
}

func (k queueRepo) sealAAD() string {
	return fmt.Sprintf("repo_queue_settings:land:%d:%s", k.account, k.repo)
}

// saveConfirmation seals c into its queue's row, whose updated_at must be c.Write.
func (e *Engine) saveConfirmation(ctx context.Context, tx pgx.Tx, k queueRepo, c landConfirmation) error {
	return e.saveConfirmationRules(ctx, tx, k, c, nil, false)
}

// saveConfirmationRules seals c into its queue's row and, when setRules is true, atomically
// persists land_rules alongside the seal.
func (e *Engine) saveConfirmationRules(ctx context.Context, tx pgx.Tx, k queueRepo, c landConfirmation, rulesJSON []byte, setRules bool) error {
	if e.SecretBox == nil {
		return conflict("The server has no key to seal a confirmation with.")
	}
	plain, err := json.Marshal(c)
	if err != nil {
		return err
	}
	seal, err := e.SecretBox.Seal(plain, k.sealAAD())
	if err != nil {
		return err
	}
	if setRules {
		_, err = tx.Exec(ctx, `UPDATE repo_queue_settings SET land_confirmed_at = $3, land_confirmed_write = $4, land_binding = $5, land_policy = $6, land_seal = $7, land_rules = $8::jsonb
			WHERE account_id = $1 AND repo = $2`, k.account, k.repo, c.ConfirmedAt, c.Write, c.Binding, c.Policy, seal, string(rulesJSON))
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE repo_queue_settings SET land_confirmed_at = $3, land_confirmed_write = $4, land_binding = $5, land_policy = $6, land_seal = $7
		WHERE account_id = $1 AND repo = $2`, k.account, k.repo, c.ConfirmedAt, c.Write, c.Binding, c.Policy, seal)
	return err
}

// landSettings is a queue's settings as releases need them.
type landSettings struct {
	mode, fileMode     string
	stopped            bool
	updatedAt          time.Time
	confirmedAt        *time.Time
	write              *time.Time
	binding            string
	policy             string
	seal               []byte
	check              []byte
	checkedAt          *time.Time
	landRules          []byte
	observedRules      []byte
	observedRulesSHA   string
	observedRulesError string
	observedRulesAt    *time.Time
	sent               bool // a release was sent, and is not over
}

func readLandSettings(ctx context.Context, q rowQuerier, k queueRepo) (landSettings, error) {
	var s landSettings
	err := q.QueryRow(ctx, `SELECT mode, file_mode, stopped, updated_at, land_confirmed_at, land_confirmed_write, coalesce(land_binding, ''), coalesce(land_policy, ''),
			land_seal, land_check, land_checked_at,
			land_rules, observed_release_rules, coalesce(observed_release_rules_sha, ''), coalesce(observed_release_rules_error, ''), observed_release_rules_at,
			EXISTS (SELECT 1 FROM repo_merge_trains t WHERE t.account_id = $1 AND t.repo = $2 AND t.state = 'releasing'
				AND t.release_phase IN ('pushing', 'uncertain', 'deploying', 'watching', 'stopped'))
		FROM repo_queue_settings WHERE account_id = $1 AND repo = $2`, k.account, k.repo).
		Scan(&s.mode, &s.fileMode, &s.stopped, &s.updatedAt, &s.confirmedAt, &s.write, &s.binding, &s.policy, &s.seal, &s.check, &s.checkedAt,
			&s.landRules, &s.observedRules, &s.observedRulesSHA, &s.observedRulesError, &s.observedRulesAt, &s.sent)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

// containerRulesDrifted reports whether the observed .intelligence/release.json on the base branch
// is missing, unreadable, or differs from the sealed confirmed policy.
func containerRulesDrifted(s landSettings, confirmedPolicy string) bool {
	if confirmedPolicy == "" || s.observedRulesError != "" || len(s.observedRules) == 0 {
		return true
	}
	obs, err := runner.ParseReleaseRules(s.observedRules)
	if err != nil {
		return true
	}
	return runner.TrainDigest(obs) != confirmedPolicy
}

// confirmation is the owner's confirmation that stands for s: of k, of a's setup, and of the last write
// of the settings. The columns beside the seal must say the same, since people and the broker read those.
// For DB-sealed container authorities, land_rules must also parse cleanly as runner.ReleaseRules and
// hash to c.Policy == s.policy.
func (e *Engine) confirmation(k queueRepo, a trainAuthority, s landSettings) (landConfirmation, bool) {
	var c landConfirmation
	if e.SecretBox == nil || a.binding == "" || s.mode != runner.QueueLand || len(s.seal) == 0 || s.confirmedAt == nil || s.write == nil || !s.write.Equal(s.updatedAt) {
		return c, false
	}
	plain, err := e.SecretBox.Open(s.seal, k.sealAAD())
	if err != nil || json.Unmarshal(plain, &c) != nil {
		return landConfirmation{}, false
	}
	baseOK := c.Account == k.account && c.Repo == k.repo && c.SessionID != "" && c.Write.Equal(s.updatedAt) &&
		c.ConfirmedAt.Truncate(time.Microsecond).Equal(s.confirmedAt.Truncate(time.Microsecond)) &&
		c.Binding == a.binding && c.Binding == s.binding && c.Policy != "" && c.Policy == s.policy
	if !baseOK {
		return landConfirmation{}, false
	}
	if !a.container {
		return c, c.Policy == a.policy
	}
	if len(s.landRules) == 0 {
		return landConfirmation{}, false
	}
	rules, err := runner.ParseReleaseRules(s.landRules)
	if err != nil || runner.TrainDigest(rules) != c.Policy {
		return landConfirmation{}, false
	}
	return c, true
}

// releases is k's setup and its mode now. With none, the setup is empty and the mode off. A caller that
// must not be overtaken by a change of the settings holds their row (readQueueSettings).
func (e *Engine) releases(ctx context.Context, q rowQuerier, k queueRepo) (trainAuthority, ReleaseGate, error) {
	a, ok := e.binding(k)
	if !ok && !e.ContainerReleases {
		return trainAuthority{}, ReleasesOff, nil
	}
	s, err := readLandSettings(ctx, q, k)
	if errors.Is(err, ErrNotFound) {
		return a, ReleasesOff, nil
	}
	if err != nil {
		return a, ReleasesOff, err
	}
	if !ok {
		a = e.containerAuthority(k, s)
	}
	a, gate := e.gateOf(k, a, s)
	return a, gate, nil
}

// gateOf is a's mode by the settings s, and a as it is then.
func (e *Engine) gateOf(k queueRepo, a trainAuthority, s landSettings) (trainAuthority, ReleaseGate) {
	if c, ok := e.confirmation(k, a, s); ok && !s.stopped && s.fileMode == runner.QueueLand {
		if a.container && containerRulesDrifted(s, c.Policy) {
			if s.sent {
				return a, ReleasesDraining
			}
			return a, ReleasesOff
		}
		a.since = c.ConfirmedAt // the same on every server, so a restart ends no handover
		if a.container {
			if rules, err := runner.ParseReleaseRules(s.landRules); err == nil {
				a.host.Rules = rules
				a.policy = c.Policy
			}
		}
		return a, ReleasesLand
	}
	if s.sent {
		return a, ReleasesDraining
	}
	return a, ReleasesOff
}

// landingOn is k's setup as host has it, while releases are on; false when they are not, or host makes none.
func (e *Engine) landingOn(ctx context.Context, k queueRepo, host string) (trainAuthority, bool, error) {
	a, gate, err := e.releases(ctx, e.p, k)
	if err != nil || gate != ReleasesLand {
		return trainAuthority{}, false, err
	}
	a, ok := a.on(host)
	return a, ok, nil
}

// reconcileReleases looks at each repository that is set up for releases.
func (e *Engine) reconcileReleases(ctx context.Context) error {
	var errs []error
	for k, a := range e.trains {
		errs = append(errs, e.scheduleTrains(ctx, k, a))
		if a.sampling != nil {
			errs = append(errs, e.tellTrains(ctx, k, a))
		}
	}
	if e.ContainerReleases {
		errs = append(errs, e.reconcileContainerTrains(ctx))
	}
	return errors.Join(errs...)
}

// quietTrains ends what is being prepared while releases are not on.
func (e *Engine) quietTrains(ctx context.Context, k queueRepo) error {
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		s, err := readQueueSettings(ctx, tx, k)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, gate, err := e.releases(ctx, tx, k); err != nil || gate == ReleasesLand {
			return err // turned on meanwhile
		}
		return e.dropReleases(ctx, tx, k, whyQuiet(s))
	})
}

func whyQuiet(s queueSettings) string {
	if s.stopped && s.stoppedReason != "" {
		return "the merge queue is stopped (" + strings.TrimSuffix(strings.TrimSpace(s.stoppedReason), ".") + ")"
	}
	return "release disabled or stopped"
}

// dropReleases takes back each release that was not sent, and each change that waits for one. The
// settings' row is held, so no push is allowed meanwhile. One that was sent goes on being followed.
func (e *Engine) dropReleases(ctx context.Context, tx pgx.Tx, k queueRepo, why string) error {
	rows, err := tx.Query(ctx, `SELECT `+releaseColumns+` FROM repo_merge_trains WHERE account_id=$1 AND repo=$2 AND state='releasing'
 AND release_phase IN ('assembling','testing','checking','triage','ready','reserved') ORDER BY created_at,id FOR UPDATE`, k.account, k.repo)
	if err != nil {
		return err
	}
	unsent, err := pgx.CollectRows(rows, readRelease)
	if err != nil {
		return err
	}
	now := e.Now()
	if err := cancelTrainRequests(ctx, tx, now, why, "account_id=$3 AND repo=$4 AND handover IS NOT NULL AND train_id IS NULL", k.account, k.repo); err != nil {
		return err
	}
	for _, t := range unsent { // a reserved one too: only pushing sends
		if err := t.abort(ctx, tx, why, false, now); err != nil {
			return err
		}
	}
	return nil
}

// turnOffReleases is dropReleases for the owner's Off: ordinary lands are free again at once, too. Only a
// push that may be under way keeps its hold. A server that is not set up for releases does it as well: one
// that was may have left them behind.
func (e *Engine) turnOffReleases(ctx context.Context, tx pgx.Tx, k queueRepo) error {
	if err := e.dropReleases(ctx, tx, k, "the owner turned landing off"); err != nil {
		return err
	}
	// Last, since a land that holds it has its run locked. One that reserves now is over before this goes
	// on, and one that comes later finds releases off (reserveWorker).
	if err := lockLandRepo(ctx, tx, k); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE repo_land_leases SET released_at = $3 WHERE account_id = $1 AND repo = $2 AND worker_run_id IS NOT NULL AND released_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM repo_merge_trains WHERE account_id = $1 AND repo = $2 AND state = 'releasing' AND release_phase IN ('pushing', 'uncertain'))`,
		k.account, k.repo, e.Now())
	return err
}
