package devbox_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

func TestUnidentifiedAcceptedOrderStopsAtRestart(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"empty":     "",
		"missing":   `{"transaction":{}}`,
		"blank":     `{"transaction":{"id":" "}}`,
		"malformed": `{"transaction":`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			now := testNow
			box := newFakeBox(t)
			robot := newFakeRobot(t, box, auctionListings(0.18, 0.19, 0.19, 0.19, 0.19)...)
			robot.orderErr = map[int]int{900001: 412, 900002: 412, 900003: 412}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			// Let Robot take the fourth order, but lose its ID as the process shuts down.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/transaction") && orders(robot) == 3 {
					reply := httptest.NewRecorder()
					robot.srv.Config.Handler.ServeHTTP(reply, r)
					if reply.Code != http.StatusCreated {
						t.Errorf("fourth order status = %d", reply.Code)
					}
					stop()
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(body))
					return
				}
				robot.srv.Config.Handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			p := newRobotProvider(t, robot, box)
			p.Robot.BaseURL = server.URL
			first, _ := newTestDetector(f, p, &fakePush{}, &now)
			_, err := first.Provision(ctx, f.accountID, "devbox-test", approved(t, p), devbox.ProvisionOpts{})
			if !errors.Is(err, devbox.ErrMaybeOrdered) || errors.Is(err, devbox.ErrHandover) {
				t.Errorf("Provision = %v, want an ambiguous order", err)
			}
			restarted := newRobotProvider(t, robot, box)
			restarted.OrderTimeout = time.Second
			next, _ := newTestDetector(f, restarted, &fakePush{}, &now)
			if err := next.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			next.WaitProvisions()
			var accepted int
			robot.with(func() { accepted = len(robot.txs) })
			if got := robot.orderIDs(); !slices.Equal(got, []string{"900001", "900002", "900003", "900004"}) || accepted != 1 {
				t.Errorf("orders across restart = %v, accepted %d, want four attempts and one acceptance", got, accepted)
			}
			f.checkRefusals("900001", "900002", "900003")
			var id string
			if err := f.d.Owner.QueryRow(t.Context(), `SELECT id::text FROM devbox_instances`).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if b := f.box(id); b.state != "failed" || b.step != devbox.StepOrder || b.orderID != "" ||
				b.leased || b.resumes != 0 || !strings.Contains(b.lastErr, devbox.ErrMaybeOrdered.Error()) {
				t.Errorf("want an unresolved order requiring a manual check, got %+v", b)
			}
			if _, accrued, _ := f.failedBox(); accrued == 0 {
				t.Error("cleared the estimated cost of a possibly placed order")
			}
		})
	}
}

type stopAfterLeaseCheck struct {
	*devbox.RobotProvider
	stop context.CancelFunc
}

func (p stopAfterLeaseCheck) Create(ctx context.Context, req devbox.CreateReq) (devbox.InstanceRef, error) {
	check := req.BeforeOrder
	req.BeforeOrder = func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}
		p.stop()
		<-ctx.Done()
		return nil
	}
	return p.RobotProvider.Create(ctx, req)
}

