package web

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
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/gateway"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/lead"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// What a release host does through the server (README, Merge queue): it claims its one push, fetches the
// changes, and sends the push with Git, which the server hands to the secret broker. The server never has
// a login of the repository either. Each of these routes answers 404 unless releases are on.

type releaseKey struct {
	account int64
	repo    string
}

// ReleaseConfig sets the server up for the merge queue's releases of one or more repositories. Its zero value is a
// server that makes none.
type ReleaseConfig struct {
	Settings *workflow.ReleaseSettings  // nil: nothing is bound (backward-compatible singular repo)
	Repos    []workflow.ReleaseSettings // multi-repo/lane release settings
	Missing  []string                   // the names of RELEASE_ settings that are not there, or not right
	// Proxies (RELEASE_TRUSTED_PROXIES) are the reverse proxies whose word that a host's connection is
	// encrypted counts. Nil: none, so a release command is signed only on a connection with TLS here.
	Proxies  *gateway.Forwarders
	Broker   workflow.ReleaseBroker // nil: every release is refused
	GitHub   PublicGitHub
	Coalesce *workflow.CoalesceConfig // nil: start trains immediately without waiting
	// Lifetime is how long this server works on releases. Default: Config.Context.
	Lifetime context.Context
}

func (r ReleaseConfig) allSettings() []workflow.ReleaseSettings {
	if len(r.Repos) == 0 {
		if r.Settings == nil {
			return nil
		}
		return []workflow.ReleaseSettings{*r.Settings}
	}
	out := make([]workflow.ReleaseSettings, 0, len(r.Repos)+1)
	seen := map[releaseKey]bool{}
	for _, s := range r.Repos {
		k := releaseKey{s.Account, s.Repo}
		seen[k] = true
		out = append(out, s)
	}
	if r.Settings != nil {
		k := releaseKey{r.Settings.Account, r.Settings.Repo}
		if !seen[k] {
			out = append([]workflow.ReleaseSettings{*r.Settings}, out...)
		}
	}
	return out
}

// maxReleasePush is the largest push the relay takes: the broker's own limit, and room for the command.
const maxReleasePush = secretbroker.DefaultReleaseMaxPush + 4096

// releaseAnswerWait is how long the broker may take after a grant's end: it deletes its token before it answers.
const releaseAnswerWait = 30 * time.Second

// GitHubRepoChecker asks the secret broker about a repository's GitHub App permissions,
// branch protection rules, and .intelligence/{queue.txt,release.json}
// (secretbroker.Client.GitHubCheckRepo).
type GitHubRepoChecker interface {
	GitHubCheckRepo(ctx context.Context, req secretbroker.GitHubCheckRepoRequest) (secretbroker.GitHubRepoCheck, error)
}

func repoChecker(cfg Config) GitHubRepoChecker {
	if cfg.RepoChecker != nil {
		return cfg.RepoChecker
	}
	if c, ok := cfg.Releases.Broker.(GitHubRepoChecker); ok && c != nil {
		return c
	}
	if c, ok := cfg.GitCredentials.(GitHubRepoChecker); ok && c != nil {
		return c
	}
	if c, ok := cfg.SecretRequests.(GitHubRepoChecker); ok && c != nil {
		return c
	}
	return nil
}

// bindReleases gives the engine what cfg says. A setup that does not fit binds nothing, and /queue says so.
func (a *app) bindReleases(cfg Config) {
	r := cfg.Releases
	a.wf.ReleaseSetup = workflow.ReleaseSetup{Missing: r.Missing, Signs: a.signsFor}
	a.wf.ReleaseBroker = r.Broker
	a.wf.TrainCoalesce = r.Coalesce
	lifetime := r.Lifetime
	if lifetime == nil {
		lifetime = cfg.Context
	}
	if a.wf.ContainerReleases {
		a.wf.ContainerReleaseActive = func() bool {
			return lifetime.Err() == nil && (cfg.Lead == nil || cfg.Lead.State() == lead.Leading)
		}
		a.wf.MainTip = r.GitHub.Contains
		a.wf.Delivery = a.deliveryReads(r.GitHub)
	}
	all := r.allSettings()
	if len(all) == 0 || len(r.Missing) > 0 {
		return
	}
	if r.Broker == nil {
		a.wf.ReleaseSetup.Missing = []string{"BROKER_SOCKET"}
		return
	}
	bound := make(map[releaseKey]*workflow.ReleaseSettings, len(all))
	files := make(map[string]*releaseFile, len(all))
	for i := range all {
		s := all[i]
		if err := a.wf.BindReleases(lifetime, s); err != nil {
			log.Printf("merge queue releases are not set up: %v", err)
			a.wf.ReleaseSetup.Missing = []string{"RELEASE_ settings that fit together (the server's log says more)"}
			return
		}
		cp := s
		bound[releaseKey{s.Account, s.Repo}] = &cp
		files[s.Repo] = &releaseFile{github: r.GitHub, now: cfg.Now, repo: s.Repo, branch: s.Branch, want: s.Policy()}
	}
	a.releases = bound
	a.wf.MainTip = r.GitHub.Contains
	a.wf.Delivery = a.deliveryReads(r.GitHub)
	a.wf.ReleaseSetup.RulesDiffer = func(ctx context.Context, repo string) bool {
		if f := files[repo]; f != nil {
			return f.differs(ctx, repo)
		}
		return false
	}
}

