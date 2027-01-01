// Package secretbroker is `intelligence secret-broker` (V2): the one process that reads the
// Vaultwarden broker account and hands catalog secrets to runs, by policy, with an audit row for
// every mint, fetch, revocation and refusal (audit).
//
// It runs apart from the server, as its own database role (db.SecretBrokerGroup: it writes only
// derived_credentials, audit and secret_* tables, and cannot grant itself anything), with its own
// sealing key (BROKER_SEALING_KEY, never INTELLIGENCE_SECRETS_KEY), and answers only on a local
// Unix socket that the server and the gateway share. A run receives a secret only when the run
// requested it (its workflow's or repository's declarations, secret_requests) and a browser session
// granted it to the run's workflow, repository or account (secret_grants): requested ∩ granted.
// Approval none delivers at once, per_run waits for one approval per run, per_use for one per
// delivery; spend secrets are per_use unless the catalog says otherwise.
//
// Nothing here logs a value or a token, and no error carries one.
package secretbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/agenttext"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/secretbox"
)

// Refusals. None carries a value or a token.
var (
	ErrUnauthorized = errors.New("run or gateway credential not accepted")
	ErrBadRequest   = errors.New("bad secret request")
	ErrNotFound     = errors.New("no such run or catalog entry for this account")
	ErrEngine       = errors.New("the catalog entry's engine is not configured in this broker")
)

// DeniedError is a refusal by policy: not requested, not granted, denied by Zach, the wrong
// delivery. Its reason names the secret, never its value.
type DeniedError struct {
	Reason string
	Code   string // which refusal, for a caller that treats it apart (DeniedNoBotName); mostly ""
}

// DeniedNoBotName is a Paseo bot's proposal that PDW would not take in the bot's own name.
const DeniedNoBotName = "no_bot_name"

func (e *DeniedError) Error() string { return "secret refused: " + e.Reason }

// PendingError is a delivery waiting for Zach's approval (ApprovalID, per_run or per_use). Ask
// again, with the approval id, once it is decided.
type PendingError struct {
	ApprovalID string
	Scope      string
}

func (e *PendingError) Error() string {
	return "secret waits for approval " + e.ApprovalID + " (" + e.Scope + ")"
}

// Broker hands catalog secrets to runs. DB connects as the broker's role.
type Broker struct {
	DB      *pgxpool.Pool
	Static  Engine         // the static (Vaultwarden) engine; nil: not configured
	GitHub  *GitHubApp     // the github_app engine; nil: not configured
	PDW     *PDWEngine     // the pdw engine (per-run PDW child tokens); nil: not configured
	Release *ReleaseEngine // makes the merge queue's release pushes; nil: not configured
	Box     *secretbox.Box // BROKER_SEALING_KEY: seals the broker's upstream roots
	Now     func() time.Time
	// Version is reported with its capabilities in secret_broker_status (ReportStatus).
	Version string

	statusMu  sync.Mutex
	startedAt time.Time

	writesAudit atomic.Bool // its role may write audit (audit)
}

func (b *Broker) now() time.Time {
	now := time.Now
	if b.Now != nil {
		now = b.Now
	}
	return now().UTC().Truncate(time.Microsecond)
}

// Owner is what a request is for: one workflow run, one turn of a container bot (for PDW only),
// one container merge train (for GitHub only), one routine gate of a container bot (for PDW only), or
// one shell session (shell.go).
type Owner struct {
	RunID     string `json:"run_id,omitempty"`
	BotTurnID string `json:"bot_turn_id,omitempty"`
	TrainID   string `json:"train_id,omitempty"`
	GateID    string `json:"gate_id,omitempty"`
	ShellID   string `json:"shell_id,omitempty"`
}

func (o Owner) ok() bool { return isUUID(o.RunID) }

// approvals is the secret_approvals column o's approvals are found by, and its id.
func (o Owner) approvals() (string, any) {
	if o.ShellID != "" {
		return "shell_id", o.ShellID
	}
	return "run_id", o.args()
}

// args is the owner as the run_id column takes it: NULL for a bot turn or merge train, which
// matches no run's row.
func (o Owner) args() any {
	if o.RunID == "" {
		return nil
	}
	return o.RunID
}

// errBotTurnRoot refuses a bot turn's run credential everywhere but PDW: a bot reaches no catalog
// secret, GitHub token or SSH session (README, Bots: V2 container turns).
var errBotTurnRoot = &DeniedError{Reason: "a bot turn's run credential reaches only PDW"}

// errTrainRoot refuses a container merge train's run credential everywhere but GitHub: a train
// reaches no Vaultwarden secret, PDW, SSH session or secret catalog.
var errTrainRoot = &DeniedError{Reason: "a merge train's run credential reaches only GitHub"}

// errGateRoot refuses a routine gate's run credential everywhere but PDW, as a bot turn's.
var errGateRoot = &DeniedError{Reason: "a routine gate's run credential reaches only PDW"}

// nullable is s, or NULL when s is empty.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// principals are what a run's grants can name: its workflow and its repository; and, for standing
// PDW, whether it is a V2 run and when it was created.
type principals struct {
	runID      string
	workflowID string
	repos      []string
	v2         bool
	createdAt  time.Time
	// shell: a shell session's, whose repository is known only as GitHub's canonical name. repos are in lower
	// case, a grant names the repository in any, and the strictest of several under its names decides.
	shell    bool
	personal bool // a live, server-bound personal box epoch
}

