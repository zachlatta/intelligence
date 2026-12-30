package web

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestDevboxAddRepoAndVerifyRoutes(t *testing.T) {
	t.Parallel()
	f := newDevboxMonitorFixture(t)
	h, host := f.h, f.inst.HostName
	f.exec(t, `UPDATE devbox_instances SET state = 'verifying', step = 'verify' WHERE id = $1`, f.inst.ID)
	callerKey := keyOf(t, h, "fleet-host-1")

	// Session auth adds a repo by devbox ID.
	rec := call(t, h, http.MethodPost, "/api/devboxes/"+f.inst.ID+"/repos", `{"repo":"acme/app","directory":"/w/app"}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("session add-repo: %d %s", rec.Code, rec.Body)
	}
	var addResp addDevboxRepoResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &addResp); err != nil {
		t.Fatalf("decode add-repo: %v", err)
	}
	if addResp.HostName != host || addResp.Repo != "acme/app" || addResp.Directory != "/w/app" || addResp.CommandID == "" {
		t.Fatalf("add-repo resp = %+v", addResp)
	}

	// Host key bearer auth adds a second repo by host name and triggers verify.
	bearer := map[string]string{"Authorization": "Bearer " + callerKey}
	rec = call(t, anon(h), http.MethodPost, "/api/devboxes/"+host+"/repos", `{"repo":"acme/tools"}`, bearer)
	if rec.Code != http.StatusOK {
		t.Fatalf("host-key add-repo: %d %s", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/devboxes/"+host+"/verify", `{}`, bearer)
	if rec.Code != http.StatusOK {
		t.Fatalf("host-key verify: %d %s", rec.Code, rec.Body)
	}
	var verifyResp verifyDevboxResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &verifyResp); err != nil {
		t.Fatalf("decode verify: %v", err)
	}
	if verifyResp.DevboxID != f.inst.ID || verifyResp.HostName != host || verifyResp.State != "verifying" {
		t.Fatalf("verify resp = %+v", verifyResp)
	}

	// Invalid repo is 400.
	if rec := call(t, h, http.MethodPost, "/api/devboxes/"+host+"/repos", `{"repo":"not-a-repo"}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad repo: %d, want 400", rec.Code)
	}
	// Unknown devbox is 404.
	if rec := call(t, h, http.MethodPost, "/api/devboxes/no-such-box/verify", `{}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown box: %d, want 404", rec.Code)
	}
}

// Only the owner, signed in in a browser, ends a box, and the page then says that it is on its way out.
func TestOnlyTheOwnerEndsADevbox(t *testing.T) {
	t.Parallel()
	f := newDevboxMonitorFixture(t)
	f.exec(t, `UPDATE devbox_instances SET state = 'ready', ready_at = now() WHERE id = $1`, f.inst.ID)
	path := "/api/devboxes/" + f.inst.ID + "/end"
	bearer := map[string]string{"Authorization": "Bearer " + keyOf(t, f.h, "fleet-host-1")}
	if rec := call(t, anon(f.h), http.MethodPost, path, `{}`, bearer); rec.Code != http.StatusForbidden {
		t.Fatalf("a host key ends a box: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(f.h), http.MethodPost, path, `{}`, sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Fatalf("signed out: %d %s", rec.Code, rec.Body)
	}
	rec := call(t, f.h, http.MethodPost, path, `{}`, sameOriginFetch)
	var out endDevboxResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusOK || err != nil || out.HostName != f.inst.HostName || out.State != "draining" {
		t.Fatalf("end: %d %s", rec.Code, rec.Body)
	}
	var boxes devboxesPayload
	if err := json.Unmarshal(get(t, f.h, "/api/devboxes", nil).Body.Bytes(), &boxes); err != nil || len(boxes.Boxes) != 1 || boxes.Boxes[0].EndRequestedAt == nil || boxes.Boxes[0].State != "draining" {
		t.Fatalf("the page is told %+v (%v)", boxes.Boxes, err)
	}
	if rec := call(t, f.h, http.MethodPost, "/api/devboxes/no-such-box/end", `{}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown box: %d, want 404", rec.Code)
	}
}

