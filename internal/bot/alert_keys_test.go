package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/webpush"
)

func countRows(t *testing.T, f *fixture, q string, args ...any) int {
	t.Helper()
	var n int
	if err := f.d.Owner.QueryRow(f.ctx, q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func TestDeviceAlertKeyLifecycleAndDelivery(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Name: "Ops Watch", Slug: "ops-watch", Role: "Watch devices",
		Provider: "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := f.clock.Now()
	expiresAt := now.Add(30 * 24 * time.Hour)
	key, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "garage-ups", expiresAt)
	if err != nil {
		t.Fatalf("CreateAlertKey: %v", err)
	}
	if !strings.HasPrefix(key.Key, AlertKeyPrefix) || !strings.HasPrefix(key.Key, key.Prefix) {
		t.Fatalf("unexpected key format: %+v", key)
	}
	if !key.ExpiresAt.Equal(expiresAt) || key.DeviceName != "garage-ups" {
		t.Fatalf("unexpected key metadata: %+v", key)
	}

	// Cross-account creation/revocation refused.
	if _, err := f.s.CreateAlertKey(f.ctx, f.bob, b.ID, "stolen", expiresAt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob CreateAlertKey on ann's bot = %v, want ErrNotFound", err)
	}
	if _, err := f.s.RevokeAlertKey(f.ctx, f.bob, b.ID, key.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bob RevokeAlertKey on ann's bot = %v, want ErrNotFound", err)
	}

	// Send alert with zero hosts online: succeeds, creates notification_events, starts NO turn or run.
	auth, err := f.s.AuthenticateAlertKey(f.ctx, key.Key)
	if err != nil {
		t.Fatalf("AuthenticateAlertKey: %v", err)
	}
	res, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID:      "ups-001-before",
		Title:   "Utility power lost",
		Body:    "On battery backup: 18 minutes left (42% load).",
		Urgency: UrgencyUrgent,
	})
	if err != nil {
		t.Fatalf("SendDeviceAlert: %v", err)
	}
	if res.Replayed || res.EventID == 0 || res.BotSlug != "ops-watch" || res.DeviceName != "garage-ups" || res.Urgency != UrgencyUrgent {
		t.Fatalf("unexpected result: %+v", res)
	}

	// Verify notification_events row and push payload.
	var kind, convID, convTitle, title, body, link, tag, urgency string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT kind, conversation_id, conversation_title, title, body, url, tag, urgency
		FROM notification_events WHERE id = $1`, res.EventID).
		Scan(&kind, &convID, &convTitle, &title, &body, &link, &tag, &urgency); err != nil {
		t.Fatalf("read notification_events: %v", err)
	}
	if kind != "bot_alert" || convID != "bot-"+b.ID || convTitle != "Ops Watch" || link != "/bots/ops-watch" || tag != "bot-"+b.ID || urgency != "urgent" {
		t.Fatalf("unexpected notification row: kind=%q conv=%q title=%q link=%q tag=%q urgency=%q", kind, convID, convTitle, link, tag, urgency)
	}
	if !strings.Contains(title, "garage-ups") || !strings.Contains(title, "Utility power lost") {
		t.Fatalf("title %q must identify device garage-ups and alert title", title)
	}
	if body != "On battery backup: 18 minutes left (42% load)." {
		t.Fatalf("body = %q", body)
	}
	f.push.mu.Lock()
	pushCount := len(f.push.msgs)
	lastPush := f.push.msgs[pushCount-1]
	f.push.mu.Unlock()
	if pushCount != 1 || lastPush.URL != "/bots/ops-watch" || !lastPush.SuppressAndroidBrowserIfSSE {
		t.Fatalf("unexpected push: count=%d msg=%+v", pushCount, lastPush)
	}

	// Verify NO turn or workflow run was started, and raw key is nowhere in notification_events.
	if n := countRows(t, f, `SELECT count(*) FROM bot_turns WHERE bot_id = $1`, b.ID); n != 0 {
		t.Fatalf("expected 0 bot_turns, got %d", n)
	}
	if n := countRows(t, f, `SELECT count(*) FROM workflow_runs`); n != 0 {
		t.Fatalf("expected 0 workflow_runs, got %d", n)
	}
	if strings.Contains(title, key.Key) || strings.Contains(body, key.Key) {
		t.Fatal("raw key appeared in notice")
	}

	// Verify last_used_at was updated.
	var lastUsed *time.Time
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT last_used_at FROM bot_alert_keys WHERE id = $1`, key.ID).Scan(&lastUsed); err != nil {
		t.Fatal(err)
	}
	if lastUsed == nil || !lastUsed.Equal(now) {
		t.Fatalf("last_used_at = %v, want %v", lastUsed, now)
	}

	// Duplicate id returns first result and sends nothing twice.
	f.clock.Add(10 * time.Second)
	res2, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID:      "ups-001-before",
		Title:   "Utility power lost",
		Body:    "On battery backup: 18 minutes left (42% load).",
		Urgency: UrgencyUrgent,
	})
	if err != nil {
		t.Fatalf("replay SendDeviceAlert: %v", err)
	}
	if !res2.Replayed || res2.EventID != res.EventID || !res2.CreatedAt.Equal(res.CreatedAt) {
		t.Fatalf("unexpected replay result: %+v (first: %+v)", res2, res)
	}
	f.push.mu.Lock()
	pushCount = len(f.push.msgs)
	f.push.mu.Unlock()
	if pushCount != 1 {
		t.Fatalf("push count after replay = %d, want 1", pushCount)
	}
	if n := countRows(t, f, `SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
		t.Fatalf("notification_events count = %d, want 1", n)
	}

	// Making and revoking a key are each on the audit log once, without the key.
	for range 2 {
		if _, err := f.s.RevokeAlertKey(f.ctx, f.ann, b.ID, key.ID); err != nil {
			t.Fatal(err)
		}
	}
	for _, action := range []string{"bot_alert_key.create", "bot_alert_key.revoke"} {
		if n := f.scalar(`SELECT count(*) FROM audit_events WHERE account_id = $1 AND action = $2 AND object_id = $3
			AND summary->>'device_name' = 'garage-ups' AND summary->>'bot_id' = $4`, f.ann, action, key.ID, b.ID); n != 1 {
			t.Errorf("%s is on the audit log %d times, want once", action, n)
		}
	}
	if n := f.scalar(`SELECT count(*) FROM audit_events WHERE position($1 in summary::text) > 0`, key.Key); n != 0 {
		t.Errorf("the raw key is in %d audit rows", n)
	}
}

func TestDeviceAlertConcurrentIdempotency(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Name: "Ops Watch", Slug: "ops-watch",
		Provider: "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
	})
	if err != nil {
		t.Fatal(err)
	}
	key, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "garage-ups", f.clock.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := f.s.AuthenticateAlertKey(f.ctx, key.Key)
	if err != nil {
		t.Fatal(err)
	}

	const workers = 6
	start := make(chan struct{})
	results := make([]DeviceAlertResult, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	var freshCount atomic.Int32
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			r, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
				ID:      "concurrent-same-id",
				Title:   "Generator starting",
				Body:    "Transfer switch moving to generator.",
				Urgency: UrgencyNormal,
			})
			results[idx], errs[idx] = r, err
			if err == nil && !r.Replayed {
				freshCount.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	var eventID int64
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d err: %v", i, errs[i])
		}
		if eventID == 0 {
			eventID = results[i].EventID
		} else if results[i].EventID != eventID {
			t.Fatalf("worker %d eventID=%d, want %d", i, results[i].EventID, eventID)
		}
	}
	if freshCount.Load() != 1 {
		t.Fatalf("fresh deliveries = %d, want 1", freshCount.Load())
	}
	f.push.mu.Lock()
	pushCount := len(f.push.msgs)
	f.push.mu.Unlock()
	if pushCount != 1 {
		t.Fatalf("push count = %d, want 1", pushCount)
	}
	if n := countRows(t, f, `SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
		t.Fatalf("notification_events count = %d, want 1", n)
	}
}

