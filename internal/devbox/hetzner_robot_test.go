package devbox_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	deploydevbox "github.com/zachlatta/intelligence/deploy/devbox"
	"github.com/zachlatta/intelligence/internal/devbox"
)

const imageSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

var testNow = time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)

func newRobotProvider(t *testing.T, robot *fakeRobot, box *fakeBox) *devbox.RobotProvider {
	return &devbox.RobotProvider{
		Robot: robot.client(),
		Image: devbox.RobotImage{
			Store: devbox.ObjectStore{Endpoint: "https://fsn1.your-objectstorage.com", Bucket: "devboxes-test",
				AccessKeyID: "testkeyid", SecretAccessKey: "test-secret-not-real"},
			Key:    "devbox/devbox-ubuntu-26.04-20261128-abcdef123456.tar.zst",
			SHA256: imageSHA,
		},
		SSH:          box,
		EURUSD:       1.10,
		MaxHourlyUSD: 0.40,
		MinRAMGiB:    32,
		PollEvery:    time.Millisecond,
		Now:          func() time.Time { return testNow },
		Logf:         func(string, ...any) {},
	}
}

// Prices are net EUR/h; the provider charges the gross (19% VAT) price at 1.10 USD/EUR.
func usd(netEUR float64) float64 { return math.Round(netEUR*1.19*1.10*10000) / 10000 }

func standardListings() []product {
	hdd := nvme(1000001, "Intel Core i7-8700", 64, 0.10, "FSN1-DC14", 13000)
	hdd.Description = []string{"Intel Core i7-8700", "2x HDD SATA 2,0 TB Enterprise"}
	hdd.HDDText = "ENT.HDD"
	notHourly := nvme(1000002, "Intel Core i7-8700", 64, 0.11, "FSN1-DC14", 13000)
	notHourly.Hourly, notHourly.HourlyVAT = nil, nil
	return []product{
		hdd,
		notHourly,
		nvme(1000003, "Intel Core i7-6700", 16, 0.08, "HEL1-DC2", 8000),     // too little RAM
		nvme(1000004, "AMD Ryzen 9 5950X", 128, 0.40, "FSN1-DC18", 46000),   // over the ceiling
		nvme(1000005, "Intel Core i7-8700", 64, 0.16, "ASH-DC1", 13000),     // outside the allowed locations
		nvme(1000006, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000),   // the cheapest that fits
		nvme(1000007, "AMD Ryzen 7 3700X", 64, 0.21, "HEL1-DC7", 24000),     // faster, a bit dearer
		nvme(1000008, "Intel Xeon E3-1275 v6", 64, 0.19, "NBG1-DC3", 10000), // 4 cores
	}
}

func TestRobotQuoteFiltersLiveMarket(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)

	spec, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
	if err != nil {
		t.Fatal(err)
	}
	want := devbox.Spec{Provider: "hetzner_auction", ProductID: "1000006", Location: "fsn1", CPUs: 12, RAMGiB: 64,
		DiskGB: 1024, HourlyUSD: usd(0.18), MonthlyUSD: usd(0.18 * 730), BootEstMin: 15}
	// The quote records the limits it met: the provider's defaults where the request left them.
	if l := spec.Limits; l == nil || l.MinRAMGiB != 48 || l.MinCPUs != 8 || l.MaxHourlyUSD != 0.40 ||
		!slices.Equal(l.Locations, []string{"fsn1", "nbg1", "hel1"}) || l.PreferFast {
		t.Errorf("quote limits = %+v", spec.Limits)
	}
	spec.Limits = nil
	if spec != want {
		t.Errorf("quote = %+v\nwant    %+v", spec, want)
	}
	if spec.HourlyUSD > p.MaxHourlyUSD {
		t.Errorf("quote over the ceiling")
	}

	fast, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8, PreferFast: true})
	if err != nil || fast.ProductID != "1000007" || fast.CPUs != 16 {
		t.Errorf("fast quote = %+v, %v", fast, err)
	}

	// The 4-core Xeon is cheaper than the Ryzen but has too few threads for 13.
	if s, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 32, MinCPUs: 13}); err != nil || s.ProductID != "1000007" {
		t.Errorf("13-thread quote = %+v, %v", s, err)
	}

	if _, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 256, MinCPUs: 0}); !errors.Is(err, devbox.ErrNoListing) {
		t.Errorf("256 GiB quote err = %v", err)
	}
	if got := robot.calls(); !slices.Equal(got, []string{"GET /order/server_market/product"}) {
		t.Errorf("quote calls = %v (a quote never orders)", got)
	}
}

func TestRobotCreateOrdersInstallsAndUnlocks(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	p.Overlay = func(_ context.Context, req devbox.CreateReq) ([]devbox.OverlayFile, error) {
		return []devbox.OverlayFile{{Path: "home/zrl/.config/intelligence/host.env", Mode: 0o600, UID: 1000, GID: 1000,
			Data: []byte("HOST_NAME=" + req.HostName + "\n")}}, nil
	}
	spec, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
	if err != nil {
		t.Fatal(err)
	}
	robot.with(func() { robot.reqs = nil })

	ref, err := p.Create(context.Background(), devbox.CreateReq{DevboxID: "11111111-2222-3333-4444-555555555555",
		HostName: "devbox-20261129-a1b2", Spec: spec, HardExpiresAt: testNow.Add(8 * time.Hour), SpendCapUSD: 2.50})
	if err != nil {
		t.Fatal(err)
	}
	if ref.ProviderInstanceID != "2300101" || ref.IP != "203.0.113.102" {
		t.Errorf("ref = %+v", ref)
	}

	want := []string{
		"GET /order/server_market/product/1000006",
		"POST /key",
		"POST /order/server_market/transaction",
		"GET /order/server_market/transaction/B20261129-1",
		"POST /server/2300101",
		"DELETE /key/" + robotKeyFingerprint(t, robot),
	}
	if got := robot.calls(); !slices.Equal(got, want) {
		t.Errorf("robot calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	order := findReq(robot, "POST", "/order/server_market/transaction")
	if order.Form.Get("product_id") != "1000006" || len(order.Form["authorized_key[]"]) != 1 ||
		!slices.Equal(order.Form["addon[]"], []string{"primary_ipv4"}) || order.Form.Has("test") ||
		order.Form.Has("comment") || order.Form.Has("password") {
		t.Errorf("order form = %v", order.Form)
	}
	if n := findReq(robot, "POST", "/server/2300101"); n.Form.Get("server_name") != "devbox-20261129-a1b2" {
		t.Errorf("server name form = %v", n.Form)
	}
	if box.installOn != 1 || box.unpinned != 0 {
		t.Errorf("installed on Rescue boot %d (want the delivered one), unpinned %d", box.installOn, box.unpinned)
	}
	if n := robot.keyCount(); n != 0 {
		t.Errorf("the provider left %d SSH keys in Robot", n)
	}

	// The installer ran with the image's presigned URL and sha256, and the overlay.
	args := shellWords(box.installCmd)
	if flagValue(args, "--image-sha256") != imageSHA || flagValue(args, "--hostname") != "devbox-20261129-a1b2" ||
		!slices.Contains(args, "--yes") || flagValue(args, "--overlay") == "" {
		t.Errorf("install command = %q", box.installCmd)
	}
	img, err := url.Parse(flagValue(args, "--image-url"))
	if err != nil || img.Scheme != "https" || img.Host != "fsn1.your-objectstorage.com" ||
		img.Path != "/devboxes-test/devbox/devbox-ubuntu-26.04-20261128-abcdef123456.tar.zst" ||
		img.Query().Get("X-Amz-Signature") == "" || img.Query().Get("X-Amz-Expires") != "3600" {
		t.Errorf("image url = %v (%v)", img, err)
	}
	if strings.Contains(box.installCmd, "test-secret-not-real") || strings.Contains(box.installCmd, robotPass) {
		t.Error("a credential reached the box")
	}
	if !strings.HasPrefix(box.unlockKey, "ssh-ed25519 ") {
		t.Errorf("unlock key = %q", box.unlockKey)
	}
	if got := string(box.overlay["home/zrl/.config/intelligence/host.env"]); got != "HOST_NAME=devbox-20261129-a1b2\n" {
		t.Errorf("overlay = %q", got)
	}
	if h := box.overlayHdr["home/zrl/.config/intelligence/host.env"]; h == nil || h.Mode != 0o600 || h.Uid != 1000 {
		t.Errorf("overlay header = %+v", h)
	}

	// Unlocked once through dropbear with the passphrase the installer got, then the key is gone.
	if box.unlocks != 1 || box.stateOf("203.0.113.102") != "os" {
		t.Errorf("unlocks = %d, state = %q", box.unlocks, box.stateOf("203.0.113.102"))
	}
	if !box.secretBuffersZeroed() {
		t.Error("the LUKS passphrase is still in a buffer the provider owns")
	}
}

func robotKeyFingerprint(t *testing.T, robot *fakeRobot) string {
	t.Helper()
	r := findReq(robot, "POST", "/key")
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(r.Form.Get("data")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.Form.Get("name"), "devbox-") {
		t.Errorf("key name = %q", r.Form.Get("name"))
	}
	return ssh.FingerprintLegacyMD5(pub)
}

func findReq(robot *fakeRobot, method, path string) robotReq {
	for _, r := range robot.requests() {
		if r.Method == method && r.Path == path {
			return r
		}
	}
	return robotReq{}
}

func approved(t *testing.T, p *devbox.RobotProvider) devbox.Spec {
	t.Helper()
	spec, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func TestRobotCreateRaceGuardSubstitutesWithinTenPercent(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box,
		nvme(1000006, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000),
		nvme(1000010, "Intel Core i7-8700", 64, 0.21, "FSN1-DC14", 13000),  // +16.7%: too dear
		nvme(1000011, "Intel Core i7-8700", 32, 0.185, "FSN1-DC14", 13000), // less RAM than approved
		nvme(1000012, "Intel Core i7-8700", 64, 0.195, "FSN1-DC14", 13000), // +8.3%: the substitute
		nvme(1000013, "Intel Core i7-8700", 64, 0.197, "FSN1-DC14", 13000), // +9.4%, dearer than 12
	)
	p := newRobotProvider(t, robot, box)
	spec := approved(t, p)
	robot.with(func() { delete(robot.products, 1000006) }) // sold between the proposal and the click

	ref, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-concurrent-1", Spec: spec,
		HardExpiresAt: testNow.Add(8 * time.Hour), SpendCapUSD: 2.50})
	if err != nil {
		t.Fatal(err)
	}
	if order := findReq(robot, "POST", "/order/server_market/transaction"); order.Form.Get("product_id") != "1000012" {
		t.Errorf("ordered %q, want the cheapest equivalent 1000012", order.Form.Get("product_id"))
	}
	if ref.ProviderInstanceID == "" {
		t.Error("no server")
	}

	// Gone at order time (listed a moment ago): the next equivalent is ordered.
	box2 := newFakeBox(t)
	robot2 := newFakeRobot(t, box2,
		nvme(1000006, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000),
		nvme(1000012, "Intel Core i7-8700", 64, 0.195, "FSN1-DC14", 13000))
	p2 := newRobotProvider(t, robot2, box2)
	spec2 := approved(t, p2)
	robot2.with(func() { robot2.soldOnOrder[1000006] = true })
	if _, err := p2.Create(context.Background(), devbox.CreateReq{HostName: "devbox-concurrent-2", Spec: spec2,
		HardExpiresAt: testNow.Add(8 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var ordered []string
	for _, r := range robot2.requests() {
		if r.Path == "/order/server_market/transaction" {
			ordered = append(ordered, r.Form.Get("product_id"))
		}
	}
	if !slices.Equal(ordered, []string{"1000006", "1000012"}) {
		t.Errorf("orders = %v", ordered)
	}
}

func TestRobotCreateFailsSafelyWithoutAnEquivalent(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box,
		nvme(1000006, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000),
		nvme(1000010, "Intel Core i7-8700", 64, 0.21, "FSN1-DC14", 13000))
	p := newRobotProvider(t, robot, box)
	spec := approved(t, p)
	robot.with(func() { delete(robot.products, 1000006) })

	_, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-concurrent-3", Spec: spec,
		HardExpiresAt: testNow.Add(8 * time.Hour)})
	if !errors.Is(err, devbox.ErrSoldOut) {
		t.Fatalf("err = %v, want ErrSoldOut", err)
	}
	for _, r := range robot.requests() {
		if r.Method == http.MethodPost {
			t.Errorf("POST %s with nothing to order", r.Path)
		}
	}
}

