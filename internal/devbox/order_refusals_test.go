package devbox_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/devbox"
)

// failedBox is the account's one box: its state, cost and error.
func (f *fixture) failedBox() (state string, accrued float64, lastError string) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT state, accrued_usd, last_error FROM devbox_instances
		WHERE account_id = $1 ORDER BY created_at DESC, id LIMIT 1`, f.accountID).Scan(&state, &accrued, &lastError); err != nil {
		f.t.Fatal(err)
	}
	return state, accrued, lastError
}

func refusal(product string) error {
	return &devbox.OrderRefusedError{ProductID: product, Code: "PRECONDITION_FAILED", Message: "a requirement is not met"}
}

// A box that fails before anything was ordered costs nothing, whatever failed it, and takes nothing
// from the month's budget. One that failed with an order placed, or that may have placed one, keeps
// its cost.
func TestAFailureBeforeAnOrderCostsNothing(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		hook func(ctx context.Context, req devbox.CreateReq) error
		want float64
	}{
		"refused with 412": {func(context.Context, devbox.CreateReq) error { return refusal("900001") }, 0},
		"network error": {func(context.Context, devbox.CreateReq) error {
			return &net.OpError{Op: "dial", Err: errors.New("connection refused")}
		}, 0},
		"sold":          {func(context.Context, devbox.CreateReq) error { return devbox.ErrSoldOut }, 0},
		"anything else": {func(context.Context, devbox.CreateReq) error { return errors.New("no image is active") }, 0},
		"after its order was placed": {func(ctx context.Context, req devbox.CreateReq) error {
			if err := req.OnOrderPlaced(ctx, "B20261129-1"); err != nil {
				return err
			}
			return errors.New("not delivered")
		}, 0.18},
		"after its server was delivered": {func(ctx context.Context, req devbox.CreateReq) error {
			if err := req.OnOrdered(ctx, devbox.InstanceRef{ProviderInstanceID: "2300101", IP: "192.0.2.9"}); err != nil {
				return err
			}
			return errors.New("the install failed")
		}, 0.18},
		"its order's answer was lost": {func(context.Context, devbox.CreateReq) error {
			return fmt.Errorf("%w: connection reset", devbox.ErrMaybeOrdered)
		}, 0.18},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			now := t0
			fake := devbox.NewFakeProvider("hetzner_auction")
			fake.SetCreateHook(tc.hook)
			rec, _ := newTestDetector(f, fake, &fakePush{}, &now)
			ctx := context.Background()
			if _, err := rec.Provision(ctx, f.accountID, "devbox-example-1", fake.DefaultSpec, devbox.ProvisionOpts{}); err == nil {
				t.Fatal("Provision succeeded")
			}
			if state, accrued, _ := f.failedBox(); state != "failed" || accrued != tc.want {
				t.Errorf("box: %s, $%v; want failed, $%v", state, accrued, tc.want)
			}
			if err := rec.Reconcile(ctx); err != nil { // a later pass accrues nothing either
				t.Fatal(err)
			}
			if spent, err := rec.MonthlySpend(ctx, f.accountID, now); err != nil || spent != tc.want {
				t.Errorf("the month's spend = $%v, %v; want $%v", spent, err, tc.want)
			}
			rec.MonthlyBudgetUSD = 0.10
			if err := rec.CheckBudget(ctx, f.accountID, now); (err != nil) != (tc.want > 0) {
				t.Errorf("a $0.10 budget after it: %v", err)
			}
		})
	}
}

// A box that never ordered anything before its provisioning timeout costs nothing either.
func TestATimeoutBeforeAnOrderCostsNothing(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, state, created_at, hard_expires_at, accrued_usd)
		VALUES ($1, 'devbox-example-1', 'hetzner_auction', 0.18, 'provisioning', $2, $3, 0.18)`, f.accountID, t0, t0.Add(8*time.Hour))
	now = t0.Add(devbox.AuctionProvisionTimeout + time.Minute)
	for range 2 {
		if err := rec.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if state, accrued, _ := f.failedBox(); state != "deleted" || accrued != 0 {
		t.Errorf("box: %s, $%v; want deleted, $0", state, accrued)
	}
}

