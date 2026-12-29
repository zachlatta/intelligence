package workflow

import (
	"context"
	"encoding/json"
	"fmt"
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
	Gate                ReleaseGate          `json:"gate"`
	Binding             string               `json:"binding"` // what turning them on confirms; "" when they are not set up
	Needs               []ReleaseNeed        `json:"needs"`   // in the order to do them; none while they are on
	Notices             []string             `json:"notices"` // what to know. They stop nothing
	Confirmed           bool                 `json:"confirmed"`
	SigningHostReady    bool                 `json:"signingHostReady"`
	RulesMismatchReason string               `json:"rulesMismatchReason"`
	LoginCheckMatches   bool                 `json:"loginCheckMatches"`
	LoginCheckFresh     bool                 `json:"loginCheckFresh"`
	ConfirmedRules      *runner.ReleaseRules `json:"confirmedRules,omitempty"`
	ObservedRules       *runner.ReleaseRules `json:"observedRules,omitempty"`
	ObservedRulesSHA    string               `json:"observedRulesSha,omitempty"`
	ObservedRulesError  string               `json:"observedRulesError,omitempty"`
	ContainerMode       bool                 `json:"containerMode,omitempty"`
}

// CanConfirm says only the owner's password is still needed.
func (s ReleaseStatus) CanConfirm() bool {
	return s.Gate != ReleasesLand && s.Binding != "" && s.ObservedRulesError == "" &&
		len(s.Needs) == 1 && (s.Needs[0].Code == "confirm" || s.Needs[0].Code == "rules_changed")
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
		case "confirm", "rules_changed":
			s.Needs = slices.Insert(s.Needs, i, loginCheckNeed())
			return
		}
	}
}

// RowQuerier is a transaction or a pool that ReleaseSetup.Signs reads through.
type RowQuerier = rowQuerier

