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
			if err := req.OnOrderPlaced(ctx, "B20261129-1", req.Spec); err != nil {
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

func (f *fakeRobot) orderIDs() (ids []string) {
	for _, r := range f.requests() {
		if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/transaction") {
			ids = append(ids, r.Form.Get("product_id"))
		}
	}
	return ids
}

func (f *fixture) checkRefusals(want ...string) {
	f.t.Helper()
	var got []string
	if err := f.d.Owner.QueryRow(context.Background(), `SELECT array_agg(product_id ORDER BY id)
		FROM devbox_listing_refusals WHERE account_id = $1 AND provider = 'hetzner_auction'
		AND code = 'PRECONDITION_FAILED' AND retry_after = refused_at + interval '24 hours'`, f.accountID).Scan(&got); err != nil {
		f.t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		f.t.Errorf("refusals = %v, want %v", got, want)
	}
}

func auctionListings(prices ...float64) (list []product) {
	for i, price := range prices {
		list = append(list, nvme(900001+i, "Intel Core i7-8700", 64, price, "FSN1-DC14", 13000))
	}
	return list
}

func TestRobotOrderRefusedWith412(t *testing.T) {
	t.Parallel()
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d refused", n), func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			ctx := context.Background()
			now := testNow
			box := newFakeBox(t)
			robot := newFakeRobot(t, box, auctionListings(0.18, 0.19, 0.19, 0.19)...)
			robot.orderErr = map[int]int{900001: 412}
			if n == 2 {
				robot.orderErr[900002] = 412
			}
			p := newRobotProvider(t, robot, box)
			push := &fakePush{}
			_, det := newTestDetector(f, p, push, &now)
			prop, err := det.Propose(ctx, f.accountID, "owner", "a test")
			if err != nil {
				t.Fatal(err)
			}
			inst, err := det.ApproveProposal(ctx, f.accountID, prop.ID, "owner", devbox.ApprovalOpts{})
			if err != nil {
				t.Fatal(err)
			}
			det.Wait()
			ids := []string{"900001", "900002", "900003", "900004"}
			if got := robot.orderIDs(); !slices.Equal(got, ids[:n+1]) {
				t.Errorf("orders = %v, want %v", got, ids[:n+1])
			}
			f.checkRefusals(ids[:n]...)
			if b := f.box(inst.ID); b.state != "bootstrapping" || b.step != devbox.StepConnect ||
				b.orderID == "" || b.serverID == "" || box.unlocks != 1 || robot.keyCount() != 0 {
				t.Fatalf("expected the replacement installed and unlocked, got %+v", b)
			}
			var spec devbox.Spec
			var hourly, monthly, accrued float64
			if err := f.d.Owner.QueryRow(ctx, `SELECT i.spec_json, i.hourly_usd, i.monthly_usd, i.accrued_usd
				FROM devbox_instances i JOIN devbox_proposals p ON p.id = i.proposal_id AND p.devbox_id = i.id
				WHERE i.id = $1 AND p.id = $2 AND p.status = 'approved' AND p.spec_json->>'productId' = '900001'`,
				inst.ID, prop.ID).Scan(&spec, &hourly, &monthly, &accrued); err != nil {
				t.Fatal(err)
			}
			if spec.ProductID != ids[n] || spec.Limits == nil || spec.HourlyUSD != hourly || spec.MonthlyUSD != monthly ||
				hourly != usd(0.19) || monthly != usd(0.19*730) || accrued != hourly {
				t.Errorf("ordered spec = %+v, hourly %v, monthly %v, accrued %v", spec, hourly, monthly, accrued)
			}
			// A successful order ends any pause, but its refused listings stay on cooldown.
			for _, sent := range push.records() {
				if sent.Msg.Title == "Hetzner refuses devbox orders" {
					t.Error("warned about a pause despite a successful replacement")
				}
			}
			f.exec(`UPDATE devbox_instances SET state = 'deleted'`)
			now = now.Add(time.Minute)
			f.queueForBox(now.Add(-15 * time.Minute))
			if props, err := det.Detect(ctx); err != nil || len(props) != 1 || props[0].Spec.ProductID != ids[n+1] {
				t.Errorf("next proposals = %v, %v, want listing %s", props, err, ids[n+1])
			}
		})
	}
}