// A box whose server died while its order was being sent, and which no server looked at again until its
// timeout, may have been ordered: it keeps its cost and says where to look, also once it is closed.
func TestATimeoutWhileOrderingKeepsItsCost(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	rec, _ := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	ctx := context.Background()
	f.exec(`INSERT INTO devbox_instances (account_id, host_name, provider, hourly_usd, state, step, created_at, hard_expires_at, accrued_usd, create_lease_until)
		VALUES ($1, 'devbox-example-1', 'hetzner_auction', 0.18, 'provisioning', 'order', $2, $3, 0.18, now() - interval '1 hour')`, f.accountID, t0, t0.Add(8*time.Hour))
	now = t0.Add(devbox.AuctionProvisionTimeout + 5*time.Minute)
	for range 2 {
		if err := rec.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	state, accrued, lastError := f.failedBox()
	if state != "deleted" || accrued != 0.18 {
		t.Errorf("box: %s, $%v; want deleted, its $0.18 kept", state, accrued)
	}
	if !strings.Contains(lastError, "still at step order") || !strings.Contains(lastError, "check Hetzner Robot (https://robot.hetzner.com)") {
		t.Errorf("last_error = %q, want where it stopped and where to look", lastError)
	}
	if spent, err := rec.MonthlySpend(ctx, f.accountID, now); err != nil || spent != 0.18 {
		t.Errorf("the month's spend = $%v, %v; want $0.18", spent, err)
	}
}

// A listing refused with 412 is not quoted again for a day, the box says to look in Robot, and the
// refusal is in SQL.
func TestARefusedListingIsNotOfferedAgain(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	fake.DefaultSpec.ProductID = "900001"
	fake.CreateErr = refusal("900001")
	_, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()
	f.queueForBox(now.Add(-15 * time.Minute))
	props, err := det.Detect(ctx)
	if err != nil || len(props) != 1 {
		t.Fatalf("Detect = %d proposals, %v", len(props), err)
	}
	if _, err := det.ApproveProposal(ctx, f.accountID, props[0].ID, "zach", devbox.ApprovalOpts{}); err != nil {
		t.Fatal(err)
	}
	det.Wait()
	if _, accrued, lastError := f.failedBox(); accrued != 0 || !strings.Contains(lastError, "https://robot.hetzner.com") ||
		!strings.Contains(lastError, "a requirement is not met") || !strings.Contains(lastError, "900001") {
		t.Errorf("failed box: $%v, %q; want $0 and where to look", accrued, lastError)
	}
	if err := db.CheckContract(ctx, f.d.Owner, f.d.Readonly); err != nil {
		t.Error(err)
	}
	var product, code string
	var until time.Time
	var paused *time.Time
	if err := f.d.Owner.QueryRow(ctx, `SELECT product_id, code, retry_after, orders_paused_until FROM devbox_listing_refusals
		WHERE account_id = $1 AND provider = 'hetzner_auction' AND refused_at = $2`, f.accountID, now).Scan(&product, &code, &until, &paused); err != nil ||
		product != "900001" || code != "PRECONDITION_FAILED" || !until.Equal(now.Add(24*time.Hour)) || paused != nil {
		t.Errorf("refusal row = %s %s until %v, paused %v, %v", product, code, until, paused, err)
	}

	for range 3 { // the only listing is refused: nothing to propose, minute after minute
		now = now.Add(time.Minute)
		if props, err := det.Detect(ctx); len(props) != 0 || err != nil && !errors.Is(err, devbox.ErrNoListing) {
			t.Fatalf("Detect after the refusal = %d proposals, %v", len(props), err)
		}
	}
	if got := fake.QuoteReqs(); !slices.Equal(got[len(got)-1].Skip, []string{"900001"}) {
		t.Errorf("quote skips %v, want the refused listing", got[len(got)-1].Skip)
	}
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); !errors.Is(err, devbox.ErrNoListing) {
		t.Errorf("a proposal by hand of the refused listing: %v, want ErrNoListing", err)
	}

	fake.DefaultSpec.ProductID = "900002" // another listing is fine
	if props, err = det.Detect(ctx); err != nil || len(props) != 1 {
		t.Fatalf("Detect with another listing = %d proposals, %v", len(props), err)
	}
	if err := det.DenyProposal(ctx, f.accountID, props[0].ID, "zach"); err != nil {
		t.Fatal(err)
	}
	fake.DefaultSpec.ProductID = "900001"
	now = t0.Add(24*time.Hour + time.Minute)
	if _, err := det.Propose(ctx, f.accountID, "zach", "a test"); err != nil {
		t.Errorf("the listing a day later: %v", err)
	}
}

