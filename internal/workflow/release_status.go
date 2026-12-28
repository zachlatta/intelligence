package workflow

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// What /queue says of releases: whether they are on, and what is missing before the owner can turn them
// on. The stored mode alone says neither: Gate does.

// releaseCheckGood is how long a check of the release App's login counts for turning releases on.
const releaseCheckGood = 10 * time.Minute

// Who can do something about a ReleaseNeed.
const (
	NeedOwner = "owner"
	NeedSetup = "setup"
)

// ReleaseNeed is one thing that is missing, in plain words.
type ReleaseNeed struct {
	Code string `json:"code"`
	Text string `json:"message"`
	Who  string `json:"who"`
}

// ReleaseStatus is how releases of a repository stand.
type ReleaseStatus struct {
	Gate                ReleaseGate   `json:"gate"`
	Binding             string        `json:"binding"` // what turning them on confirms; "" when they are not set up
	Needs               []ReleaseNeed `json:"needs"`   // in the order to do them; none while they are on
	Notices             []string      `json:"notices"` // what to know. They stop nothing
	Confirmed           bool          `json:"confirmed"`
	SigningHostReady    bool          `json:"signingHostReady"`
	RulesMismatchReason string        `json:"rulesMismatchReason"`
	LoginCheckMatches   bool          `json:"loginCheckMatches"`
	LoginCheckFresh     bool          `json:"loginCheckFresh"`
}

// CanConfirm says only the owner's password is still needed.
func (s ReleaseStatus) CanConfirm() bool {
	return s.Gate != ReleasesLand && s.Binding != "" && len(s.Needs) == 1 && s.Needs[0].Code == "confirm"
}

func loginCheckNeed() ReleaseNeed {
	return ReleaseNeed{Code: "check_login", Who: NeedOwner, Text: "The release login has not been checked in the last 10 minutes."}
}

// ExpireLoginCheck updates an observation for display between refreshes. The check
// limits when the owner can confirm, never how long a confirmation lasts.
func (s *ReleaseStatus) ExpireLoginCheck(now time.Time, checkedAt *time.Time) {
	if !s.LoginCheckFresh || releaseCheckFresh(now, checkedAt) {
		return
	}
	s.LoginCheckFresh = false
	if s.Confirmed {
		return
	}
	for i, need := range s.Needs {
		switch need.Code {
		case "check_login":
			return
		case "login":
			s.Needs[i] = loginCheckNeed()
			return
		case "confirm":
			s.Needs = slices.Insert(s.Needs, i, loginCheckNeed())
			return
		}
	}
}

// ReleaseSetup is what the server's own settings say of releases, beside what BindReleases was given.
type ReleaseSetup struct {
	Missing []string // the names of settings that are not there, or not right
	// Signs says whether release commands are signed on host's connection of now. They are not on one that
	// does not count as encrypted, and then the host is sent none. Without it, no remote host is eligible.
	Signs func(ctx context.Context, host string) (bool, error)
	// RulesDiffer says whether the repository's release.json is known to be other than the server's
	// rules. Nil: it is not known.
	RulesDiffer func(ctx context.Context, repo string) bool
}

const (
	// NoticeNoWall is also how the page knows that the list of hosts below it counts.
	NoticeNoWall  = "Release checks run without a wall around them: they can read what the host's user can read."
	noticeBypass  = "Whether the release App can get past the branch's rules: not known."
	noticeStale   = "The setup changed since you confirmed. Confirm again."
	noticeOneSent = "One push was already sent. It cannot be called back."
)

// confirmationToken covers the rules as well as the setup shared with the broker.
func (a trainAuthority) confirmationToken() string {
	return runner.TrainDigest([]string{a.binding, a.policy})
}

// ReleaseStatus says how releases of repo stand. ErrNotFound: it has no merge queue.
func (e *Engine) ReleaseStatus(ctx context.Context, account int64, repo string) (ReleaseStatus, error) {
	k := queueRepo{account, repo}
	s, err := readLandSettings(ctx, e.p, k)
	if err != nil {
		return ReleaseStatus{}, err
	}
	return e.releaseStatus(ctx, k, s)
}