func TestDeviceAlertValidationRateLimitExpiryRevocationAndArchivedBot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Name: "Ops Watch", Slug: "ops-watch",
		Provider: "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Bad device names rejected.
	for _, badName := range []string{"", "   ", "<b>ups</b>", "https://example.com", "a\nb", strings.Repeat("a", MaxAlertDeviceNameRunes+1)} {
		if _, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, badName, f.clock.Now().Add(time.Hour)); err == nil {
			t.Errorf("CreateAlertKey accepted bad device name %q", badName)
		}
	}

	key, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "rack-sensor", f.clock.Now().Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := f.s.AuthenticateAlertKey(f.ctx, key.Key)
	if err != nil {
		t.Fatal(err)
	}

	// Validation: urgency outside normal/urgent, bad lengths, markup/links in title or body.
	badReqs := []DeviceAlertRequest{
		{ID: "", Title: "ok", Body: "ok", Urgency: "normal"},
		{ID: "id with space", Title: "ok", Body: "ok", Urgency: "normal"},
		{ID: strings.Repeat("x", MaxAlertIDRunes+1), Title: "ok", Body: "ok", Urgency: "normal"},
		{ID: "t1", Title: "", Body: "ok", Urgency: "normal"},
		{ID: "t2", Title: strings.Repeat("a", MaxAlertTitleRunes+1), Body: "ok", Urgency: "normal"},
		{ID: "t3", Title: "ok", Body: strings.Repeat("a", MaxAlertBodyRunes+1), Urgency: "normal"},
		{ID: "u1", Title: "ok", Body: "ok", Urgency: ""},
		{ID: "u2", Title: "ok", Body: "ok", Urgency: "low"},
		{ID: "u3", Title: "ok", Body: "ok", Urgency: "high"},
		{ID: "u4", Title: "ok", Body: "ok", Urgency: "critical"},
		{ID: "m1", Title: "<b>Power</b> lost", Body: "ok", Urgency: "normal"},
		{ID: "m2", Title: "ok", Body: "See <a href=\"https://example.com\">status</a>", Urgency: "normal"},
		{ID: "m3", Title: "ok", Body: "Click [here](https://example.com)", Urgency: "normal"},
		{ID: "m4", Title: "ok", Body: "Visit https://example.com/alert", Urgency: "normal"},
		{ID: "m5", Title: "ok", Body: "Visit www.example.com", Urgency: "normal"},
		{ID: "m6", Title: "**Urgent** check", Body: "ok", Urgency: "normal"},
		{ID: "m7", Title: "ok", Body: "Run `rm -rf`", Urgency: "normal"},
		{ID: "m8", Title: "ok", Body: "# Heading", Urgency: "normal"},
	}
	for _, req := range badReqs {
		if _, err := f.s.SendDeviceAlert(f.ctx, auth, req); err == nil {
			t.Errorf("SendDeviceAlert accepted invalid request %+v", req)
		}
	}

	// Rate limit: AlertBurstLimit succeed, next distinct id returns AlertRateLimitError,
	// while replaying an already-accepted id still succeeds.
	for i := range AlertBurstLimit {
		_, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
			ID:      fmt.Sprintf("burst-%d", i),
			Title:   fmt.Sprintf("Check %d (temp 42C > 40C)", i),
			Body:    "Sensor rack_1_temp reported 42C.",
			Urgency: UrgencyNormal,
		})
		if err != nil {
			t.Fatalf("burst %d failed: %v", i, err)
		}
	}
	var rlErr *AlertRateLimitError
	_, err = f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID: "burst-over", Title: "Too many", Body: "Over limit", Urgency: UrgencyNormal,
	})
	if !errors.As(err, &rlErr) || rlErr.RetryAfter <= 0 {
		t.Fatalf("over burst limit err = %v, want *AlertRateLimitError", err)
	}
	// Replaying burst-0 still succeeds even while rate-limited!
	if r, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID: "burst-0", Title: "Check 0", Body: "Retry", Urgency: UrgencyNormal,
	}); err != nil || !r.Replayed {
		t.Fatalf("replay while rate-limited: r=%+v err=%v", r, err)
	}

	// Advance past burst window: allowed again.
	f.clock.Add(AlertBurstWindow + time.Second)
	if _, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID: "after-window", Title: "Recovered", Body: "Temp normal.", Urgency: UrgencyNormal,
	}); err != nil {
		t.Fatalf("after burst window: %v", err)
	}

	// Unknown, expired, and revoked keys all return ErrAlertKeyInvalid.
	if _, err := f.s.AuthenticateAlertKey(f.ctx, "ibak_unknown_key"); !errors.Is(err, ErrAlertKeyInvalid) {
		t.Fatalf("unknown key err = %v, want ErrAlertKeyInvalid", err)
	}
	expKey, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "short-lived", f.clock.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Add(2 * time.Minute)
	if _, err := f.s.AuthenticateAlertKey(f.ctx, expKey.Key); !errors.Is(err, ErrAlertKeyInvalid) {
		t.Fatalf("expired key err = %v, want ErrAlertKeyInvalid", err)
	}
	revoked, err := f.s.RevokeAlertKey(f.ctx, f.ann, b.ID, key.ID)
	if err != nil || !revoked {
		t.Fatalf("RevokeAlertKey: revoked=%v err=%v", revoked, err)
	}
	if _, err := f.s.AuthenticateAlertKey(f.ctx, key.Key); !errors.Is(err, ErrAlertKeyInvalid) {
		t.Fatalf("revoked key err = %v, want ErrAlertKeyInvalid", err)
	}

	// Archiving a bot revokes its alert keys in the same transaction; creating a new key is refused.
	key2, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "active-before-archive", f.clock.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.Delete(f.ctx, f.ann, Owner("ann"), b.ID); err != nil {
		t.Fatalf("archive bot: %v", err)
	}
	if _, err := f.s.AuthenticateAlertKey(f.ctx, key2.Key); !errors.Is(err, ErrAlertKeyInvalid) {
		t.Fatalf("archived bot key err = %v, want ErrAlertKeyInvalid (revoked on archive)", err)
	}
	if _, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "after-archive", f.clock.Now().Add(24*time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateAlertKey on archived bot = %v, want ErrNotFound", err)
	}
}