func (b *Broker) principals(ctx context.Context, q querier, account int64, o Owner) (principals, error) {
	p := principals{runID: o.RunID}
	if !o.ok() {
		return p, errBotTurnRoot
	}
	var repo, repoURL string
	err := q.QueryRow(ctx, `SELECT workflow_id::text, repo, coalesce(repo_url, ''), runtime = 'container', created_at
		FROM workflow_runs WHERE id = $1::uuid AND account_id = $2`,
		o.RunID, account).Scan(&p.workflowID, &repo, &repoURL, &p.v2, &p.createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	p.repos = repoPrincipals(repo)
	if u, ok := normalizeRepo(repoURL); ok {
		p.repos = append(p.repos, u) // a V2 run's repository, as github.com/<owner>/<repo>
	}
	return p, err
}

// entry is a catalog row: where a value is and its policy, never the value.
type entry struct {
	ID, Name, Engine, VaultItemID, Field, DeliveryDefault, Sensitivity string
	Approval                                                           *string
	ProxyRule                                                          json.RawMessage
	MaxLease                                                           time.Duration
}

// resolved is a catalog entry granted to a run, with how it is delivered and what it waits on.
type resolved struct {
	entry
	grant    grant
	delivery string
	approval string
	// full: standing access decides for this run, raised to full before the run was created, and no
	// approval stands before it, so a run admitted with write has it (access).
	full bool
}

// access is what a pdw entry gives a run that asked for asked and was admitted with admitted, what
// the server recorded (secret_requests.admitted_access; "" when nothing did). Standing full access is
// only for a run recorded as admitted with write: a server that predates it records nothing, and one
// that knows it records read for a workflow that names read, so both keep what the grant gives.
func (r resolved) access(asked *string, admitted string) string {
	if r.full && admitted == "write" {
		return "write"
	}
	return effectiveAccess(r.grant.Access, asked)
}

// resolve finds the requested entry and the most specific live grant of it to p.
// It is a DeniedError when there is no such entry or no grant.
func (b *Broker) resolve(ctx context.Context, q querier, account int64, p principals, req Requested) (resolved, error) {
	name := req.Name
	var r resolved
	var rule []byte
	err := q.QueryRow(ctx, `SELECT id::text, name, engine, vault_item_id, field, delivery_default, sensitivity, approval,
			proxy_rule, max_lease
		FROM secret_catalog WHERE account_id = $1 AND name = $2`, account, name).
		Scan(&r.ID, &r.Name, &r.Engine, &r.VaultItemID, &r.Field, &r.DeliveryDefault, &r.Sensitivity, &r.Approval, &rule, &r.MaxLease)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, &DeniedError{Reason: name + " is not in the secret catalog"}
	}
	if err != nil {
		return r, err
	}
	r.ProxyRule = rule
	// Personal access is an account policy for proxy delivery only. Do
	// not manufacture a workflow grant or change a catalog entry's scope.
	if p.personal && r.DeliveryDefault == "proxy" && (r.Engine == "static" || r.Engine == "pdw") {
		r.delivery, r.approval = "proxy", "none"
		return r, nil
	}
	return b.resolveGrant(ctx, q, p, req, r.entry)
}

// resolveGrant applies the same grant precedence and caps to fetches and approval reviews.
// Reviews supply only the catalog's policy fields.
func (b *Broker) resolveGrant(ctx context.Context, q querier, p principals, req Requested, catalog entry) (resolved, error) {
	r := resolved{entry: catalog}
	repos := p.repos
	if repos == nil {
		repos = []string{}
	}
	// A workflow grant moved to standing read decides only for runs created before it was moved
	// (moved: it no longer decides for this run), but a read-only one still caps the workflow's
	// later runs at read, whichever grant decides for them; standing read (v2_workflows) only for
	// V2 runs created at or after it was granted, and only for PDW (README "Secret broker",
	// Standing PDW). full: standing access was raised to full before the run was created; read off
	// the row as JSON, so on a schema that has no full_access_at yet the grant is what it was, read.
	rows, err := q.Query(ctx, `SELECT id::text, principal_kind, principal, delivery, approval, access, expires_at,
			superseded_at IS NOT NULL AND $5 >= superseded_at AS moved,
			coalesce($5 >= (to_jsonb(secret_grants) ->> 'full_access_at')::timestamptz, false) AS full_access
		FROM secret_grants
		WHERE catalog_id = $1 AND revoked_at IS NULL
		  -- A moved grant caps at read past its own expiry, as long as it stays moved (not revoked;
		  -- revoking standing read restores it, and then its expiry applies again), as
		  -- workflow_pdw_access says; every other grant, and a moved one for earlier runs, only
		  -- while live.
		  AND (expires_at IS NULL OR expires_at > $2 OR (superseded_at IS NOT NULL AND $5 >= superseded_at))
		  AND (principal_kind = 'account_default'
		       OR (principal_kind = 'workflow' AND principal = $3)
		       OR (principal_kind = 'repo' AND (principal = ANY ($4) OR $7 AND lower(principal) = ANY ($4)))
		       OR (principal_kind = 'v2_workflows' AND principal = 'all' AND access = 'read' AND $6 AND $5 >= granted_at))`,
		r.ID, b.now(), p.workflowID, repos, p.createdAt, p.v2 && r.Engine == "pdw", p.shell)
	if err != nil {
		return r, err
	}
	readCap, full := false, false
	var gs []grant
	_, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) {
		var g grant
		var moved, fullAccess bool
		if err := row.Scan(&g.ID, &g.Kind, &g.Principal, &g.Delivery, &g.Approval, &g.Access, &g.ExpiresAt, &moved, &fullAccess); err != nil {
			return struct{}{}, err
		}
		full = full || (g.Kind == standingKind && fullAccess)
		if moved {
			readCap = readCap || (g.Access != nil && *g.Access == "read")
		} else {
			gs = append(gs, g)
		}
		return struct{}{}, nil
	})
	if err != nil {
		return r, err
	}
	source := req.Source
	if p.shell {
		source = "repo" // as a repository's request: proxy only, and of its names the strictest
	}
	g, ok := pickGrant(gs, source)
	if ok && readCap {
		read := "read"
		g.Access = &read
	}
	if !ok {
		return r, &DeniedError{Reason: req.Name + " is not granted to this run's workflow, repository or account"}
	}
	r.grant = g
	r.delivery = effectiveDelivery(g.Delivery, req.Delivery, r.DeliveryDefault)
	r.approval = effectiveApproval(r.Approval, r.Sensitivity, g.Approval)
	if g.Kind == standingKind {
		if r.approval, err = b.standingApproval(ctx, q, r, p); err != nil {
			return r, err
		}
		// Full access never rides on an approval: the owner was asked to approve read-only PDW there.
		r.full = full && r.approval == "none"
	}
	return r, nil
}

// Requested is one secret a run asks for, from its workflow's or repository's declarations or
// the run itself (Source), with the delivery it asks for ("" for the catalog's) and why.
type Requested struct {
	Name     string `json:"name"`
	Delivery string `json:"delivery,omitempty"`
	Source   string `json:"source"`
	Why      string `json:"why,omitempty"`
	// Access narrows a minting engine's credential: read (a workflow that declares pdw: read)
	// refuses writes. "": as granted.
	Access string `json:"access,omitempty"`
}

