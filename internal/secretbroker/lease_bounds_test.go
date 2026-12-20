package secretbroker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runcreds"
)

// Every value here is made up; the vault is the fake bw serve and the database a throwaway one,
// reached as the broker's own restricted role (dbtest.SecretBroker).

func (c *clock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// gatewayFor mints a gateway token for run's container on host-a allowing the secrets route.
func (f fixture) gatewayFor(t *testing.T, run, container string) string {
	t.Helper()
	tok, _ := f.mint(t, 1, run, container)
	gw, _, err := f.creds.MintGateway(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: container},
		runcreds.GatewaySpec{Routes: []string{"secrets"}})
	if err != nil {
		t.Fatal(err)
	}
	return gw.Reveal()
}

// grantDeadline is a grant's expires_at as stored (to the microsecond).
func (f fixture) grantDeadline(t *testing.T, id string) time.Time {
	t.Helper()
	var at time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT expires_at FROM secret_grants WHERE id = $1::uuid`, id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// lease is a derived credential's expiry and whether it is revoked.
func (f fixture) lease(t *testing.T, id string) (time.Time, bool) {
	t.Helper()
	var at time.Time
	var revoked bool
	if err := f.d.Owner.QueryRow(ctx, `SELECT expires_at, revoked_at IS NOT NULL FROM derived_credentials WHERE id = $1::uuid`, id).
		Scan(&at, &revoked); err != nil {
		t.Fatal(err)
	}
	return at, revoked
}

// liveLeasesPast counts the live vault_secret leases that end after at.
func (f fixture) liveLeasesPast(t *testing.T, at time.Time) int {
	t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM derived_credentials
		WHERE kind = 'vault_secret' AND revoked_at IS NULL AND expires_at > $1`, at).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func expiring(at time.Time) *time.Time { return &at }