func TestDeviceAlertArchiveAndUndoKeepsKeysRevoked(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Name: "Ops Watch", Slug: "ops-watch",
		Provider: "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
	})
	if err != nil {
		t.Fatal(err)
	}
	key, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "garage-ups", f.clock.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	var before, proposed, after []byte
	if err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		var err error
		_, before, proposed, err = f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_delete", b.ID, "", nil)
		if err != nil {
			return err
		}
		var stale bool
		_, after, stale, err = f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_delete", b.ID, before, proposed)
		if err != nil {
			return err
		}
		if stale {
			return errors.New("unexpected stale proposal")
		}
		return nil
	}); err != nil {
		t.Fatalf("apply bot_delete proposal: %v", err)
	}

	if _, err := f.s.AuthenticateAlertKey(f.ctx, key.Key); !errors.Is(err, ErrAlertKeyInvalid) {
		t.Fatalf("after archive AuthenticateAlertKey = %v, want ErrAlertKeyInvalid", err)
	}

	// Undo the archive: the bot is live again, but its old alert key stays permanently revoked.
	if err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		_, err := f.s.UndoProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_delete", b.ID, before, after)
		return err
	}); err != nil {
		t.Fatalf("undo bot_delete proposal: %v", err)
	}
	if _, err := f.s.Get(f.ctx, f.ann, b.ID); err != nil {
		t.Fatalf("bot not restored after undo: %v", err)
	}
	if _, err := f.s.AuthenticateAlertKey(f.ctx, key.Key); !errors.Is(err, ErrAlertKeyInvalid) {
		t.Fatalf("after undo archive AuthenticateAlertKey = %v, want ErrAlertKeyInvalid", err)
	}
	// Even a cached AlertKeyAuth from before archive must fail SendDeviceAlert with ErrAlertKeyInvalid.
	if _, err := f.s.SendDeviceAlert(f.ctx, AlertKeyAuth{
		AccountID: f.ann, KeyID: key.ID, BotID: b.ID, BotSlug: b.Slug, BotName: b.Name, DeviceName: key.DeviceName,
	}, DeviceAlertRequest{
		ID: "after-undo", Title: "Test", Body: "Should stay revoked.", Urgency: UrgencyUrgent,
	}); !errors.Is(err, ErrAlertKeyInvalid) {
		t.Fatalf("after undo archive SendDeviceAlert = %v, want ErrAlertKeyInvalid", err)
	}
}

