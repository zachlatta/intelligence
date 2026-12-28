package secretbroker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// The release engine pushes a merge queue's release to GitHub (README, Merge queue). It is the last
// guard and the only place with the write credential: a GitHub App of its own, installed on one
// repository, whose key is the sealed root GitHubReleaseKeyRoot. It shares neither App, key nor
// profile with the github_app engine (github.go), which serves runs.
//
// It believes nothing it is told. The server signs a grant for one push by one host, with that host's
// release key (fleet.TrainSigner); the engine checks the signature, reads for itself that releases are
// confirmed on and that the grant is the live one, and reads the push's own bytes: one branch, from the
// granted commit to one that descends from it. Only then does it open the key and make a token, which it
// deletes as the push ends.
//
// It also reads the branch's rules, with a token that may only read (CheckBranch), while a release that
// is not sent yet is under way. While the queue is off or in shadow it opens the key for one thing only:
// the owner's own check of the App (CheckApp).

// GitHubReleaseKeyRoot is the sealed root that holds the release App's private key (PEM).
const GitHubReleaseKeyRoot = "github_release_app_key"

const (
	// ReleaseGrantTTL is the longest a grant may live.
	ReleaseGrantTTL = 45 * time.Second
	// DefaultReleaseMaxPush is the largest push taken.
	DefaultReleaseMaxPush = 50 << 20

	// releaseWarmup is how long a new process takes no push. Until then a grant may be from before it
	// began and used already, which only the process that took it would know. It is a grant's longest
	// life, and what the server's clock and the broker's may differ by.
	releaseWarmup    = ReleaseGrantTTL + 2*time.Second
	releaseIDKept    = time.Minute // after what it was used for has ended
	releaseMaxPush   = 512 << 20
	releaseMaxAdvert = 16 << 20
	releasePhase     = "pushing" // repo_merge_trains.release_phase once the server has granted the push
	releaseMode      = "land"
	releaseRulesPage = 100
)

// releasePreparing are the phases of a release whose push has not gone out.
var releasePreparing = []string{"assembling", "testing", "checking", "triage", "ready", "reserved", releasePhase}

// ReleaseConfig is the release engine's settings. The account, repository, branch and hosts are pinned
// here, so no request can name others.
type ReleaseConfig struct {
	AppID      string // the release App's numeric id
	OtherAppID string // the github_app engine's, which must be another App; "" when there is none
	Account    int64
	Repo       string // github.com/<owner>/<name>
	Branch     string // the one branch it pushes to
	// HostKeys has each host that may push, and the public key of what the server signs with for it
	// alone, so no two are the same. A host that is not here pushes nothing.
	HostKeys map[string]ed25519.PublicKey
	MaxPush  int64  // bytes; 0: DefaultReleaseMaxPush
	APIURL   string // default https://api.github.com
	GitURL   string // default https://github.com
	// Key opens the App's private key. It is called only for a push that passed every check, for the
	// branch's rules during a release, and for the owner's check of the App.
	Key func(context.Context) (Value, error)
	// State reads the release trainID as it is now, from the database and never from a request. With no
	// such release it still says the mode.
	State func(ctx context.Context, trainID string) (ReleaseState, error)
	Logf  func(format string, args ...any)

	stallAfter time.Duration // how long a push may take to arrive; 0: ReleaseGrantTTL
}

func (c ReleaseConfig) Binding() string {
	return ReleaseBinding(c.AppID, c.Account, c.Repo, c.Branch, c.HostKeys)
}

// ReleaseBinding names one setup: the App, the account, the repository, the branch and each host's key.
// The owner's confirmation is for one of them. The server works it out from its own settings and the
// broker from its own, so a confirmation holds only while both have what the owner saw.
func ReleaseBinding(appID string, account int64, repo, branch string, hostKeys map[string]ed25519.PublicKey) string {
	return runner.TrainDigest([]any{"release binding v1", appID, account, repo, branch, hostKeys})
}

// ReleaseState is the release a grant is for, as the database has it.
type ReleaseState struct {
	Mode       string // in effect: the lower of the owner's setting and the repository's file
	Confirmed  bool   // the owner confirmed releases, and has not changed the mode since
	Binding    string // what they confirmed (ReleaseBinding)
	Stopped    bool
	Phase      string
	TrainID    string
	Command    string // the push command under way, and its epoch
	Epoch      string
	Lease      string
	LeaseUntil time.Time // zero: released
	Repo       string
	Branch     string
	Host       string
	Base, Tip  string
}

// ReleaseCheck asks what the App may do, once, as the owner turns releases on. Host is any release
// host: its key signs, as for a push.
type ReleaseCheck struct {
	Binding string    `json:"binding"`
	ID      string    `json:"id"`
	Host    string    `json:"host"`
	Repo    string    `json:"repo"`
	Expires time.Time `json:"expires"`
}

type SignedReleaseCheck struct {
	Check     ReleaseCheck `json:"check"`
	Signature []byte       `json:"signature"`
}