func TestShutdownAfterLeaseCheckResumesBeforeFirstPOST(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := testNow
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, auctionListings(0.18)...)
	p := newRobotProvider(t, robot, box)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	first, _ := newTestDetector(f, stopAfterLeaseCheck{p, stop}, &fakePush{}, &now)
	_, err := first.Provision(ctx, f.accountID, "devbox-test", approved(t, p), devbox.ProvisionOpts{})
	if !errors.Is(err, devbox.ErrHandover) || orders(robot) != 0 {
		t.Errorf("before restart: %v, orders %v, want handover without an order", err, robot.orderIDs())
	}
	var id string
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT id::text FROM devbox_instances`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	next, _ := newTestDetector(f, newRobotProvider(t, robot, box), &fakePush{}, &now)
	if err := next.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	next.WaitProvisions()
	if b := f.box(id); b.resumes != 1 || b.orderID == "" || b.step != devbox.StepConnect || orders(robot) != 1 {
		t.Errorf("after restart: %+v, orders %v, want one resumed order and install", b, robot.orderIDs())
	}
}

func TestOrderHandoverDoesNotResetReplacementLimit(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusPreconditionFailed, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			now := testNow
			box := newFakeBox(t)
			robot := newFakeRobot(t, box, auctionListings(0.18, 0.19, 0.19, 0.19, 0.19)...)
			robot.orderErr = map[int]int{900001: status, 900002: status, 900003: status, 900004: status}
			p := newRobotProvider(t, robot, box)
			spec := approved(t, p)
			first, _ := newTestDetector(f, p, &fakePush{}, &now)
			ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
			defer stop()
			// Shut down during the live market read after two definite non-placements.
			robot.with(func() {
				robot.listMarket = func(r *http.Request) bool {
					if orders(robot) == 2 {
						stop()
						<-r.Context().Done()
					}
					return true
				}
			})
			_, err := first.Provision(ctx, f.accountID, "devbox-test", spec, devbox.ProvisionOpts{})
			if err == nil || orders(robot) != 2 {
				t.Fatalf("expected interruption after two orders, got %v, %v", robot.orderIDs(), err)
			}
			robot.with(func() { robot.listMarket = nil })
			next, _ := newTestDetector(f, newRobotProvider(t, robot, box), &fakePush{}, &now)
			if err := next.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			next.WaitProvisions()
			if got := robot.orderIDs(); !slices.Equal(got, []string{"900001", "900002"}) {
				t.Errorf("orders across restart = %v, want no further attempts", got)
			}
			if state, accrued, last := f.failedBox(); state != "failed" || accrued != 0 || last == "" {
				t.Errorf("state %s, accrued %v, error %q", state, accrued, last)
			}
			if status == http.StatusPreconditionFailed {
				f.checkRefusals("900001", "900002")
			}
		})
	}
}

func TestReconcileKeepsReplacementCost(t *testing.T) {
	t.Parallel()
	f := setup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	now := testNow
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	rec, _ := newTestDetector(f, fake, &fakePush{}, &now)
	replacement := fake.DefaultSpec
	replacement.ProductID = "900002"
	replacement.HourlyUSD, replacement.MonthlyUSD = 0.19, 120
	requests := make(chan devbox.CreateReq, 1)
	failDelivery := make(chan struct{})
	fake.SetCreateHook(func(_ context.Context, req devbox.CreateReq) error {
		requests <- req
		select {
		case <-failDelivery:
			return errors.New("delivery failed")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	inst, err := rec.StartProvision(ctx, f.accountID, "devbox-test", fake.DefaultSpec, devbox.ProvisionOpts{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		rec.WaitProvisions()
	}()
	holder, err := f.d.Owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background())
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, devbox.BoxLockKey(inst.ID)); err != nil {
		t.Fatal(err)
	}
	// Reconcile reads the quote, then waits on our box lock. Place the replacement
	// before releasing the lock so the tick tries to write its stale estimate.
	done := make(chan error, 1)
	go func() { done <- rec.Reconcile(ctx) }()
	eventually(t, "reconciliation to wait on the box lock", func() bool {
		var waiting bool
		if err := f.d.Owner.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid)))`, holder.Conn().PgConn().PID()).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting
	})
	select {
	case req := <-requests:
		if err := req.OnOrderPlaced(ctx, "order-test", replacement); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	close(failDelivery)
	rec.WaitProvisions()
	if err := rec.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	var hourly, monthly float64
	if err := f.d.Owner.QueryRow(ctx, `SELECT hourly_usd, monthly_usd FROM devbox_instances WHERE id = $1`, inst.ID).Scan(&hourly, &monthly); err != nil {
		t.Fatal(err)
	}
	state, accrued, last := f.failedBox()
	if state != "failed" || last != "delivery failed" || hourly != replacement.HourlyUSD ||
		monthly != replacement.MonthlyUSD || accrued != replacement.HourlyUSD {
		t.Errorf("state %s, error %q, hourly %v, monthly %v, accrued %v", state, last, hourly, monthly, accrued)
	}
}

func TestReplacementRefreshesConcurrentRefusals(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := testNow
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, auctionListings(0.18, 0.19, 0.19, 0.19, 0.19)...)
	robot.orderErr = map[int]int{900001: 412, 900003: 409}
	p := newRobotProvider(t, robot, box)
	// Another provision records a refusal and then a sold listing during our first two POSTs.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/transaction") {
			skip := map[string]string{"900001": "900002", "900003": "900004"}[r.PostFormValue("product_id")]
			if skip != "" {
				code := "PRECONDITION_FAILED"
				if skip == "900004" {
					code = "SOLD_OUT"
				}
				if _, err := f.d.Owner.Exec(r.Context(), `INSERT INTO devbox_listing_refusals
					(account_id, provider, product_id, code, refused_at, retry_after)
					VALUES ($1, $2, $3, $4, $5, $6)`,
					f.accountID, p.Name(), skip, code, now, now.Add(24*time.Hour)); err != nil {
					t.Error(err)
				}
			}
		}
		robot.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	p.Robot.BaseURL = server.URL
	rec, _ := newTestDetector(f, p, &fakePush{}, &now)
	if _, err := rec.Provision(t.Context(), f.accountID, "devbox-test", approved(t, p), devbox.ProvisionOpts{}); err != nil {
		t.Fatal(err)
	}
	if got := robot.orderIDs(); !slices.Equal(got, []string{"900001", "900003", "900005"}) {
		t.Errorf("orders = %v, want only untried listings outside cooldown", got)
	}
	f.checkRefusals("900002", "900001")
}