func TestDeviceAlertConcurrentRevokeAndSend(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Name: "Ops Watch", Slug: "ops-watch",
		Provider: "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Run multiple rounds of concurrent SendDeviceAlert and RevokeAlertKey to catch lock-order deadlocks.
	for round := range 8 {
		key, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, fmt.Sprintf("device-%d", round), f.clock.Now().Add(24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		auth, err := f.s.AuthenticateAlertKey(f.ctx, key.Key)
		if err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		const senders = 4
		sendErrs := make([]error, senders)
		var revokeOK bool
		var revokeErr error

		for i := range senders {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, sendErrs[idx] = f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
					ID:      fmt.Sprintf("r%d-s%d", round, idx),
					Title:   "Concurrent check",
					Body:    "Checking lock ordering.",
					Urgency: UrgencyNormal,
				})
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			revokeOK, revokeErr = f.s.RevokeAlertKey(f.ctx, f.ann, b.ID, key.ID)
		}()

		close(start)
		wg.Wait()

		if revokeErr != nil || !revokeOK {
			t.Fatalf("round %d RevokeAlertKey: ok=%v err=%v", round, revokeOK, revokeErr)
		}
		for i, serr := range sendErrs {
			if serr != nil && !errors.Is(serr, ErrAlertKeyInvalid) {
				t.Fatalf("round %d sender %d unexpected error: %v", round, i, serr)
			}
		}

		// After revoke has committed, every subsequent alert and auth MUST fail with ErrAlertKeyInvalid.
		if _, err := f.s.AuthenticateAlertKey(f.ctx, key.Key); !errors.Is(err, ErrAlertKeyInvalid) {
			t.Fatalf("round %d post-revoke auth = %v, want ErrAlertKeyInvalid", round, err)
		}
		if _, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
			ID: fmt.Sprintf("r%d-after", round), Title: "Late alert", Body: "Must fail.", Urgency: UrgencyUrgent,
		}); !errors.Is(err, ErrAlertKeyInvalid) {
			t.Fatalf("round %d post-revoke send = %v, want ErrAlertKeyInvalid", round, err)
		}
	}
}