// Decision is what a requested secret comes to for a run.
type Decision struct {
	Name string `json:"name"`
	// Status: granted (delivered on fetch), awaiting_approval (per_run, not yet decided), per_use
	// (each fetch asks), denied (the owner refused it for this run), ungranted (requested, not granted:
	// an ask for the owner) or unknown (not in the catalog). A shell's PDW is unavailable when it is not configured.
	Status     string `json:"status"`
	Delivery   string `json:"delivery,omitempty"`
	Approval   string `json:"approval,omitempty"`
	ApprovalID string `json:"approval_id,omitempty"`
	Access     string `json:"access,omitempty"` // a pdw entry's: read or write
	// StandingFull: standing full access decides for this run of a pdw entry, so it has write access,
	// more than Access, once the caller records that it admitted it so (secret_requests.admitted_access):
	// a server that knows full access does, unless the run's workflow names read itself.
	StandingFull bool `json:"standing_full,omitempty"`
}

const maxRequests = 64

// Evaluate records what a run requests and says what each comes to: requested ∩
// granted, and what each granted one waits on. A per_run grant asks for its approval here, once,
// so it can be shown with the run's own approval. The caller is the server, at admission.
func (b *Broker) Evaluate(ctx context.Context, account int64, o Owner, reqs []Requested) ([]Decision, error) {
	if o.ShellID != "" {
		return b.evaluateShell(ctx, account, o, reqs)
	}
	if !o.ok() || len(reqs) > maxRequests {
		return nil, ErrBadRequest
	}
	for _, r := range reqs {
		if !validName(r.Name) || !slices.Contains([]string{"workflow", "repo", "run"}, r.Source) ||
			!knownDelivery(r.Delivery) || (r.Access != "" && r.Access != "read" && r.Access != "write") ||
			len(r.Why) > 500 || agenttext.Validate(r.Why) != nil {
			return nil, ErrBadRequest
		}
	}
	var out []Decision
	err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		p, err := b.principals(ctx, tx, account, o)
		if err != nil {
			return err
		}
		run := o.args()
		out = out[:0]
		for _, req := range reqs {
			var engine string // "": not in the catalog
			err := tx.QueryRow(ctx, `SELECT engine FROM secret_catalog WHERE account_id = $1 AND name = $2`, account, req.Name).Scan(&engine)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if req.Source == "repo" && engine != "" && engine != "static" {
				// A repository's file asks for static proxy secrets only: another repository or PDW is
				// its workflow's to ask for, whatever is granted to the account. Nothing is recorded.
				out = append(out, Decision{Name: req.Name, Status: "ungranted"})
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO secret_requests (account_id, run_id, name, delivery, source, why, access)
				VALUES ($1, $2, $3, nullif($4, ''), $5, $6, nullif($7, '')) ON CONFLICT DO NOTHING`,
				account, run, req.Name, req.Delivery, req.Source, req.Why, req.Access); err != nil {
				return err
			}
			d := Decision{Name: req.Name}
			r, err := b.resolve(ctx, tx, account, p, req)
			var denied *DeniedError
			switch {
			case errors.As(err, &denied):
				d.Status = "ungranted"
				if !b.inCatalog(ctx, tx, account, req.Name) {
					d.Status = "unknown"
				}
				out = append(out, d)
				continue
			case err != nil:
				return err
			}
			if req.Source == "repo" && r.delivery != "proxy" {
				d.Status = "ungranted" // the grant pins a delivery into the container (policy)
				out = append(out, d)
				continue
			}
			if r.Engine != "static" {
				// What the run asked for when it was first recorded: a repeated request changes nothing,
				// and one its repository made before the entry was registered counts for nothing.
				var asked *string
				err := tx.QueryRow(ctx, `SELECT access FROM secret_requests WHERE run_id = $1::uuid AND name = $2 AND source <> 'repo'`, run, req.Name).Scan(&asked)
				if errors.Is(err, pgx.ErrNoRows) {
					d.Status = "ungranted"
					out = append(out, d)
					continue
				}
				if err != nil {
					return err
				}
				if r.Engine == "pdw" {
					d.Access, d.StandingFull = r.access(asked, ""), r.full
				}
			}
			d.Delivery, d.Approval = r.delivery, r.approval
			switch r.approval {
			case "none":
				d.Status = "granted"
			case "per_use":
				d.Status = "per_use"
			default:
				id, status, err := b.runApproval(ctx, tx, account, o, r.ID, req.Why, "")
				if err != nil {
					return err
				}
				d.ApprovalID = id
				d.Status = map[string]string{"approved": "granted", "pending": "awaiting_approval", "denied": "denied"}[status]
			}
			out = append(out, d)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (b *Broker) inCatalog(ctx context.Context, q querier, account int64, name string) bool {
	var n int
	_ = q.QueryRow(ctx, `SELECT count(*) FROM secret_catalog WHERE account_id = $1 AND name = $2`, account, name).Scan(&n)
	return n > 0
}

// runApproval is the run's (or shell session's) per_run approval of catalog entry id: asked (pending) when there is
// none yet. It returns its id and status.
func (b *Broker) runApproval(ctx context.Context, q querier, account int64, o Owner, catalogID, why, cost string) (string, string, error) {
	col, owner := o.approvals()
	if _, err := q.Exec(ctx, `INSERT INTO secret_approvals (account_id, catalog_id, `+col+`, scope, why, cost_estimate)
		VALUES ($1, $2, $3, 'per_run', $4, $5) ON CONFLICT DO NOTHING`, account, catalogID, owner, why, cost); err != nil {
		return "", "", err
	}
	var id, status string
	err := q.QueryRow(ctx, `SELECT id::text, status FROM secret_approvals
		WHERE catalog_id = $1 AND `+col+` = $2::uuid AND scope = 'per_run'`, catalogID, owner).Scan(&id, &status)
	return id, status, err
}

// root is a live run credential, as the broker reads it (it cannot change one).
type root struct {
	ID            string // "": a Paseo bot turn, which has a gateway token and no run credential
	AccountID     int64
	Owner         Owner
	Host          string
	ContainerID   string
	Generation    int
	HardExpiresAt time.Time
	GateBot       string // a routine gate's bot
}

// liveRootIn reads the run credential through q where cond holds and checks it is live: not
// revoked, suspended, past its hard expiry or idle. Strictly run-only (refuses bot turns and
// container trains).
func (b *Broker) liveRootIn(ctx context.Context, q querier, cond string, arg any) (root, error) {
	r, err := b.liveAnyRootIn(ctx, q, cond, arg)
	if err == nil {
		switch {
		case r.Owner.BotTurnID != "":
			return r, errBotTurnRoot
		case r.Owner.TrainID != "":
			return r, errTrainRoot
		case r.Owner.GateID != "":
			return r, errGateRoot
		case r.Owner.ShellID != "":
			return r, errShellRoot
		}
	}
	return r, err
}

// liveGitHubRoot reads a live root credential for GitHub: accepts workflow runs, container
// merge trains and shells, never bot turns.
func (b *Broker) liveGitHubRoot(ctx context.Context, cond string, arg any) (root, error) {
	return b.liveGitHubRootIn(ctx, b.DB, cond, arg)
}

// liveGitHubRootIn is liveGitHubRoot read through q (a transaction).
func (b *Broker) liveGitHubRootIn(ctx context.Context, q querier, cond string, arg any) (root, error) {
	r, err := b.liveAnyRootIn(ctx, q, cond, arg)
	if err == nil && r.Owner.BotTurnID != "" {
		return r, errBotTurnRoot
	}
	if err == nil && r.Owner.GateID != "" {
		return r, errGateRoot
	}
	return r, err
}

// liveAnyRootIn reads any live run credential (run, bot turn, container merge train or shell). train_id,
// shell_id and the gate columns are read via to_jsonb(run_credentials) so a broker deployed before the server
// applies their migrations still serves workflow runs and bot turns without failing on 42703.
func (b *Broker) liveAnyRootIn(ctx context.Context, q querier, cond string, arg any) (root, error) {
	var (
		r                  root
		idleEnd            time.Time
		revoked, suspended bool
	)
	err := q.QueryRow(ctx, `SELECT id::text, account_id, coalesce(run_id::text, ''), coalesce(bot_turn_id::text, ''),
			coalesce(to_jsonb(run_credentials) ->> 'train_id', ''),
			coalesce(to_jsonb(run_credentials) ->> 'gate_command_id', ''), coalesce(to_jsonb(run_credentials) ->> 'gate_bot_id', ''),
			coalesce(to_jsonb(run_credentials) ->> 'shell_id', ''),
			host, container_id, generation, hard_expires_at, coalesce(last_used_at, created_at) + idle_timeout,
			revoked_at IS NOT NULL, suspended_at IS NOT NULL
		FROM run_credentials WHERE `+cond, arg).
		Scan(&r.ID, &r.AccountID, &r.Owner.RunID, &r.Owner.BotTurnID, &r.Owner.TrainID, &r.Owner.GateID, &r.GateBot, &r.Owner.ShellID, &r.Host, &r.ContainerID, &r.Generation, &r.HardExpiresAt, &idleEnd, &revoked, &suspended)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrUnauthorized
	}
	if err != nil {
		return r, err
	}
	now := b.now()
	if revoked || suspended || !now.Before(r.HardExpiresAt) || !now.Before(idleEnd) {
		return r, ErrUnauthorized
	}
	return r, nil
}

// FetchRequest is a value request from inside a run's container: the server forwards it from the
// container's agent.sock with the run credential, and the host and container the host agent
// vouched for.
type FetchRequest struct {
	RunToken     string `json:"run_token"`
	Host         string `json:"host"`
	ContainerID  string `json:"container_id"`
	Name         string `json:"name"`
	Delivery     string `json:"delivery,omitempty"`    // exec_env or tmpfs_file; "": as granted
	ApprovalID   string `json:"approval_id,omitempty"` // the per_use approval this fetch uses
	Why          string `json:"why,omitempty"`
	CostEstimate string `json:"cost_estimate,omitempty"`
}

// Lease is one delivered secret: its value, how it is delivered and until when. A proxy lease
// also carries the catalog's proxy rule, for the gateway.
type Lease struct {
	Name         string          `json:"name"`
	Value        Value           `json:"-"`
	Delivery     string          `json:"delivery"`
	CredentialID string          `json:"derived_credential_id"`
	ExpiresAt    time.Time       `json:"expires_at"`
	ProxyRule    json.RawMessage `json:"proxy_rule,omitempty"`
}

// Fetch delivers a granted, requested secret to a run's container by exec env or tmpfs file. A
// proxy-only secret is refused here: only the gateway receives it (Proxy).
func (b *Broker) Fetch(ctx context.Context, req FetchRequest) (Lease, error) {
	hash, ok := runcreds.HashRunToken(req.RunToken)
	if !ok || req.Host == "" || req.ContainerID == "" {
		return Lease{}, ErrUnauthorized
	}
	if !validName(req.Name) || (req.Delivery != "" && req.Delivery != "exec_env" && req.Delivery != "tmpfs_file") ||
		(req.ApprovalID != "" && !isUUID(req.ApprovalID)) || len(req.Why) > 500 || len(req.CostEstimate) > 200 ||
		agenttext.Validate(req.Why+" "+req.CostEstimate) != nil {
		return Lease{}, ErrBadRequest
	}
	check := func(ctx context.Context, q querier) (root, error) {
		rt, err := b.liveRootIn(ctx, q, `token_hash = $1`, hash)
		if err != nil {
			return root{}, err
		}
		if rt.Host != req.Host || rt.ContainerID != req.ContainerID {
			return root{}, ErrUnauthorized
		}
		return rt, nil
	}
	rt, err := check(ctx, b.DB)
	if err != nil {
		return Lease{}, err
	}
	return b.deliver(ctx, rt, check, req.Name, req.Delivery, false, req.ApprovalID, req.Why, req.CostEstimate)
}

// ProxyRequest is the gateway's request for a proxy-delivered secret, to inject into a run's
// request on its secrets/<name> route. Host is the gateway token's source host, as the gateway
// saw it (tailnet WhoIs).
type ProxyRequest struct {
	GatewayToken string `json:"gateway_token"`
	Host         string `json:"host"`
	Name         string `json:"name"`
	ApprovalID   string `json:"approval_id,omitempty"`
}

// Proxy delivers a proxy secret to the gateway, for the run the gateway token was derived from.
// The token must allow the secrets route (secrets, or secrets/<name>).
func (b *Broker) Proxy(ctx context.Context, req ProxyRequest) (Lease, error) {
	hash, ok := runcreds.HashGatewayToken(req.GatewayToken)
	if !ok || req.Host == "" {
		return Lease{}, ErrUnauthorized
	}
	if !validName(req.Name) || (req.ApprovalID != "" && !isUUID(req.ApprovalID)) {
		return Lease{}, ErrBadRequest
	}
	// The token, its route and its run credential are read again in the delivery's transaction,
	// after the vault read (check).
	check := func(ctx context.Context, q querier) (root, error) {
		rt, routes, err := b.gatewaySecretRootIn(ctx, q, hash, req.Host)
		if err != nil {
			return root{}, err
		}
		if !slices.Contains(routes, "secrets") && !slices.Contains(routes, "secrets/"+req.Name) {
			return rt, &DeniedError{Reason: "the gateway token does not allow the secrets/" + req.Name + " route"}
		}
		return rt, nil
	}
	rt, err := check(ctx, b.DB)
	var denied *DeniedError
	if errors.As(err, &denied) {
		_ = b.audit(ctx, b.DB, event{account: rt.AccountID, kind: "deny", root: rt, name: req.Name, delivery: "proxy", detail: denied.Reason})
	}
	if err != nil {
		return Lease{}, err
	}
	return b.deliver(ctx, rt, check, req.Name, "proxy", true, req.ApprovalID, "", "")
}

// gatewayRoot is the live run credential a gateway token (by its hash) was derived from, used
// from host, with the token's routes. A host-scoped token has no run, so no root: unauthorized.
func (b *Broker) gatewayRoot(ctx context.Context, hash []byte, host string) (root, []string, error) {
	return b.gatewayRootIn(ctx, b.DB, hash, host)
}

// gatewayRootIn is gatewayRoot read through q (a delivery's transaction). Strictly run-only.
func (b *Broker) gatewayRootIn(ctx context.Context, q querier, hash []byte, host string) (root, []string, error) {
	rt, routes, err := b.gatewaySecretRootIn(ctx, q, hash, host)
	if err == nil && rt.Owner.ShellID != "" {
		return rt, nil, errShellRoot
	}
	return rt, routes, err
}

// gatewaySecretRootIn is gatewayRootIn that also takes a shell's gateway token: for proxy secrets only.
func (b *Broker) gatewaySecretRootIn(ctx context.Context, q querier, hash []byte, host string) (root, []string, error) {
	rt, routes, err := b.gatewayRawRootIn(ctx, q, hash, host)
	if err == nil {
		switch {
		case rt.Owner.BotTurnID != "":
			return rt, nil, errBotTurnRoot
		case rt.Owner.TrainID != "":
			return rt, nil, errTrainRoot
		case rt.Owner.GateID != "":
			return rt, nil, errGateRoot
		}
	}
	return rt, routes, err
}

// gatewayAnyRootIn is gatewayRootIn that also takes a bot turn's, a routine gate's or a shell's gateway token: for PDW only.
// Container merge trains are refused here.
func (b *Broker) gatewayAnyRootIn(ctx context.Context, q querier, hash []byte, host string) (root, []string, error) {
	rt, routes, err := b.gatewayRawRootIn(ctx, q, hash, host)
	if err == nil && rt.Owner.TrainID != "" {
		return rt, nil, errTrainRoot
	}
	return rt, routes, err
}

// gatewayGitHubRoot reads a gateway token's live root for GitHub: accepts workflow runs and
// container merge trains, never bot turns.
func (b *Broker) gatewayGitHubRoot(ctx context.Context, hash []byte, host string) (root, []string, error) {
	rt, routes, err := b.gatewayRawRootIn(ctx, b.DB, hash, host)
	if err == nil && rt.Owner.BotTurnID != "" {
		return rt, nil, errBotTurnRoot
	}
	if err == nil && rt.Owner.GateID != "" {
		return rt, nil, errGateRoot
	}
	return rt, routes, err
}

// key names what one PDW child belongs to: a run credential, or a Paseo bot turn.
func (r root) key() string {
	if r.ID == "" {
		return "turn:" + r.Owner.BotTurnID
	}
	return r.ID
}

// gatewayRawRootIn reads a gateway token's live root: a run credential, or (for a Paseo bot turn,
// which has no run credential behind it) the turn itself for as long as the token lasts.
func (b *Broker) gatewayRawRootIn(ctx context.Context, q querier, hash []byte, host string) (root, []string, error) {
	var (
		rootID    *string
		turnID    *string
		account   int64
		tokenHost string
		routes    []string
		expires   *time.Time
		revoked   bool
	)
	err := q.QueryRow(ctx, `SELECT run_credential_id::text, bot_turn_id::text, account_id, host, routes, expires_at, revoked_at IS NOT NULL
		FROM derived_credentials WHERE token_hash = $1 AND kind = 'gateway'`, hash).
		Scan(&rootID, &turnID, &account, &tokenHost, &routes, &expires, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return root{}, nil, ErrUnauthorized
	}
	if err != nil {
		return root{}, nil, err
	}
	if revoked || tokenHost != host || (expires != nil && !b.now().Before(*expires)) {
		return root{}, nil, ErrUnauthorized
	}
	if rootID == nil {
		if turnID == nil || expires == nil {
			return root{}, nil, ErrUnauthorized
		}
		return root{AccountID: account, Owner: Owner{BotTurnID: *turnID}, Host: host, HardExpiresAt: *expires}, routes, nil
	}
	rt, err := b.liveAnyRootIn(ctx, q, `id = $1::uuid`, *rootID)
	if err != nil {
		return root{}, nil, err
	}
	if rt.Host != host {
		return root{}, nil, ErrUnauthorized
	}
	return rt, routes, nil
}

// recheck reads a delivery's run credential again (and, for the gateway, its token and route)
// through q, for the delivery's transaction.
type recheck func(ctx context.Context, q querier) (root, error)

// deliver is Fetch's and Proxy's policy and lease: requested ∩ granted, the right delivery, the
// approval, then the value and its lease row, with mint and fetch events. A refusal is a deny
// event.
//
// Every delivery is decided now: a lease already delivered (still live) is never the authority for
// another. The policy is checked before the vault is read and again, with the run credential
// (check), in the transaction that records the delivery, after the read, so what was revoked, ended
// or decided while the vault answered stops it. A lease ends by the catalog's lease length, the
// run credential's hard expiry and the deadline of the grant the broker picked, whichever is first.
//
// This refuses new requests; it cannot take back a value already handed over. A value the gateway
// used goes only into the request it was fetched for (the gateway keeps no proxy value between
// requests), and an exec_env or tmpfs_file value is in the container until it ends: the sweep marks
// those exposed, for rotation.
func (b *Broker) deliver(ctx context.Context, rt root, check recheck, name, want string, gateway bool, approvalID, why, cost string) (Lease, error) {
	l, err := b.authorize(ctx, rt, check, name, want, gateway, approvalID, why, cost)
	var denied *DeniedError
	if errors.As(err, &denied) {
		_ = b.audit(ctx, b.DB, event{account: rt.AccountID, kind: "deny", root: rt, name: name, delivery: want, detail: denied.Reason})
	}
	return l, err
}

// policy is what a delivery of name to rt comes to, read through q: the run's request, the entry
// and the grant the broker picks, the delivery, and the approval it waits on (useID: the per_use
// approval it uses).
func (b *Broker) policy(ctx context.Context, q querier, rt root, name, want string, gateway bool, approvalID, why, cost string) (resolved, string, error) {
	if rt.Owner.ShellID != "" {
		return b.shellSecret(ctx, q, rt, name, gateway, approvalID)
	}
	p, err := b.principals(ctx, q, rt.AccountID, rt.Owner)
	if err != nil {
		return resolved{}, "", err
	}
	run := rt.Owner.args()
	var requested *string
	var source string
	err = q.QueryRow(ctx, `SELECT delivery, source FROM secret_requests
		WHERE run_id = $1::uuid AND name = $2`,
		run, name).Scan(&requested, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return resolved{}, "", &DeniedError{Reason: name + " was not requested by this run's workflow or repository"}
	}
	if err != nil {
		return resolved{}, "", err
	}
	req := Requested{Name: name, Source: source}
	if requested != nil {
		req.Delivery = *requested
	}
	r, err := b.resolve(ctx, q, rt.AccountID, p, req)
	if err != nil {
		return resolved{}, "", err
	}
	switch {
	case r.Engine == "github_app":
		return resolved{}, "", &DeniedError{Reason: name + " is a GitHub repository, not a secret: git reaches it through intelligence git-credential or the gateway's /git/ route"}
	case r.Engine == "pdw":
		return resolved{}, "", &DeniedError{Reason: name + " is PDW: the broker mints a PDW token for the gateway's /pdw/ route, never a value"}
	case source == "repo" && r.delivery != "proxy":
		return resolved{}, "", &DeniedError{Reason: name + " is granted as " + r.delivery + ": a repository's request is delivered by proxy only"}
	case gateway && r.delivery != "proxy":
		return resolved{}, "", &DeniedError{Reason: name + " is granted as " + r.delivery + ", not to the gateway"}
	case !gateway && r.delivery == "proxy":
		return resolved{}, "", &DeniedError{Reason: name + " is proxy only: the gateway injects it, and it never enters the container"}
	case !gateway && want != "" && want != r.delivery:
		return resolved{}, "", &DeniedError{Reason: name + " is granted as " + r.delivery + ", not " + want}
	}
	useID := ""
	switch r.approval {
	case "per_run":
		id, status, err := b.runApproval(ctx, q, rt.AccountID, rt.Owner, r.ID, why, cost)
		if err != nil {
			return resolved{}, "", err
		}
		switch status {
		case "pending":
			return resolved{}, "", &PendingError{ApprovalID: id, Scope: "per_run"}
		case "denied":
			return resolved{}, "", &DeniedError{Reason: name + " was denied for this run"}
		}
	case "per_use":
		useID, err = b.useApproval(ctx, q, rt, r.ID, approvalID, name, why, cost)
		if err != nil {
			return resolved{}, "", err
		}
	}
	return r, useID, nil
}

func (b *Broker) authorize(ctx context.Context, rt root, check recheck, name, want string, gateway bool, approvalID, why, cost string) (Lease, error) {
	r, useID, err := b.policy(ctx, b.DB, rt, name, want, gateway, approvalID, why, cost)
	if err != nil {
		return Lease{}, err
	}
	var eng Engine
	if r.Engine == "static" {
		eng = b.Static
	}
	if eng == nil {
		return Lease{}, ErrEngine
	}
	val, err := eng.Fetch(ctx, Item{Name: r.Name, VaultItemID: r.VaultItemID, Field: r.Field})
	if err != nil {
		return Lease{}, err
	}
	var l Lease
	err = pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
		// The vault read may have been slow: decide again, as of now, before anything is recorded.
		now := b.now()
		cur, err := check(ctx, tx)
		if err != nil {
			return err
		}
		if cur.ID != rt.ID {
			return ErrUnauthorized
		}
		use := approvalID
		if useID != "" {
			use = useID // the approval this delivery took: still approved and unused
		}
		r2, useID2, err := b.policy(ctx, tx, cur, name, want, gateway, use, why, cost)
		if err != nil {
			return err
		}
		if r2.ID != r.ID || r2.Engine != r.Engine || r2.VaultItemID != r.VaultItemID || r2.Field != r.Field {
			return &DeniedError{Reason: name + " changed in the catalog while it was read: ask again"}
		}
		r, useID, rt = r2, useID2, cur
		l = Lease{Name: r.Name, Value: val, Delivery: r.delivery}
		if gateway {
			l.ProxyRule = r.ProxyRule
		}
		// The latest a lease of this entry may end: the catalog's lease length, the run credential's
		// hard expiry and the picked grant's deadline. A live lease that ends later (delivered under a
		// grant since revoked or replaced, or before the catalog's lease was shortened) is ended now.
		bound := now.Add(r.MaxLease)
		if rt.HardExpiresAt.Before(bound) {
			bound = rt.HardExpiresAt
		}
		if g := r.grant.ExpiresAt; g != nil && g.Before(bound) {
			bound = *g
		}
		if _, err := tx.Exec(ctx, `UPDATE derived_credentials SET revoked_at = $4
			WHERE run_credential_id = $1::uuid AND kind = 'vault_secret' AND upstream_ref = $2 AND delivery = $3
			  AND revoked_at IS NULL AND expires_at > $4
			  AND expires_at > least(minted_at + make_interval(secs => $5), $6, coalesce($7, 'infinity'::timestamptz))`,
			rt.ID, r.ID, r.delivery, now, r.MaxLease.Seconds(), rt.HardExpiresAt, r.grant.ExpiresAt); err != nil {
			return err
		}
		if useID != "" {
			tag, err := tx.Exec(ctx, `UPDATE secret_approvals SET used_at = $2
				WHERE id = $1::uuid AND status = 'approved' AND scope = 'per_use' AND used_at IS NULL`, useID, now)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return &DeniedError{Reason: "approval " + useID + " was already used"}
			}
		} else {
			// Once per run: a live lease of the same entry and delivery, within the bound, is
			// delivered again.
			err := tx.QueryRow(ctx, `SELECT id::text, expires_at FROM derived_credentials
				WHERE run_credential_id = $1::uuid AND kind = 'vault_secret' AND upstream_ref = $2 AND delivery = $3
				  AND revoked_at IS NULL AND expires_at > $4 AND expires_at <= $5
				ORDER BY minted_at DESC LIMIT 1`, rt.ID, r.ID, r.delivery, now, bound).Scan(&l.CredentialID, &l.ExpiresAt)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if l.CredentialID == "" {
			l.ExpiresAt = bound
			if err := tx.QueryRow(ctx, `INSERT INTO derived_credentials
				(account_id, run_credential_id, kind, host, upstream_ref, delivery, minted_at, expires_at)
				VALUES ($1, $2::uuid, 'vault_secret', $3, $4, $5, $6, $7) RETURNING id::text`,
				rt.AccountID, rt.ID, rt.Host, r.ID, r.delivery, now, l.ExpiresAt).Scan(&l.CredentialID); err != nil {
				return err
			}
			detail := r.approval + " approval"
			if useID != "" {
				detail += " " + useID
			}
			if err := b.audit(ctx, tx, event{account: rt.AccountID, kind: "mint", root: rt, derived: l.CredentialID,
				name: r.Name, delivery: r.delivery, detail: detail}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE derived_credentials SET last_used_at = $2 WHERE id = $1::uuid`, l.CredentialID, now); err != nil {
			return err
		}
		detail := "container"
		if gateway {
			detail = "gateway"
		}
		if err := b.audit(ctx, tx, event{account: rt.AccountID, kind: "fetch", root: rt, derived: l.CredentialID,
			name: r.Name, delivery: r.delivery, detail: detail}); err != nil {
			return err
		}
		// The queries above may have been slow: the lease must still be live as the delivery
		// commits, else nothing is recorded or delivered.
		if !b.now().Before(l.ExpiresAt) {
			return &DeniedError{Reason: name + "'s lease ended while the delivery was decided: ask again"}
		}
		return nil
	})
	if err != nil {
		return Lease{}, err
	}
	return l, nil
}