// A second 412 in a row, on another listing, is about the account: the detector stops proposing for
// an hour, then two, and says once per pause where to look. A person may still try, and an order
// that goes through ends the count.
func TestRepeatedRefusalsPauseTheDetector(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	push := &fakePush{}
	rec, det := newTestDetector(f, fake, push, &now)
	ctx := context.Background()
	f.queueForBox(now.Add(-15 * time.Minute))
	refuse := func(product string) {
		t.Helper()
		fake.CreateErr = refusal(product)
		spec := fake.DefaultSpec
		spec.ProductID = product
		if _, err := rec.Provision(ctx, f.accountID, "devbox-"+product, spec, devbox.ProvisionOpts{}); err == nil {
			t.Fatal("Provision succeeded")
		}
	}
	guidance := func() (n int) {
		for _, p := range push.records() {
			if p.Msg.Title == "Hetzner refuses devbox orders" && strings.Contains(p.Msg.Body, "https://robot.hetzner.com") {
				n++
			}
		}
		return n
	}
	proposes := func(want bool, when string) {
		t.Helper()
		props, err := det.Detect(ctx)
		if err != nil || (len(props) == 1) != want {
			t.Fatalf("%s: Detect = %d proposals, %v; want one = %v", when, len(props), err, want)
		}
		for _, p := range props {
			f.exec(`UPDATE devbox_proposals SET status = 'superseded' WHERE id = $1`, p.ID)
		}
	}

	refuse("900001")
	proposes(true, "after one refusal")
	if guidance() != 0 {
		t.Error("one refused listing already says the account is refused")
	}
	refuse("900002")
	if guidance() != 1 {
		t.Errorf("%d pushes after the second refusal, want 1", guidance())
	}
	for range 3 {
		now = now.Add(15 * time.Minute)
		proposes(false, "during the pause")
	}
	if p, err := det.Propose(ctx, f.accountID, "zach", "a test"); err != nil {
		t.Errorf("a person's proposal during the pause: %v", err)
	} else {
		f.exec(`UPDATE devbox_proposals SET status = 'superseded' WHERE id = $1`, p.ID)
	}
	now = now.Add(16 * time.Minute)
	proposes(true, "an hour later")
	refuse("900003")
	now = now.Add(119 * time.Minute)
	proposes(false, "in the second, longer pause")
	now = now.Add(2 * time.Minute)
	proposes(true, "after two hours")
	if guidance() != 2 {
		t.Errorf("%d pushes, want one per pause", guidance())
	}

	fake.CreateErr = nil
	if _, err := rec.Provision(ctx, f.accountID, "devbox-works", fake.DefaultSpec, devbox.ProvisionOpts{}); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE devbox_instances SET state = 'deleted'`)
	now = now.Add(time.Minute)
	refuse("900004")
	proposes(true, "after one refusal since an order that worked")
}

// Approving checks that the listing is still for sale. A sold one orders nothing, records no box and
// closes its proposal, so another can be made; an auction that does not answer leaves it pending.
func TestApprovalChecksTheListingIsForSale(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	_, det := newTestDetector(f, fake, &fakePush{}, &now)
	ctx := context.Background()
	p, err := det.Propose(ctx, f.accountID, "zach", "a test")
	if err != nil {
		t.Fatal(err)
	}
	status := func(id string) (s string) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, `SELECT status FROM devbox_proposals WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	boxes := func() (n int) {
		t.Helper()
		if err := f.d.Owner.QueryRow(ctx, `SELECT count(*) FROM devbox_instances`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	fake.CheckErr = errors.New("robot is down")
	if _, err := det.ApproveProposal(ctx, f.accountID, p.ID, "zach", devbox.ApprovalOpts{}); !errors.Is(err, devbox.ErrAuctionUnreachable) {
		t.Errorf("approving with the auction down: %v, want ErrAuctionUnreachable", err)
	}
	if s := status(p.ID); s != "pending" || boxes() != 0 {
		t.Errorf("then: proposal %s, %d boxes; want it still pending", s, boxes())
	}
	fake.CheckErr = devbox.ErrSoldOut
	if _, err := det.ApproveProposal(ctx, f.accountID, p.ID, "zach", devbox.ApprovalOpts{}); !errors.Is(err, devbox.ErrSoldOut) {
		t.Errorf("approving a sold listing: %v, want ErrSoldOut", err)
	}
	if s := status(p.ID); s != "superseded" || boxes() != 0 || len(fake.CreateReqs()) != 0 {
		t.Errorf("then: proposal %s, %d boxes, %d orders; want none", s, boxes(), len(fake.CreateReqs()))
	}
	fake.CheckErr = nil
	if p, err = det.Propose(ctx, f.accountID, "zach", "a test"); err != nil {
		t.Fatalf("proposing again: %v", err)
	}
	if _, err := det.ApproveProposal(ctx, f.accountID, p.ID, "zach", devbox.ApprovalOpts{}); err != nil {
		t.Fatalf("approving a listing for sale: %v", err)
	}
	det.Wait()
	if len(fake.CreateReqs()) != 1 {
		t.Errorf("%d orders, want 1", len(fake.CreateReqs()))
	}
}

// CheckListing reads the market and never orders: fine while the listing or an equivalent the race
// guard allows is for sale, ErrSoldOut otherwise.
func TestRobotCheckListing(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, nvme(900001, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000),
		nvme(900002, "Intel Core i7-8700", 64, 0.19, "FSN1-DC14", 13000))
	p := newRobotProvider(t, robot, box)
	req := devbox.CreateReq{HostName: "example-devbox-1", Spec: approved(t, p), HardExpiresAt: testNow.Add(8 * time.Hour)}
	check := func(want error, when string) {
		t.Helper()
		if err := p.CheckListing(context.Background(), req); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", when, err, want)
		}
	}
	check(nil, "for sale")
	robot.with(func() { delete(robot.products, 900001) })
	check(nil, "sold, with an equivalent")
	req.Skip = []string{"900002"}
	check(devbox.ErrSoldOut, "sold, and the equivalent was refused")
	req.Skip = nil
	robot.with(func() { delete(robot.products, 900002) })
	check(devbox.ErrSoldOut, "both sold")
	robot.with(func() { robot.productGetErr = 500 })
	if err := p.CheckListing(context.Background(), req); err == nil || errors.Is(err, devbox.ErrSoldOut) {
		t.Errorf("robot down: %v, want its error", err)
	}
	for _, r := range robot.requests() {
		if r.Method != http.MethodGet {
			t.Errorf("%s %s: a check changes nothing", r.Method, r.Path)
		}
	}
}