func TestDeviceAlertConcurrentArchiveAndSendNoDeadlock(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// Multiple rounds of concurrent SendDeviceAlert and Delete (archiveBot) must never deadlock (40P01).
	for round := range 8 {
		b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
			Name: fmt.Sprintf("Ops Watch %d", round), Slug: fmt.Sprintf("ops-watch-arch-%d", round),
			Provider: "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
		})
		if err != nil {
			t.Fatal(err)
		}
		key, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, fmt.Sprintf("ups-%d", round), f.clock.Now().Add(24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		auth, err := f.s.AuthenticateAlertKey(f.ctx, key.Key)
		if err != nil {
			t.Fatal(err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		const senders = 4
		sendErrs := make([]error, senders)
		var archiveErr error

		for i := range senders {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				_, sendErrs[idx] = f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
					ID:      fmt.Sprintf("arch-r%d-s%d", round, idx),
					Title:   "Concurrent archive check",
					Body:    "Checking lock ordering against archiveBot.",
					Urgency: UrgencyUrgent,
				})
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			archiveErr = f.s.Delete(f.ctx, f.ann, Owner("ann"), b.ID)
		}()

		close(start)
		wg.Wait()

		if archiveErr != nil {
			t.Fatalf("round %d archive error (possible deadlock): %v", round, archiveErr)
		}
		for i, serr := range sendErrs {
			if serr != nil && !errors.Is(serr, ErrAlertKeyInvalid) && !errors.Is(serr, ErrAlertBotUnavailable) {
				t.Fatalf("round %d sender %d unexpected error (possible deadlock): %v", round, i, serr)
			}
		}
		if _, err := f.s.AuthenticateAlertKey(f.ctx, key.Key); !errors.Is(err, ErrAlertKeyInvalid) {
			t.Fatalf("round %d post-archive auth = %v, want ErrAlertKeyInvalid", round, err)
		}
	}
}

func TestDeviceAlertConcurrentCreateArchiveAndUndoLeavesNoLiveKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	// Multiple rounds of concurrent CreateAlertKey and bot_delete proposal apply, followed by undo,
	// must never leave an active key that authenticates after undo.
	for round := range 8 {
		b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
			Name: fmt.Sprintf("Ops Watch C%d", round), Slug: fmt.Sprintf("ops-watch-create-%d", round),
			Provider: "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Prepare the bot_delete proposal snapshot before racing ApplyProposalTx against CreateAlertKey.
		var before, proposed []byte
		if err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
			var perr error
			_, before, proposed, perr = f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_delete", b.ID, "", nil)
			return perr
		}); err != nil {
			t.Fatalf("round %d prepare bot_delete: %v", round, err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		const creators = 4
		createdKeys := make([]AlertKey, creators)
		createErrs := make([]error, creators)
		var after []byte
		var applyErr error

		for i := range creators {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				createdKeys[idx], createErrs[idx] = f.s.CreateAlertKey(
					f.ctx, f.ann, b.ID, fmt.Sprintf("dev-%d-%d", round, idx), f.clock.Now().Add(24*time.Hour),
				)
			}(i)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			applyErr = pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
				var stale bool
				var err error
				_, after, stale, err = f.s.ApplyProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_delete", b.ID, before, proposed)
				if err != nil {
					return err
				}
				if stale {
					return errors.New("unexpected stale proposal")
				}
				return nil
			})
		}()

		close(start)
		wg.Wait()

		if applyErr != nil {
			t.Fatalf("round %d apply bot_delete: %v", round, applyErr)
		}
		for i, cerr := range createErrs {
			if cerr != nil && !errors.Is(cerr, ErrNotFound) {
				t.Fatalf("round %d creator %d unexpected error: %v", round, i, cerr)
			}
		}

		// Undo the archive so the bot is live again.
		if err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
			_, err := f.s.UndoProposalTx(f.ctx, tx, f.ann, "account:ann", "bot_delete", b.ID, before, after)
			return err
		}); err != nil {
			t.Fatalf("round %d undo bot_delete: %v", round, err)
		}

		// Every key created during the race MUST have been revoked by archiveBot and stay invalid after undo.
		for i, k := range createdKeys {
			if k.Key == "" {
				continue
			}
			if _, err := f.s.AuthenticateAlertKey(f.ctx, k.Key); !errors.Is(err, ErrAlertKeyInvalid) {
				t.Fatalf("round %d creator %d key survived archive+undo: err=%v, want ErrAlertKeyInvalid", round, i, err)
			}
		}
	}
}

