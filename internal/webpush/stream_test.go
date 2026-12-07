package webpush_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/webpush"
)

func TestRecordEventAndRLS(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	accts := accounts.New(d.Owner, roles)
	a1, err := accts.Create(ctx, "alice", "password-twelve-chars")
	if err != nil {
		t.Fatal(err)
	}
	a2, err := accts.Create(ctx, "bob", "password-twelve-chars")
	if err != nil {
		t.Fatal(err)
	}

	changes := fleet.NewChanges(d.Owner)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go changes.Run(runCtx)
	changes.Ready(ctx)

	wake, stop := changes.Subscribe(fleet.NotificationsTopic(a1.ID))
	defer stop()

	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	id, err := webpush.RecordEvent(ctx, d.Owner, a1.ID, webpush.NotificationEvent{
		Kind:              "workflow_ask",
		ConversationID:    "workflow-11111111-1111-1111-1111-111111111111",
		ConversationTitle: "Fix the build",
		Title:             "Fix the build needs you",
		Body:              "Which branch?",
		URL:               "/workflow-runs/11111111-1111-1111-1111-111111111111#reply",
		Tag:               "workflow-11111111-1111-1111-1111-111111111111",
		CreatedAt:         now,
	})
	if err != nil || id <= 0 {
		t.Fatalf("RecordEvent: id=%d err=%v", id, err)
	}

	select {
	case <-wake:
	case <-time.After(3 * time.Second):
		t.Fatal("expected fleet notification wake on RecordEvent")
	}

	r1, err := accts.Reader(ctx, a1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := accts.Reader(ctx, a2)
	if err != nil {
		t.Fatal(err)
	}
	var c1, c2 int
	if err := r1.QueryRow(ctx, `SELECT count(*) FROM notification_events`).Scan(&c1); err != nil {
		t.Fatal(err)
	}
	if err := r2.QueryRow(ctx, `SELECT count(*) FROM notification_events`).Scan(&c2); err != nil {
		t.Fatal(err)
	}
	if c1 != 1 || c2 != 0 {
		t.Fatalf("RLS counts: alice=%d bob=%d, want 1 and 0", c1, c2)
	}
}

func TestAndroidStreamClientSuppressesAndroidWebPushOnly(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	accts := accounts.New(d.Owner, roles)
	a1, err := accts.Create(ctx, "alice", "password-twelve-chars")
	if err != nil {
		t.Fatal(err)
	}

	pubB64, privB64, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := webpush.ParseVAPID(pubB64, privB64, "mailto:alerts@example.com")
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var hitPaths []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hitPaths = append(hitPaths, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	store := &webpush.Store{
		DB:     d.Owner,
		Client: &webpush.Client{VAPID: vapid, HTTP: srv.Client(), Now: func() time.Time { return now }},
		Now:    func() time.Time { return now },
	}

	makeSub := func(suffix string) webpush.Subscription {
		uaPriv, err := ecdh.P256().GenerateKey(bytes.NewReader(bytes.Repeat([]byte{byte(len(suffix) + 1)}, 64)))
		if err != nil {
			t.Fatal(err)
		}
		return webpush.Subscription{
			Endpoint: srv.URL + suffix,
			P256dh:   base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			Auth:     base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{4}, 16)),
		}
	}

	androidSubID, err := store.Upsert(ctx, a1.ID, makeSub("/android"), "Mozilla/5.0 (Linux; Android 17; Pixel 11 Pro) AppleWebKit/537.36 Chrome/135.0 Mobile Safari/537.36")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(ctx, a1.ID, makeSub("/mac"), "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/135.0 Safari/537.36"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(ctx, a1.ID, makeSub("/iphone"), "Mozilla/5.0 (iPhone; CPU iPhone OS 19_0 like Mac OS X) Mobile/15E148 Safari/604.1"); err != nil {
		t.Fatal(err)
	}

	// Register an active Android SSE client with suppress_phone_web_push=true.
	if err := webpush.UpsertStreamClient(ctx, d.Owner, a1.ID, "pixel-client-1", "Pixel 11 Pro", "android", true, now); err != nil {
		t.Fatalf("UpsertStreamClient: %v", err)
	}

	// Non-streamed alert (e.g. hostwatch / account Web Push test): SuppressAndroidBrowserIfSSE=false
	// MUST still deliver to Android Chrome Web Push even while the Android SSE client is connected.
	plainMsg := webpush.Message{Title: "Host silent", Body: "build-box stopped reporting", URL: "/resources", Tag: "host-silent"}
	sent, _, err := store.SendAccount(ctx, a1.ID, plainMsg)
	if err != nil || sent != 3 {
		t.Fatalf("SendAccount non-streamed alert while Android SSE active: sent=%d err=%v, want 3", sent, err)
	}
	mu.Lock()
	hitPaths = nil
	mu.Unlock()

	streamedMsg := webpush.Message{
		Title:                       "Hi",
		Body:                        "Reply",
		URL:                         "/workflow-runs/1",
		Tag:                         "t1",
		SuppressAndroidBrowserIfSSE: true,
	}

	// Stream-backed SendAccount should skip Android Chrome Web Push, but still send to macOS and iPhone.
	sent, _, err = store.SendAccount(ctx, a1.ID, streamedMsg)
	if err != nil || sent != 2 {
		t.Fatalf("SendAccount stream-backed while Android SSE active: sent=%d err=%v, want 2", sent, err)
	}
	mu.Lock()
	got := append([]string(nil), hitPaths...)
	hitPaths = nil
	mu.Unlock()
	for _, p := range got {
		if p == "/android" {
			t.Fatalf("expected /android to be suppressed while Android SSE client is connected, got %v", got)
		}
	}

	// SendSubscription directly to the Android sub for a stream-backed notification should also be suppressed.
	sentOne, _, err := store.SendSubscription(ctx, a1.ID, androidSubID, streamedMsg)
	if err != nil || sentOne {
		t.Fatalf("SendSubscription while Android SSE active: sent=%v err=%v, want false", sentOne, err)
	}

	// Once the Android SSE client disconnects, Android Chrome Web Push resumes.
	if err := webpush.DisconnectStreamClient(ctx, d.Owner, a1.ID, "pixel-client-1", now.Add(5*time.Second)); err != nil {
		t.Fatalf("DisconnectStreamClient: %v", err)
	}
	sent, _, err = store.SendAccount(ctx, a1.ID, streamedMsg)
	if err != nil || sent != 3 {
		t.Fatalf("SendAccount after Android SSE disconnect: sent=%d err=%v, want 3", sent, err)
	}

	// Reconnect, then advance time past StreamClientFreshTTL (stale heartbeat): Android Chrome resumes.
	if err := webpush.UpsertStreamClient(ctx, d.Owner, a1.ID, "pixel-client-1", "Pixel 11 Pro", "android", true, now); err != nil {
		t.Fatal(err)
	}
	now = now.Add(webpush.StreamClientFreshTTL + time.Second)
	sent, _, err = store.SendAccount(ctx, a1.ID, streamedMsg)
	if err != nil || sent != 3 {
		t.Fatalf("SendAccount after stale heartbeat: sent=%d err=%v, want 3", sent, err)
	}
}