// SigningBytes are what the server signs. Their first line is their own, so the signature is good for
// no push (hostclient.GrantBytes) and no command.
func (c ReleaseCheck) SigningBytes() []byte {
	return []byte("intelligence/release/check/v2\n" + runner.TrainDigest(c))
}

// ReleaseQuery asks for the branch's rules, once, for the release TrainID on Host, whose key signs.
type ReleaseQuery struct {
	ID      string    `json:"id"`
	TrainID string    `json:"trainId"`
	Host    string    `json:"host"`
	Repo    string    `json:"repo"`
	Branch  string    `json:"branch"`
	Expires time.Time `json:"expires"`
}

type SignedReleaseQuery struct {
	Query     ReleaseQuery `json:"query"`
	Signature []byte       `json:"signature"`
}

func (q ReleaseQuery) SigningBytes() []byte {
	return []byte("intelligence/release/branch/v1\n" + runner.TrainDigest(q))
}

// How a push ended.
const (
	ReleaseSent    = "sent"
	ReleaseRefused = "refused" // the branch did not change by it
	ReleaseUnknown = "unknown" // it may have: look at the branch, and never send again
)

// ReleaseResult is a push's outcome. Its words are the engine's own, never GitHub's.
type ReleaseResult struct {
	Outcome string `json:"outcome"`
	Code    string `json:"code,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Revoked bool   `json:"revoked"` // a token was made, and is deleted
}

// ReleaseAppCheck is what the App's installation may do and how the branch is protected, and whether
// that is right. Code and Reason are of the first thing that is not.
type ReleaseAppCheck struct {
	Binding     string            `json:"binding,omitempty"`
	OK          bool              `json:"ok"`
	Code        string            `json:"code,omitempty"`
	Reason      string            `json:"reason,omitempty"`
	Permissions map[string]string `json:"permissions,omitempty"`
	Branch      *ReleaseBranch    `json:"branch,omitempty"` // nil: not looked at, since the App itself is not right
}

// Whether the App can get past the branch's rules.
const (
	ReleaseBypassNever   = "never"
	ReleaseBypassCan     = "can_bypass"
	ReleaseBypassUnknown = "unknown" // GitHub does not say. It is shown, and stops nothing
)

// ReleaseBranch is the branch as GitHub has it now, and whether its rules fit releases.
type ReleaseBranch struct {
	OK      bool     `json:"ok"`
	Code    string   `json:"code,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Tip     string   `json:"tip,omitempty"`
	Rules   []string `json:"rules,omitempty"` // the kinds of rule on it (GitHub's names), sorted
	Bypass  string   `json:"bypass,omitempty"`
	Revoked bool     `json:"revoked"` // a token was made, and is deleted
}

const (
	codeNotConfigured   = "not_configured"
	codeSetupMismatch   = "setup_mismatch"
	codeBadGrant        = "bad_grant"
	codeGrantExpired    = "grant_expired"
	codeGrantUsed       = "grant_used"
	codeStateUnknown    = "state_unknown"
	codeNotLand         = "not_land"
	codeStateMismatch   = "state_mismatch"
	codeTooLarge        = "too_large"
	codePushUnreadable  = "push_unreadable"
	codePushMismatch    = "push_mismatch"
	codeNotFastForward  = "not_fast_forward"
	codeNoKey           = "no_key"
	codeBadKey          = "bad_key"
	codeNotInstalled    = "not_installed"
	codeSuspended       = "suspended"
	codeWrongApp        = "wrong_app"
	codeAllRepositories = "all_repositories"
	codeNoWrite         = "no_write"
	codeWorkflows       = "workflows"
	codeTooWide         = "too_wide"
	codeGitHubDown      = "github_down"
	codeNoToken         = "no_token"
	codeMoved           = "moved"
	codeGitHubRefused   = "github_refused"
	codeUnknown         = "unknown_result"
	codeNotConfirmed    = "not_confirmed"
	codeRulesUnread     = "rules_unreadable"
	codeRulesMissing    = "rules_missing"
	codeRulesBlock      = "rules_block"
	codeCanBypass       = "can_bypass"
)