func TestRobotCreateKeepsTheBoxUnderItsSpendCap(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	// Approved at 0.1990 EUR net (0.2605 USD gross): 8 h = $2.08. The substitute is +9%, within
	// the race tolerance, but 8 h of it would cost more than a $2.20 cap.
	robot := newFakeRobot(t, box,
		nvme(1000006, "Intel Core i7-8700", 64, 0.199, "FSN1-DC14", 13000),
		nvme(1000012, "Intel Core i7-8700", 64, 0.217, "FSN1-DC14", 13000))
	p := newRobotProvider(t, robot, box)
	spec := approved(t, p)
	robot.with(func() { delete(robot.products, 1000006) })
	_, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-cap-1", Spec: spec,
		HardExpiresAt: testNow.Add(8 * time.Hour), SpendCapUSD: 2.20})
	if !errors.Is(err, devbox.ErrSoldOut) {
		t.Fatalf("err = %v, want ErrSoldOut (the substitute breaks the cap)", err)
	}

	// A quote over the ceiling is never ordered, even if it is still listed.
	robot.with(func() { robot.products[1000006] = nvme(1000006, "Intel Core i7-8700", 64, 0.199, "FSN1-DC14", 13000) })
	over := spec
	over.HourlyUSD = 0.01
	if _, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-cap-2", Spec: over,
		HardExpiresAt: testNow.Add(8 * time.Hour)}); !errors.Is(err, devbox.ErrSoldOut) {
		t.Errorf("listing dearer than approved: err = %v", err)
	}
}

func TestRobotCreateCancelsAndZeroesTheKeyWhenInstallFails(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	box.installFail = true
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	_, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-fail-1", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)})
	if err == nil || !strings.Contains(err.Error(), "2300101") {
		t.Fatalf("err = %v, want an install error naming the server", err)
	}
	c := findReq(robot, "POST", "/server/2300101/cancellation")
	if c.Form.Get("cancellation_date") != "now" || c.Form.Get("reserve_location") != "false" {
		t.Errorf("cancellation form = %v", c.Form)
	}
	if !robot.cancelled(2300101) || robot.keyCount() != 0 {
		t.Errorf("server cancelled = %v, keys left = %d", robot.cancelled(2300101), robot.keyCount())
	}
	if !box.secretBuffersZeroed() {
		t.Error("passphrase left in a buffer")
	}
}

func TestRobotCreateRetriesUnlockUntilDropbearAnswers(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	box.failUnlock = 3
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	if _, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-slow-1", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if box.unlocks != 1 || !box.secretBuffersZeroed() {
		t.Errorf("unlocks = %d", box.unlocks)
	}
}

// dropbear can answer before cryptsetup asks for the passphrase (the md array or the NVMe disks
// are still coming up): cryptroot-unlock then exits 1 without reading it. That is a box still
// booting, not a refused key.
func TestRobotCreateRetriesUnlockUntilCryptsetupPrompts(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	box.notPrompting = []string{"Try again later\n", "Error: Timeout reached while waiting for askpass.\n"}
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	if _, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-slow-2", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if box.unlocks != 1 || len(box.notPrompting) != 0 || !box.secretBuffersZeroed() {
		t.Errorf("unlocks = %d, early attempts left = %d", box.unlocks, len(box.notPrompting))
	}
}

// cryptroot-unlock's non-interactive mode runs `wait_for_prompt || exit 1`, and wait_for_prompt
// returns 1 with nothing on stdout or stderr when it finds askpass before /sbin/cryptsetup has
// started. The passphrase was never read, so that is a box still booting too.
func TestRobotCreateRetriesUnlockOnSilentWaitForPromptExit(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	box.notPrompting = []string{"", "", ""}
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	if _, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-slow-3", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if box.unlocks != 1 || len(box.notPrompting) != 0 || !box.secretBuffersZeroed() {
		t.Errorf("unlocks = %d, early attempts left = %d", box.unlocks, len(box.notPrompting))
	}
}

// When the boot timeout cuts an unlock attempt short, the error still names what the box last
// answered: "context deadline exceeded" twice over says nothing about why it never unlocked.
func TestRobotCreateUnlockTimeoutKeepsTheLastAnswer(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	box.notPrompting = []string{"", "Error: Timeout reached while waiting for askpass.\n"}
	box.hangUnlock = true
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	p.BootTimeout = 300 * time.Millisecond
	_, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-stuck-1", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)})
	if err == nil || !strings.Contains(err.Error(), "Timeout reached while waiting for askpass") ||
		!strings.Contains(err.Error(), "3 attempts") || strings.Contains(err.Error(), "last: context deadline exceeded") {
		t.Fatalf("err = %v, want the deadline, the attempt count and the last answer from the box", err)
	}
	if !robot.cancelled(2300101) || !box.secretBuffersZeroed() {
		t.Errorf("cancelled = %v", robot.cancelled(2300101))
	}
}