func (e *Engine) releaseStatus(ctx context.Context, k queueRepo, s landSettings) (ReleaseStatus, error) {
	out := ReleaseStatus{Gate: ReleasesOff, Needs: []ReleaseNeed{}, Notices: []string{}}
	need := func(code, who, text string) {
		out.Needs = append(out.Needs, ReleaseNeed{Code: code, Text: text, Who: who})
	}
	a, bound := e.binding(k)
	if !bound {
		names := strings.Join(e.ReleaseSetup.Missing, ", ")
		if names == "" {
			names = "all of them"
		}
		need("server_setup", NeedSetup, "The server's release settings are missing: "+names+".")
		return out, nil
	}
	out.Binding = a.confirmationToken()
	_, out.Gate = e.gateOf(k, a, s)
	if !a.walled {
		out.Notices = append(out.Notices, NoticeNoWall)
	}
	check, checked := a.releaseCheckOf(s)
	out.LoginCheckMatches = checked
	out.LoginCheckFresh = checked && releaseCheckFresh(e.Now(), s.checkedAt)
	if checked && check.Branch != nil && check.Branch.Bypass == secretbroker.ReleaseBypassUnknown {
		out.Notices = append(out.Notices, noticeBypass)
	}
	if out.Gate == ReleasesDraining {
		out.Notices = append(out.Notices, noticeOneSent)
	}

	if len(e.ReleaseSetup.Missing) > 0 {
		need("server_setup", NeedSetup, "The server's release settings are missing: "+strings.Join(e.ReleaseSetup.Missing, ", ")+".")
	}
	if e.SecretBox == nil {
		need("no_sealing_key", NeedSetup, "The server has no key to seal a confirmation with.")
	}
	// One host must be both: online with this version, and on a connection that its commands are signed for.
	hosts, online, err := e.eligibleTrainHosts(ctx, e.p, k, a)
	if err != nil {
		return out, err
	}
	out.SigningHostReady = len(hosts) > 0
	if online && !out.SigningHostReady {
		need("proxy", NeedSetup, "No connection to a release host counts as encrypted, so no command is signed.")
	}
	if !online {
		need("no_host", NeedSetup, "No release host is online with this version.")
	}
	if s.fileMode != runner.QueueLand {
		need("file_mode", NeedSetup, runner.QueueFile+" on the main branch does not say mode land.")
	}
	if s.mode != "" && e.ReleaseSetup.RulesDiffer != nil && e.ReleaseSetup.RulesDiffer(ctx, k.repo) {
		out.RulesMismatchReason = runner.ReleaseFile + " is not the same as the server's rules."
		need("rules_differ", NeedSetup, out.RulesMismatchReason)
	}
	if _, ok := e.confirmation(k, a, s); ok {
		out.Confirmed = true
		return out, nil // they are on, or a stop or one of the needs above holds them
	}
	switch {
	case !out.LoginCheckFresh:
		out.Needs = append(out.Needs, loginCheckNeed())
	case !check.OK:
		need("login", NeedOwner, check.Reason)
	}
	if s.mode == runner.QueueLand && s.confirmedAt != nil {
		out.Notices = append(out.Notices, noticeStale)
	}
	need("confirm", NeedOwner, "You have not turned landing on.") // alone: the page asks for the password
	return out, nil
}

// releaseCheckOf is the last check of the release App's login; false when there is none.
func (a trainAuthority) releaseCheckOf(s landSettings) (secretbroker.ReleaseAppCheck, bool) {
	var c secretbroker.ReleaseAppCheck
	if s.checkedAt == nil || len(s.check) == 0 || json.Unmarshal(s.check, &c) != nil || c.Binding == "" || c.Binding != a.binding {
		return secretbroker.ReleaseAppCheck{}, false
	}
	return c, true
}

// releaseCheckFresh says whether the last check still counts. One from a clock ahead of this one does not.
func releaseCheckFresh(now time.Time, checkedAt *time.Time) bool {
	if checkedAt == nil {
		return false
	}
	age := now.Sub(*checkedAt)
	return age >= 0 && age <= releaseCheckGood
}

// SaveReleaseCheck keeps what the owner's check of the release App's login said. It turns nothing on.
func (e *Engine) SaveReleaseCheck(ctx context.Context, a QueueActor, repo string, c secretbroker.ReleaseAppCheck) error {
	if a.BotID != "" || a.SessionID == "" {
		return forbidden("only the owner checks the release login")
	}
	if !queueRepoRe.MatchString(repo) {
		return ErrNotFound
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET land_check = $3, land_checked_at = $4 WHERE account_id = $1 AND repo = $2`, a.Account, repo, data, e.Now())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return e.auditRelease(ctx, tx, queueRepo{a.Account, repo}, "merge_queue.check_login", map[string]any{"ok": c.OK, "release_result_code": c.Code})
	})
	if err == nil {
		e.refreshQueueStatus(ctx, queueRepo{a.Account, repo})
	}
	return err
}

// readyToLand refuses to turn releases of k on while something is missing that only its owner can see to.
// binding is the setup that they were shown.
func (e *Engine) readyToLand(k queueRepo, a QueueActor, s landSettings, binding string) error {
	bound, ok := e.binding(k)
	switch {
	case !a.Confirmed || a.SessionID == "" || a.BotID != "":
		return forbidden("only the owner turns landing on, signed in on the Merge queue page, with their password")
	case !ok:
		return conflict("This server is not set up for releases of this repository.")
	case e.SecretBox == nil:
		return conflict("The server has no key to seal a confirmation with.")
	case binding == "" || binding != bound.confirmationToken():
		return conflict("The release setup changed. Reload the page.")
	case s.fileMode != runner.QueueLand:
		return conflict("%s on the main branch does not say mode land.", runner.QueueFile)
	}
	if c, ok := bound.releaseCheckOf(s); !ok || !c.OK || !releaseCheckFresh(e.Now(), s.checkedAt) {
		return conflict("Check the release login first.")
	}
	return nil
}