func TestRobotSoldOutCooldownAndAccountPauses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		statuses []int
		sold     []string
		refused  []string
		paused   bool
	}{
		{"replacement succeeds", []int{409, 404}, []string{"900001", "900002"}, nil, false},
		{"all sold", []int{404, 409, 404, 409}, []string{"900001", "900002", "900003", "900004"}, nil, false},
		{"one refusal", []int{409, 412, 404, 409}, []string{"900001", "900003", "900004"}, []string{"900002"}, false},
		{"two refusals", []int{412, 409, 412, 404}, []string{"900002", "900004"}, []string{"900001", "900003"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			ctx := t.Context()
			now := testNow
			box := newFakeBox(t)
			// The market still advertises every sold listing.
			robot := newFakeRobot(t, box, auctionListings(0.18, 0.19, 0.19, 0.19, 0.19)...)
			robot.orderErr = make(map[int]int)
			for i, status := range tc.statuses {
				robot.orderErr[900001+i] = status
			}
			p := newRobotProvider(t, robot, box)
			push := &fakePush{}
			rec, det := newTestDetector(f, p, push, &now)
			_, err := rec.Provision(ctx, f.accountID, "devbox-test", approved(t, p), devbox.ProvisionOpts{})
			next := "900005"
			if len(tc.statuses) < 4 {
				if err != nil || orders(robot) != 3 {
					t.Fatalf("replacement: %v, orders %v", err, robot.orderIDs())
				}
				f.exec(`UPDATE devbox_instances SET state = 'deleted'`)
				next = "900004"
			} else {
				var refused *devbox.OrderRefusedError
				if orders(robot) != 4 || (len(tc.refused) == 0 && !errors.Is(err, devbox.ErrSoldOut)) ||
					(len(tc.refused) > 0 && !errors.As(err, &refused)) {
					t.Fatalf("exhausted replacements: %v, orders %v", err, robot.orderIDs())
				}
				if _, accrued, _ := f.failedBox(); accrued != 0 {
					t.Errorf("accrued %v after confirmed failures", accrued)
				}
			}
			f.checkRefusals(tc.refused...)
			var sold []string
			var pauses int
			if err := f.d.Owner.QueryRow(ctx, `SELECT array_agg(product_id ORDER BY id) FILTER
				(WHERE code = 'SOLD_OUT' AND message <> '' AND orders_paused_until IS NULL
				AND retry_after = refused_at + interval '24 hours'), count(orders_paused_until)
				FROM devbox_listing_refusals WHERE account_id = $1 AND provider = $2`, f.accountID, p.Name()).Scan(&sold, &pauses); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(sold, tc.sold) {
				t.Errorf("sold = %v, want %v", sold, tc.sold)
			}
			notices := 0
			for _, sent := range push.records() {
				if sent.Msg.Title == "Hetzner refuses devbox orders" {
					notices++
				}
			}
			want := 0
			if tc.paused {
				want = 1
			}
			if pauses != want || notices != want {
				t.Errorf("pauses = %d, notices = %d, want %d each", pauses, notices, want)
			}
			// Even a stray pause timestamp on a sold listing cannot block the detector.
			f.exec(`UPDATE devbox_listing_refusals SET orders_paused_until = refused_at + interval '1 day' WHERE code = 'SOLD_OUT'`)
			now = now.Add(time.Minute)
			f.queueForBox(now.Add(-15 * time.Minute))
			props, err := det.Detect(ctx)
			if err != nil || (tc.paused && len(props) != 0) || (!tc.paused && (len(props) != 1 || props[0].Spec.ProductID != next)) {
				t.Errorf("Detect = %v, %v, want paused = %t, next listing %s", props, err, tc.paused, next)
			}
		})
	}
}

func TestRobotOrderFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		statuses []int
		refused  []string
		maybe    bool
	}{
		{"all refused", []int{412, 412, 412, 412}, []string{"900001", "900002", "900003", "900004"}, false},
		{"mixed", []int{409, 412, 412, 404}, []string{"900002", "900003"}, false},
		{"refused then ambiguous", []int{412, 503}, []string{"900001"}, true},
		{"ambiguous", []int{500}, nil, true},
		{"refused then throttled", []int{412, 429}, []string{"900001"}, false},
		{"unauthorized", []int{401}, nil, false},
		{"forbidden", []int{403}, nil, false},
		{"other bad request", []int{400}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			ctx := context.Background()
			now := testNow
			box := newFakeBox(t)
			// A fifth eligible listing would succeed if the shared replacement cap were exceeded.
			robot := newFakeRobot(t, box, auctionListings(0.18, 0.19, 0.19, 0.19, 0.19)...)
			robot.orderErr = make(map[int]int)
			for i, status := range tc.statuses {
				robot.orderErr[900001+i] = status
			}
			p := newRobotProvider(t, robot, box)
			rec, _ := newTestDetector(f, p, &fakePush{}, &now)
			_, err := rec.Provision(ctx, f.accountID, "devbox-test", approved(t, p), devbox.ProvisionOpts{})
			if err == nil || errors.Is(err, devbox.ErrMaybeOrdered) != tc.maybe {
				t.Fatalf("Provision = %v, want failure, maybe ordered = %v", err, tc.maybe)
			}
			want := []string{"900001", "900002", "900003", "900004"}[:len(tc.statuses)]
			if got := robot.orderIDs(); !slices.Equal(got, want) || robot.keyCount() != 0 {
				t.Errorf("orders = %v, want %v, keys left = %d", got, want, robot.keyCount())
			}
			f.checkRefusals(tc.refused...)
			var orderID string
			if err := f.d.Owner.QueryRow(ctx, `SELECT provider_order_id FROM devbox_instances`).Scan(&orderID); err != nil {
				t.Fatal(err)
			}
			state, accrued, last := f.failedBox()
			if state != "failed" || orderID != "" || last != err.Error() || last == "" {
				t.Errorf("state %s, order %q, last_error %q, err %v", state, orderID, last, err)
			}
			if len(tc.statuses) == 4 && !strings.Contains(last, "PRECONDITION_FAILED") {
				t.Errorf("missing refusal reason in %q", last)
			}
			if len(tc.statuses) < 4 {
				var re *devbox.RobotError
				if !errors.As(err, &re) || re.Status != tc.statuses[len(tc.statuses)-1] {
					t.Errorf("lost the final order error: %v", err)
				}
			}
			if tc.maybe && accrued != usd(0.18) || !tc.maybe && accrued != 0 {
				t.Errorf("accrued_usd = %v, maybe ordered = %v", accrued, tc.maybe)
			}
		})
	}
}

func TestRobotReplacementsWhenApprovedListingOnCooldown(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, auctionListings(0.18, 0.19, 0.19, 0.19, 0.19)...)
	robot.orderErr = map[int]int{900002: 412, 900003: 409, 900004: 412}
	p := newRobotProvider(t, robot, box)
	req := devbox.CreateReq{HostName: "devbox-test", Spec: approved(t, p), Skip: []string{"900001"}}
	_, err := p.Create(context.Background(), req)
	if got := robot.orderIDs(); err == nil || !slices.Equal(got, []string{"900002", "900003", "900004"}) {
		t.Errorf("orders = %v, err = %v, want only three replacements", got, err)
	}
}

// Even if shutdown coincides with a lost answer, handing the order to the next process
// to start again from scratch could buy two servers.
func TestAmbiguousOrderDuringShutdownFailsClosed(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := testNow
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := devbox.NewFakeProvider(devbox.ProviderHetznerAuction)
	fake.SetCreateHook(func(ctx context.Context, req devbox.CreateReq) error {
		req.OnStep(ctx, devbox.StepOrder, "ordering")
		cancel()
		<-ctx.Done()
		return fmt.Errorf("%w: %w", devbox.ErrMaybeOrdered, ctx.Err())
	})
	rec, _ := newTestDetector(f, fake, &fakePush{}, &now)
	_, err := rec.Provision(ctx, f.accountID, "devbox-test", fake.DefaultSpec, devbox.ProvisionOpts{})
	if state, accrued, _ := f.failedBox(); !errors.Is(err, devbox.ErrMaybeOrdered) || state != "failed" || accrued == 0 {
		t.Errorf("state %s, accrued_usd %v, err %v", state, accrued, err)
	}
}

func TestRobotRefusalKeepsApprovalLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		price, cap float64
	}{
		{"over ten percent", 0.21, 2.50},
		{"over spend cap", 0.19, 1.90},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := setup(t)
			now := testNow
			box := newFakeBox(t)
			robot := newFakeRobot(t, box, auctionListings(0.18, tc.price)...)
			robot.orderErr = map[int]int{900001: 412}
			p := newRobotProvider(t, robot, box)
			rec, _ := newTestDetector(f, p, &fakePush{}, &now)
			_, err := rec.Provision(context.Background(), f.accountID, "devbox-test", approved(t, p), devbox.ProvisionOpts{SpendCapUSD: tc.cap})
			var refused *devbox.OrderRefusedError
			if !errors.As(err, &refused) || refused.ProductID != "900001" || orders(robot) != 1 {
				t.Fatalf("Provision = %v, orders = %v", err, robot.orderIDs())
			}
			f.checkRefusals("900001")
			if state, accrued, last := f.failedBox(); state != "failed" || accrued != 0 || !strings.Contains(last, "PRECONDITION_FAILED") {
				t.Errorf("state %s, accrued_usd %v, last_error %q", state, accrued, last)
			}
		})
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