func (a *app) releaseRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/queue/check-login", a.queueWrite(a.checkReleaseLogin))
	mux.HandleFunc("POST /api/queue/trains/{id}/resolve", a.queueWrite(a.resolveStuckTrain))
	mux.HandleFunc("POST /api/queue/releases/{command}/claim", a.whileLanding(a.hostWrite(a.releaseHost(a.claimTrain))))
	mux.HandleFunc("POST /api/queue/releases/{command}/bundles/{bundle}", a.whileLanding(a.hostWrite(a.releaseHost(a.releaseBundle))))
	mux.HandleFunc("POST /api/queue/releases/{command}/step", a.whileLanding(a.hostWrite(a.releaseHost(a.releaseStep))))
	mux.HandleFunc("GET /api/queue/releases/{command}/git/info/refs", a.whileLanding(a.hostGit(a.releaseHost(a.releaseRefs))))
	mux.HandleFunc("POST /api/queue/releases/{command}/git/git-receive-pack", a.whileLanding(a.hostGit(a.releaseHost(a.relayRelease))))
}

// hostGit is hostWrite for Git, which sends no JSON.
func (a *app) hostGit(h func(accounts.Account, string) http.HandlerFunc) http.HandlerFunc {
	return a.recordRefused(func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		if acct, host, ok := a.hostCaller(w, r); ok {
			h(acct, host)(w, r)
		}
	})
}

// landing says whether releases are on for any configured repository now.
func (a *app) landing(ctx context.Context) (bool, error) {
	for _, s := range a.releases {
		gate, err := a.wf.ReleaseGate(ctx, s.Account, s.Repo)
		if err != nil {
			return false, err
		}
		if gate == workflow.ReleasesLand {
			return true, nil
		}
	}
	return false, nil
}

// landingRepo says whether releases are on for account's repo now.
func (a *app) landingRepo(ctx context.Context, account int64, repo string) (bool, error) {
	s := a.releases[releaseKey{account, repo}]
	if s == nil {
		return false, nil
	}
	gate, err := a.wf.ReleaseGate(ctx, s.Account, s.Repo)
	return err == nil && gate == workflow.ReleasesLand, err
}

// whileLanding is h, and 404 to everybody unless releases are on, as if the route did not exist. It goes
// around all else, so that no other answer tells that it does.
func (a *app) whileLanding(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		on, err := a.landing(r.Context())
		switch {
		case err != nil:
			workflowResult(w, "", err)
		case !on:
			http.NotFound(w, r)
		default:
			h(w, r)
		}
	}
}

func (a *app) hasReleaseAccount(account int64) bool {
	for k := range a.releases {
		if k.account == account {
			return true
		}
	}
	return false
}

// releaseHost is h for the hosts of an account whose releases are configured here.
func (a *app) releaseHost(h func(accounts.Account, string) http.HandlerFunc) func(accounts.Account, string) http.HandlerFunc {
	return func(acct accounts.Account, host string) http.HandlerFunc {
		if !a.hasReleaseAccount(acct.ID) {
			return http.NotFound
		}
		return h(acct, host)
	}
}

// recordRelease puts one act of a release host in the audit log, also when that host has hung up.
func (a *app) recordRelease(r *http.Request, account int64, repo, action, result string, summary map[string]any) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	return audit.Record(ctx, a.cfg.DB, audit.Entry{CreatedAt: a.cfg.Now(), AccountID: audit.AccountID(account), Actor: audit.ActorFrom(r.Context()),
		Action: action, ObjectType: "merge_queue", ObjectID: repo, Result: result, Summary: summary})
}

