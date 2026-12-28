package secretbroker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/runner"
)

func TestReleaseStates(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	broker := dbtest.SecretBroker(t, d)
	if err := db.CheckSecretBrokerRole(ctx, broker); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckContract(ctx, d.Owner, d.Readonly); err != nil {
		t.Fatal(err)
	}
	read := func(want ReleaseState) {
		t.Helper()
		got, err := ReleaseStates(broker, 1, relRepo, "main")(ctx, relTrain)
		if err != nil {
			t.Fatal(err)
		}
		if !got.LeaseUntil.Equal(want.LeaseUntil) {
			t.Fatalf("the lease ends at %s, want %s", got.LeaseUntil, want.LeaseUntil)
		}
		got.LeaseUntil = want.LeaseUntil
		if got != want {
			t.Fatalf("got  %+v\nwant %+v", got, want)
		}
	}
	read(ReleaseState{Mode: "off"}) // no queue at all

	exec(`INSERT INTO accounts (id, username, password_hash, role_name) VALUES (1, 'one', 'x', 'role_1'), (2, 'two', 'x', 'role_2')`)
	exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES (1, $1, 'land', 'land'), (2, $1, 'land', 'land')`, relRepo)
	read(ReleaseState{Mode: "land"}) // on, says the row, but nobody confirmed it

	const confirm = `UPDATE repo_queue_settings SET land_confirmed_at = now(), land_confirmed_write = updated_at, land_binding = 'a setup', land_seal = '\x01' WHERE account_id = 1`
	exec(confirm)
	read(ReleaseState{Mode: "land", Confirmed: true, Binding: "a setup"})
	for name, spoil := range map[string]string{
		"another write since": `UPDATE repo_queue_settings SET updated_at = updated_at + interval '1 microsecond' WHERE account_id = 1`,
		"no seal":             `UPDATE repo_queue_settings SET land_seal = NULL WHERE account_id = 1`,
		"no time":             `UPDATE repo_queue_settings SET land_confirmed_at = NULL WHERE account_id = 1`,
		"no write":            `UPDATE repo_queue_settings SET land_confirmed_write = NULL WHERE account_id = 1`,
	} {
		exec(spoil)
		if s, err := ReleaseStates(broker, 1, relRepo, "main")(ctx, relTrain); err != nil || s.Confirmed {
			t.Errorf("%s: confirmed %v, %v", name, s.Confirmed, err)
		}
		exec(confirm)
	}
	exec(`UPDATE repo_queue_settings SET land_binding = NULL WHERE account_id = 1`)
	read(ReleaseState{Mode: "land"})
	exec(confirm)

	// The lower of the setting and the file, whichever that is.
	for _, c := range [][3]string{{"land", "shadow", "shadow"}, {"shadow", "land", "shadow"}, {"off", "land", "off"}, {"land", "off", "off"}, {"land", "", "off"}, {"land", "none", "off"}} {
		exec(`UPDATE repo_queue_settings SET mode = $1, file_mode = $2 WHERE account_id = 1`, c[0], c[1])
		read(ReleaseState{Mode: c[2], Confirmed: true, Binding: "a setup"})
	}
	exec(`UPDATE repo_queue_settings SET mode = 'land', file_mode = 'land', stopped = true, stopped_at = now() WHERE account_id = 1`)
	read(ReleaseState{Mode: "land", Confirmed: true, Binding: "a setup", Stopped: true})
	exec(`UPDATE repo_queue_settings SET stopped = false, stopped_at = NULL WHERE account_id = 1`)

	// A release that is being assembled has no branch of its own; a later one never gets the broker's.
	exec(`INSERT INTO repo_merge_trains (id, account_id, repo, mode, state, release_phase, host, created_at) VALUES ($1, 1, $2, 'land', 'releasing', 'assembling', 'builder', now())`, relTrain, relRepo)
	on := ReleaseState{Mode: "land", Confirmed: true, Binding: "a setup", TrainID: relTrain, Repo: relRepo, Host: "builder", Phase: "assembling", Branch: "main"}
	read(on)
	exec(`UPDATE repo_merge_trains SET release_phase = 'ready'`)
	on.Phase, on.Branch = "ready", ""
	read(on)

	base, tip := strings.Repeat("a", 40), strings.Repeat("b", 40)
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	exec(`INSERT INTO repo_land_leases (id, account_id, repo, train_id, expires_at, release_lane) VALUES ($1, 1, $2, $3, $4, 'shared')`, relLease, relRepo, relTrain, until)
	exec(`UPDATE repo_merge_trains SET release_phase = 'pushing', command_id = $1, release_epoch = $2, release_lease = $3, base_sha = $4, tip_sha = $5,
		release_build = '{"Rules":{"Branch":"stable"}}'`, relCmd, relEpoch, relLease, base, tip)
	on.Phase, on.Branch, on.Command, on.Epoch, on.Lease, on.LeaseUntil, on.Base, on.Tip = "pushing", "stable", relCmd, relEpoch, relLease, until, base, tip
	read(on)
	exec(`UPDATE repo_land_leases SET released_at = now()`)
	on.LeaseUntil = time.Time{}
	read(on)

	// Another account's release, or one that is over, is none.
	none := ReleaseState{Mode: "land", Confirmed: true, Binding: "a setup"}
	exec(`UPDATE repo_merge_trains SET state = 'superseded', release_phase = 'closed', ended_at = now()`)
	read(none)
	if s, err := ReleaseStates(broker, 2, relRepo, "main")(ctx, relTrain); err != nil || s.TrainID != "" || s.Confirmed {
		t.Fatalf("account 2 sees %+v, %v", s, err)
	}
	if _, err := ReleaseStates(broker, 1, relRepo, "main")(ctx, "x"); err == nil {
		t.Fatal("read a release with no id")
	}

	// What it asks of an ordinary run's lease it still may (github.go).
	if _, err := broker.Exec(ctx, `SELECT id FROM repo_land_leases WHERE account_id = 1 AND repo = $1 AND run_id IS NULL AND released_at IS NULL AND expires_at > now()`, relRepo); err != nil {
		t.Error(err)
	}
	// It reads the columns above and no other, and writes none of the three tables.
	for _, q := range []string{"SELECT land_check FROM repo_queue_settings", "SELECT stopped_reason FROM repo_queue_settings", "SELECT release_proof FROM repo_merge_trains",
		"SELECT worker_head FROM repo_land_leases", "SELECT * FROM repo_land_leases",
		"UPDATE repo_queue_settings SET mode = 'land'", "UPDATE repo_merge_trains SET release_phase = 'pushing'", "UPDATE repo_land_leases SET released_at = NULL",
		"DELETE FROM repo_queue_settings", "SELECT 1 FROM repo_land_requests"} {
		if _, err := broker.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestParseConfigRelease(t *testing.T) {
	t.Parallel()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(pub)
	good := map[string]string{"BROKER_RELEASE_APP_ID": "123456", "BROKER_RELEASE_ACCOUNT": "1", "BROKER_RELEASE_REPO": relRepo, "BROKER_RELEASE_BRANCH": "main",
		"BROKER_RELEASE_HOST_KEYS": "builder=" + key}
	parse := func(change map[string]string) (Config, error) {
		m := map[string]string{"BROKER_DATABASE_URL": "postgres://broker@db/app", "BROKER_SEALING_KEY": sealingKey()}
		for k, v := range good {
			m[k] = v
		}
		for k, v := range change {
			m[k] = v
		}
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		return ParseConfig(fs, nil, env(m))
	}
	c, err := parse(nil)
	if err != nil || c.Release == nil || c.Release.Account != 1 || !bytes.Equal(c.Release.HostKeys["builder"], pub) ||
		c.Release.Binding() != ReleaseBinding("123456", 1, relRepo, "main", map[string]ed25519.PublicKey{"builder": pub}) {
		t.Fatalf("%+v %v", c.Release, err)
	}
	none := map[string]string{}
	for k := range good {
		none[k] = ""
		if _, err := parse(map[string]string{k: ""}); err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("without %s: %v", k, err)
		}
	}
	if c, err := parse(none); err != nil || c.Release != nil {
		t.Fatalf("none set: %+v %v", c.Release, err)
	}
	for name, change := range map[string]map[string]string{
		"the runs' App":   {"BROKER_GITHUB_APP_ID": "123456"},
		"no number":       {"BROKER_RELEASE_ACCOUNT": "one"},
		"another forge":   {"BROKER_RELEASE_REPO": "example.com/acme/app"},
		"no branch name":  {"BROKER_RELEASE_BRANCH": "a..b"},
		"a short key":     {"BROKER_RELEASE_HOST_KEYS": "builder=" + base64.StdEncoding.EncodeToString(pub[:16])},
		"a host twice":    {"BROKER_RELEASE_HOST_KEYS": "builder=" + key + ",builder=" + key},
		"one key for two": {"BROKER_RELEASE_HOST_KEYS": "builder=" + key + ",second=" + key},
		"no host":         {"BROKER_RELEASE_HOST_KEYS": ","},
	} {
		if _, err := parse(change); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// releaseSocket serves h where a client finds the broker.
func releaseSocket(t *testing.T, h http.Handler) *Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "broker") // a socket's path has a short limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return NewClient(filepath.Join(dir, "s"))
}

// TestReleaseClient: what the server asks over the socket is what the engine is asked, and an answer it
// cannot read never counts as a refusal.
func TestReleaseClient(t *testing.T) {
	t.Parallel()
	if ReleaseGrantHeader != runner.ReleaseGrantHeader {
		t.Fatal("the host and the broker name the grant's header differently")
	}
	g := newReleaseRig(t)
	c := releaseSocket(t, Handler(&Broker{Release: g.engine}, "v"))
	check := ReleaseCheck{Binding: g.cfg.Binding(), ID: relCmd, Host: "builder", Repo: relRepo, Expires: g.now().UTC().Add(30 * time.Second)}
	if a, err := c.ReleaseCheck(ctx, SignedReleaseCheck{Check: check, Signature: ed25519.Sign(g.key, check.SigningBytes())}); err != nil || !a.OK || a.Branch == nil || a.Branch.Tip != g.base {
		t.Fatalf("%+v %v", a, err)
	}
	q := ReleaseQuery{ID: relEpoch, TrainID: relTrain, Host: "builder", Repo: relRepo, Branch: "main", Expires: g.now().UTC().Add(30 * time.Second)}
	if b, err := c.ReleaseBranch(ctx, SignedReleaseQuery{Query: q, Signature: ed25519.Sign(g.key, q.SigningBytes())}); err != nil || !b.OK || b.Tip != g.base {
		t.Fatalf("%+v %v", b, err)
	}
	if b, err := c.ReleaseBranch(ctx, SignedReleaseQuery{Query: q}); err != nil || b.OK || b.Code != codeBadGrant {
		t.Fatalf("unsigned: %+v %v", b, err)
	}
	s := g.sign(g.grant())
	unsigned := s
	unsigned.Signature = nil
	if r, err := c.ReleasePush(ctx, unsigned, bytes.NewReader(g.body())); err != nil || r.Outcome != ReleaseRefused || r.Code != codeBadGrant {
		t.Fatalf("unsigned: %+v %v", r, err)
	}
	if r, err := c.ReleasePush(ctx, s, bytes.NewReader(g.body())); err != nil || r.Outcome != ReleaseSent || g.main() != g.tip {
		t.Fatalf("%+v %v", r, err)
	}

	push := func(c *Client) (ReleaseResult, error) {
		return c.ReleasePush(context.WithoutCancel(ctx), s, bytes.NewReader(nil))
	}
	for name, h := range map[string]http.Handler{"no engine": Handler(&Broker{}, "v"), "a broker from before": http.NotFoundHandler()} {
		old := releaseSocket(t, h)
		if r, err := push(old); err != nil || r.Outcome != ReleaseRefused || r.Code != codeNotConfigured {
			t.Errorf("%s: %+v %v", name, r, err)
		}
		if a, err := old.ReleaseCheck(ctx, SignedReleaseCheck{}); err != nil || a.OK || a.Code != codeNotConfigured || a.Reason == "" {
			t.Errorf("%s: %+v %v", name, a, err)
		}
		if b, err := old.ReleaseBranch(ctx, SignedReleaseQuery{}); err != nil || b.OK || b.Code != codeNotConfigured || b.Reason == "" {
			t.Errorf("%s: %+v %v", name, b, err)
		}
	}
	say := func(status int, body string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status); _, _ = io.WriteString(w, body) })
	}
	for name, h := range map[string]http.Handler{"an error": say(500, `{"outcome":"refused"}`), "no JSON": say(200, "sent"), "no outcome": say(200, "{}"),
		"cut off": http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })} {
		if r, err := push(releaseSocket(t, h)); err == nil || r.Outcome != ReleaseUnknown || r.Report("refs/heads/main") != nil {
			t.Errorf("%s: %+v %v", name, r, err)
		}
	}
	if r, err := push(NewClient("/nonexistent/broker.sock")); err == nil || r.Outcome != ReleaseUnknown {
		t.Errorf("no broker: %+v %v", r, err)
	}
}