// releaseReasons is every sentence the engine answers with.
var releaseReasons = map[string]string{
	codeNotConfigured:   "The secret broker has no release App set up.",
	codeSetupMismatch:   "The server and the secret broker have different release settings.",
	codeBadGrant:        "The push has no valid permission from the server.",
	codeGrantExpired:    "The permission for this push is not valid at this time.",
	codeGrantUsed:       "The permission for this push was used already.",
	codeStateUnknown:    "The secret broker could not read the queue's state.",
	codeNotLand:         "The merge queue is not turned on to land.",
	codeStateMismatch:   "The push is not the release that is under way.",
	codeTooLarge:        "The push is larger than the limit.",
	codePushUnreadable:  "The push did not arrive whole.",
	codePushMismatch:    "The push is not the one approved change of the one branch.",
	codeNotFastForward:  "The push does not prove that it only adds commits to the branch.",
	codeNoKey:           "The release App's key is missing.",
	codeBadKey:          "The release App's key cannot be read.",
	codeNotInstalled:    "The release App is not installed on the repository.",
	codeSuspended:       "The release App's installation is suspended.",
	codeWrongApp:        "The installation belongs to another App.",
	codeAllRepositories: "The release App is installed on every repository: limit it to this one.",
	codeNoWrite:         "The release App lacks write access to the repository's contents.",
	codeWorkflows:       "The release App may change workflow files, which it must not.",
	codeTooWide:         "The release App has more permissions than it needs.",
	codeGitHubDown:      "GitHub did not answer as expected.",
	codeNoToken:         "GitHub gave no token for the push.",
	codeMoved:           "The branch moved since the release was tested.",
	codeGitHubRefused:   "GitHub refused the push.",
	codeUnknown:         "The push may have happened: its result did not come back.",
	codeNotConfirmed:    "The owner's confirmation is for another App, branch or set of hosts.",
	codeRulesUnread:     "The branch's protection rules could not be read.",
	codeRulesMissing:    "The branch is not protected against deletion and rewriting.",
	codeRulesBlock:      "The branch has a rule that may stop a direct push.",
	codeCanBypass:       "The release App can get past the branch's rules, which it must not.",
}

func releaseRefusal(code string) ReleaseResult {
	return ReleaseResult{Outcome: ReleaseRefused, Code: code, Reason: releaseReasons[code]}
}

// releasePermissions is all a release token may do, and releaseExtras what its App may have beside.
var (
	releasePermissions = map[string]string{"contents": "write", "metadata": "read"}
	releaseExtras      = map[string]string{"checks": "read"}
	releaseReadOnly    = map[string]string{"contents": "read", "metadata": "read"}
)

// releaseNeeds are the rules the branch must have, and releaseHarmless the others that no release push
// can meet. Any other kind may stop one, also one this version does not know.
var (
	releaseNeeds    = []string{"deletion", "non_fast_forward"}
	releaseHarmless = []string{"creation"}
)

// ReleaseEngine makes release pushes. A nil one refuses everything as not configured.
type ReleaseEngine struct {
	c       ReleaseConfig
	binding string
	app     *GitHubApp
	git     string
	now     func() time.Time
	started time.Time
	one     chan struct{} // one push at a time: each is held in memory

	mu   sync.Mutex
	used map[string]time.Time // a push's lease, or a check's or query's id → until when it is kept
}

var releaseBranchRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)