// claimTrain is POST /api/queue/releases/{command}/claim {"digest", "lease"}: the host's one permission
// to push, signed, for at most 45 seconds.
func (a *app) claimTrain(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var claim hostclient.TrainClaim
		if !decodeWorkflowJSON(w, r, &claim) {
			return
		}
		grant, err := a.wf.ClaimTrain(r.Context(), acct.ID, host, r.PathValue("command"), claim)
		bundleAnswer(w, grant, err)
	}
}

// releaseBundle is POST /api/queue/releases/{command}/bundles/{bundle} {}: a short-lived URL of one change
// that the release is assembled from.
func (a *app) releaseBundle(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if decodeWorkflowJSON(w, r, &struct{}{}) {
			url, err := a.wf.ReleaseBundleURL(r.Context(), acct.ID, host, r.PathValue("command"), r.PathValue("bundle"))
			bundleAnswer(w, map[string]string{"url": url}, err)
		}
	}
}

// releaseStep is POST /api/queue/releases/{command}/step {"digest"}: 200 {"ok": true} while the next check of
// the host's triage may still start, else 404.
func (a *app) releaseStep(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var claim hostclient.TrainClaim
		if !decodeWorkflowJSON(w, r, &claim) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if err := a.wf.CheckTrainStep(r.Context(), acct.ID, host, r.PathValue("command"), claim); err != nil {
			http.NotFound(w, r) // the host starts no check without a plain yes, whatever the reason
			return
		}
		writeJSON(w, hostclient.TrainStep{OK: true})
	}
}

// releaseGrant is the grant that r carries, if this server signed it for host and for the command in r's
// path, and it still holds. Any other request is answered 403.
func (a *app) releaseGrant(w http.ResponseWriter, r *http.Request, acct accounts.Account, host string) (hostclient.SignedTrainGrant, bool) {
	var s hostclient.SignedTrainGrant
	refuse := func() (hostclient.SignedTrainGrant, bool) {
		http.Error(w, "no valid permission to push", http.StatusForbidden)
		return hostclient.SignedTrainGrant{}, false
	}
	values := r.Header.Values(secretbroker.ReleaseGrantHeader)
	if len(values) != 1 || len(values[0]) > 8<<10 {
		return refuse()
	}
	raw, err := base64.StdEncoding.DecodeString(values[0])
	if err != nil {
		return refuse()
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&s) != nil || s.Grant.CommandID != r.PathValue("command") || !a.cfg.Now().Before(s.Grant.Expires) || s.Grant.Target.Account != acct.ID {
		return refuse()
	}
	signer := a.releaseSignerFor(s.Grant.Target.Account, s.Grant.Target.Repo, host)
	if signer == nil || s.Grant.Target != signer.Target || !ed25519.Verify(ed25519.PublicKey(signer.Key[ed25519.PrivateKeySize-ed25519.PublicKeySize:]), hostclient.GrantBytes(s.Grant), s.Signature) {
		return refuse()
	}
	return s, true
}

func releaseHostSigner(s *workflow.ReleaseSettings, host string) *fleet.TrainSigner {
	if s == nil {
		return nil
	}
	for _, h := range s.Hosts {
		if h.Name == host && h.Signer != nil && len(h.Signer.Key) == ed25519.PrivateKeySize {
			return h.Signer
		}
	}
	return nil
}

func (a *app) releaseSignerFor(account int64, repo, host string) *fleet.TrainSigner {
	return releaseHostSigner(a.releases[releaseKey{account, repo}], host)
}

// releaseRefs is GET /api/queue/releases/{command}/git/info/refs?service=git-receive-pack: what Git asks
// before it pushes. It is told of the one branch, at the release's base.
func (a *app) releaseRefs(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("service") != "git-receive-pack" {
			http.Error(w, "only pushes", http.StatusForbidden)
			return
		}
		s, ok := a.releaseGrant(w, r, acct, host)
		if !ok {
			return
		}
		if on, err := a.landingRepo(r.Context(), s.Grant.Target.Account, s.Grant.Target.Repo); err != nil {
			workflowResult(w, "", err)
			return
		} else if !on {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(secretbroker.ReleaseAdvertisement(s.Grant))
	}
}