// useApproval finds the per_use approval a delivery of catalog entry id uses: the one named, or
// any approved and unused; else it asks for one (pending). It returns the approved approval's id.
func (b *Broker) useApproval(ctx context.Context, q querier, rt root, catalogID, approvalID, name, why, cost string) (string, error) {
	col, run := rt.Owner.approvals()
	owner := `catalog_id = $1 AND ` + col + ` = $2::uuid AND scope = 'per_use'`
	if approvalID != "" {
		var status string
		var used bool
		err := q.QueryRow(ctx, `SELECT status, used_at IS NOT NULL FROM secret_approvals WHERE `+owner+` AND id = $3::uuid`,
			catalogID, run, approvalID).Scan(&status, &used)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return "", &DeniedError{Reason: "no such approval of " + name + " for this run or shell"}
		case err != nil:
			return "", err
		case status == "pending":
			return "", &PendingError{ApprovalID: approvalID, Scope: "per_use"}
		case status == "denied":
			return "", &DeniedError{Reason: name + " was denied (approval " + approvalID + ")"}
		case used:
			return "", &DeniedError{Reason: "approval " + approvalID + " was already used"}
		}
		return approvalID, nil
	}
	var id, status string
	err := q.QueryRow(ctx, `SELECT id::text, status FROM secret_approvals WHERE `+owner+`
		AND (status = 'pending' OR (status = 'approved' AND used_at IS NULL))
		ORDER BY status = 'approved' DESC, requested_at LIMIT 1`, catalogID, run).Scan(&id, &status)
	switch {
	case err == nil && status == "approved":
		return id, nil
	case err == nil:
		return "", &PendingError{ApprovalID: id, Scope: "per_use"}
	case !errors.Is(err, pgx.ErrNoRows):
		return "", err
	}
	if rt.Owner.ShellID != "" { // a no stands for the session: looked for last, so none decided meanwhile is missed
		var denied bool
		if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM secret_approvals WHERE `+owner+` AND status = 'denied')`, catalogID, run).Scan(&denied); err != nil {
			return "", err
		}
		if denied {
			return "", &DeniedError{Reason: name + " was denied for this shell"}
		}
	}
	if _, err := q.Exec(ctx, `INSERT INTO secret_approvals (account_id, catalog_id, `+col+`, scope, why, cost_estimate)
		VALUES ($1, $2, $3, 'per_use', $4, $5) ON CONFLICT DO NOTHING`, rt.AccountID, catalogID, run, why, cost); err != nil {
		return "", err
	}
	if err := q.QueryRow(ctx, `SELECT id::text FROM secret_approvals WHERE `+owner+` AND status = 'pending'`,
		catalogID, run).Scan(&id); err != nil {
		return "", err
	}
	return "", &PendingError{ApprovalID: id, Scope: "per_use"}
}

// event is one thing done with a credential: by name and id, never a value.
type event struct {
	account                         int64
	kind                            string
	root                            root
	derived, name, delivery, detail string
}

// audit records e in audit. A release of the server lets the broker's role write that, and drops secret_events with it.
// Until then the role may write only secret_events, from where the database carries each row over (bridge_secret_events).
// So the broker asks, until the answer is yes: it runs on through that release, and may be older or newer than it.
func (b *Broker) audit(ctx context.Context, q querier, e event) error {
	if !b.writesAudit.Load() {
		var may bool
		if err := q.QueryRow(ctx, `SELECT coalesce(has_column_privilege(to_regclass('public.audit'), 'data', 'INSERT'), false)`).Scan(&may); err != nil {
			return err
		}
		if !may {
			return b.auditBridged(ctx, q, e)
		}
		b.writesAudit.Store(true)
	}
	return audit.RecordSecret(ctx, q, audit.SecretEvent{At: b.now(), Account: e.account, Kind: e.kind, RunID: e.root.Owner.RunID, RootID: e.root.ID, DerivedID: e.derived,
		Host: e.root.Host, ContainerID: e.root.ContainerID, Name: e.name, Delivery: e.delivery, Detail: e.detail})
}

func (b *Broker) auditBridged(ctx context.Context, q querier, e event) error {
	_, err := q.Exec(ctx, `INSERT INTO secret_events
		(account_id, at, kind, run_id, run_credential_id, derived_credential_id, host, container_id, secret_name, delivery, detail)
		VALUES ($1, $2, $3, nullif($4, '')::uuid, nullif($5, '')::uuid, nullif($6, '')::uuid, $7, $8, $9, $10, $11)`,
		e.account, b.now(), e.kind, e.root.Owner.RunID, e.root.ID, e.derived, e.root.Host, e.root.ContainerID, e.name, e.delivery, e.detail)
	return err
}

// Sweep finishes revocations: every lease of a revoked run credential (the cascade revokes them in
// the database) and every lease past its expiry gets its revoke_result and a revoke event. A
// static secret delivered into a container (exec_env, tmpfs_file) cannot be recalled: it is
// exposed, with an expose event, for the rotation report. One the gateway held is ok. GitHub
// installation tokens are deleted upstream (sweepGitHub); SSH session certificates are settled
// (sweepSSH). It returns how many leases it finished.
func (b *Broker) Sweep(ctx context.Context) (int, error) {
	now := b.now()
	// Leases past their expiry, or of a root revoked while they were minted.
	if _, err := b.DB.Exec(ctx, `UPDATE derived_credentials SET revoked_at = $1
		WHERE kind IN ('vault_secret', 'pdw_token') AND revoked_at IS NULL AND expires_at <= $1`, now); err != nil {
		return 0, err
	}
	if _, err := b.DB.Exec(ctx, `UPDATE derived_credentials d SET revoked_at = rc.revoked_at
		FROM run_credentials rc
		WHERE rc.id = d.run_credential_id AND rc.revoked_at IS NOT NULL
		  AND d.kind IN ('vault_secret', 'pdw_token') AND d.revoked_at IS NULL`); err != nil {
		return 0, err
	}
	// A turn's end revokes its PDW child in the database; one recorded just after is revoked here.
	if _, err := b.DB.Exec(ctx, `UPDATE derived_credentials d SET revoked_at = $1
		FROM bot_turns t
		WHERE t.id = d.bot_turn_id AND t.status NOT IN ('starting', 'running')
		  AND d.kind = 'pdw_token' AND d.revoked_at IS NULL`, now); err != nil {
		return 0, err
	}
	n, err := b.sweepPDW(ctx, now)
	if err != nil {
		return n, err
	}
	rows, err := b.DB.Query(ctx, `SELECT d.id::text, d.account_id, d.delivery, rc.id::text,
			coalesce(rc.run_id::text, ''), rc.host, rc.container_id,
			coalesce(c.name, ''), coalesce(rc.revoke_reason, '')
		FROM derived_credentials d
		JOIN run_credentials rc ON rc.id = d.run_credential_id
		LEFT JOIN secret_catalog c ON c.id::text = d.upstream_ref
		WHERE d.kind = 'vault_secret' AND d.revoked_at IS NOT NULL AND d.revoke_result = ''
		ORDER BY d.revoked_at LIMIT 500`)
	if err != nil {
		return n, err
	}
	type done struct {
		id       string
		account  int64
		delivery string
		root     root
		name     string
		reason   string
	}
	todo, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (done, error) {
		var d done
		return d, row.Scan(&d.id, &d.account, &d.delivery, &d.root.ID, &d.root.Owner.RunID,
			&d.root.Host, &d.root.ContainerID, &d.name, &d.reason)
	})
	if err != nil {
		return n, err
	}
	for _, d := range todo {
		result := "ok"
		if d.delivery == "exec_env" || d.delivery == "tmpfs_file" {
			result = "exposed"
		}
		detail := "lease expired"
		if d.reason != "" {
			detail = "run credential revoked: " + d.reason
		}
		err := pgx.BeginFunc(ctx, b.DB, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE derived_credentials SET revoke_result = $2 WHERE id = $1::uuid AND revoke_result = ''`, d.id, result)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			n++
			ev := event{account: d.account, kind: "revoke", root: d.root, derived: d.id, name: d.name, delivery: d.delivery, detail: detail}
			if err := b.audit(ctx, tx, ev); err != nil {
				return err
			}
			if result == "exposed" {
				ev.kind, ev.detail = "expose", "static value was in the container ("+d.delivery+"): rotate it if the run is suspect"
				return b.audit(ctx, tx, ev)
			}
			return nil
		})
		if err != nil {
			return n, err
		}
	}
	gh, err := b.sweepGitHub(ctx, now)
	if err != nil {
		return n + gh, err
	}
	sh, err := b.sweepSSH(ctx, now)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		// a broker released before the server has migrated: no ssh tables yet, so no certificates
		return n + gh, nil
	}
	return n + gh + sh, err
}