// Unlock attempts are logged when the answer changes (not every poll), and the success with its
// attempt count; the passphrase is never in a log line.
func TestRobotCreateLogsUnlockAttempts(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	box.notPrompting = []string{"", "", "Try again later\n", "Try again later\n"}
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	var mu sync.Mutex
	var lines []string
	p.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	if _, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-log-1", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var unlockLines []string
	for _, l := range lines {
		if bytes.Contains([]byte(l), box.passphrase) {
			t.Fatalf("log line holds the passphrase: %q", l)
		}
		if strings.Contains(l, "unlock") {
			unlockLines = append(unlockLines, l)
		}
	}
	want := []string{"attempt 1", "attempt 3", "after 5 attempts"}
	if len(unlockLines) != len(want) {
		t.Fatalf("unlock log lines = %q, want %d lines like %q", unlockLines, len(want), want)
	}
	for i, w := range want {
		if !strings.Contains(unlockLines[i], w) || !strings.Contains(unlockLines[i], "devbox-log-1") {
			t.Errorf("unlock log line %d = %q, want %q and the host name", i, unlockLines[i], w)
		}
	}
	if !strings.Contains(unlockLines[2], "cryptroot set up successfully") {
		t.Errorf("success logged without the box's answer: %q", unlockLines[2])
	}
	if !strings.Contains(unlockLines[1], "Try again later") {
		t.Errorf("changed answer not logged: %q", unlockLines[1])
	}
}

// After the prompt, cryptroot-unlock waits ten seconds for cryptsetup to answer and exits 1 with
// "Timeout reached while waiting for PID" if it has not: no verdict on the key, so try again (a
// wrong key then ends in "maximum number of tries exceeded").
func TestRobotCreateRetriesUnlockWhenCryptsetupAnswersLate(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	box.answerLate = []string{"Error: Timeout reached while waiting for PID 412.\n"}
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	if _, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-slow-4", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if box.unlocks != 1 || len(box.answerLate) != 0 || !box.secretBuffersZeroed() {
		t.Errorf("unlocks = %d, late answers left = %d", box.unlocks, len(box.answerLate))
	}
}

func TestRobotCreateStopsWhenTheKeyIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, stderr string }{
		{"bad-password", ""},
		{"max-tries", "cryptsetup: maximum number of tries exceeded for cryptroot\n"},
		// The prompt was reached and the key sent, whatever went wrong after.
		{"prompted-silent", "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			box := newFakeBox(t)
			box.refuseUnlock = true
			box.refuseStderr = tc.stderr
			robot := newFakeRobot(t, box, standardListings()...)
			p := newRobotProvider(t, robot, box)
			_, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-refused-1", Spec: approved(t, p),
				HardExpiresAt: testNow.Add(8 * time.Hour)})
			if err == nil || !strings.Contains(err.Error(), "refused the key") ||
				!strings.Contains(err.Error(), "Please unlock disk cryptroot") {
				t.Fatalf("err = %v, want a refused key with cryptroot-unlock's stdout", err)
			}
			if box.unlocks != 1 || !robot.cancelled(2300101) || !box.secretBuffersZeroed() {
				t.Errorf("unlocks = %d, cancelled = %v", box.unlocks, robot.cancelled(2300101))
			}
		})
	}
}

// A crypttab entry cryptroot-unlock does not know will not fix itself: stop at once.
func TestRobotCreateStopsWhenCryptrootUnlockRefusesTheDevice(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	box.notPrompting = []string{"Error: Refusing to process unknown device cryptroot\n", "", "", ""}
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	_, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-refused-2", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)})
	if err == nil || !strings.Contains(err.Error(), "unknown device") {
		t.Fatalf("err = %v, want the unknown device", err)
	}
	if len(box.notPrompting) != 3 || !robot.cancelled(2300101) || !box.secretBuffersZeroed() {
		t.Errorf("attempts left = %d, cancelled = %v", len(box.notPrompting), robot.cancelled(2300101))
	}
}

// When cryptroot's cryptsetup is gone, devbox-unlock opens the volume itself, and a wrong key then
// reads as cryptsetup's own "No key available": that will not fix itself either.
func TestRobotCreateStopsWhenDevboxUnlockOpensWithAWrongKey(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	box.notPrompting = []string{"devbox-unlock: askpass is waiting but cryptsetup exited without reading a key (its error went to the console); opening cryptroot here\n" +
		"No key available with this passphrase.\ndevbox-unlock: cryptsetup open /dev/md127 exited 2; state: ...\n", "", ""}
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	_, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-refused-3", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)})
	if err == nil || !strings.Contains(err.Error(), "refused the key") || !strings.Contains(err.Error(), "No key available") {
		t.Fatalf("err = %v, want the refused key", err)
	}
	if len(box.notPrompting) != 2 || !robot.cancelled(2300101) || !box.secretBuffersZeroed() {
		t.Errorf("attempts left = %d, cancelled = %v", len(box.notPrompting), robot.cancelled(2300101))
	}
}

// createOn runs one Create against a fresh fake, with set adjusting the fake Robot, box and
// provider first.
func createOn(t *testing.T, name string, set func(*fakeRobot, *fakeBox, *devbox.RobotProvider)) (*fakeRobot, *fakeBox, error) {
	t.Helper()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	p.BootTimeout = 2 * time.Second
	if set != nil {
		robot.with(func() { set(robot, box, p) })
	}
	_, err := p.Create(context.Background(), devbox.CreateReq{HostName: name, Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)})
	return robot, box, err
}

// A ready auction order carries the host keys of the Rescue the server is delivered in, with the
// order's key authorized (live, 2026-12-02, as unpadded base64 SHA256 fingerprints): Create pins
// them and installs there, with no Rescue activation and no reset. Every shape Robot might use pins.
func TestRobotCreateInstallsInTheDeliveredRescuePinnedToTheOrdersHostKeys(t *testing.T) {
	t.Parallel()
	for _, shape := range []string{"", "md5", "flat", "data", "prefixed"} {
		t.Run("shape="+shape, func(t *testing.T) {
			t.Parallel()
			robot, box, err := createOn(t, "devbox-order-1", func(r *fakeRobot, _ *fakeBox, _ *devbox.RobotProvider) {
				r.rescueHostShape = shape
			})
			if err != nil {
				t.Fatal(err)
			}
			if box.installOn != 1 || box.unpinned != 0 || box.unlocks != 1 {
				t.Errorf("install on boot %d, unpinned %d, unlocks %d", box.installOn, box.unpinned, box.unlocks)
			}
			for _, c := range robot.calls() {
				if strings.Contains(c, "/boot/") || strings.Contains(c, "/reset/") {
					t.Errorf("Create called %s; the delivered Rescue needs no activation or reset", c)
				}
			}
		})
	}
}

// With no host keys on the order, Create arms Rescue and resets into it. Until the reset lands
// the delivered Rescue (same key authorized; same host key unless rotate) keeps answering and
// Robot's last activation still describes it: nothing may be installed there.
func TestRobotCreateWithoutOrderHostKeysInstallsOnlyInTheNewRescue(t *testing.T) {
	t.Parallel()
	for _, rotate := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotate=%v", rotate), func(t *testing.T) {
			t.Parallel()
			_, box, err := createOn(t, "devbox-fallback-1", func(r *fakeRobot, b *fakeBox, _ *devbox.RobotProvider) {
				r.noOrderHostKeys, r.resetLag = true, 4
				b.rotate = rotate
			})
			if err != nil {
				t.Fatal(err)
			}
			if box.installOn != 2 || box.unpinned != 0 {
				t.Errorf("installed on Rescue boot %d (want 2, the one after the reset), unpinned %d", box.installOn, box.unpinned)
			}
		})
	}
}

func TestRobotCreateRefusesAnUnpinnedRescue(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*fakeRobot){
		"never reported":   func(r *fakeRobot) { r.noOrderHostKeys, r.noRescueHost = true, true },
		"other activation": func(r *fakeRobot) { r.noOrderHostKeys, r.staleLastRescue = true, true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			robot, box, err := createOn(t, "devbox-pin-1", func(r *fakeRobot, _ *fakeBox, p *devbox.RobotProvider) {
				set(r)
				p.BootTimeout = 200 * time.Millisecond
			})
			if err == nil || !strings.Contains(err.Error(), "no Rescue host key to pin") {
				t.Fatalf("err = %v, want a host key refusal", err)
			}
			if box.installCmd != "" || box.unpinned != 0 || len(box.commands) != 0 {
				t.Errorf("an unpinned Rescue got SSH: install %q, unpinned %d, commands %q", box.installCmd, box.unpinned, box.commands)
			}
			if !robot.cancelled(2300101) {
				t.Error("server not cancelled")
			}
		})
	}
}