// Robot's 412 is an OrderRefusedError and stops the Create there: no other listing is tried, since
// the account may be what is refused. Refused listings are neither quoted nor ordered.
func TestRobotOrderRefusedWith412(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, nvme(900001, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000),
		nvme(900002, "Intel Core i7-8700", 64, 0.19, "FSN1-DC14", 13000))
	robot.orderErr = map[int]int{900001: http.StatusPreconditionFailed}
	p := newRobotProvider(t, robot, box)
	req := devbox.CreateReq{HostName: "example-devbox-1", Spec: approved(t, p), HardExpiresAt: testNow.Add(8 * time.Hour)}
	_, err := p.Create(context.Background(), req)
	var refused *devbox.OrderRefusedError
	if !errors.As(err, &refused) || refused.ProductID != "900001" || refused.Code != "PRECONDITION_FAILED" || errors.Is(err, devbox.ErrMaybeOrdered) {
		t.Fatalf("Create = %v, want an OrderRefusedError", err)
	}
	orders := func() (ids []string) {
		for _, r := range robot.requests() {
			if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/transaction") {
				ids = append(ids, r.Form.Get("product_id"))
			}
		}
		return ids
	}
	if got := orders(); !slices.Equal(got, []string{"900001"}) || robot.keyCount() != 0 {
		t.Errorf("orders = %v, %d keys left", got, robot.keyCount())
	}
	if s, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, Skip: []string{"900001"}}); err != nil || s.ProductID != "900002" {
		t.Errorf("quote skipping the refused listing = %+v, %v", s, err)
	}
	req.Skip = []string{"900001"} // refused since it was proposed: the equivalent is bought
	if _, err := p.Create(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := orders(); !slices.Equal(got, []string{"900001", "900002"}) {
		t.Errorf("orders = %v, want the refused listing once", got)
	}
}

// An order sent whose answer never came may have been taken; one that never left was not.
func TestRobotOrderWithoutAnAnswerMayHaveBeenPlaced(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, nvme(900001, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000))
	p := newRobotProvider(t, robot, box)
	req := devbox.CreateReq{HostName: "example-devbox-1", Spec: approved(t, p), HardExpiresAt: testNow.Add(8 * time.Hour)}
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/transaction") {
			panic(http.ErrAbortHandler) // the connection drops after the order was read
		}
		robot.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer cut.Close()
	p.Robot.BaseURL = cut.URL
	if _, err := p.Create(context.Background(), req); !errors.Is(err, devbox.ErrMaybeOrdered) {
		t.Errorf("no answer to the order: %v, want ErrMaybeOrdered", err)
	}
	down := httptest.NewServer(nil)
	down.Close()
	p.Robot.BaseURL = down.URL
	if _, err := p.Create(context.Background(), req); err == nil || errors.Is(err, devbox.ErrMaybeOrdered) {
		t.Errorf("Robot unreachable: %v, want a plain failure", err)
	}
}