// relayRelease is POST /api/queue/releases/{command}/git/git-receive-pack: Git's push, which the secret
// broker checks again and makes. An unknown result is 502 with no body: Git must not say that it was refused.
func (a *app) relayRelease(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, ok := a.releaseGrant(w, r, acct, host)
		if !ok {
			return
		}
		if r.Header.Get("Content-Type") != "application/x-git-receive-pack-request" || r.Header.Get("Content-Encoding") != "" {
			http.Error(w, "send a git-receive-pack request", http.StatusUnsupportedMediaType)
			return
		}
		// The whole push is here before the last look at the settings, so nothing slow comes after that.
		_ = http.NewResponseController(w).SetReadDeadline(s.Grant.Expires)
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxReleasePush))
		if err != nil {
			http.Error(w, "the push did not arrive whole", http.StatusBadRequest)
			return
		}
		// The attempt is in the log before the broker can hear of it, and how it ended after: one with no
		// end is a push that nobody can say anything of.
		push := func() map[string]any {
			return map[string]any{"host": host, "train": s.Grant.TrainID, "command": s.Grant.CommandID, "base": s.Grant.Base, "tip": s.Grant.Tip}
		}
		ended := func(result secretbroker.ReleaseResult) error {
			said, summary := audit.ResultDone, push()
			if result.Outcome == secretbroker.ReleaseRefused {
				said = audit.ResultRefused
			}
			summary["outcome"], summary["release_result_code"] = result.Outcome, result.Code
			return a.recordRelease(r, s.Grant.Target.Account, s.Grant.Target.Repo, "merge_queue.push_result", said, summary)
		}
		if err := a.recordRelease(r, s.Grant.Target.Account, s.Grant.Target.Repo, "merge_queue.push", audit.ResultDone, push()); err != nil {
			workflowResult(w, "", err)
			return
		}
		if on, err := a.landingRepo(r.Context(), s.Grant.Target.Account, s.Grant.Target.Repo); err != nil || !on {
			if aerr := ended(secretbroker.ReleaseResult{Outcome: secretbroker.ReleaseRefused, Code: "not_land"}); aerr != nil {
				log.Printf("merge queue push of release %s: %v", s.Grant.TrainID, aerr)
			}
			if err != nil {
				workflowResult(w, "", err)
				return
			}
			http.NotFound(w, r)
			return
		}
		// A host that hangs up does not cut the push short: it could no longer be told how it ended.
		ctx, cancel := context.WithDeadline(context.WithoutCancel(r.Context()), s.Grant.Expires.Add(releaseAnswerWait))
		defer cancel()
		unknown := secretbroker.ReleaseResult{Outcome: secretbroker.ReleaseUnknown, Code: "broker_unavailable"}
		result, err := a.cfg.Releases.Broker.ReleasePush(ctx, s, bytes.NewReader(body))
		defer a.refreshReleaseHost(ctx, host)
		if err != nil {
			log.Printf("merge queue push of release %s: %v", s.Grant.TrainID, err)
			result = unknown
		}
		if err := ended(result); err != nil {
			// The host is told no more than the log is: the release is settled by what the branch holds.
			log.Printf("merge queue push of release %s: %v", s.Grant.TrainID, err)
			result = unknown
		}
		w.Header().Set("Cache-Control", "no-store")
		report := result.Report("refs/heads/" + s.Grant.Target.Branch)
		if report == nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		_, _ = w.Write(report)
	}
}

type checkLoginRequest struct {
	Repo string `json:"repo"`
}