// A Robot API error while reading the Rescue's host keys is in the refusal and in the TOFU log,
// not hidden behind "Robot reported no host key".
func TestRobotCreateSurfacesRobotErrorsReadingRescueHostKeys(t *testing.T) {
	t.Parallel()
	_, _, err := createOn(t, "devbox-ratelimit-1", func(r *fakeRobot, _ *fakeBox, p *devbox.RobotProvider) {
		r.noOrderHostKeys, r.rescueReadErr = true, "RATE_LIMIT_EXCEEDED"
		p.BootTimeout = 200 * time.Millisecond
	})
	if err == nil || !strings.Contains(err.Error(), "no Rescue host key to pin") || !strings.Contains(err.Error(), "RATE_LIMIT_EXCEEDED") {
		t.Fatalf("err = %v, want the refusal with Robot's RATE_LIMIT_EXCEEDED", err)
	}

	var mu sync.Mutex
	var logs []string
	_, box, err := createOn(t, "devbox-ratelimit-2", func(r *fakeRobot, _ *fakeBox, p *devbox.RobotProvider) {
		r.noOrderHostKeys, r.rescueReadErr = true, "RATE_LIMIT_EXCEEDED"
		p.BootTimeout = 200 * time.Millisecond
		p.AllowRescueTOFU = true
		p.Logf = func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logs = append(logs, fmt.Sprintf(format, args...))
		}
	})
	if err != nil || box.installCmd == "" {
		t.Fatalf("TOFU create: err %v, install %q", err, box.installCmd)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.ContainsFunc(logs, func(l string) bool {
		return strings.Contains(l, "trusting the first") && strings.Contains(l, "RATE_LIMIT_EXCEEDED")
	}) {
		t.Errorf("no TOFU log line with the Robot error in %q", logs)
	}
}

func TestRobotCreateTrustsAnUnreportedRescueOnlyWhenTOFUIsOn(t *testing.T) {
	t.Parallel()
	_, box, err := createOn(t, "devbox-tofu-1", func(r *fakeRobot, _ *fakeBox, p *devbox.RobotProvider) {
		r.noOrderHostKeys, r.noRescueHost = true, true
		p.BootTimeout = 200 * time.Millisecond
		p.AllowRescueTOFU = true
	})
	if err != nil || box.installCmd == "" {
		t.Fatalf("err %v, install %q", err, box.installCmd)
	}
}