// TestStaticLeaseEndsWithItsGrant: a lease never outlives the grant it was delivered under, and
// at the grant's exact deadline nothing more is delivered, even with the lease's row still live.
func TestStaticLeaseEndsWithItsGrant(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e := stripe
	e.MaxLeaseSeconds = 60
	f.catalog(t, 1, e)
	g := f.grant(t, 1, GrantSpec{Catalog: e.Name, PrincipalKind: "account_default", ExpiresAt: expiring(f.clk.now().Add(15 * time.Second))})
	deadline := f.grantDeadline(t, g)
	f.request(t, 1, f.run, e.Name)
	gw := f.gatewayFor(t, f.run, "c1")
	req := ProxyRequest{GatewayToken: gw, Host: "host-a", Name: e.Name}
	l, err := f.b.Proxy(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !l.ExpiresAt.Equal(deadline) {
		t.Fatalf("lease ends %v, the grant at %v", l.ExpiresAt, deadline)
	}
	if at, _ := f.lease(t, l.CredentialID); !at.Equal(deadline) {
		t.Fatalf("lease row ends %v, the grant at %v", at, deadline)
	}
	// Just before the deadline: the same lease again, still bound to the grant.
	f.clk.set(deadline.Add(-time.Microsecond))
	if l2, err := f.b.Proxy(ctx, req); err != nil || l2.CredentialID != l.CredentialID || !l2.ExpiresAt.Equal(deadline) {
		t.Fatalf("before the deadline: %+v %v", l2, err)
	}
	// At the deadline exactly: refused.
	f.clk.set(deadline)
	var denied *DeniedError
	if _, err := f.b.Proxy(ctx, req); !errors.As(err, &denied) {
		t.Fatalf("at the grant's deadline: %v", err)
	}
	if n := f.liveLeasesPast(t, deadline); n != 0 {
		t.Fatalf("%d leases outlive the grant", n)
	}
}

// TestReusedLeaseIsBoundToTheGrantThatNowApplies: a lease delivered under a long grant is not
// handed out again past the deadline of a fresh, shorter grant that replaced it; the delivery is a
// lease bound to the shorter grant, and the old lease is ended.
func TestReusedLeaseIsBoundToTheGrantThatNowApplies(t *testing.T) {
	t.Parallel()
	for _, maxLease := range []int64{60, 20, 0} {
		f := setup(t)
		e := stripe
		e.MaxLeaseSeconds = maxLease
		f.catalog(t, 1, e)
		long := f.grant(t, 1, GrantSpec{Catalog: e.Name, PrincipalKind: "account_default", ExpiresAt: expiring(f.clk.now().Add(time.Hour))})
		f.request(t, 1, f.run, e.Name)
		req := ProxyRequest{GatewayToken: f.gatewayFor(t, f.run, "c1"), Host: "host-a", Name: e.Name}
		first, err := f.b.Proxy(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		f.clk.add(5 * time.Second)
		if err := f.admin.RevokeGrant(ctx, 1, "zach", long); err != nil {
			t.Fatal(err)
		}
		// Right after the revocation, with the old lease still live: refused.
		var denied *DeniedError
		if _, err := f.b.Proxy(ctx, req); !errors.As(err, &denied) {
			t.Fatalf("max %d: after the sole grant's revocation: %v", maxLease, err)
		}
		short := f.grant(t, 1, GrantSpec{Catalog: e.Name, PrincipalKind: "account_default", ExpiresAt: expiring(f.clk.now().Add(15 * time.Second))})
		deadline := f.grantDeadline(t, short)
		l, err := f.b.Proxy(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		// Only a lease that already ends by the fresh deadline (the 20-second one) is handed out again.
		if !l.ExpiresAt.Equal(deadline) || (first.ExpiresAt.After(deadline) && l.CredentialID == first.CredentialID) {
			t.Fatalf("max %d: lease %s ends %v, the fresh grant at %v", maxLease, l.CredentialID, l.ExpiresAt, deadline)
		}
		if at, revoked := f.lease(t, l.CredentialID); !at.Equal(deadline) || revoked {
			t.Fatalf("max %d: no lease bound to the shorter grant (%v %v)", maxLease, at, revoked)
		}
		if at, revoked := f.lease(t, first.CredentialID); at.After(deadline) && !revoked {
			t.Fatalf("max %d: the old lease outlives the grant (%v)", maxLease, at)
		}
		f.clk.set(deadline)
		if _, err := f.b.Proxy(ctx, req); !errors.As(err, &denied) {
			t.Fatalf("max %d: at the fresh grant's deadline: %v", maxLease, err)
		}
		if n := f.liveLeasesPast(t, deadline); n != 0 {
			t.Fatalf("max %d: %d leases outlive the grant", maxLease, n)
		}
	}
}

// TestLeaseIsBoundByTheGrantTheBrokerPicks: the most specific grant decides, and its deadline is
// the lease's, even when a broader grant lasts longer.
func TestLeaseIsBoundByTheGrantTheBrokerPicks(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, stripe)
	f.grant(t, 1, GrantSpec{Catalog: stripe.Name, PrincipalKind: "account_default"})
	wf := f.grant(t, 1, GrantSpec{Catalog: stripe.Name, PrincipalKind: "workflow", Principal: f.wf, ExpiresAt: expiring(f.clk.now().Add(time.Minute))})
	deadline := f.grantDeadline(t, wf)
	f.request(t, 1, f.run, stripe.Name)
	req := ProxyRequest{GatewayToken: f.gatewayFor(t, f.run, "c1"), Host: "host-a", Name: stripe.Name}
	l, err := f.b.Proxy(ctx, req)
	if err != nil || !l.ExpiresAt.Equal(deadline) {
		t.Fatalf("lease %v ends %v, the workflow grant at %v", err, l.ExpiresAt, deadline)
	}
	// Past the workflow grant, the account's default applies: a new lease of its own length.
	f.clk.set(deadline)
	l2, err := f.b.Proxy(ctx, req)
	if err != nil || l2.CredentialID == l.CredentialID || !l2.ExpiresAt.Equal(deadline.Add(8*time.Hour)) {
		t.Fatalf("after the workflow grant: %+v %v", l2.ExpiresAt, err)
	}
}

// pausingEngine is the static engine with a pause: during runs before the value comes back, as a
// slow vault read would let things change.
type pausingEngine struct {
	Engine
	during func()
}

func (p *pausingEngine) Fetch(c context.Context, it Item) (Value, error) {
	v, err := p.Engine.Fetch(c, it)
	if p.during != nil {
		p.during()
	}
	return v, err
}

// TestAuthorityIsCheckedAgainAfterTheVaultRead: what changes while the vault is read (the grant,
// the run credential, the gateway token) stops the delivery: no lease, no fetch event.
func TestAuthorityIsCheckedAgainAfterTheVaultRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(f fixture, grant, gw string, tok string)
		want   func(error) bool
	}{
		{"grant revoked", func(f fixture, grant, _, _ string) {
			if err := f.admin.RevokeGrant(ctx, 1, "zach", grant); err != nil {
				t.Error(err)
			}
		}, func(err error) bool { var d *DeniedError; return errors.As(err, &d) }},
		{"grant expired", func(f fixture, grant, _, _ string) { f.clk.set(f.grantDeadline(t, grant)) },
			func(err error) bool { var d *DeniedError; return errors.As(err, &d) }},
		{"run credential revoked", func(f fixture, _, _, tok string) {
			if err := f.creds.Revoke(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, "container_exit"); err != nil {
				t.Error(err)
			}
		}, func(err error) bool { return errors.Is(err, ErrUnauthorized) }},
		{"gateway token revoked", func(f fixture, _, gw, _ string) {
			hash, _ := runcreds.HashGatewayToken(gw)
			if _, err := f.d.Owner.Exec(ctx, `UPDATE derived_credentials SET revoked_at = now() WHERE token_hash = $1`, hash); err != nil {
				t.Error(err)
			}
		}, func(err error) bool { return errors.Is(err, ErrUnauthorized) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			f.catalog(t, 1, stripe)
			grant := f.grant(t, 1, GrantSpec{Catalog: stripe.Name, PrincipalKind: "account_default", ExpiresAt: expiring(f.clk.now().Add(30 * time.Second))})
			f.request(t, 1, f.run, stripe.Name)
			tok, _ := f.mint(t, 1, f.run, "c1")
			gwTok, _, err := f.creds.MintGateway(ctx, tok, runcreds.Binding{Host: "host-a", ContainerID: "c1"}, runcreds.GatewaySpec{Routes: []string{"secrets"}})
			if err != nil {
				t.Fatal(err)
			}
			gw := gwTok.Reveal()
			eng := &pausingEngine{Engine: f.b.Static}
			f.b.Static = eng
			req := ProxyRequest{GatewayToken: gw, Host: "host-a", Name: stripe.Name}
			// A lease already delivered is no stand-in for the authority checked after the read.
			if _, err := f.b.Proxy(ctx, req); err != nil {
				t.Fatal(err)
			}
			fetches := f.events(t, "fetch")
			eng.during = func() { tc.change(f, grant, gw, tok) }
			if _, err := f.b.Proxy(ctx, req); !tc.want(err) {
				t.Fatalf("delivered after the change: %v", err)
			}
			if n := f.events(t, "fetch"); n != fetches {
				t.Fatalf("%d fetch events after the change", n-fetches)
			}
		})
	}
}