type blockingPusher struct {
	started   chan struct{}
	release   chan struct{}
	mu        sync.Mutex
	calls     int
	ctxErr    error
	completed bool
}

func (p *blockingPusher) SendAccount(ctx context.Context, _ int64, _ webpush.Message) (int, int, error) {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.mu.Unlock()
	if first {
		close(p.started)
		<-p.release
	}
	p.mu.Lock()
	p.ctxErr = ctx.Err()
	p.completed = true
	p.mu.Unlock()
	return 1, 0, ctx.Err()
}

func TestDeviceAlertPushSurvivesCallerCancel(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	bp := &blockingPusher{started: make(chan struct{}), release: make(chan struct{})}
	f.s.Push = bp

	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Name: "Ops Watch", Slug: "ops-watch",
		Provider: "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
	})
	if err != nil {
		t.Fatal(err)
	}
	key, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "garage-ups", f.clock.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := f.s.AuthenticateAlertKey(f.ctx, key.Key)
	if err != nil {
		t.Fatal(err)
	}

	reqCtx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	var firstRes DeviceAlertResult
	var firstErr error
	go func() {
		defer close(done)
		firstRes, firstErr = f.s.SendDeviceAlert(reqCtx, auth, DeviceAlertRequest{
			ID: "drop-mid-push", Title: "Power lost", Body: "Switching to UPS.", Urgency: UrgencyUrgent,
		})
	}()

	<-bp.started
	cancel()
	close(bp.release)
	<-done

	if firstErr != nil {
		t.Fatalf("SendDeviceAlert after mid-push cancel: %v", firstErr)
	}
	bp.mu.Lock()
	ctxErr, completed, calls := bp.ctxErr, bp.completed, bp.calls
	bp.mu.Unlock()
	if !completed || ctxErr != nil || calls != 1 {
		t.Fatalf("push did not survive caller cancel: completed=%v ctxErr=%v calls=%d", completed, ctxErr, calls)
	}

	// Retry with same id returns Replayed=true without a duplicate push.
	retryRes, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID: "drop-mid-push", Title: "Power lost", Body: "Switching to UPS.", Urgency: UrgencyUrgent,
	})
	if err != nil {
		t.Fatalf("retry SendDeviceAlert: %v", err)
	}
	if !retryRes.Replayed || retryRes.EventID != firstRes.EventID {
		t.Fatalf("retry = %+v, want Replayed=true EventID=%d", retryRes, firstRes.EventID)
	}
	bp.mu.Lock()
	calls = bp.calls
	bp.mu.Unlock()
	if calls != 1 {
		t.Fatalf("push calls after retry = %d, want 1", calls)
	}
}