// ReleaseSetup is what the server's own settings say of releases, beside what BindReleases was given.
type ReleaseSetup struct {
	Missing []string // the names of settings that are not there, or not right
	// Signs says whether release commands are signed on host's connection of now. They are not on one that
	// does not count as encrypted, and then the host is sent none. Without it, no remote host is eligible.
	// It reads through q, which is often a transaction that holds the queue's row: a second connection
	// from the pool could be one that those who wait for that row have, and then nobody goes on.
	Signs func(ctx context.Context, q RowQuerier, host string) (bool, error)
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
	if !bound && e.ContainerReleases {
		return e.containerReleaseStatus(ctx, k, s)
	}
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

// storedContainerRepoCheck is written to repo_queue_settings.land_check for container releases: it
// embeds secretbroker.ReleaseAppCheck so existing /queue readers unmarshal it cleanly, while also
// carrying the GitHub App ID and branch name from secretbroker.GitHubRepoCheck.
type storedContainerRepoCheck struct {
	secretbroker.ReleaseAppCheck
	AppID      string `json:"app_id,omitempty"`
	BranchName string `json:"branch_name,omitempty"`
	Repo       string `json:"repo,omitempty"`
}

func parseContainerRepoCheck(raw []byte) (storedContainerRepoCheck, bool) {
	if len(raw) == 0 {
		return storedContainerRepoCheck{}, false
	}
	var c storedContainerRepoCheck
	if json.Unmarshal(raw, &c) == nil && (c.AppID != "" || c.BranchName != "") {
		return c, true
	}
	// Fallback: accept raw secretbroker.GitHubRepoCheck JSON directly.
	var g secretbroker.GitHubRepoCheck
	if json.Unmarshal(raw, &g) == nil && (g.AppID != "" || g.Branch != "") {
		out := storedContainerRepoCheck{
			ReleaseAppCheck: secretbroker.ReleaseAppCheck{
				OK:          g.OK,
				Code:        g.Code,
				Reason:      g.Reason,
				Permissions: g.Permissions,
				Branch: &secretbroker.ReleaseBranch{
					OK:      g.OK,
					Code:    g.Code,
					Reason:  g.Reason,
					Tip:     g.BaseSHA,
					Rules:   g.Rules,
					Bypass:  g.Bypass,
					Revoked: g.Revoked,
				},
			},
			AppID:      g.AppID,
			BranchName: g.Branch,
			Repo:       g.Repo,
		}
		return out, true
	}
	return storedContainerRepoCheck{}, false
}

func (e *Engine) containerReleaseStatus(ctx context.Context, k queueRepo, s landSettings) (ReleaseStatus, error) {
	out := ReleaseStatus{
		Gate:               ReleasesOff,
		Needs:              []ReleaseNeed{},
		Notices:            []string{},
		ObservedRulesSHA:   s.observedRulesSHA,
		ObservedRulesError: s.observedRulesError,
		ContainerMode:      true,
	}
	need := func(code, who, text string) {
		out.Needs = append(out.Needs, ReleaseNeed{Code: code, Text: text, Who: who})
	}
	a := e.containerAuthority(k, s)
	if len(s.landRules) > 0 {
		if confirmedRules, err := runner.ParseReleaseRules(s.landRules); err == nil {
			out.ConfirmedRules = &confirmedRules
		}
	}
	var observedPolicy string
	var branchMismatchErr string
	if s.observedRulesError == "" && len(s.observedRules) > 0 {
		if obs, err := runner.ParseReleaseRules(s.observedRules); err == nil {
			if obs.Branch != "" && a.branch != "" && obs.Branch != a.branch {
				branchMismatchErr = fmt.Sprintf("%s branch %q does not match %q.", runner.ReleaseFile, obs.Branch, a.branch)
				out.ObservedRulesError = branchMismatchErr
			} else {
				out.ObservedRules = &obs
				observedPolicy = runner.TrainDigest(obs)
			}
		}
	}
	if a.binding != "" && observedPolicy != "" {
		out.Binding = runner.TrainDigest([]any{a.binding, observedPolicy})
	}
	_, out.Gate = e.gateOf(k, a, s)

	chk, hasCheck := parseContainerRepoCheck(s.check)
	checked := hasCheck && a.binding != "" && (chk.Binding == "" || chk.Binding == a.binding) && s.checkedAt != nil
	out.LoginCheckMatches = checked
	out.LoginCheckFresh = checked && releaseCheckFresh(e.Now(), s.checkedAt)
	if checked && chk.Branch != nil && chk.Branch.Bypass == secretbroker.ReleaseBypassUnknown {
		out.Notices = append(out.Notices, noticeBypass)
	}
	if out.Gate == ReleasesDraining {
		out.Notices = append(out.Notices, noticeOneSent)
	}

	if e.SecretBox == nil {
		need("no_sealing_key", NeedSetup, "The server has no key to seal a confirmation with.")
	}
	hostReady, err := e.hasEligibleContainerTrainHost(ctx, e.p, k.account)
	if err != nil {
		return out, err
	}
	imageRef, err := e.latestRuntimeImage(ctx, e.p)
	if err != nil {
		return out, err
	}
	out.SigningHostReady = hostReady && imageRef != ""
	if !hostReady {
		need("no_host", NeedSetup, "No container host is online with this version.")
	}
	if imageRef == "" {
		need("no_image", NeedSetup, "No runtime image is published yet.")
	}
	if s.fileMode != runner.QueueLand {
		need("file_mode", NeedSetup, runner.QueueFile+" on the main branch does not say mode land.")
	}

	c, confirmed := e.confirmation(k, a, s)
	if confirmed && !containerRulesDrifted(s, c.Policy) {
		out.Confirmed = true
		return out, nil
	}
	switch {
	case !out.LoginCheckFresh:
		out.Needs = append(out.Needs, loginCheckNeed())
	case !chk.OK:
		reason := chk.Reason
		if reason == "" {
			reason = "The release login check failed."
		}
		need("login", NeedOwner, reason)
	}
	if confirmed && containerRulesDrifted(s, c.Policy) {
		if s.observedRulesError != "" {
			out.RulesMismatchReason = s.observedRulesError
		} else {
			out.RulesMismatchReason = runner.ReleaseFile + " changed on the base branch since it was confirmed."
		}
		out.Notices = append(out.Notices, noticeStale)
		need("rules_changed", NeedOwner, out.RulesMismatchReason)
		return out, nil
	}
	if s.observedRulesError != "" || branchMismatchErr != "" {
		why := s.observedRulesError
		if why == "" {
			why = branchMismatchErr
		}
		out.RulesMismatchReason = why
		need("rules_changed", NeedOwner, why)
		return out, nil
	}
	if observedPolicy == "" {
		need("rules_changed", NeedOwner, runner.ReleaseFile+" has not been read from the base branch yet.")
		return out, nil
	}
	if s.mode == runner.QueueLand && s.confirmedAt != nil {
		out.Notices = append(out.Notices, noticeStale)
	}
	need("confirm", NeedOwner, "You have not turned landing on.")
	return out, nil
}

// CheckReleaseLogin inspects repo via the secret broker's GitHubCheckRepo endpoint and persists
// the login check, queue file mode, and observed release rules on repo_queue_settings.
func (e *Engine) CheckReleaseLogin(ctx context.Context, a QueueActor, repo string) (secretbroker.GitHubRepoCheck, error) {
	if a.BotID != "" || a.SessionID == "" {
		return secretbroker.GitHubRepoCheck{}, forbidden("only the owner checks the release login")
	}
	if !queueRepoRe.MatchString(repo) {
		return secretbroker.GitHubRepoCheck{}, ErrNotFound
	}
	if !e.ContainerReleases || e.CheckRepo == nil {
		return secretbroker.GitHubRepoCheck{}, conflict("This server is not set up for container releases of this repository.")
	}
	check, err := e.CheckRepo(ctx, a.Account, repo, "")
	if err != nil {
		return secretbroker.GitHubRepoCheck{}, err
	}
	if err := e.RecordRepoCheck(ctx, a, repo, check); err != nil {
		return secretbroker.GitHubRepoCheck{}, err
	}
	return check, nil
}

type parsedRepoFiles struct {
	fileMode, fileError string
	obsRulesJSON        []byte
	obsRulesErr         string
}

func parseRepoConfigFiles(c secretbroker.GitHubRepoCheck) (parsedRepoFiles, error) {
	var out parsedRepoFiles
	switch {
	case c.QueueFile.Error != "":
		out.fileMode, out.fileError = runner.QueueOff, c.QueueFile.Error
	case !c.QueueFile.Found:
		out.fileMode, out.fileError = queueNoFile, ""
	default:
		cfg, perr := runner.ParseQueueFile([]byte(c.QueueFile.Content))
		if perr != nil {
			out.fileMode, out.fileError = runner.QueueOff, perr.Error()
		} else {
			out.fileMode, out.fileError = cfg.Mode, ""
		}
	}
	switch {
	case c.ReleaseFile.Error != "":
		out.obsRulesErr = c.ReleaseFile.Error
	case !c.ReleaseFile.Found:
		out.obsRulesErr = fmt.Sprintf("%s was not found on %s.", runner.ReleaseFile, c.Branch)
	default:
		rules, perr := runner.ParseReleaseRules([]byte(c.ReleaseFile.Content))
		if perr != nil {
			out.obsRulesErr = perr.Error()
		} else if rules.Branch != "" && c.Branch != "" && rules.Branch != c.Branch {
			out.obsRulesErr = fmt.Sprintf("%s branch %q does not match %q.", runner.ReleaseFile, rules.Branch, c.Branch)
		} else {
			var err error
			out.obsRulesJSON, err = json.Marshal(rules)
			if err != nil {
				return parsedRepoFiles{}, err
			}
		}
	}
	return out, nil
}

// RecordRepoCheck persists a broker GitHubRepoCheck result into repo_queue_settings: land_check,
// land_checked_at, file_mode/file_error (from QueueFile), and observed_release_rules* (from
// ReleaseFile). It turns nothing on.
func (e *Engine) RecordRepoCheck(ctx context.Context, a QueueActor, repo string, c secretbroker.GitHubRepoCheck) error {
	if a.BotID != "" || a.SessionID == "" {
		return forbidden("only the owner checks the release login")
	}
	if !queueRepoRe.MatchString(repo) {
		return ErrNotFound
	}
	stored := storedContainerRepoCheck{
		ReleaseAppCheck: secretbroker.ReleaseAppCheck{
			OK:          c.OK,
			Code:        c.Code,
			Reason:      c.Reason,
			Permissions: c.Permissions,
		},
		AppID:      c.AppID,
		BranchName: c.Branch,
		Repo:       repo,
	}
	if c.AppID != "" && c.Branch != "" {
		stored.Binding = ContainerReleaseBinding(a.Account, repo, c.Branch, c.AppID)
	}
	if c.Branch != "" || c.BaseSHA != "" {
		stored.Branch = &secretbroker.ReleaseBranch{
			OK:      c.OK,
			Code:    c.Code,
			Reason:  c.Reason,
			Tip:     c.BaseSHA,
			Rules:   c.Rules,
			Bypass:  c.Bypass,
			Revoked: c.Revoked,
		}
	}
	data, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	now := e.Now()
	readFiles := c.BaseSHA != ""
	var parsed parsedRepoFiles
	if readFiles {
		parsed, err = parseRepoConfigFiles(c)
		if err != nil {
			return err
		}
	}
	err = pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		var tagRows int64
		if readFiles {
			var obsParam any
			if len(parsed.obsRulesJSON) > 0 {
				obsParam = string(parsed.obsRulesJSON)
			}
			tag, err := tx.Exec(ctx, `UPDATE repo_queue_settings
				SET land_check = $3, land_checked_at = $4,
				    file_mode = $5, file_error = $6,
				    observed_release_rules = $7::jsonb,
				    observed_release_rules_sha = $8,
				    observed_release_rules_error = $9,
				    observed_release_rules_at = $4
				WHERE account_id = $1 AND repo = $2`,
				a.Account, repo, data, now, parsed.fileMode, parsed.fileError, obsParam, c.BaseSHA, parsed.obsRulesErr)
			if err != nil {
				return err
			}
			tagRows = tag.RowsAffected()
		} else {
			tag, err := tx.Exec(ctx, `UPDATE repo_queue_settings SET land_check = $3, land_checked_at = $4 WHERE account_id = $1 AND repo = $2`,
				a.Account, repo, data, now)
			if err != nil {
				return err
			}
			tagRows = tag.RowsAffected()
		}
		if tagRows == 0 {
			return ErrNotFound
		}
		return e.auditRelease(ctx, tx, queueRepo{a.Account, repo}, "merge_queue.check_login", map[string]any{"ok": c.OK, "release_result_code": c.Code})
	})
	if err == nil {
		e.refreshQueueStatus(ctx, queueRepo{a.Account, repo})
	}
	return err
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
func (e *Engine) readyToLand(k queueRepo, a QueueActor, s landSettings, binding string) (trainAuthority, []byte, error) {
	bound, ok := e.binding(k)
	if !ok && e.ContainerReleases {
		bound, ok = e.containerAuthority(k, s), true
	}
	switch {
	case !a.Confirmed || a.SessionID == "" || a.BotID != "":
		return trainAuthority{}, nil, forbidden("only the owner turns landing on, signed in on the Merge queue page, with their password")
	case !ok:
		return trainAuthority{}, nil, conflict("This server is not set up for releases of this repository.")
	case e.SecretBox == nil:
		return trainAuthority{}, nil, conflict("The server has no key to seal a confirmation with.")
	case s.fileMode != runner.QueueLand:
		return trainAuthority{}, nil, conflict("%s on the main branch does not say mode land.", runner.QueueFile)
	}
	if !bound.container {
		if binding == "" || binding != bound.confirmationToken() {
			return trainAuthority{}, nil, conflict("The release setup changed. Reload the page.")
		}
		if c, ok := bound.releaseCheckOf(s); !ok || !c.OK || !releaseCheckFresh(e.Now(), s.checkedAt) {
			return trainAuthority{}, nil, conflict("Check the release login first.")
		}
		return bound, nil, nil
	}
	chk, hasCheck := parseContainerRepoCheck(s.check)
	if !hasCheck || bound.binding == "" || !chk.OK || !releaseCheckFresh(e.Now(), s.checkedAt) {
		return trainAuthority{}, nil, conflict("Check the release login first.")
	}
	if s.observedRulesError != "" || len(s.observedRules) == 0 {
		return trainAuthority{}, nil, conflict("%s on the base branch is missing or invalid.", runner.ReleaseFile)
	}
	obs, err := runner.ParseReleaseRules(s.observedRules)
	if err != nil {
		return trainAuthority{}, nil, conflict("%s on the base branch is invalid: %s", runner.ReleaseFile, err)
	}
	if obs.Branch != "" && bound.branch != "" && obs.Branch != bound.branch {
		return trainAuthority{}, nil, conflict("%s branch %q does not match %q.", runner.ReleaseFile, obs.Branch, bound.branch)
	}
	obsJSON, err := json.Marshal(obs)
	if err != nil {
		return trainAuthority{}, nil, err
	}
	obsPolicy := runner.TrainDigest(obs)
	bound.policy = obsPolicy
	bound.host.Rules = obs
	wantToken := runner.TrainDigest([]any{bound.binding, obsPolicy})
	if binding == "" || binding != wantToken {
		return trainAuthority{}, nil, conflict("The release setup changed. Reload the page.")
	}
	return bound, obsJSON, nil
}