// NewReleaseEngine checks c. A missing or wrong setting is an error and no engine.
func NewReleaseEngine(c ReleaseConfig) (*ReleaseEngine, error) {
	repo, ok := normalizeRepo(c.Repo)
	switch {
	case !ok || repo != c.Repo:
		return nil, errors.New("the release repository must be github.com/<owner>/<name>, in lower case")
	case !releaseBranchRE.MatchString(c.Branch) || strings.Contains(c.Branch, "..") || strings.Contains(c.Branch, "//") ||
		strings.HasSuffix(c.Branch, "/") || strings.HasSuffix(c.Branch, ".") || strings.HasSuffix(c.Branch, ".lock"):
		return nil, errors.New("the release branch is not a branch name")
	case c.Account <= 0:
		return nil, errors.New("the release engine needs its account")
	case len(c.HostKeys) == 0:
		return nil, errors.New("the release engine needs each release host's key")
	case c.Key == nil || c.State == nil:
		return nil, errors.New("the release engine needs its key and its state")
	case c.OtherAppID != "" && c.OtherAppID == c.AppID:
		return nil, errors.New("the release App must be an App of its own")
	case c.MaxPush < 0 || c.MaxPush > releaseMaxPush:
		return nil, errors.New("the release push limit is out of range")
	}
	keys, seen := make(map[string]ed25519.PublicKey, len(c.HostKeys)), map[string]bool{}
	for host, key := range c.HostKeys {
		key = bytes.Clone(key) // the caller may write to its own later
		if host == "" || len(key) != ed25519.PublicKeySize {
			return nil, errors.New("a release host's key is not an Ed25519 public key")
		}
		if seen[string(key)] {
			return nil, errors.New("two release hosts have the same key: each needs its own")
		}
		keys[host], seen[string(key)] = key, true
	}
	c.HostKeys = keys
	if c.MaxPush == 0 {
		c.MaxPush = DefaultReleaseMaxPush
	}
	if c.stallAfter == 0 {
		c.stallAfter = ReleaseGrantTTL
	}
	if c.GitURL == "" {
		c.GitURL = "https://github.com"
	}
	u, err := url.Parse(strings.TrimRight(c.GitURL, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Scheme != "https" && (u.Scheme != "http" || !loopback(u.Hostname())) {
		return nil, errors.New("the release Git address must be an https URL (http only on loopback)")
	}
	// No proxy, no redirect and no kept connection: the token goes to GitHub alone, and a lost answer
	// makes no transport send a push again.
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSHandshakeTimeout: 10 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	app, err := NewGitHubApp(GitHubConfig{AppID: c.AppID, APIURL: c.APIURL, HTTP: client})
	if err != nil {
		return nil, errors.New("the release App's id or API address is not valid")
	}
	if c.Logf == nil {
		c.Logf = log.Printf
	}
	owner, name := githubOwnerName(repo)
	return &ReleaseEngine{c: c, binding: c.Binding(), app: app, git: u.String() + "/" + owner + "/" + name + ".git", now: time.Now, started: time.Now(),
		one: make(chan struct{}, 1), used: map[string]time.Time{}}, nil
}

// ReleaseKey opens account's release App key; it is ReleaseConfig.Key for b.
func (b *Broker) ReleaseKey(account int64) func(context.Context) (Value, error) {
	return func(ctx context.Context) (Value, error) { return b.Root(ctx, account, GitHubReleaseKeyRoot) }
}

// signed says whether the server signed message for host.
func (e *ReleaseEngine) signed(host string, message, signature []byte) bool {
	key, ok := e.c.HostKeys[host]
	return ok && ed25519.Verify(key, message, signature)
}

// timely says whether what expires then holds now. What would live longer than ReleaseGrantTTL is
// refused, whatever the server signed.
func (e *ReleaseEngine) timely(expires time.Time) bool {
	left := expires.Sub(e.now())
	return left > 0 && left <= ReleaseGrantTTL
}

// holds says whether work under ctx, for what expires then, may go on.
func (e *ReleaseEngine) holds(ctx context.Context, expires time.Time) bool {
	return ctx.Err() == nil && e.now().Before(expires)
}

// use takes id, and refuses it from then on. It forgets id after keep, so keep must not be before the
// last moment at which something else would still let id through.
func (e *ReleaseEngine) use(id string, keep time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	maps.DeleteFunc(e.used, func(_ string, until time.Time) bool { return until.Before(now) })
	if _, ok := e.used[id]; ok {
		return false
	}
	e.used[id] = keep
	return true
}

// release reads trainID's state, and says why it is not a release to work for ("" when it is).
func (e *ReleaseEngine) release(ctx context.Context, trainID string) (ReleaseState, string) {
	s, err := e.c.State(ctx, trainID)
	switch {
	case err != nil:
		return s, codeStateUnknown
	case s.Mode != releaseMode || !s.Confirmed || s.Stopped:
		return s, codeNotLand
	case s.Binding != e.binding:
		return s, codeNotConfirmed
	case s.TrainID != trainID || s.Repo != e.c.Repo || s.Branch != e.c.Branch:
		return s, codeStateMismatch
	}
	return s, ""
}

// live reads the state, and says why g is not the push that is under way, or may no longer go on
// ("" when it may).
func (e *ReleaseEngine) live(ctx context.Context, g runner.TrainGrant) (ReleaseState, string) {
	s, code := e.release(ctx, g.TrainID)
	switch {
	case !e.holds(ctx, g.Expires):
		return s, codeGrantExpired
	case code != "":
		return s, code
	case s.Phase != releasePhase || s.Command != g.CommandID || s.Epoch != g.Epoch || s.Lease != g.Lease || !e.now().Before(s.LeaseUntil) ||
		s.Host != g.Target.Host || s.Base != g.Base || s.Tip != g.Tip:
		return s, codeStateMismatch
	}
	return s, ""
}

// Push checks and makes the push that body, a git-receive-pack request, asks for. One push is read at a
// time, and a Read that blocks is not cut here: the caller must see that body ends (Handler sets a
// deadline).
func (e *ReleaseEngine) Push(ctx context.Context, s hostclient.SignedTrainGrant, body io.Reader) ReleaseResult {
	if e == nil {
		return releaseRefusal(codeNotConfigured)
	}
	r := e.push(ctx, s, body)
	if r.Outcome == ReleaseSent {
		e.c.Logf("release push: sent")
	} else {
		e.c.Logf("release push: %s: %s", r.Outcome, r.Reason)
	}
	return r
}

func (e *ReleaseEngine) push(ctx context.Context, s hostclient.SignedTrainGrant, body io.Reader) (result ReleaseResult) {
	g := s.Grant
	t := g.Target
	if !e.signed(t.Host, hostclient.GrantBytes(g), s.Signature) || !t.Valid() || t.Account != e.c.Account ||
		t.Repo != e.c.Repo || t.Branch != e.c.Branch ||
		!isUUID(g.CommandID) || !isUUID(g.TrainID) || !isUUID(g.Epoch) || !isUUID(g.Lease) || !oidRE.MatchString(g.Base) || !oidRE.MatchString(g.Tip) ||
		g.Base == zeroOID || g.Tip == zeroOID || g.Base == g.Tip {
		return releaseRefusal(codeBadGrant)
	}
	if !e.timely(g.Expires) || e.now().Sub(e.started) < releaseWarmup {
		return releaseRefusal(codeGrantExpired)
	}
	ctx, cancel := context.WithTimeout(ctx, g.Expires.Sub(e.now()))
	defer cancel()
	if _, code := e.live(ctx, g); code != "" {
		return releaseRefusal(code)
	}
	select {
	case e.one <- struct{}{}:
		defer func() { <-e.one }()
	case <-ctx.Done():
	}
	if !e.holds(ctx, g.Expires) { // select may take the place although ctx is over
		return releaseRefusal(codeGrantExpired)
	}
	if body == nil {
		return releaseRefusal(codePushUnreadable)
	}
	data, err := io.ReadAll(io.LimitReader(contextReader{ctx, body}, e.c.MaxPush+1))
	switch {
	case int64(len(data)) > e.c.MaxPush:
		return releaseRefusal(codeTooLarge)
	case err != nil:
		return releaseRefusal(codePushUnreadable)
	}
	cmd, pack, err := readPush(data)
	if err != nil || cmd != (pushCommand{g.Base, g.Tip, "refs/heads/" + e.c.Branch}) {
		return releaseRefusal(codePushMismatch)
	}
	commits, err := readPack(ctx, pack)
	if !e.holds(ctx, g.Expires) {
		return releaseRefusal(codeGrantExpired)
	}
	if err != nil || !commits.descends(g.Tip, g.Base) {
		return releaseRefusal(codeNotFastForward)
	}
	// Every check that needs no credential has passed. Waiting, reading and checking took time, so the
	// state is read again: a stop since then opens no key.
	state, code := e.live(ctx, g)
	if code != "" {
		return releaseRefusal(code)
	}
	// One push for each lease, so its record outlives the lease and not only this grant: a later grant
	// for the same lease must not send again what may have been sent.
	if !e.use("push "+g.Lease, state.LeaseUntil.Add(releaseIDKept)) {
		return releaseRefusal(codeGrantUsed)
	}

	app, code := e.installation(ctx)
	if code != "" {
		return releaseRefusal(code)
	}
	token, ok, revoked := e.mint(ctx, app, releasePermissions)
	if !ok {
		result = releaseRefusal(codeNoToken)
		result.Revoked = revoked
		return result
	}
	defer func() { result.Revoked = e.revoke(ctx, token) }()
	if at, ok := e.tip(ctx, token); !ok {
		return releaseRefusal(codeGitHubDown)
	} else if at != g.Base {
		return releaseRefusal(codeMoved)
	}
	// The last look before the send: a stop since the key was opened ends it here.
	if _, code := e.live(ctx, g); code != "" {
		return releaseRefusal(code)
	}
	return e.send(ctx, token, cmd, pack)
}

// releaseApp is the App's installation on the repository, and the App's own short login to it.
type releaseApp struct {
	id    int64
	jwt   string
	perms map[string]string
}

// installation opens the App's key, reads what its installation on the repository may do and says what
// is wrong with it ("" when nothing). It makes no token.
func (e *ReleaseEngine) installation(ctx context.Context) (releaseApp, string) {
	v, err := e.c.Key(ctx)
	if errors.Is(err, ErrNotFound) {
		return releaseApp{}, codeNoKey
	}
	if err != nil {
		return releaseApp{}, codeBadKey
	}
	key, err := parseGitHubAppKey([]byte(v.Reveal()))
	if err != nil {
		return releaseApp{}, codeBadKey
	}
	jwt, err := e.app.jwt(key, e.now())
	if err != nil {
		return releaseApp{}, codeBadKey
	}
	var in struct {
		ID          int64             `json:"id"`
		AppID       json.Number       `json:"app_id"`
		Selection   string            `json:"repository_selection"`
		Suspended   *string           `json:"suspended_at"`
		Permissions map[string]string `json:"permissions"`
	}
	owner, name := githubOwnerName(e.c.Repo)
	status, err := e.app.call(ctx, http.MethodGet, "/repos/"+owner+"/"+name+"/installation", jwt, nil, &in)
	app := releaseApp{id: in.ID, jwt: jwt, perms: in.Permissions}
	switch {
	case status == http.StatusNotFound:
		return releaseApp{}, codeNotInstalled
	case err != nil || status != http.StatusOK || in.ID <= 0:
		return releaseApp{}, codeGitHubDown
	case in.AppID.String() != e.c.AppID:
		return app, codeWrongApp
	case in.Suspended != nil:
		return app, codeSuspended
	case in.Selection != "selected":
		return app, codeAllRepositories
	}
	return app, releaseVerdict(in.Permissions)
}

// mint makes a token for the one repository that may do perms. It is this engine's own and not
// GitHubApp.mint, which drops some answers with a token in them: here any token that GitHub gave and
// that is not right is deleted (revoked), however the rest of the answer reads, and is never returned.
func (e *ReleaseEngine) mint(ctx context.Context, app releaseApp, perms map[string]string) (token Value, ok, revoked bool) {
	_, name := githubOwnerName(e.c.Repo)
	// Only the token has a type here, so that nothing else in the answer can hide it.
	var out struct {
		Token        string          `json:"token"`
		ExpiresAt    json.RawMessage `json:"expires_at"`
		Permissions  json.RawMessage `json:"permissions"`
		Repositories json.RawMessage `json:"repositories"`
	}
	status, err := e.app.call(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", app.id), app.jwt,
		map[string]any{"repositories": []string{name}, "permissions": perms}, &out)
	if out.Token == "" {
		return Value{}, false, false
	}
	token = Value{s: out.Token}
	var expires time.Time
	var may map[string]string
	var repos []struct {
		Name string `json:"name"`
	}
	if err == nil && status == http.StatusCreated &&
		json.Unmarshal(out.ExpiresAt, &expires) == nil && !expires.IsZero() &&
		json.Unmarshal(out.Permissions, &may) == nil && tooMuch(may, perms) == "" &&
		json.Unmarshal(out.Repositories, &repos) == nil && len(repos) == 1 && strings.EqualFold(repos[0].Name, name) {
		return token, true, false
	}
	return Value{}, false, e.revoke(ctx, token)
}

// releaseVerdict says what is wrong with an App that may do perms: too little, or more than it needs.
func releaseVerdict(perms map[string]string) string {
	if perms["contents"] != "write" {
		return codeNoWrite
	}
	if perms["workflows"] != "" {
		return codeWorkflows
	}
	allowed := maps.Clone(releasePermissions)
	maps.Copy(allowed, releaseExtras)
	if tooMuch(perms, allowed) != "" {
		return codeTooWide
	}
	return ""
}

// CheckApp says what the App's installation may do and how the branch is protected. It is the owner's
// check as they turn releases on, so it works in every mode; the engine knows that they asked only by
// the server's signature. Its one token may only read, and is deleted before the answer. It works right
// after a start too (releaseWarmup is for pushes): one check asked for twice only reads twice.
func (e *ReleaseEngine) CheckApp(ctx context.Context, s SignedReleaseCheck) ReleaseAppCheck {
	if e == nil {
		return ReleaseAppCheck{Code: codeNotConfigured, Reason: releaseReasons[codeNotConfigured]}
	}
	answer := func(code string, perms map[string]string) ReleaseAppCheck {
		return ReleaseAppCheck{Binding: e.binding, OK: code == "", Code: code, Reason: releaseReasons[code], Permissions: perms}
	}
	c := s.Check
	switch {
	case !e.signed(c.Host, c.SigningBytes(), s.Signature) || !isUUID(c.ID) || c.Repo != e.c.Repo:
		return answer(codeBadGrant, nil)
	case c.Binding == "" || c.Binding != e.binding:
		return answer(codeSetupMismatch, nil)
	case !e.timely(c.Expires):
		return answer(codeGrantExpired, nil)
	case !e.use("check "+c.ID, c.Expires.Add(releaseIDKept)):
		return answer(codeGrantUsed, nil)
	}
	ctx, cancel := context.WithTimeout(ctx, c.Expires.Sub(e.now()))
	defer cancel()
	app, code := e.installation(ctx)
	if code != "" {
		return answer(code, app.perms)
	}
	b := e.branch(ctx, app)
	out := answer(b.Code, app.perms)
	out.Branch = &b
	return out
}

// CheckBranch reads the branch and its rules for a release that is being prepared. In any other state
// it opens no key.
func (e *ReleaseEngine) CheckBranch(ctx context.Context, s SignedReleaseQuery) ReleaseBranch {
	if e == nil {
		return branchRefusal(codeNotConfigured)
	}
	q := s.Query
	switch {
	case !e.signed(q.Host, q.SigningBytes(), s.Signature) || !isUUID(q.ID) || !isUUID(q.TrainID) || q.Repo != e.c.Repo || q.Branch != e.c.Branch:
		return branchRefusal(codeBadGrant)
	case !e.timely(q.Expires):
		return branchRefusal(codeGrantExpired)
	}
	ctx, cancel := context.WithTimeout(ctx, q.Expires.Sub(e.now()))
	defer cancel()
	now, code := e.release(ctx, q.TrainID)
	if code == "" && (now.Host != q.Host || !slices.Contains(releasePreparing, now.Phase)) {
		code = codeStateMismatch
	}
	if code != "" {
		return branchRefusal(code)
	}
	if !e.use("branch "+q.ID, q.Expires.Add(releaseIDKept)) {
		return branchRefusal(codeGrantUsed)
	}
	app, code := e.installation(ctx)
	if code != "" {
		return branchRefusal(code)
	}
	return e.branch(ctx, app)
}

func branchRefusal(code string) ReleaseBranch {
	return ReleaseBranch{Code: code, Reason: releaseReasons[code]}
}

// branch reads the branch and its rules, with a token of its own that may only read.
func (e *ReleaseEngine) branch(ctx context.Context, app releaseApp) (b ReleaseBranch) {
	token, ok, revoked := e.mint(ctx, app, releaseReadOnly)
	if !ok {
		b = branchRefusal(codeNoToken)
		b.Revoked = revoked
		return b
	}
	defer func() { b.Revoked = e.revoke(ctx, token) }()
	code := e.readBranch(ctx, token, &b)
	b.OK, b.Code, b.Reason = code == "", code, releaseReasons[code]
	return b
}

func (e *ReleaseEngine) readBranch(ctx context.Context, token Value, b *ReleaseBranch) string {
	owner, name := githubOwnerName(e.c.Repo)
	get := func(path string, out any) (int, error) {
		return e.app.call(ctx, http.MethodGet, "/repos/"+owner+"/"+name+path, token.Reveal(), nil, out)
	}
	branch := url.PathEscape(e.c.Branch)
	var rules []struct {
		Type    string `json:"type"`
		Ruleset int64  `json:"ruleset_id"`
	}
	status, err := get(fmt.Sprintf("/rules/branches/%s?per_page=%d", branch, releaseRulesPage), &rules)
	if err != nil || status != http.StatusOK || len(rules) >= releaseRulesPage { // more pages: not all are read
		return codeRulesUnread
	}
	sets := map[int64]bool{}
	for _, r := range rules {
		b.Rules, sets[r.Ruleset] = append(b.Rules, r.Type), true
	}
	slices.Sort(b.Rules)
	b.Rules = slices.Compact(b.Rules)
	for _, kind := range b.Rules {
		if !slices.Contains(releaseNeeds, kind) && !slices.Contains(releaseHarmless, kind) {
			return codeRulesBlock
		}
	}
	for _, need := range releaseNeeds {
		if !slices.Contains(b.Rules, need) {
			return codeRulesMissing
		}
	}
	bypass := ReleaseBypassNever
	for _, id := range slices.Sorted(maps.Keys(sets)) {
		var set struct {
			Bypass *string `json:"current_user_can_bypass"` // the App's own, which is who asks
		}
		status, err := get(fmt.Sprintf("/rulesets/%d", id), &set)
		switch {
		case err == nil && (status == http.StatusForbidden || status == http.StatusNotFound):
			bypass = ReleaseBypassUnknown
		case err != nil || status != http.StatusOK:
			return codeRulesUnread
		case set.Bypass == nil:
			bypass = ReleaseBypassUnknown
		case *set.Bypass != "never":
			b.Bypass = ReleaseBypassCan
			return codeCanBypass
		}
	}
	b.Bypass = bypass
	var at struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	status, err = get("/branches/"+branch, &at)
	if err != nil || status != http.StatusOK || !oidRE.MatchString(at.Commit.SHA) {
		return codeGitHubDown
	}
	b.Tip = at.Commit.SHA
	return ""
}

// revoke deletes token at GitHub, whatever became of ctx and of what it was made for. Each try has its
// own limit, so one that hangs leaves time for the next.
func (e *ReleaseEngine) revoke(ctx context.Context, token Value) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	for try := range 3 {
		if try > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(try) * 250 * time.Millisecond):
			}
		}
		one, stop := context.WithTimeout(ctx, 6*time.Second)
		_, err := e.app.revoke(one, token)
		stop()
		if err == nil {
			return true
		}
	}
	e.c.Logf("release: a token was not deleted at GitHub; it ends by itself within the hour")
	return false
}