// Wipe arms a fresh Rescue (activation answers "host_key": []) and pins the keys Robot reports
// for it once the activation is consumed, whatever the old system answers meanwhile.
func TestRobotWipePinsTheHostKeysRobotReportsOnceRescueBoots(t *testing.T) {
	t.Parallel()
	for _, lag := range []int{0, 4} {
		t.Run(fmt.Sprintf("lag=%d", lag), func(t *testing.T) {
			t.Parallel()
			p, robot, box, id := provisioned(t)
			robot.with(func() { robot.resetLag = lag })
			box.rotate = true
			if _, err := p.Wipe(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			if box.wipeCmd == "" || box.unpinned != 0 {
				t.Errorf("wipe %q, unpinned %d", box.wipeCmd, box.unpinned)
			}
		})
	}
}

func TestRobotWipePinsTheHostKeysOfTheActivation(t *testing.T) {
	t.Parallel()
	p, robot, box, id := provisioned(t)
	robot.with(func() { robot.rescueHostOnActivation = true })
	if _, err := p.Wipe(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if box.wipeCmd == "" || box.unpinned != 0 {
		t.Errorf("wipe %q, unpinned %d", box.wipeCmd, box.unpinned)
	}
	for _, c := range robot.calls() {
		if strings.HasPrefix(c, "GET /boot/") {
			t.Errorf("read %s though the activation reported the host keys", c)
		}
	}
}

func TestRobotCreateTestOrderStopsAfterValidation(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	p.TestOrders = true
	_, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-test-1", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)})
	if !errors.Is(err, devbox.ErrTestOrder) {
		t.Fatalf("err = %v", err)
	}
	if o := findReq(robot, "POST", "/order/server_market/transaction"); o.Form.Get("test") != "true" {
		t.Errorf("order form = %v", o.Form)
	}
	var servers int
	robot.with(func() { servers = len(robot.servers) })
	if servers != 0 || robot.keyCount() != 0 {
		t.Errorf("servers = %d, keys = %d", servers, robot.keyCount())
	}
}

func TestRobotCreateHonorsContext(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	robot.with(func() { robot.readyAfter = 1 << 30 }) // never ready
	p := newRobotProvider(t, robot, box)
	// The deadline is meant to pass while Create waits for Robot to deliver the server. At 50 ms a
	// loaded machine sometimes spent it inside the request that adds the key, which then left Robot
	// holding a key Create never heard of.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := p.Create(ctx, devbox.CreateReq{HostName: "devbox-ctx-1", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if robot.keyCount() != 0 {
		t.Error("key left in Robot")
	}
}

// provisioned returns a provider with one box created and unlocked.
func provisioned(t *testing.T) (*devbox.RobotProvider, *fakeRobot, *fakeBox, string) {
	t.Helper()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	ref, err := p.Create(context.Background(), devbox.CreateReq{HostName: "devbox-wipe-1", Spec: approved(t, p),
		HardExpiresAt: testNow.Add(8 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	robot.mu.Lock()
	robot.reqs = nil
	robot.mu.Unlock()
	return p, robot, box, ref.ProviderInstanceID
}

func TestRobotWipeRunsTheVerifiedWipeInRescue(t *testing.T) {
	t.Parallel()
	p, robot, box, id := provisioned(t)
	var live []string
	p.LiveHeaderWipe = func(_ context.Context, providerID string) error {
		live = append(live, providerID)
		return errors.New("box unreachable") // best effort: the Rescue wipe still runs
	}
	res, err := p.Wipe(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if res.Method != devbox.WipeNVMeUser || !res.VerifiedAt.Equal(testNow) {
		t.Errorf("wipe = %+v", res)
	}
	if !slices.Equal(live, []string{id}) {
		t.Errorf("live header wipe calls = %v", live)
	}
	want := []string{
		"GET /server/" + id,
		"POST /key",
		"POST /boot/" + id + "/rescue",
		"POST /reset/" + id,
		"GET /boot/" + id + "/rescue",
		"GET /boot/" + id + "/rescue/last",
		"DELETE /key/" + robotKeyFingerprint(t, robot),
	}
	if got := robot.calls(); !slices.Equal(got, want) {
		t.Errorf("robot calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if r := findReq(robot, "POST", "/reset/"+id); r.Form.Get("type") != "hw" {
		t.Errorf("reset form = %v", r.Form)
	}
	if string(box.files["devbox-wipe"]) != string(deploydevbox.WipeScript) {
		t.Error("the box did not get the repository's devbox-wipe")
	}
	if !strings.HasPrefix(box.wipeCmd, "/root/devbox-wipe --json /root/devbox-wipe.json wipe ") ||
		!strings.Contains(box.wipeCmd, `lsblk -dnpo NAME,TYPE`) {
		t.Errorf("wipe command = %q", box.wipeCmd)
	}
	for _, r := range robot.requests() {
		if strings.HasSuffix(r.Path, "/cancellation") {
			t.Error("Wipe cancelled the server; that is Delete's job")
		}
	}
}

func TestRobotWipeFailsWhenADiskDoesNotVerify(t *testing.T) {
	t.Parallel()
	p, _, box, id := provisioned(t)
	box.wipeJSON = `{"ok":false,"action":"wipe","wipe_method":"none","disks":[` +
		`{"device":"/dev/nvme0n1","method":"nvme_crypto","verified":true},` +
		`{"device":"/dev/nvme1n1","method":"none","verified":false,"errors":["zero reads failed at 4096"]}]}`
	box.wipeExit = 1
	_, err := p.Wipe(context.Background(), id)
	if err == nil || !strings.Contains(err.Error(), "/dev/nvme1n1") || !strings.Contains(err.Error(), "zero reads failed") {
		t.Fatalf("err = %v", err)
	}

	// ok:true but a method the schema does not allow, or no disks: still refused.
	for _, out := range []string{
		`{"ok":true,"action":"wipe","wipe_method":"shred","disks":[{"device":"/dev/sda","method":"shred","verified":true}]}`,
		`{"ok":true,"action":"wipe","wipe_method":"nvme_crypto","disks":[]}`,
		`not json`,
	} {
		box.wipeJSON, box.wipeExit = out, 0
		if _, err := p.Wipe(context.Background(), id); err == nil {
			t.Errorf("wipe output %s accepted", out)
		}
	}
}

func TestRobotWipeOutlivesAShortReconcileTick(t *testing.T) {
	t.Parallel()
	p, _, box, id := provisioned(t)
	box.wipeDelay = make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, err := p.Wipe(ctx, id)
	cancel()
	if !errors.Is(err, devbox.ErrWipeInProgress) {
		t.Fatalf("err = %v, want ErrWipeInProgress", err)
	}
	// The next tick joins the same wipe instead of starting another.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, err = p.Wipe(ctx2, id)
	cancel2()
	if !errors.Is(err, devbox.ErrWipeInProgress) {
		t.Fatalf("second err = %v", err)
	}
	close(box.wipeDelay)
	res, err := p.Wipe(context.Background(), id)
	if err != nil || res.Method != devbox.WipeNVMeUser {
		t.Fatalf("wipe = %+v, %v", res, err)
	}
	box.mu.Lock()
	n := 0
	for _, c := range box.commands {
		if strings.HasPrefix(c, "/root/devbox-wipe ") {
			n++
		}
	}
	box.mu.Unlock()
	if n != 1 {
		t.Errorf("wipe ran %d times", n)
	}
}

func TestRobotWipeOfAGoneServerIsCryptoEraseOnly(t *testing.T) {
	t.Parallel()
	p, robot, _, id := provisioned(t)
	if err := p.Delete(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	res, err := p.Wipe(context.Background(), id)
	if err != nil || res.Method != devbox.WipeCryptoEraseOnly {
		t.Fatalf("wipe = %+v, %v", res, err)
	}
	res, err = p.Wipe(context.Background(), "9999999")
	if err != nil || res.Method != devbox.WipeCryptoEraseOnly {
		t.Fatalf("unknown server wipe = %+v, %v", res, err)
	}
	for _, r := range robot.requests() {
		if strings.HasPrefix(r.Path, "/boot/") {
			t.Error("rescue booted on a cancelled server")
		}
	}
}

func TestRobotDeleteCancelsNowAndIsIdempotent(t *testing.T) {
	t.Parallel()
	p, robot, box, id := provisioned(t)
	if err := p.Delete(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	c := findReq(robot, "POST", "/server/"+id+"/cancellation")
	if c.Form.Get("cancellation_date") != "now" || c.Form.Get("reserve_location") != "false" {
		t.Errorf("cancellation form = %v", c.Form)
	}
	n, _ := strconv.Atoi(id)
	var ip string
	robot.with(func() { ip = robot.servers[n].IP })
	if !robot.cancelled(n) || box.stateOf(ip) != "off" {
		t.Error("not cancelled")
	}
	if err := p.Delete(context.Background(), id); err != nil {
		t.Errorf("second delete: %v", err)
	}
	if err := p.Delete(context.Background(), "9999999"); err != nil {
		t.Errorf("unknown server: %v", err)
	}
	if err := p.Delete(context.Background(), "not-a-number"); err == nil {
		t.Error("bad id accepted")
	}

	_, robot2, _, id2 := provisioned(t)
	n2, _ := strconv.Atoi(id2)
	robot2.with(func() { robot2.cancelErr[n2] = "INTERNAL_ERROR" })
	p2 := newRobotProvider(t, robot2, newFakeBox(t))
	if err := p2.Delete(context.Background(), id2); err == nil || !strings.Contains(err.Error(), "INTERNAL_ERROR") {
		t.Errorf("failed cancellation err = %v", err)
	}
}

func TestRobotStatusAndListActive(t *testing.T) {
	t.Parallel()
	p, robot, _, id := provisioned(t)
	st, err := p.Status(context.Background(), id)
	if err != nil || st.State != "running" || st.IP != "203.0.113.102" {
		t.Errorf("status = %+v, %v", st, err)
	}
	robot.with(func() {
		robot.servers[4000001] = &fakeServer{Number: 4000001, IP: "203.0.113.9", Name: "", Status: "in process"}
		robot.servers[4000002] = &fakeServer{Number: 4000002, IP: "203.0.113.10", Name: "old", Status: "ready", Cancelled: true}
	})
	if st, _ := p.Status(context.Background(), "4000001"); st.State != "provisioning" {
		t.Errorf("in process status = %+v", st)
	}
	if st, _ := p.Status(context.Background(), "4000002"); st.State != "deleted" {
		t.Errorf("cancelled status = %+v", st)
	}
	if st, err := p.Status(context.Background(), "9999999"); err != nil || st.State != "not_found" {
		t.Errorf("unknown status = %+v, %v", st, err)
	}

	list, err := p.ListActive(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(list, func(a, b devbox.ProviderInstance) int {
		return strings.Compare(a.ProviderInstanceID, b.ProviderInstanceID)
	})
	want := []devbox.ProviderInstance{
		{ProviderInstanceID: id, HostName: "devbox-wipe-1", IP: "203.0.113.102", Managed: true},
		// Unnamed (crashed between order and naming): on the dedicated devboxes account, still ours.
		{ProviderInstanceID: "4000001", HostName: "", IP: "203.0.113.9", Managed: true},
	}
	if !slices.Equal(list, want) {
		t.Errorf("list = %+v", list)
	}
	p.SharedAccount = true
	list, _ = p.ListActive(context.Background())
	for _, inst := range list {
		if inst.ProviderInstanceID == "4000001" && inst.Managed {
			t.Error("on a shared account an unnamed server is not ours")
		}
	}

	robot.with(func() { robot.servers = map[int]*fakeServer{} })
	if list, err := p.ListActive(context.Background()); err != nil || len(list) != 0 {
		t.Errorf("empty account list = %v, %v", list, err)
	}
}

func TestRobotSharedAccountSweepsOnlyThisPrefixsServers(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	robot.with(func() {
		for i, name := range []string{
			"devbox-20261130-a1b2c3",     // 5000000: the default prefix's name
			"zrl-devbox-20261130-d4e5f6", // 5000001: this install's custom prefix
			"amy-devbox-20261130-0a0b0c", // 5000002: another person's prefix
			"devbox-mine",                // 5000003: hand-named, not a generated name
			"",                           // 5000004: unnamed
			"zrl-devbox-x-20261130-a1b2c3",
		} {
			robot.servers[5000000+i] = &fakeServer{Number: 5000000 + i, IP: "203.0.113.50", Name: name, Status: "ready"}
		}
	})
	managed := func() []string {
		t.Helper()
		list, err := p.ListActive(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, inst := range list {
			if inst.Managed {
				out = append(out, inst.HostName)
			}
		}
		slices.Sort(out)
		return out
	}

	// Dedicated account (the default): every server is ours, whatever the prefix.
	p.HostNamePrefix = "zrl-devbox"
	if got := managed(); len(got) != 6 {
		t.Errorf("dedicated account managed = %q, want all 6", got)
	}

	p.SharedAccount = true
	p.HostNamePrefix = ""
	if got := managed(); !slices.Equal(got, []string{"devbox-20261130-a1b2c3"}) {
		t.Errorf("shared account, default prefix managed = %q", got)
	}
	p.HostNamePrefix = "devbox"
	if got := managed(); !slices.Equal(got, []string{"devbox-20261130-a1b2c3"}) {
		t.Errorf("shared account, prefix devbox managed = %q", got)
	}
	p.HostNamePrefix = "zrl-devbox"
	if got := managed(); !slices.Equal(got, []string{"zrl-devbox-20261130-d4e5f6"}) {
		t.Errorf("shared account, prefix zrl-devbox managed = %q", got)
	}
}

func TestRobotErrorsNeverCarryCredentials(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	p.Robot.Password = "wrong-password-not-real"
	_, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 32, MinCPUs: 0})
	var re *devbox.RobotError
	if !errors.As(err, &re) || re.Status != 401 {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "wrong-password-not-real") || strings.Contains(err.Error(), robotUser) {
		t.Errorf("credential in error: %v", err)
	}
}

func TestRobotProviderFromEnv(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"DEVBOXES_ROBOT_USER":                 robotUser,
		"DEVBOXES_ROBOT_PASSWORD":             robotPass,
		"DEVBOXES_S3_ENDPOINT":                "https://fsn1.your-objectstorage.com",
		"DEVBOXES_S3_BUCKET":                  "devboxes-test",
		"DEVBOXES_S3_ACCESS_KEY_ID":           "testkeyid",
		"DEVBOXES_S3_SECRET_ACCESS_KEY":       "test-secret-not-real",
		"DEVBOXES_IMAGE_KEY":                  "devbox/devbox-ubuntu-26.04-20261128-abcdef123456.tar.zst",
		"DEVBOXES_IMAGE_SHA256":               imageSHA,
		"DEVBOXES_EUR_USD":                    "1.08",
		"DEVBOXES_LOCATIONS":                  "fsn1, hel1",
		"DEVBOXES_ROBOT_TEST_ORDERS":          "1",
		"DEVBOXES_MAX_HOURLY_USD":             "0.25",
		"DEVBOXES_MIN_RAM_GIB":                "48",
		"DEVBOXES_RESCUE_ACCEPT_ANY_HOST_KEY": "",
		"DEVBOXES_SERVER_URL":                 testServerURL,
		"DEVBOXES_TAILSCALE_AUTH_KEY":         testTSKey,
	}
	getenv := func(k string) string { return env[k] }
	p, err := devbox.RobotProviderFromEnv(getenv, newFakeBox(t))
	if err != nil {
		t.Fatal(err)
	}
	if p.Robot.BaseURL != "https://robot-ws.your-server.de" || p.Robot.User != robotUser || p.EURUSD != 1.08 ||
		!slices.Equal(p.Locations, []string{"fsn1", "hel1"}) || !p.TestOrders || p.MaxHourlyUSD != 0.25 ||
		p.MinRAMGiB != 48 || p.Image.SHA256 != imageSHA || p.Image.Store.Bucket != "devboxes-test" || p.AllowRescueTOFU {
		t.Errorf("provider = %+v", p)
	}
	if p.HostNamePrefix != "devbox" {
		t.Errorf("unset DEVBOXES_NAME_PREFIX: HostNamePrefix = %q, want devbox", p.HostNamePrefix)
	}
	for _, tc := range []struct{ raw, want string }{{"zrl-devbox", "zrl-devbox"}, {"  zrl-devbox ", "zrl-devbox"}, {"   ", "devbox"}} {
		m := map[string]string{"DEVBOXES_NAME_PREFIX": tc.raw}
		for k, v := range env {
			m[k] = v
		}
		got, err := devbox.RobotProviderFromEnv(func(k string) string { return m[k] }, newFakeBox(t))
		if err != nil || got.HostNamePrefix != tc.want {
			t.Errorf("DEVBOXES_NAME_PREFIX=%q: HostNamePrefix = %v, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	for _, raw := range []string{"ZRL-devbox", "zrl_devbox", "-zrl", "zrl-", "zrl.devbox", strings.Repeat("a", 48)} {
		m := map[string]string{"DEVBOXES_NAME_PREFIX": raw}
		for k, v := range env {
			m[k] = v
		}
		if _, err := devbox.RobotProviderFromEnv(func(k string) string { return m[k] }, newFakeBox(t)); err == nil ||
			!strings.Contains(err.Error(), "DEVBOXES_NAME_PREFIX") {
			t.Errorf("DEVBOXES_NAME_PREFIX=%q: err = %v, want one naming the setting", raw, err)
		}
	}

	defaults := map[string]string{}
	for k, v := range env {
		defaults[k] = v
	}
	for _, k := range []string{"DEVBOXES_EUR_USD", "DEVBOXES_LOCATIONS", "DEVBOXES_ROBOT_TEST_ORDERS", "DEVBOXES_MAX_HOURLY_USD", "DEVBOXES_MIN_RAM_GIB"} {
		delete(defaults, k)
	}
	p, err = devbox.RobotProviderFromEnv(func(k string) string { return defaults[k] }, newFakeBox(t))
	if err != nil {
		t.Fatal(err)
	}
	// $2.50 per box over the 8 h lifetime: no listing above $0.3125/h.
	if p.MaxHourlyUSD != 0.3125 || p.TestOrders || len(p.Locations) != 3 || p.EURUSD != 1.20 {
		t.Errorf("defaults = %+v", p)
	}

	// The image may come from the catalog (devbox_images) alone: both image settings may be
	// left out, but not just one.
	noImage := map[string]string{}
	for k, v := range env {
		noImage[k] = v
	}
	delete(noImage, "DEVBOXES_IMAGE_KEY")
	delete(noImage, "DEVBOXES_IMAGE_SHA256")
	if _, err := devbox.RobotProviderFromEnv(func(k string) string { return noImage[k] }, newFakeBox(t)); err != nil {
		t.Errorf("without an env image (the catalog's active one): %v", err)
	}
	for _, missing := range []string{"DEVBOXES_ROBOT_USER", "DEVBOXES_ROBOT_PASSWORD", "DEVBOXES_S3_SECRET_ACCESS_KEY", "DEVBOXES_IMAGE_SHA256"} {
		m := map[string]string{}
		for k, v := range env {
			m[k] = v
		}
		delete(m, missing)
		_, err := devbox.RobotProviderFromEnv(func(k string) string { return m[k] }, newFakeBox(t))
		if err == nil || !strings.Contains(err.Error(), missing) {
			t.Errorf("without %s: err = %v", missing, err)
		}
		if err != nil && (strings.Contains(err.Error(), robotPass) || strings.Contains(err.Error(), "test-secret-not-real")) {
			t.Errorf("credential in error: %v", err)
		}
	}
	bad := map[string]string{}
	for k, v := range env {
		bad[k] = v
	}
	bad["DEVBOXES_IMAGE_SHA256"] = "not-a-sha"
	if _, err := devbox.RobotProviderFromEnv(func(k string) string { return bad[k] }, newFakeBox(t)); err == nil {
		t.Error("bad sha accepted")
	}
}

func TestRobotCreateReportsTheServerBeforeInstallingAndCancelsIfThatFails(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	p := newRobotProvider(t, robot, box)
	var got []devbox.InstanceRef
	req := devbox.CreateReq{HostName: "devbox-ordered-1", Spec: approved(t, p), HardExpiresAt: testNow.Add(8 * time.Hour),
		OnOrdered: func(_ context.Context, ref devbox.InstanceRef) error {
			if box.installCmd != "" {
				t.Error("OnOrdered after the install started")
			}
			got = append(got, ref)
			return nil
		}}
	ref, err := p.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ProviderInstanceID != ref.ProviderInstanceID || got[0].IP != ref.IP {
		t.Errorf("OnOrdered got %v, want provider/ip matching %v", got, ref)
	}
	if !strings.HasPrefix(ref.SSHHostKey, "ssh-ed25519 ") || !strings.HasPrefix(ref.SSHFingerprint, "SHA256:") {
		t.Errorf("Create did not record SSH host key and fingerprint: %+v", ref)
	}

	box2 := newFakeBox(t)
	robot2 := newFakeRobot(t, box2, standardListings()...)
	p2 := newRobotProvider(t, robot2, box2)
	req.OnOrdered = func(context.Context, devbox.InstanceRef) error { return errors.New("row is gone") }
	if _, err := p2.Create(context.Background(), req); err == nil || !strings.Contains(err.Error(), "row is gone") {
		t.Fatalf("err = %v", err)
	}
	if !robot2.cancelled(2300101) || box2.installCmd != "" {
		t.Errorf("cancelled = %v, install = %q", robot2.cancelled(2300101), box2.installCmd)
	}
}

func TestRobotCreateFitsInsideTheAuctionProvisionTimeout(t *testing.T) {
	t.Parallel()
	p := &devbox.RobotProvider{}
	if d := p.CreateDeadline(); d <= 0 || d >= devbox.AuctionProvisionTimeout {
		t.Errorf("create deadline %s, want under %s", d, devbox.AuctionProvisionTimeout)
	}
}

// Robot usually delivers an auction server in 3 to 7 minutes, but one order on 2026-12-03 was
// still "in process" when the old fixed 15-minute wait ran out, and the box failed with a bare
// "context deadline exceeded". The wait now takes the Create budget less what the work after
// delivery needs, so a slow delivery still gets a box.
func TestRobotOrderWaitCoversASlowDelivery(t *testing.T) {
	t.Parallel()
	p := &devbox.RobotProvider{}
	wait := p.OrderDeadline()
	if wait < 25*time.Minute {
		t.Errorf("order wait %s, want at least 25m: a delivery past 15m must still succeed", wait)
	}
	if rest := p.CreateDeadline() - wait; rest < devbox.RobotPostDeliveryReserve {
		t.Errorf("after the order wait, Create has %s left, want at least %s to install and unlock",
			rest, devbox.RobotPostDeliveryReserve)
	}
	// The reconciler's provisioning timeout also covers the readiness checks after Create.
	if rest := devbox.AuctionProvisionTimeout - wait; rest < 15*time.Minute {
		t.Errorf("after the order wait, provisioning has %s left, want at least 15m", rest)
	}

	// An explicit OrderTimeout still wins, and never runs past the Create deadline.
	p.OrderTimeout = 5 * time.Minute
	if got := p.OrderDeadline(); got != 5*time.Minute {
		t.Errorf("explicit order wait = %s, want 5m", got)
	}
	short := &devbox.RobotProvider{CreateTimeout: 4 * time.Minute}
	if got := short.OrderDeadline(); got <= 0 || got >= 4*time.Minute {
		t.Errorf("order wait under a 4m Create = %s, want positive and shorter", got)
	}
}

// An order Robot never delivers fails with what happened (the order, how long it waited and its
// last status) and says the orphan sweep cancels the server if it is delivered later.
func TestRobotCreateNamesAnUndeliveredOrder(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, standardListings()...)
	robot.with(func() { robot.readyAfter = math.MaxInt })
	p := newRobotProvider(t, robot, box)
	p.OrderTimeout = 50 * time.Millisecond
	spec, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Create(context.Background(), devbox.CreateReq{DevboxID: "11111111-2222-3333-4444-555555555555",
		HostName: "devbox-20261129-a1b2", Spec: spec, HardExpiresAt: testNow.Add(8 * time.Hour), SpendCapUSD: 2.50})
	if err == nil {
		t.Fatal("Create succeeded for an order Robot never delivered")
	}
	for _, want := range []string{"devbox order B20261129-1", "not delivered", `"in process"`, "orphan sweep"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to contain %q", err, want)
		}
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if robot.keyCount() != 0 {
		t.Errorf("the temporary Robot key was left behind")
	}
}

// TestRobotCreateInstallsTheCatalogsActiveImage: with ActiveImage set (the devbox_images
// catalog), Create installs the active image, not the env one; with none active it falls back to
// the env image, and with neither it fails before ordering anything.
func TestRobotCreateInstallsTheCatalogsActiveImage(t *testing.T) {
	t.Parallel()
	const activeSHA = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	for _, tc := range []struct {
		name     string
		active   bool
		envImage bool
		wantSHA  string
		wantPath string
	}{
		{"active wins", true, true, activeSHA, "/devboxes-test/devbox/devbox-ubuntu-26.04-20261204-0123456789ab.tar.zst"},
		{"env fallback", false, true, imageSHA, "/devboxes-test/devbox/devbox-ubuntu-26.04-20261128-abcdef123456.tar.zst"},
		{"neither", false, false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			box := newFakeBox(t)
			robot := newFakeRobot(t, box, standardListings()...)
			p := newRobotProvider(t, robot, box)
			if !tc.envImage {
				p.Image.Key, p.Image.SHA256 = "", ""
			}
			p.ActiveImage = func(context.Context) (string, string, bool, error) {
				if !tc.active {
					return "", "", false, nil
				}
				return "devbox/devbox-ubuntu-26.04-20261204-0123456789ab.tar.zst", activeSHA, true, nil
			}
			spec, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
			if err != nil {
				t.Fatal(err)
			}
			robot.with(func() { robot.reqs = nil })
			_, err = p.Create(context.Background(), devbox.CreateReq{DevboxID: "11111111-2222-3333-4444-555555555555",
				HostName: "devbox-20261204-c0ffee", Spec: spec, HardExpiresAt: testNow.Add(8 * time.Hour), SpendCapUSD: 2.50})
			if tc.wantSHA == "" {
				if err == nil || !strings.Contains(err.Error(), "image") {
					t.Fatalf("Create with no image = %v, want an image error", err)
				}
				if len(robot.calls()) != 0 {
					t.Errorf("robot calls with no image: %v", robot.calls())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			args := shellWords(box.installCmd)
			if got := flagValue(args, "--image-sha256"); got != tc.wantSHA {
				t.Errorf("--image-sha256 = %s, want %s", got, tc.wantSHA)
			}
			img, err := url.Parse(flagValue(args, "--image-url"))
			if err != nil || img.Path != tc.wantPath {
				t.Errorf("image url path = %v (%v), want %s", img, err, tc.wantPath)
			}
		})
	}
}

func TestRobotQuoteCachesMarketProductsAndOrderVerifiesLive(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box,
		nvme(1000006, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000),
		nvme(1000012, "Intel Core i7-8700", 64, 0.195, "FSN1-DC14", 13000),
	)
	now := testNow
	p := newRobotProvider(t, robot, box)
	p.Now = func() time.Time { return now }

	marketListCalls := func() int {
		n := 0
		for _, r := range robot.requests() {
			if r.Method == http.MethodGet && r.Path == "/order/server_market/product" {
				n++
			}
		}
		return n
	}

	// Repeated quotes within TTL hit the in-memory cache without repeat HTTP calls.
	spec1, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
	if err != nil || spec1.ProductID != "1000006" {
		t.Fatalf("first quote = %+v, %v", spec1, err)
	}
	spec2, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
	if err != nil || spec2.ProductID != "1000006" {
		t.Fatalf("cached quote = %+v, %v", spec2, err)
	}
	if got := marketListCalls(); got != 1 {
		t.Fatalf("market list calls within TTL = %d, want 1", got)
	}

	// Advancing past TTL triggers a fresh upstream fetch; concurrent callers coalesce to one call.
	now = now.Add(6 * time.Minute)
	robot.with(func() {
		robot.products[1000005] = nvme(1000005, "Intel Core i7-8700", 64, 0.17, "FSN1-DC14", 13000)
	})
	var wg sync.WaitGroup
	errs := make([]error, 8)
	ids := make([]string, 8)
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
			errs[i], ids[i] = err, s.ProductID
		}(i)
	}
	wg.Wait()
	for i := range 8 {
		if errs[i] != nil || ids[i] != "1000005" {
			t.Fatalf("concurrent quote %d = %q, %v; want 1000005", i, ids[i], errs[i])
		}
	}
	if got := marketListCalls(); got != 2 {
		t.Fatalf("market list calls after coalesced expiry refresh = %d, want 2", got)
	}

	// Errors are never cached: an immediate retry after recovery succeeds at the same timestamp.
	now = now.Add(6 * time.Minute)
	savedPass := p.Robot.Password
	p.Robot.Password = "wrong-password-not-real"
	if _, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8}); err == nil {
		t.Fatal("quote with bad password succeeded")
	}
	p.Robot.Password = savedPass
	if s, err := p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8}); err != nil || s.ProductID != "1000005" {
		t.Fatalf("quote right after error = %+v, %v; errors must not be cached", s, err)
	}

	// Order/Create still verifies live availability even while the cache is warm: if the approved
	// listing sold after Quote cached it, Create checks Robot live and buys a live substitute.
	robot.with(func() {
		delete(robot.products, 1000005)
		delete(robot.products, 1000006)
		robot.reqs = nil
	})
	specApproved := spec1
	ref, err := p.Create(context.Background(), devbox.CreateReq{
		HostName:      "devbox-live-order",
		Spec:          specApproved,
		HardExpiresAt: now.Add(8 * time.Hour),
		SpendCapUSD:   2.50,
	})
	if err != nil {
		t.Fatalf("Create with stale cached listing: %v", err)
	}
	if ref.ProviderInstanceID == "" {
		t.Fatal("Create returned empty instance id")
	}
	if got := marketListCalls(); got != 1 {
		t.Fatalf("Create live substitute lookup made %d market list calls, want 1", got)
	}
	if order := findReq(robot, http.MethodPost, "/order/server_market/transaction"); order.Form.Get("product_id") != "1000012" {
		t.Errorf("ordered %q, want live substitute 1000012", order.Form.Get("product_id"))
	}
}

// A listing that sells while a quote's auction fetch is on its way is not put back in the cache by
// that fetch: the next quote reads the auction again.
func TestRobotQuoteDropsAFetchTheOrderOutdated(t *testing.T) {
	t.Parallel()
	box := newFakeBox(t)
	robot := newFakeRobot(t, box,
		nvme(1000006, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000),
		nvme(1000012, "Intel Core i7-8700", 64, 0.195, "FSN1-DC14", 13000),
	)
	p := newRobotProvider(t, robot, box)
	held := &holdFirstList{next: http.DefaultTransport, read: make(chan struct{}), release: make(chan struct{})}
	p.Robot.HTTP = &http.Client{Transport: held}
	q := devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8}

	type quoted struct {
		spec devbox.Spec
		err  error
	}
	early := make(chan quoted, 1)
	go func() {
		spec, err := p.Quote(context.Background(), q)
		early <- quoted{spec, err}
	}()
	<-held.read // the auction as it was, with 1000006 for sale

	robot.with(func() { delete(robot.products, 1000006) })
	_, err := p.Create(context.Background(), devbox.CreateReq{
		HostName:      "devbox-outdated-fetch",
		Spec:          devbox.Spec{Provider: devbox.ProviderHetznerAuction, ProductID: "1000006", CPUs: 12, RAMGiB: 64, HourlyUSD: usd(0.18)},
		HardExpiresAt: testNow.Add(8 * time.Hour),
		SpendCapUSD:   2.50,
	})
	close(held.release)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if e := <-early; e.err != nil || e.spec.ProductID != "1000006" {
		t.Fatalf("early quote = %+v, %v", e.spec, e.err)
	}
	if spec, err := p.Quote(context.Background(), q); err == nil && spec.ProductID == "1000006" {
		t.Errorf("quoted the sold listing %s from an outdated fetch", spec.ProductID)
	}
}

// holdFirstList holds the first auction listing's answer, once read, until release is closed.
type holdFirstList struct {
	next          http.RoundTripper
	held          atomic.Bool
	read, release chan struct{}
}

func (h *holdFirstList) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := h.next.RoundTrip(r)
	if r.URL.Path == "/order/server_market/product" && h.held.CompareAndSwap(false, true) {
		close(h.read)
		<-h.release
	}
	return res, err
}