// TestPerUseApprovalIsCheckedAfterTheVaultRead: an approval used by another delivery while this
// one read the vault is not used twice.
func TestPerUseApprovalIsCheckedAfterTheVaultRead(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e := stripe
	e.Sensitivity = "spend" // per_use
	f.catalog(t, 1, e)
	f.grant(t, 1, GrantSpec{Catalog: e.Name, PrincipalKind: "account_default"})
	f.request(t, 1, f.run, e.Name)
	req := ProxyRequest{GatewayToken: f.gatewayFor(t, f.run, "c1"), Host: "host-a", Name: e.Name}
	var pending *PendingError
	if _, err := f.b.Proxy(ctx, req); !errors.As(err, &pending) {
		t.Fatalf("before approval: %v", err)
	}
	if err := f.admin.DecideApproval(ctx, 1, "zach", pending.ApprovalID, true); err != nil {
		t.Fatal(err)
	}
	req.ApprovalID = pending.ApprovalID
	eng := &pausingEngine{Engine: f.b.Static}
	f.b.Static = eng
	eng.during = func() {
		eng.during = nil
		if _, err := f.b.Proxy(ctx, req); err != nil {
			t.Errorf("the first delivery: %v", err)
		}
	}
	var denied *DeniedError
	if _, err := f.b.Proxy(ctx, req); !errors.As(err, &denied) {
		t.Fatalf("one approval delivered twice: %v", err)
	}
}