func (e *ReleaseEngine) request(ctx context.Context, method, path string, token Value, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.git+path, body)
	if err != nil {
		return nil, err
	}
	req.GetBody = nil // never sent twice
	req.SetBasicAuth("x-access-token", token.Reveal())
	req.Header.Set("User-Agent", "git/intelligence-secret-broker")
	return e.app.http.Do(req)
}

// tip is the branch's commit now, as GitHub offers it to a push.
func (e *ReleaseEngine) tip(ctx context.Context, token Value) (string, bool) {
	resp, err := e.request(ctx, http.MethodGet, "/info/refs?service=git-receive-pack", token, nil)
	if err != nil {
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, releaseMaxAdvert))
	if err != nil || resp.StatusCode != http.StatusOK {
		return "", false
	}
	line, data, flush, err := pktLine(data)
	if err != nil || flush || strings.TrimSpace(string(line)) != "# service=git-receive-pack" {
		return "", false
	}
	if _, data, flush, err = pktLine(data); err != nil || !flush {
		return "", false
	}
	for {
		line, data, flush, err = pktLine(data)
		if err != nil {
			return "", false
		}
		if flush {
			return "", true // no such branch: no commit's name, so it is not the base
		}
		text, _, _ := strings.Cut(strings.TrimSuffix(string(line), "\n"), "\x00")
		if oid, ref, ok := strings.Cut(text, " "); ok && ref == "refs/heads/"+e.c.Branch {
			return oid, oidRE.MatchString(oid)
		}
	}
}