// marketWatch is a provider whose listings WatchMarket keeps fresh, on a clock the test moves.
type marketWatch struct {
	p     *devbox.RobotProvider
	robot *fakeRobot
	asked chan *http.Request // one for each listing of the auction, held until let
	let   chan bool          // true lists it, false fails it
	said  chan string        // what the provider logged
	now   atomic.Pointer[time.Time]
}

func watchMarket(t *testing.T, every time.Duration) *marketWatch {
	t.Helper()
	box := newFakeBox(t)
	w := &marketWatch{robot: newFakeRobot(t, box, nvme(1000006, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000)),
		asked: make(chan *http.Request, 100), let: make(chan bool), said: make(chan string, 100)}
	w.p = newRobotProvider(t, w.robot, box)
	w.p.MarketEvery = every
	w.p.Logf = func(format string, args ...any) { w.said <- fmt.Sprintf(format, args...) }
	w.at(testNow)
	w.p.Now = func() time.Time { return *w.now.Load() }
	w.robot.listMarket = func(r *http.Request) bool {
		w.asked <- r
		select {
		case ok := <-w.let:
			return ok
		case <-r.Context().Done():
			return false
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.p.WatchMarket(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select { // with a listing still on its way, too
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("WatchMarket goes on after its context has ended")
		}
	})
	return w
}

func (w *marketWatch) at(now time.Time) { w.now.Store(&now) }

func (w *marketWatch) waitAsked(t *testing.T) {
	t.Helper()
	select {
	case <-w.asked:
	case <-time.After(20 * time.Second):
		t.Fatal("the auction is not being read")
	}
}

// quote is a proposal's quote, which fails rather than wait for a listing the test holds.
func (w *marketWatch) quote(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := w.p.Quote(ctx, devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
	return err
}

// quoted waits for the listing just let go to be kept.
func (w *marketWatch) quoted(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		_, err := w.p.Quote(ctx, devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
		cancel()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
}

// The listings are read again in the background before they are too old, so a quote never waits for
// Hetzner: here every later reading is held while the quotes are made.
func TestQuotesDoNotWaitForTheAuctionWhileItIsWatched(t *testing.T) {
	t.Parallel()
	w := watchMarket(t, 20*time.Millisecond)
	w.waitAsked(t)
	w.let <- true
	w.quoted(t)
	for round := range 3 {
		w.waitAsked(t) // the next reading, on its way
		w.at(testNow.Add(time.Duration(round+1) * 4 * time.Minute))
		if err := w.quote(t); err != nil {
			t.Fatalf("round %d: a quote waited for the auction: %v", round, err)
		}
		w.let <- true // kept as of the clock now, four minutes on
		for deadline := time.Now().Add(20 * time.Second); len(w.asked) == 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the auction is not read again")
			}
		}
	}
}

// A listing that sold clears the listings: they are read again at once, not at the next interval.
func TestTheAuctionIsReadAgainOnceAListingSells(t *testing.T) {
	t.Parallel()
	w := watchMarket(t, time.Hour)
	w.waitAsked(t)
	w.let <- true
	w.quoted(t)
	sold := make(chan error, 1)
	go func() {
		sold <- w.p.CheckListing(context.Background(), devbox.CreateReq{Spec: devbox.Spec{ProductID: "999", HourlyUSD: 1, RAMGiB: 32}, SpendCapUSD: 5,
			HardExpiresAt: testNow.Add(8 * time.Hour)})
	}()
	w.waitAsked(t) // one is CheckListing's own, live, for an equivalent; the other the watch's
	w.waitAsked(t)
	w.let <- true
	w.let <- true
	if err := <-sold; err != nil {
		t.Errorf("CheckListing = %v", err)
	}
	w.quoted(t)
	if n := len(w.asked); n != 0 {
		t.Errorf("read the auction %d times more", n)
	}
}

// When the auction cannot be read in the background, a quote does as it did without the watch: it
// uses what is kept while that is fresh, then reads the auction itself, and says why it cannot.
func TestQuotesReadTheAuctionThemselvesWhenTheWatchFails(t *testing.T) {
	t.Parallel()
	w := watchMarket(t, time.Hour)
	w.waitAsked(t)
	w.let <- false
	select {
	case line := <-w.said:
		if !strings.Contains(line, "could not read the auction") || !strings.Contains(line, "503") {
			t.Errorf("logged %q, want why the auction could not be read", line)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the failure is not logged")
	}
	failed := make(chan error, 1)
	quote := func() {
		_, err := w.p.Quote(context.Background(), devbox.QuoteRequest{MinRAMGiB: 48, MinCPUs: 8})
		failed <- err
	}
	go quote()
	w.waitAsked(t)
	w.let <- false
	var robotErr *devbox.RobotError
	if err := <-failed; !errors.As(err, &robotErr) || robotErr.Status != http.StatusServiceUnavailable {
		t.Errorf("quote = %v, want Hetzner's refusal", err)
	}
	go quote()
	w.waitAsked(t)
	w.let <- true
	if err := <-failed; err != nil {
		t.Errorf("once Hetzner answers: %v", err)
	}
	if err := w.quote(t); err != nil {
		t.Errorf("from what is kept: %v", err)
	}
}

// marketAnswers is Hetzner's auction in memory: it answers each reading with the next status (200
// once they run out) and keeps when it was asked.
type marketAnswers struct {
	mu       sync.Mutex
	start    time.Time
	statuses []int
	asked    []time.Duration // since start
}

func (m *marketAnswers) RoundTrip(r *http.Request) (*http.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := http.StatusOK
	if n := len(m.asked); n < len(m.statuses) {
		status = m.statuses[n]
	}
	m.asked = append(m.asked, time.Since(m.start))
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("[]")), Request: r}, nil
}