func TestBrokerSyncIncludesGitOnlyForActiveEphemeralDevboxes(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.SecretBox = testSecretBox(t)
		c.DevboxGitToken = "ghs_test_ephemeral_token"
		c.DevboxGitUserName = "Test Bot"
		c.DevboxGitUserEmail = "bot@example.com"
	})
	regularKey := keyOf(t, h, "regular-host")
	activeBoxKey := keyOf(t, h, "burst-active")
	deletedBoxKey := keyOf(t, h, "burst-deleted")

	for _, sql := range []string{
		`INSERT INTO hosts (name, ephemeral, last_seen) VALUES ('regular-host', false, now()), ('burst-active', true, now()), ('burst-deleted', true, now())
		 ON CONFLICT (name) DO UPDATE SET ephemeral = EXCLUDED.ephemeral`,
		`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, idle_timeout_min, hard_expires_at, spend_cap_usd, state, step)
		 VALUES ($1, 'burst-active', 'hetzner-auction', 0.25, 30, now() + interval '4 hours', 5, 'verifying', 'verify'),
		        ($1, 'burst-deleted', 'hetzner-auction', 0.25, 30, now() + interval '4 hours', 5, 'deleted', 'order')`,
	} {
		var err error
		if strings.Contains(sql, "$1") {
			_, err = d.Owner.Exec(t.Context(), sql, h.acct.ID)
		} else {
			_, err = d.Owner.Exec(t.Context(), sql)
		}
		if err != nil {
			t.Fatalf("setup %q: %v", sql, err)
		}
	}

	syncBundle := func(key string) hostclient.LeaseBundle {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/broker/leases/sync", `{}`, map[string]string{"Authorization": "Bearer " + key})
		if rec.Code != http.StatusOK {
			t.Fatalf("sync: %d %s", rec.Code, rec.Body)
		}
		var b hostclient.LeaseBundle
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatalf("decode bundle: %v", err)
		}
		return b
	}

	active := syncBundle(activeBoxKey)
	if active.Git == nil || active.Git.Token != "ghs_test_ephemeral_token" || active.Git.UserName != "Test Bot" || active.Git.UserEmail != "bot@example.com" {
		t.Fatalf("active devbox git = %+v", active.Git)
	}
	if reg := syncBundle(regularKey); reg.Git != nil {
		t.Fatalf("regular host received git creds: %+v", reg.Git)
	}
	if del := syncBundle(deletedBoxKey); del.Git != nil {
		t.Fatalf("deleted devbox received git creds: %+v", del.Git)
	}
}

func TestStreamSendsDevboxHostKeysOnHelloAndUpdate(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.DevboxTailnetDomain = "tailnet.example.com"
	})

	key1 := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIInitialDevboxHostKey000000000000000000000001"
	key2 := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAISecondDevboxHostKey0000000000000000000000002"
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO devbox_instances
		(account_id, host_name, provider, hourly_usd, idle_timeout_min, hard_expires_at, spend_cap_usd, state, step, ssh_host_key, ssh_fingerprint)
		VALUES ($1, 'burst-ssh-1', 'hetzner-auction', 0.25, 30, now() + interval '4 hours', 5, 'ready', 'verify', $2, 'SHA256:abc')`,
		h.acct.ID, key1); err != nil {
		t.Fatal(err)
	}

	b := openStream(t, h, "fleet-peer-1")
	if len(b.hello.DevboxHostKeys) != 1 || b.hello.DevboxHostKeys[0].Host != "burst-ssh-1" || b.hello.DevboxHostKeys[0].PublicKey != key1 {
		t.Fatalf("hello.DevboxHostKeys = %+v", b.hello.DevboxHostKeys)
	}
	if b.hello.DevboxHostKeys[0].Domain != "tailnet.example.com" {
		t.Fatalf("domain = %q, want tailnet.example.com", b.hello.DevboxHostKeys[0].Domain)
	}

	// Inserting a second active devbox notifies the devbox topic and pushes a DevboxHostKeysFrame.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO devbox_instances
		(account_id, host_name, provider, hourly_usd, idle_timeout_min, hard_expires_at, spend_cap_usd, state, step, ssh_host_key, ssh_fingerprint)
		VALUES ($1, 'burst-ssh-2', 'hetzner-auction', 0.25, 30, now() + interval '4 hours', 5, 'verifying', 'verify', $2, 'SHA256:def')`,
		h.acct.ID, key2); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f, err := b.ReadFrame(ctx)
	if err != nil {
		t.Fatalf("read devbox_host_keys frame: %v", err)
	}
	if f.Type != hostclient.DevboxHostKeysFrame || len(f.DevboxHostKeys) != 2 {
		t.Fatalf("frame = %+v, want DevboxHostKeysFrame with 2 keys", f)
	}
}