func TestDeviceAlertNotifyPolicyAndQuietHours(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// 23:00 UTC is inside quiet hours 22:00-07:00 UTC.
	f.clock = &clock{t: time.Date(2026, 12, 23, 23, 0, 0, 0, time.UTC)}
	f.s.Now = f.clock.Now

	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Name: "Ops Watch", Slug: "ops-watch", NotifyPolicy: NotifyAll,
		QuietHours: &QuietHours{Start: "22:00", End: "07:00", TZ: "UTC"},
		Provider:   "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
	})
	if err != nil {
		t.Fatal(err)
	}
	key, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "garage-ups", f.clock.Now().Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := f.s.AuthenticateAlertKey(f.ctx, key.Key)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Quiet hours active + normal urgency -> held back (409), id not consumed, no event, no push.
	_, err = f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID: "quiet-normal-1", Title: "Routine check", Body: "Battery at 95%.", Urgency: UrgencyNormal,
	})
	if Status(err) != 409 || !strings.Contains(err.Error(), "quiet hours") {
		t.Fatalf("quiet + normal err = %v (status=%d), want 409 quiet hours", err, Status(err))
	}
	if n := countRows(t, f, `SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
		t.Fatalf("expected 0 notification_events, got %d", n)
	}
	if n := countRows(t, f, `SELECT count(*) FROM bot_alert_deliveries WHERE key_id = $1`, key.ID); n != 0 {
		t.Fatalf("expected 0 bot_alert_deliveries, got %d", n)
	}
	f.push.mu.Lock()
	pushCount := len(f.push.msgs)
	f.push.mu.Unlock()
	if pushCount != 0 {
		t.Fatalf("expected 0 pushes during quiet hours, got %d", pushCount)
	}

	// 2. Quiet hours active + urgent urgency -> allowed and sent.
	urgRes, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID: "quiet-urgent-1", Title: "Utility power lost", Body: "On battery.", Urgency: UrgencyUrgent,
	})
	if err != nil || urgRes.Replayed || urgRes.EventID == 0 {
		t.Fatalf("quiet + urgent: res=%+v err=%v", urgRes, err)
	}

	// After quiet hours end (08:00 UTC), retrying the SAME unconsumed normal id succeeds.
	f.clock.Add(9 * time.Hour)
	afterQuiet, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID: "quiet-normal-1", Title: "Routine check", Body: "Battery at 95%.", Urgency: UrgencyNormal,
	})
	if err != nil || afterQuiet.Replayed || afterQuiet.EventID == 0 {
		t.Fatalf("retry same id after quiet hours: res=%+v err=%v", afterQuiet, err)
	}

	// 3. notify_policy = urgent_only + normal urgency -> held back (409), id and rate limit not consumed.
	urgentOnly := NotifyUrgentOnly
	if _, err := f.s.Update(f.ctx, f.ann, Owner("ann"), b.ID, Patch{NotifyPolicy: &urgentOnly}); err != nil {
		t.Fatal(err)
	}
	for range AlertBurstLimit + 2 {
		_, err = f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
			ID: "policy-normal-1", Title: "Info", Body: "Routine.", Urgency: UrgencyNormal,
		})
		if Status(err) != 409 || !strings.Contains(err.Error(), "notify policy") {
			t.Fatalf("urgent_only + normal err = %v (status=%d), want 409 notify policy", err, Status(err))
		}
	}
	// Rate limit was not charged by held-back alerts: an urgent alert still succeeds.
	if _, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID: "policy-urgent-ok", Title: "Critical power event", Body: "Generator failed.", Urgency: UrgencyUrgent,
	}); err != nil {
		t.Fatalf("urgent_only + urgent failed: %v", err)
	}

	// 4. notify_policy = none + urgent urgency -> held back (409), id not consumed.
	nonePolicy := NotifyNone
	if _, err := f.s.Update(f.ctx, f.ann, Owner("ann"), b.ID, Patch{NotifyPolicy: &nonePolicy}); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
		ID: "policy-none-1", Title: "Power lost", Body: "On battery.", Urgency: UrgencyUrgent,
	})
	if Status(err) != 409 || !strings.Contains(err.Error(), "notify policy") {
		t.Fatalf("none + urgent err = %v (status=%d), want 409 notify policy", err, Status(err))
	}
	if n := countRows(t, f, `SELECT count(*) FROM bot_alert_deliveries WHERE key_id = $1 AND idempotency_key = 'policy-none-1'`, key.ID); n != 0 {
		t.Fatalf("policy-none-1 should not be stored in bot_alert_deliveries")
	}
}

func TestDeviceAlertPlainTextValidation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	b, err := f.s.Create(f.ctx, f.ann, Owner("ann"), Spec{
		Name: "Ops Watch", Slug: "ops-watch",
		Provider: "claude", Model: "m", BGProvider: "claude", BGModel: "m", Runtime: RuntimePaseo,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Reject links, bare domains, emails, markup, and hidden Unicode chars in deviceName.
	for _, badDevice := range []string{
		"example.com",
		"foo.example.com",
		"me@example.com",
		"https://example.com",
		"-https://example.com",
		".https://example.com",
		"+https://example.com",
		"1https://example.com",
		"//example.com",
		"rack\u202e1",
		"rack\u200bups",
		"rack\ufeffups",
		"rack\u2028ups",
		"rack\u2029ups",
		"_ups_",
		"- ups",
		"a | b",
	} {
		if _, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, badDevice, f.clock.Now().Add(time.Hour)); err == nil {
			t.Errorf("CreateAlertKey accepted bad deviceName %q", badDevice)
		}
	}

	key, err := f.s.CreateAlertKey(f.ctx, f.ann, b.ID, "garage-ups (main)", f.clock.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatalf("CreateAlertKey valid deviceName: %v", err)
	}
	auth, err := f.s.AuthenticateAlertKey(f.ctx, key.Key)
	if err != nil {
		t.Fatal(err)
	}

	// Harmless prose that MUST be accepted.
	goodCases := []struct {
		id, title, body string
	}{
		{"ok-data", "Data sync check", "data: 42 rows"},
		{"ok-file", "Error: file: missing", "Error: file: missing in /var/log/ups_status (load 1.25, temp 42.5C > 40.0C, v1.2.3)"},
		{"ok-prose", "Battery at 18% - switching to UPS_1", "Remaining: 18 min\nLoad: 42% (240W)"},
	}
	for _, tc := range goodCases {
		if _, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
			ID: tc.id, Title: tc.title, Body: tc.body, Urgency: UrgencyNormal,
		}); err != nil {
			t.Errorf("SendDeviceAlert rejected harmless prose %+v: %v", tc, err)
		}
	}

	// Links, domains, emails, Markdown markup, and hidden Unicode chars that MUST be rejected.
	badInputs := []struct {
		label, title, body string
	}{
		{"generic-scheme", "Check", "Open custom+app://action"},
		{"prefixed-dash-scheme-title", "-https://example.com", "ok"},
		{"prefixed-dot-scheme-title", ".https://example.com", "ok"},
		{"prefixed-plus-scheme-title", "+https://example.com", "ok"},
		{"prefixed-digit-scheme-title", "1https://example.com", "ok"},
		{"prefixed-dash-scheme-body", "Check", "-https://example.com"},
		{"prefixed-dot-scheme-body", "Check", ".https://example.com"},
		{"prefixed-plus-scheme-body", "Check", "+https://example.com"},
		{"prefixed-digit-scheme-body", "Check", "1https://example.com"},
		{"ftp-scheme", "Check", "See ftp://files.example.com/a"},
		{"ssh-scheme", "Check", "Run ssh://host.example.com"},
		{"file-triple-slash", "Check", "Read file:///etc/passwd"},
		{"file-single-slash", "Check", "Read file:/etc/passwd"},
		{"proto-relative-start", "//example.com/login", "ok"},
		{"proto-relative-body", "Check", "Visit //example.com/login"},
		{"bare-domain-path", "Check", "Go to example.com/login"},
		{"bare-subdomain", "Check", "Host foo.example.com down"},
		{"email", "Check", "Contact me@example.com"},
		{"data-uri-html", "Check", "data:text/html,<script>alert(1)</script>"},
		{"data-uri-base64", "Check", "data:;base64,SGVsbG8="},
		{"data-uri-comma", "Check", "data:,hello"},
		{"tel-uri", "Check", "Call tel:+15551234567"},
		{"sms-uri", "Check", "Text sms:+15551234567"},
		{"mailto-uri", "Check", "Send mailto:ops@example.com"},
		{"javascript-uri", "Check", "Run javascript:alert(1)"},
		{"vbscript-uri", "Check", "Run vbscript:msgbox(1)"},
		{"md-underscore-italic", "Check _this_ now", "ok"},
		{"md-ref-link", "Check", "See [status][1]"},
		{"md-ref-def", "Check", "[1]: /other"},
		{"md-dash-list", "Check", "- item one"},
		{"md-star-list", "Check", "* item one"},
		{"md-table", "Check", "| a | b |"},
		{"rlo-title", "Power \u202elost", "ok"},
		{"zwsp-title", "Power\u200blost", "ok"},
		{"bom-body", "Check", "\ufeffPower lost"},
		{"zl-body", "Check", "Line 1\u2028Line 2"},
		{"zp-body", "Check", "Para 1\u2029Para 2"},
		{"ctrl-bel-body", "Check", "Beep\x07now"},
	}
	for i, tc := range badInputs {
		if _, err := f.s.SendDeviceAlert(f.ctx, auth, DeviceAlertRequest{
			ID: fmt.Sprintf("bad-%d", i), Title: tc.title, Body: tc.body, Urgency: UrgencyNormal,
		}); err == nil {
			t.Errorf("SendDeviceAlert accepted %s (title=%q body=%q)", tc.label, tc.title, tc.body)
		}
	}
}