func (m *marketAnswers) times() []time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.asked)
}

// watchAnswers watches an auction that answers with statuses, on the test bubble's clock.
func watchAnswers(t *testing.T, statuses ...int) (p *devbox.RobotProvider, m *marketAnswers, stop func(), done chan struct{}) {
	t.Helper()
	m = &marketAnswers{start: time.Now(), statuses: statuses}
	p = &devbox.RobotProvider{
		Robot: &devbox.RobotClient{BaseURL: "http://robot.test", User: robotUser, Password: robotPass, HTTP: &http.Client{Transport: m}},
		Logf:  func(string, ...any) {},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done = make(chan struct{})
	go func() { p.WatchMarket(ctx); close(done) }()
	synctest.Wait()
	return p, m, cancel, done
}

// Hetzner blocks an address that goes on using a login it refuses, and orders and cancellations come
// from the same address. So after a 401 or 403 the watch leaves Hetzner alone for ten minutes, even
// when a sale clears the listings; then it goes on as before.
func TestTheAuctionWatchWaitsTenMinutesWhenHetznerRefusesTheLogin(t *testing.T) {
	t.Parallel()
	for _, refused := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(refused), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				p, m, stop, done := watchAnswers(t, refused, refused, http.StatusOK, http.StatusInternalServerError)
				for minute := 1; minute < 20; minute++ {
					time.Sleep(time.Minute)
					if minute != 10 { // when the watch asks again
						p.ClearMarket()
					}
					synctest.Wait()
				}
				time.Sleep(6 * time.Minute)
				stop()
				<-done
				want := []time.Duration{0, 10 * time.Minute, // refused twice
					20 * time.Minute,                // read, and one reading does for the sales meanwhile
					24 * time.Minute,                // the usual interval; a failure of another kind
					24*time.Minute + 30*time.Second} // is tried again as soon as ever
				if got := m.times(); !slices.Equal(got, want) {
					t.Errorf("asked Hetzner at %v, want %v", got, want)
				}
			})
		})
	}
}