// A devbox that changes between a stream's read of the keys and its hello is not in the hello, so
// the stream sends the keys again right after it.
func TestStreamSendsDevboxHostKeysChangedBeforeItsHello(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	srv := serve(t, h)
	ctx, cancel := context.WithTimeout(t.Context(), streamWait)
	defer cancel()
	h.srv.changes.Ready(ctx)
	key := keyOf(t, h, "fleet-peer-1")
	ownerExec(t, d, `INSERT INTO hosts (name, last_seen) VALUES ('fleet-peer-1', now())`)

	// The stream reads the keys, answers the dial, then waits here to attach.
	tx, err := d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM hosts WHERE name = 'fleet-peer-1' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.Dial(ctx, wsURL(srv, "fleet-peer-1"), &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	waitForLockWaiters(t, d.Owner, 1)

	announced, stop := h.srv.changes.Subscribe(fleet.DevboxTopic(h.acct.ID))
	defer stop()
	ownerExec(t, d, `INSERT INTO devbox_instances
		(account_id, host_name, provider, hourly_usd, idle_timeout_min, hard_expires_at, spend_cap_usd, state, step, ssh_host_key, ssh_fingerprint)
		VALUES ($1, 'burst-ssh-1', 'hetzner-auction', 0.25, 30, now() + interval '4 hours', 5, 'ready', 'verify', 'ssh-ed25519 AAAAexample', 'SHA256:abc')`, h.acct.ID)
	select {
	case <-announced: // and every subscriber of the topic has its wake
	case <-ctx.Done():
		t.Fatal("the devbox was never announced")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	f, err := hostclient.ReadFrame(ctx, conn)
	if err != nil || f.Type != hostclient.HelloFrame || len(f.Hello.DevboxHostKeys) != 0 {
		t.Fatalf("hello = %+v, %v; want one from before the devbox", f, err)
	}
	fctx, fcancel := context.WithTimeout(ctx, 5*time.Second)
	defer fcancel()
	f, err = hostclient.ReadFrame(fctx, conn)
	if err != nil {
		t.Fatalf("read devbox_host_keys frame: %v", err)
	}
	if f.Type != hostclient.DevboxHostKeysFrame || len(f.DevboxHostKeys) != 1 || f.DevboxHostKeys[0].Host != "burst-ssh-1" {
		t.Fatalf("frame = %+v, want DevboxHostKeysFrame with burst-ssh-1", f)
	}
}

func TestHostPickersExcludeUnreadyAndGoneDevboxes(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	ctx := t.Context()

	for _, name := range []string{"primary-1", "burst-ready", "burst-verifying", "burst-failed", "burst-deleted"} {
		_ = keyOf(t, h, name)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO hosts (name, ephemeral, stream_id, connected, last_seen)
		VALUES ('primary-1', false, gen_random_uuid(), true, now()),
		       ('burst-ready', true, gen_random_uuid(), true, now()),
		       ('burst-verifying', true, gen_random_uuid(), true, now()),
		       ('burst-failed', true, NULL, false, now() - interval '2 hours'),
		       ('burst-deleted', true, NULL, false, now() - interval '2 hours')
		ON CONFLICT (name) DO UPDATE SET ephemeral = EXCLUDED.ephemeral, stream_id = EXCLUDED.stream_id, connected = EXCLUDED.connected, last_seen = EXCLUDED.last_seen`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO devbox_instances
		(account_id, host_name, provider, hourly_usd, idle_timeout_min, hard_expires_at, spend_cap_usd, state, step)
		VALUES ($1, 'burst-ready', 'hetzner-auction', 0.25, 30, now() + interval '4 hours', 5, 'ready', 'verify'),
		       ($1, 'burst-verifying', 'hetzner-auction', 0.25, 30, now() + interval '4 hours', 5, 'verifying', 'verify'),
		       ($1, 'burst-failed', 'hetzner-auction', 0.25, 30, now() + interval '4 hours', 5, 'failed', 'order'),
		       ($1, 'burst-deleted', 'hetzner-auction', 0.25, 30, now() + interval '4 hours', 5, 'deleted', 'order')`,
		h.acct.ID); err != nil {
		t.Fatal(err)
	}

	reader := dbtest.Reader(t, d, "primary-1")
	want := []string{"burst-ready", "primary-1"}

	hosts, err := readHosts(ctx, reader)
	if err != nil {
		t.Fatalf("readHosts: %v", err)
	}
	if !slices.Equal(hosts, want) {
		t.Errorf("readHosts = %v, want %v", hosts, want)
	}

	taskHosts, err := readTaskHosts(ctx, reader)
	if err != nil {
		t.Fatalf("readTaskHosts: %v", err)
	}
	var gotTask []string
	for _, th := range taskHosts {
		gotTask = append(gotTask, th.Name)
	}
	if !slices.Equal(gotTask, want) {
		t.Errorf("readTaskHosts = %v, want %v", gotTask, want)
	}
}

func TestDevboxProposalAcceptsReposOnProposeAndApprove(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{fake.Name(): fake}, MonthlyBudgetUSD: 40}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	})

	propRec := call(t, h, http.MethodPost, "/api/devbox/proposals", `{"repos":[{"repo":"acme/one"}],"reason":"a test"}`, sameOriginFetch)
	if propRec.Code != http.StatusOK {
		t.Fatalf("propose: %d %s", propRec.Code, propRec.Body)
	}
	var prop proposeDevboxResponse
	if err := json.Unmarshal(propRec.Body.Bytes(), &prop); err != nil {
		t.Fatalf("decode propose: %v", err)
	}
	if len(prop.Repos) != 1 || prop.Repos[0].Repo != "acme/one" {
		t.Fatalf("proposal repos = %+v", prop.Repos)
	}

	appRec := call(t, h, http.MethodPost, "/api/devbox/proposals/"+prop.ProposalID+"/approve",
		`{"repos":[{"repo":"acme/two","directory":"/w/two"}]}`, sameOriginFetch)
	if appRec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", appRec.Code, appRec.Body)
	}
	var appResp approveDevboxProposalResponse
	if err := json.Unmarshal(appRec.Body.Bytes(), &appResp); err != nil {
		t.Fatalf("decode approve: %v", err)
	}
	var rawRepos []byte
	if err := d.Owner.QueryRow(t.Context(), `SELECT repos FROM devbox_instances WHERE id = $1`, appResp.DevboxID).Scan(&rawRepos); err != nil {
		t.Fatal(err)
	}
	var saved []devbox.RepoSpec
	if err := json.Unmarshal(rawRepos, &saved); err != nil || len(saved) != 1 || saved[0].Repo != "acme/two" || saved[0].Directory != "/w/two" {
		t.Fatalf("saved repos = %s (%v)", rawRepos, err)
	}
}