// send makes the push. The command is written anew, so nothing but the pack is the sender's. GitHub
// moves the branch only from cmd.old, and the repository's rules hold there too.
func (e *ReleaseEngine) send(ctx context.Context, token Value, cmd pushCommand, pack []byte) ReleaseResult {
	unknown := ReleaseResult{Outcome: ReleaseUnknown, Code: codeUnknown, Reason: releaseReasons[codeUnknown]}
	line := cmd.old + " " + cmd.tip + " " + cmd.ref + "\x00report-status agent=intelligence-secret-broker"
	head := fmt.Sprintf("%04x%s0000", len(line)+4, line)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.git+"/git-receive-pack", io.MultiReader(strings.NewReader(head), bytes.NewReader(pack)))
	if err != nil {
		return releaseRefusal(codeGitHubDown)
	}
	req.ContentLength = int64(len(head) + len(pack))
	req.SetBasicAuth("x-access-token", token.Reveal())
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	req.Header.Set("Accept", "application/x-git-receive-pack-result")
	req.Header.Set("User-Agent", "git/intelligence-secret-broker")
	resp, err := e.app.http.Do(req)
	if err != nil {
		return unknown
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound: // before any push was read
		return releaseRefusal(codeGitHubRefused)
	default:
		return unknown
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return unknown
	}
	moved, err := readReport(data, cmd.ref)
	switch {
	case err != nil:
		return unknown
	case !moved:
		return releaseRefusal(codeGitHubRefused)
	}
	return ReleaseResult{Outcome: ReleaseSent}
}