// TestRunPoliciesAreIndependent: one run's per_run decision is its own; revoking access for one
// run's workflow leaves another's grant alone.
func TestRunPoliciesAreIndependent(t *testing.T) {
	t.Parallel()
	f := setup(t)
	e := stripe
	e.Sensitivity = "high" // per_run
	f.catalog(t, 1, e)
	ga := f.grant(t, 1, GrantSpec{Catalog: e.Name, PrincipalKind: "workflow", Principal: f.wf})
	f.grant(t, 1, GrantSpec{Catalog: e.Name, PrincipalKind: "workflow", Principal: f.otherWF})
	da, db := f.request(t, 1, f.run, e.Name), f.request(t, 1, f.otherRun, e.Name)
	if err := f.admin.DecideApproval(ctx, 1, "zach", da[0].ApprovalID, true); err != nil {
		t.Fatal(err)
	}
	reqA := ProxyRequest{GatewayToken: f.gatewayFor(t, f.run, "c1"), Host: "host-a", Name: e.Name}
	reqB := ProxyRequest{GatewayToken: f.gatewayFor(t, f.otherRun, "c2"), Host: "host-a", Name: e.Name}
	if _, err := f.b.Proxy(ctx, reqA); err != nil {
		t.Fatalf("approved run: %v", err)
	}
	var pending *PendingError
	if _, err := f.b.Proxy(ctx, reqB); !errors.As(err, &pending) || pending.ApprovalID != db[0].ApprovalID {
		t.Fatalf("the other run, undecided: %v", err)
	}
	if err := f.admin.DecideApproval(ctx, 1, "zach", db[0].ApprovalID, false); err != nil {
		t.Fatal(err)
	}
	var denied *DeniedError
	if _, err := f.b.Proxy(ctx, reqB); !errors.As(err, &denied) {
		t.Fatalf("the other run, denied: %v", err)
	}
	if _, err := f.b.Proxy(ctx, reqA); err != nil {
		t.Fatalf("approved run after the other's denial: %v", err)
	}
	if err := f.admin.RevokeGrant(ctx, 1, "zach", ga); err != nil {
		t.Fatal(err)
	}
	if _, err := f.b.Proxy(ctx, reqA); !errors.As(err, &denied) {
		t.Fatalf("approved run after its grant's revocation: %v", err)
	}
}

// TestLeaseIsLiveWhenTheDeliveryIsDecided: with a clock that moves on every reading once the vault
// has answered (slow policy queries), a delivery is either refused or a lease that is still live by
// the broker's last reading of the clock; never one that ended while it was decided, at the
// grant's deadline exactly or past it.
func TestLeaseIsLiveWhenTheDeliveryIsDecided(t *testing.T) {
	t.Parallel()
	for offset := range 16 {
		f := setup(t)
		f.catalog(t, 1, stripe)
		g := f.grant(t, 1, GrantSpec{Catalog: stripe.Name, PrincipalKind: "account_default", ExpiresAt: expiring(f.clk.now().Add(30 * time.Second))})
		deadline := f.grantDeadline(t, g)
		f.request(t, 1, f.run, stripe.Name)
		req := ProxyRequest{GatewayToken: f.gatewayFor(t, f.run, "c1"), Host: "host-a", Name: stripe.Name}
		var (
			ticking bool
			last    time.Time
		)
		base := f.clk.now
		f.b.Now = func() time.Time {
			if !ticking {
				return base()
			}
			// Each reading is a millisecond after the last: the queries between are slow.
			f.clk.add(time.Millisecond)
			last = base()
			return last
		}
		eng := &pausingEngine{Engine: f.b.Static}
		f.b.Static = eng
		eng.during = func() {
			f.clk.set(deadline.Add(-time.Duration(offset) * time.Millisecond))
			ticking = true
		}
		l, err := f.b.Proxy(ctx, req)
		var denied *DeniedError
		switch {
		case err == nil && !last.Before(l.ExpiresAt):
			t.Fatalf("offset %dms: a lease ending %v delivered at %v", offset, l.ExpiresAt, last)
		case err != nil && !errors.As(err, &denied) && !errors.Is(err, ErrUnauthorized):
			t.Fatalf("offset %dms: %v", offset, err)
		}
	}
}