// Run sweeps when a run credential is revoked (LISTEN run_credential_revoked) and every interval
// (default 30 seconds) until ctx ends. logf gets errors (nil: dropped); they never carry a value.
func (b *Broker) Run(ctx context.Context, every time.Duration, logf func(format string, args ...any)) {
	if every <= 0 {
		every = 30 * time.Second
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	for ctx.Err() == nil {
		if err := b.listen(ctx, every); err != nil && ctx.Err() == nil {
			logf("secret broker: revocation listener: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(every):
			}
		}
		if _, err := b.Sweep(ctx); err != nil && ctx.Err() == nil {
			logf("secret broker: sweep: %v", err)
		}
	}
}

func (b *Broker) listen(ctx context.Context, every time.Duration) error {
	conn, err := b.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN run_credential_revoked"); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), "UNLISTEN run_credential_revoked") }()
	for ctx.Err() == nil {
		if _, err := b.Sweep(ctx); err != nil {
			return err
		}
		_ = b.ReportStatus(ctx) // best effort: PDW settings then says enforcement is unconfirmed
		wait, cancel := context.WithTimeout(ctx, every)
		_, err := conn.Conn().WaitForNotification(wait)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return err
		}
	}
	return nil
}

// rootAAD binds a sealed root to its account and name, so a ciphertext copied to another row
// does not open.
func rootAAD(account int64, name string) string {
	return "secret_broker_roots:" + strconv.FormatInt(account, 10) + ":" + name
}

