package accounts_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/gatewayauth"
	"github.com/zachlatta/intelligence/internal/pdwtokens"
	"github.com/zachlatta/intelligence/internal/runcreds"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const doorsHost, doorsContainer = "host-1", "it-doors-g0"

// building is a database with somebody and something for each kind of token to be for, and every place that checks one.
type building struct {
	t       *testing.T
	p       *pgxpool.Pool
	store   *accounts.Store
	acct    accounts.Account
	box     *secretbox.Box
	pdw     *pdwtokens.Issuer
	roots   *runcreds.Store
	bots    *bot.Store
	engine  *workflow.Engine
	flow    string // a workflow with an API trigger
	run     string // a run of it in a container
	hostRun string // and one on the host itself
	bot     string
}

func (b *building) one(q string, args ...any) (out string) {
	b.t.Helper()
	if err := b.p.QueryRow(ctx, q, args...).Scan(&out); err != nil {
		b.t.Fatalf("%s: %v", q, err)
	}
	return out
}

func newBuilding(t *testing.T, d dbtest.DB) *building {
	t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(key))
	if err != nil {
		t.Fatal(err)
	}
	pdw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { // PDW, which mints a token
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"token": %q, "info": {"id": "tok1", "scope": "agent", "expires_at": %q}}`, "pdw_tok1_secret", time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	t.Cleanup(pdw.Close)
	b := &building{t: t, p: d.Owner, store: accounts.New(d.Owner, nil), acct: accounts.Account{ID: 1, Username: "ann"}, box: box,
		pdw:   &pdwtokens.Issuer{DB: d.Owner, Box: box, Logf: t.Logf, Client: &pdwtokens.Client{BaseURL: pdw.URL, IssuerToken: "pdw_issuer_x"}},
		roots: &runcreds.Store{DB: d.Owner}, bots: &bot.Store{DB: d.Owner}, engine: workflow.NewEngine(d.Owner, time.Now)}
	b.engine.SecretBox = box
	id := b.acct.ID
	b.one(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES ($1, 'ann', 'x', 'ann_reader') RETURNING username`, id)
	b.flow = b.one(`WITH w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Task', 1, now(), now()) RETURNING id)
		INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
		SELECT id, 1, $1, '{"apiTrigger": true, "steps": [{"id": "a", "title": "A"}]}', now() FROM w RETURNING workflow_id::text`, id)
	run := func(runtime string) string {
		return b.one(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, runtime, title, input, status, created_at, updated_at)
			VALUES ($1, $2, 1, $3, $4, 'Run', 'Go', 'running', now(), now()) RETURNING id::text`, id, b.flow, doorsHost, runtime)
	}
	b.run, b.hostRun = run("container"), run("paseo")
	b.bot = b.one(`INSERT INTO bots (account_id, slug, name, provider, model, bg_provider, bg_model) VALUES ($1, 'helper', 'Helper', 'claude', 'm', 'claude', 'm') RETURNING id::text`, id)
	b.one(`INSERT INTO hosts (name, last_seen) VALUES ($1, now()) RETURNING name`, doorsHost)
	b.one(`INSERT INTO broker_lease_hosts (account_id, host, kind, providers, lease_hours, enabled, pdw, created_at, updated_at)
		VALUES ($1, $2, 'host', '{}', 24, true, true, now(), now()) RETURNING host`, id, doorsHost)
	return b
}

// door is a place that takes one kind of token. A token of another is refused there with no: any other error is a fault.
type door struct {
	kind string
	open func(token string) error
	no   error
	// like is a token that looks like this kind's, number n of them.
	like func(n int) string
}

func (b *building) doors() []door {
	starts := func(prefix string) func(int) string {
		return func(n int) string { return fmt.Sprintf("%s%043d", prefix, n) }
	}
	return []door{
		{"session", func(k string) error { _, err := b.store.Session(ctx, k); return err }, accounts.ErrNoSession, starts("")},
		{"mcp", func(k string) error { _, _, err := b.store.MCPIdentity(ctx, k); return err }, accounts.ErrNoSession, starts("imcp_")},
		{"sql", func(k string) error { _, _, err := b.store.AuthenticateSQLReadToken(ctx, k); return err }, accounts.ErrNoSession, starts("isql_")},
		{"workflow", func(k string) error { _, err := b.store.AuthenticateWorkflowAPIKey(ctx, k); return err }, accounts.ErrNoSession, starts("iwfk_")},
		{"bot_alert", func(k string) error { _, err := b.bots.AuthenticateAlertKey(ctx, k); return err }, bot.ErrAlertKeyInvalid, starts("ibak_")},
		{"enrollment", func(k string) error { _, err := b.store.Claim(ctx, b.acct, k); return err }, accounts.ErrNoSuchCode,
			func(n int) string { return fmt.Sprintf("Z%03d-%04d", n, n) }},
		{"host_pdw", func(k string) error { _, err := b.pdw.Access(ctx, k); return err }, pdwtokens.ErrNoAccess, starts("ihp_")},
		{"host", func(k string) error {
			if host, _, err := b.store.HostIdentity(ctx, k); err != nil || host != "" {
				return err
			}
			return errNoHost
		}, errNoHost, starts("ibk_")},
		{"run", func(k string) error {
			_, err := b.roots.Authenticate(ctx, k, runcreds.Binding{Host: doorsHost, ContainerID: doorsContainer})
			return err
		}, runcreds.ErrInvalid, starts("irt_")},
		{"gateway", func(k string) error {
			_, err := (&gatewayauth.Verifier{DB: b.p}).Verify(ctx, k, doorsHost)
			return err
		}, gatewayauth.ErrInvalid, starts("igt_")},
		{"agent", func(k string) error { _, err := b.engine.AgentTokenByToken(ctx, k); return err }, workflow.ErrAgentTokenInvalid, starts(workflow.AgentTokenPrefix)},
	}
}

var errNoHost = errors.New("no host's key")

// tokens are one of each kind, each made by the code that makes them for real.
func (b *building) tokens() map[string]string {
	b.t.Helper()
	ok := func(err error) {
		b.t.Helper()
		if err != nil {
			b.t.Fatal(err)
		}
	}
	id, out := b.acct.ID, map[string]string{}
	var err error
	out["session"], _, err = b.store.StartSession(ctx, b.acct, accounts.SessionMetadata{})
	ok(err)
	mcp, err := b.store.CreateMCPToken(ctx, b.acct)
	ok(err)
	sql, err := b.store.CreateSQLReadToken(ctx, b.acct, "warehouse", 0)
	ok(err)
	flow, err := b.store.CreateWorkflowAPIKey(ctx, b.acct, b.flow, "ci")
	ok(err)
	alert, err := b.bots.CreateAlertKey(ctx, id, b.bot, "doorbell", time.Time{})
	ok(err)
	out["mcp"], out["sql"], out["workflow"], out["bot_alert"] = mcp.Token, sql.Token, flow.Key, alert.Key
	e, err := b.store.Enroll(ctx, doorsHost)
	ok(err)
	_, err = b.store.Claim(ctx, b.acct, e.Code)
	ok(err)
	out["host"], _, err = b.store.Collect(ctx, e.ID, e.Secret)
	ok(err)
	again, err := b.store.Enroll(ctx, doorsHost)
	ok(err)
	out["enrollment"] = again.Code
	pdw, err := b.pdw.Deliver(ctx, id, doorsHost)
	ok(err)
	out["host_pdw"] = pdw.Token
	root, _, err := b.roots.Mint(ctx, runcreds.MintRequest{AccountID: id, Host: doorsHost, Owner: runcreds.Owner{RunID: b.run}, ContainerID: doorsContainer})
	ok(err)
	gateway, _, err := b.roots.MintHostGateway(ctx, id, doorsHost, runcreds.GatewaySpec{Providers: []string{"claude"}})
	ok(err)
	out["run"], out["gateway"] = root.Reveal(), gateway.Reveal()
	ask, secret, err := b.engine.RequestAgentToken(ctx, id, doorsHost, "agent-1", workflow.AgentTokenRequest{Scope: "all", Actions: []string{"input"}, TTL: "1h"})
	ok(err)
	_, err = b.engine.ApproveAgentToken(ctx, id, ask.ID, "ann", workflow.AgentTokenGrant{})
	ok(err)
	_, out["agent"], err = b.engine.ClaimAgentToken(ctx, id, doorsHost, ask.ID, secret)
	ok(err)
	return out
}

// Most kinds of token are rows of one table, told apart only by their kind. So each place that checks a token opens for its own
// kind and for no other: not for a real token of another kind, and not for a row of another kind under a token that looks like its own.
func TestEachKindOfTokenOpensOnlyItsOwnDoor(t *testing.T) {
	t.Parallel()
	b := newBuilding(t, dbtest.New(t))
	tokens, doors := b.tokens(), b.doors()
	if len(tokens) != 11 || len(doors) != 11 {
		t.Fatalf("%d kinds of token and %d doors, want 11 of each", len(tokens), len(doors))
	}
	for _, d := range doors {
		for kind, token := range tokens {
			switch err := d.open(token); {
			case kind == d.kind && err != nil:
				t.Errorf("a %s token does not open its own door: %v", kind, err)
			case kind != d.kind && !errors.Is(err, d.no):
				t.Errorf("a %s token at the door for %s: %v, want %q", kind, d.kind, err, d.no)
			}
		}
	}

	// Every kind that is in the table, whichever it holds by then.
	rows, err := b.p.Query(ctx, `SELECT DISTINCT kind FROM credentials ORDER BY kind`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kinds []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, k)
	}
	if len(kinds) < 7 {
		t.Fatalf("credentials holds only %v", kinds)
	}
	n := 0
	for _, d := range doors {
		for _, kind := range kinds {
			if kind == d.kind {
				continue
			}
			n++
			token := d.like(n)
			b.one(`INSERT INTO credentials (kind, token_hash, account_id, owner_kind, owner_id, host, name, prefix, sealed, created_at, expires_at, idle_timeout, last_used_at, state)
				SELECT kind, sha256(convert_to($2, 'UTF8')), account_id, owner_kind, owner_id, CASE kind WHEN 'host_pdw' THEN 'host-' || $3 ELSE host END, name, prefix, sealed,
					created_at, expires_at, idle_timeout, last_used_at, state
				FROM credentials WHERE kind = $1 LIMIT 1 RETURNING id::text`, kind, token, fmt.Sprint(n+1))
			if err := d.open(token); !errors.Is(err, d.no) {
				t.Errorf("a %s under a token like one for %s opens that door: %v, want %q", kind, d.kind, err, d.no)
			}
		}
	}
}

// The keys moved from a table of their own into credentials, and the values of a run into run_secrets. Every one that worked before works
// after: nobody signs in again, no program needs a new token, and every sealed value still opens.
func TestTheMoveIntoCredentialsEndsNoToken(t *testing.T) {
	t.Parallel()
	d := dbtest.NewBeforeMigration(t, "_access_keys.sql")
	b := newBuilding(t, d)
	hash := func(token string) string {
		sum := sha256.Sum256([]byte(token))
		return hex.EncodeToString(sum[:])
	}
	id := b.acct.ID
	tokens := map[string]string{}
	for _, d := range b.doors() {
		tokens[d.kind] = d.like(1)
	}
	b.one(`INSERT INTO host_keys (host, account_id, key_hash, created_at) VALUES ($1, $2, $3, now()) RETURNING host`, doorsHost, id, hash(tokens["host"]))
	session := b.one(`INSERT INTO sessions (token_hash, account_id, created_at, expires_at, last_seen_at, user_agent, created_from_path, client_ip)
		VALUES ($1, $2, now(), now() + interval '20 days', now() - interval '2 hours', 'Browser', '/bots', '192.0.2.1') RETURNING id::text`, hash(tokens["session"]), id)
	b.one(`INSERT INTO mcp_tokens (token_hash, account_id, created_at, expires_at) VALUES ($1, $2, now(), now() + interval '20 days') RETURNING id::text`, hash(tokens["mcp"]), id)
	b.one(`INSERT INTO sql_read_tokens (token_hash, account_id, name, token_prefix, expires_at) VALUES ($1, $2, 'warehouse', 'isql_', now() + interval '20 days') RETURNING id::text`, hash(tokens["sql"]), id)
	b.one(`INSERT INTO workflow_api_keys (key_hash, account_id, workflow_id, name, key_prefix, created_at) VALUES ($1, $2, $3, 'ci', 'iwfk_', now()) RETURNING id::text`, hash(tokens["workflow"]), id, b.flow)
	b.one(`INSERT INTO bot_alert_keys (key_hash, account_id, bot_id, device_name, key_prefix, expires_at) VALUES ($1, $2, $3, 'doorbell', 'ibak_', now() + interval '20 days') RETURNING id::text`, hash(tokens["bot_alert"]), id, b.bot)
	enrollment := b.one(`INSERT INTO host_enrollments (code_hash, secret_hash, host, created_at, expires_at) VALUES ($1, $2, $3, now(), now() + interval '1 hour') RETURNING id::text`,
		hash(tokens["enrollment"]), hash("the host's own secret"), doorsHost)
	seal := func(value, aad string) []byte {
		t.Helper()
		sealed, err := b.box.Seal([]byte(value), aad)
		if err != nil {
			t.Fatal(err)
		}
		return sealed
	}
	pdw := b.one(`SELECT gen_random_uuid()::text`)
	b.one(`INSERT INTO host_pdw_tokens (id, access_hash, account_id, host, token_id, client_name, sealed, issued_at, expires_at, idle_timeout_s)
		VALUES ($1, sha256(convert_to($2, 'UTF8')), $3, $4, 'tok1', 'intelligence-run-host-1', $5, now(), now() + interval '20 hours', 3600) RETURNING id::text`,
		pdw, tokens["host_pdw"], id, doorsHost, seal("pdw_tok1_secret", fmt.Sprintf("pdw-token\x00%s\x00%d\x00%s", pdw, id, doorsHost)))
	secret := b.one(`SELECT gen_random_uuid()::text`)
	b.one(`INSERT INTO workflow_run_secrets (id, run_id, account_id, source, name, status, ciphertext, stored_by, stored_at, expires_at)
		VALUES ($1, $2, $3, 'launch', 'Deploy key', 'stored', $4, 'ann', now(), now() + interval '1 day') RETURNING id::text`,
		secret, b.hostRun, id, seal("the value", fmt.Sprintf("intelligence/workflow_run_secrets/v1\x00%s\x00%s\x00%d", secret, b.hostRun, id)))

	if err := db.Migrate(ctx, b.p); err != nil {
		t.Fatal(err)
	}

	for _, d := range b.doors() {
		if slices.Contains([]string{"run", "gateway", "agent"}, d.kind) {
			continue // these did not move
		}
		if err := d.open(tokens[d.kind]); err != nil {
			t.Errorf("a %s token from before the move: %v", d.kind, err)
		}
	}
	if s, err := b.store.Session(ctx, tokens["session"]); err != nil || s.SessionID != session || s.UserAgent != "Browser" || s.CreatedFromPath != "/bots" || s.ClientIP != "192.0.2.1" {
		t.Errorf("the session reads %+v (%v)", s, err)
	}
	if a, err := b.pdw.Access(ctx, tokens["host_pdw"]); err != nil || a.Authorization() != "Bearer intelligence-run-host-1:pdw_tok1_secret" {
		t.Errorf("the host's PDW token does not open: %v", err)
	}
	if got, err := b.engine.FetchSecret(ctx, id, doorsHost, b.hostRun, "Deploy key"); err != nil || got.Value != "the value" {
		t.Errorf("the run's secret does not open: %v", err)
	}
	if key, _, err := b.store.Collect(ctx, enrollment, "the host's own secret"); err != nil || key == "" {
		t.Errorf("a host that asked to join before the move cannot collect its key: %v", err)
	}
}