// ReleaseAdvertisement is what the host's git is told of the remote before it pushes for g: the one
// branch, at g's base. no-thin makes git send a pack that needs nothing outside it, which the engine
// can check.
func ReleaseAdvertisement(g runner.TrainGrant) []byte {
	service := "# service=git-receive-pack\n"
	line := g.Base + " refs/heads/" + g.Target.Branch + "\x00report-status ofs-delta no-thin object-format=sha1 agent=intelligence\n"
	return fmt.Appendf(nil, "%04x%s0000%04x%s0000", len(service)+4, service, len(line)+4, line)
}

// Report is r as git reads it after a push to ref (report-status). An unknown result has none: git
// then says that the push failed to finish, and does not say that it was refused.
func (r ReleaseResult) Report(ref string) []byte {
	line := "ok " + ref + "\n"
	switch r.Outcome {
	case ReleaseSent:
	case ReleaseRefused:
		line = "ng " + ref + " " + r.Reason + "\n"
	default:
		return nil
	}
	return fmt.Appendf(nil, "%04xunpack ok\n%04x%s0000", len("unpack ok\n")+4, len(line)+4, line)
}

// ReleaseGrantHeader carries what the server signed, as base64 JSON: a grant
// (hostclient.SignedTrainGrant), a SignedReleaseCheck or a SignedReleaseQuery.
const ReleaseGrantHeader = "X-Intelligence-Release"