// checkReleaseLogin is POST /api/queue/check-login {"repo"}: what the release App may do and how the
// branch is protected, asked of the secret broker and kept for /queue. It works in every mode, pushes
// nothing and turns nothing on.
func (a *app) checkReleaseLogin(by workflow.QueueActor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req checkLoginRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		s, broker := a.releases[releaseKey{by.Account, req.Repo}], a.cfg.Releases.Broker
		if s == nil {
			if a.wf.ContainerReleases && a.wf.CheckRepo != nil {
				check, err := a.wf.CheckReleaseLogin(r.Context(), by, req.Repo)
				if err != nil {
					var ref *workflow.Refusal
					if errors.Is(err, workflow.ErrNotFound) || errors.As(err, &ref) {
						queueAnswer(w, err)
						return
					}
					log.Printf("merge queue container login check: %v", err)
					workflowMessage(w, http.StatusBadGateway, "The secret broker did not answer. Please try again.")
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				writeJSON(w, check)
				return
			}
			workflowMessage(w, http.StatusConflict, "This server is not set up for releases of this repository.")
			return
		}
		signer := s.Hosts[0].Signer // BindReleases took no setup without one
		q := secretbroker.ReleaseCheck{ID: newStreamID(), Host: signer.Target.Host, Repo: s.Repo, Binding: s.Binding(), Expires: a.cfg.Now().UTC().Add(30 * time.Second)}
		ctx, cancel := context.WithDeadline(r.Context(), q.Expires)
		defer cancel()
		answer, err := broker.ReleaseCheck(ctx, secretbroker.SignedReleaseCheck{Check: q, Signature: ed25519.Sign(signer.Key, q.SigningBytes())})
		if err != nil {
			log.Printf("merge queue login check: %v", err)
			workflowMessage(w, http.StatusBadGateway, "The secret broker did not answer. Please try again.")
			return
		}
		// A broker with older or different settings must also retire a previous success.
		mismatch := answer.Binding != q.Binding
		if mismatch && answer.OK {
			answer = secretbroker.ReleaseAppCheck{Code: "setup_mismatch", Reason: "The server and the secret broker have different release settings."}
		}
		if err := a.wf.SaveReleaseCheck(r.Context(), by, s.Repo, answer); err != nil {
			queueAnswer(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if mismatch {
			workflowMessage(w, http.StatusConflict, answer.Reason)
			return
		}
		writeJSON(w, answer)
	}
}

// signsReleases says whether a release command may be signed on r's connection: only one that is
// encrypted all the way from the host. That is TLS here, or the word of a reverse proxy that the server's
// settings name, at the connection's own address. No header names that proxy, since a caller can send any.
func (a *app) signsReleases(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto := r.Header.Values("X-Forwarded-Proto")
	if len(proto) != 1 || proto[0] != "https" || !strings.HasPrefix(a.cfg.PublicURL, "https://") {
		return false
	}
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && a.cfg.Releases.Proxies.Trusts(r.Context(), peer.Addr())
}

// releaseStreams are the ids of the host streams on this server that release commands are signed on. Which
// stream is a host's now, only the database says: two of one host can overlap, and end in any order.
type releaseStreams struct {
	mu    sync.Mutex
	signs map[string]bool
}

// attach notes the stream id until the function it returns is called.
func (s *releaseStreams) attach(id string, signs bool) (detach func()) {
	if !signs {
		return func() {}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signs == nil {
		s.signs = map[string]bool{}
	}
	s.signs[id] = true
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.signs, id)
	}
}

// Only streams of configured release hosts can change signing readiness.
func (a *app) refreshReleaseHost(ctx context.Context, host string) {
	for _, s := range a.releases {
		if releaseHostSigner(s, host) == nil {
			continue
		}
		if err := a.wf.RefreshReleaseStatus(ctx, s.Account, s.Repo); err != nil && ctx.Err() == nil {
			log.Printf("refreshing release host status (%s): %v", s.Repo, err)
		}
	}
}

// signsFor says whether release commands are signed on host's current stream (workflow.ReleaseSetup.Signs).
// One that is on another server does not count: this one cannot know.
func (a *app) signsFor(ctx context.Context, q workflow.RowQuerier, host string) (bool, error) {
	var id string
	if err := q.QueryRow(ctx, "SELECT coalesce(max(stream_id::text), '') FROM hosts WHERE name = $1", host).Scan(&id); err != nil {
		return false, err
	}
	a.releaseStreams.mu.Lock()
	defer a.releaseStreams.mu.Unlock()
	return a.releaseStreams.signs[id], nil
}

// PublicGitHub reads a public repository with no login.
type PublicGitHub struct {
	API  string       // default https://api.github.com
	HTTP *http.Client // default one that follows no redirect
}

var errGitHubRead = errors.New("GitHub did not answer as expected")

// get reads one address of github.com/<owner>/<name>'s part of the API.
func (g PublicGitHub) get(ctx context.Context, repo, path, accept string, limit int64) (int, []byte, error) {
	slug, ok := strings.CutPrefix(repo, "github.com/")
	if !ok || strings.Count(slug, "/") != 1 {
		return 0, nil, errGitHubRead
	}
	api, client := g.API, g.HTTP
	if api == "" {
		api = "https://api.github.com"
	}
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(api, "/")+"/repos/"+slug+path, nil)
	if err != nil {
		return 0, nil, errGitHubRead
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "merge-queue") // GitHub refuses a request without one
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, errGitHubRead
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return 0, nil, errGitHubRead
	}
	return resp.StatusCode, data, nil
}

var commitNameRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// commitName says whether s names a commit. All zeros is Git's name for none.
func commitName(s string) bool { return commitNameRe.MatchString(s) && strings.Trim(s, "0") != "" }

// Contains says whether commit is in the history of repo's branch (workflow.MainTip). Only what GitHub
// plainly says of these very commits is an answer: a release is settled by it. Anything else is an error.
func (g PublicGitHub) Contains(ctx context.Context, repo, branch, commit string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, has, err := g.branchHas(ctx, repo, branch, commit)
	return has, err
}

// branchHas is Contains, and the tip that it was read at.
func (g PublicGitHub) branchHas(ctx context.Context, repo, branch, commit string) (tip string, has bool, err error) {
	const accept, limit = githubJSON, maxGitHubAnswer
	type named struct {
		SHA string `json:"sha"`
	}
	var at struct {
		Commit named `json:"commit"`
	}
	status, data, err := g.get(ctx, repo, "/branches/"+url.PathEscape(branch), accept, limit)
	if err != nil || status != http.StatusOK || json.Unmarshal(data, &at) != nil || !commitName(at.Commit.SHA) || !commitName(commit) {
		return "", false, errGitHubRead
	}
	if at.Commit.SHA == commit {
		return at.Commit.SHA, true, nil
	}
	var found struct {
		SHA     string `json:"sha"`
		Message string `json:"message"`
	}
	status, data, err = g.get(ctx, repo, "/commits/"+commit, accept, limit)
	switch {
	case err != nil || json.Unmarshal(data, &found) != nil:
		return "", false, errGitHubRead
	case status == http.StatusUnprocessableEntity && found.Message == "No commit found for SHA: "+commit:
		return at.Commit.SHA, false, nil // GitHub's words for a commit that it does not have; 422 alone says other things too
	case status != http.StatusOK || found.SHA != commit:
		return "", false, errGitHubRead
	}
	var compared struct {
		Status    string `json:"status"`
		Base      named  `json:"base_commit"`
		MergeBase named  `json:"merge_base_commit"`
	}
	status, data, err = g.get(ctx, repo, fmt.Sprintf("/compare/%s...%s?per_page=1", commit, at.Commit.SHA), accept, limit)
	if err != nil || status != http.StatusOK || json.Unmarshal(data, &compared) != nil || compared.Base.SHA != commit || !commitName(compared.MergeBase.SHA) {
		return "", false, errGitHubRead
	}
	// The word and the commits must say the same: from commit, the branch is ahead when their common commit is
	// commit itself, behind when it is the branch's own, and diverged when it is a third.
	switch common := compared.MergeBase.SHA; {
	case compared.Status == "ahead" && common == commit:
		return at.Commit.SHA, true, nil
	case compared.Status == "behind" && common == at.Commit.SHA, compared.Status == "diverged" && common != commit && common != at.Commit.SHA:
		return at.Commit.SHA, false, nil
	}
	return "", false, errGitHubRead
}

// releaseFile compares the repository's own release rules with the server's, for /queue. GitHub answers
// few questions without a login, so an answer stands for five minutes, and none for one.
type releaseFile struct {
	github             PublicGitHub
	now                func() time.Time
	repo, branch, want string

	mu     sync.Mutex
	until  time.Time
	differ bool
}

func (f *releaseFile) differs(ctx context.Context, repo string) bool {
	if repo != f.repo {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.now().Before(f.until) {
		return f.differ
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	f.differ, f.until = false, f.now().Add(time.Minute)
	status, data, err := f.github.get(ctx, repo, "/contents/"+runner.ReleaseFile+"?ref="+url.QueryEscape(f.branch), "application/vnd.github.raw+json", 1<<20)
	if err != nil || status != http.StatusOK && status != http.StatusNotFound {
		return false
	}
	rules, err := runner.ParseReleaseRules(data)
	f.differ = status == http.StatusNotFound || err != nil || runner.TrainDigest(rules) != f.want
	f.until = f.now().Add(5 * time.Minute)
	return f.differ
}