// The wait after a refused login ends at once with the watch.
func TestTheAuctionWatchStopsWhileHetznerRefusesTheLogin(t *testing.T) {
	t.Parallel()
	for _, refused := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(refused), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				_, m, stop, done := watchAnswers(t, refused)
				time.Sleep(5 * time.Minute)
				stopped := time.Now()
				stop()
				<-done
				if waited := time.Since(stopped); waited != 0 {
					t.Errorf("stopped after %s", waited)
				}
				if got := m.times(); len(got) != 1 {
					t.Errorf("asked Hetzner at %v, want once", got)
				}
			})
		})
	}
}

// Any other failure is tried again after 30 seconds, then ever later up to the usual interval, and
// at once when a sale clears the listings.
func TestTheAuctionWatchTriesOtherFailuresAgainSoon(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p, m, stop, done := watchAnswers(t, slices.Repeat([]int{http.StatusInternalServerError}, 7)...)
		time.Sleep(12 * time.Minute)
		p.ClearMarket()
		synctest.Wait()
		stop()
		<-done
		want := []time.Duration{0, 30 * time.Second, 90 * time.Second, 210 * time.Second, 450 * time.Second, 690 * time.Second, 12 * time.Minute}
		if got := m.times(); !slices.Equal(got, want) {
			t.Errorf("asked Hetzner at %v, want %v", got, want)
		}
	})
}

// The reconciler watches its providers' markets while it runs, and stops with them.
func TestTheReconcilerWatchesTheMarket(t *testing.T) {
	t.Parallel()
	f := setup(t)
	box := newFakeBox(t)
	robot := newFakeRobot(t, box, nvme(1000006, "Intel Core i7-8700", 64, 0.18, "FSN1-DC14", 13000))
	asked := make(chan struct{}, 100)
	robot.listMarket = func(*http.Request) bool { asked <- struct{}{}; return true }
	p := newRobotProvider(t, robot, box)
	rec := &devbox.Reconciler{DB: f.d.Owner, Providers: map[string]devbox.Provider{p.Name(): p}, Now: func() time.Time { return testNow }}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { rec.Run(ctx); close(done) }()
	select {
	case <-asked:
	case <-time.After(20 * time.Second):
		t.Error("the auction is not read")
	}
	cancel()
	<-done
}