// Handler serves the engine's routes on the broker's socket: POST /v1/release/push, with the
// git-receive-pack request as its body, and with none POST /v1/release/check (CheckApp) and
// POST /v1/release/branch (CheckBranch).
func (e *ReleaseEngine) Handler() http.Handler {
	answer := func(w http.ResponseWriter, ok bool, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if !ok {
			w.WriteHeader(http.StatusForbidden)
		}
		_ = json.NewEncoder(w).Encode(v)
	}
	stall := ReleaseGrantTTL
	if e != nil {
		stall = e.c.stallAfter
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/release/push", func(w http.ResponseWriter, r *http.Request) {
		var s hostclient.SignedTrainGrant
		readReleaseHeader(r, &s) // a zero grant is refused as unsigned
		// A push that stops arriving would keep every other out for as long as it stays open.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(stall))
		res := e.Push(r.Context(), s, r.Body)
		answer(w, res.Outcome != ReleaseRefused, res)
	})
	mux.HandleFunc("POST /v1/release/check", func(w http.ResponseWriter, r *http.Request) {
		var s SignedReleaseCheck
		readReleaseHeader(r, &s)
		answer(w, true, e.CheckApp(r.Context(), s))
	})
	mux.HandleFunc("POST /v1/release/branch", func(w http.ResponseWriter, r *http.Request) {
		var s SignedReleaseQuery
		readReleaseHeader(r, &s)
		answer(w, true, e.CheckBranch(r.Context(), s))
	})
	return mux
}

func readReleaseHeader[T any](r *http.Request, into *T) {
	raw := r.Header.Get(ReleaseGrantHeader)
	if len(raw) > 8<<10 {
		return
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return
	}
	var v T
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(&v) == nil {
		*into = v
	}
}