// PutRoot seals an upstream root credential (a GitHub App key, a PDW issuer token) with
// BROKER_SEALING_KEY and stores it as the account's name.
func (b *Broker) PutRoot(ctx context.Context, account int64, name string, value []byte) error {
	if b.Box == nil || len(value) == 0 || !rootNameRE.MatchString(name) {
		return ErrBadRequest
	}
	sealed, err := b.Box.Seal(value, rootAAD(account, name))
	if err != nil {
		return err
	}
	_, err = b.DB.Exec(ctx, `INSERT INTO secret_broker_roots (account_id, name, sealed, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $4)
		ON CONFLICT (account_id, name) DO UPDATE SET sealed = excluded.sealed, updated_at = excluded.updated_at`,
		account, name, sealed, b.now())
	return err
}

// Root opens the account's sealed root name. It fails, without saying why, when the key is not
// the one that sealed it or the row was copied from another account or name.
func (b *Broker) Root(ctx context.Context, account int64, name string) (Value, error) {
	if b.Box == nil {
		return Value{}, ErrBadRequest
	}
	var sealed []byte
	err := b.DB.QueryRow(ctx, `SELECT sealed FROM secret_broker_roots WHERE account_id = $1 AND name = $2`, account, name).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Value{}, ErrNotFound
	}
	if err != nil {
		return Value{}, err
	}
	plain, err := b.Box.Open(sealed, rootAAD(account, name))
	if err != nil {
		return Value{}, fmt.Errorf("root %s: cannot open it with BROKER_SEALING_KEY", name)
	}
	return Value{s: string(plain)}, nil
}
