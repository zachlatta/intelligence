package webpush_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/webpush"
)

func TestStoreUpsertSendAndExpire(t *testing.T) {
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

	pubB64, privB64, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := webpush.ParseVAPID(pubB64, privB64, "mailto:alerts@example.com")
	if err != nil {
		t.Fatal(err)
	}

	var code atomic.Int32
	code.Store(http.StatusCreated)
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(int(code.Load()))
	}))
	defer srv.Close()

	now := time.Date(2026, 11, 23, 6, 30, 0, 0, time.UTC)
	store := &webpush.Store{
		DB:     d.Owner,
		Client: &webpush.Client{VAPID: vapid, HTTP: srv.Client(), Now: func() time.Time { return now }},
		Now:    func() time.Time { return now },
	}

	uaPriv, err := ecdh.P256().GenerateKey(bytes.NewReader(bytes.Repeat([]byte{5}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	sub := webpush.Subscription{
		Endpoint: srv.URL + "/sub/1",
		P256dh:   base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{4}, 16)),
	}

	id1, err := store.Upsert(ctx, a1.ID, sub, "Android Chrome")
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	// Upserting the same endpoint updates in place and keeps the same row ID.
	id2, err := store.Upsert(ctx, a1.ID, sub, "Android Chrome 2")
	if err != nil || id2 != id1 {
		t.Fatalf("Upsert duplicate: id=%q (want %q) err=%v", id2, id1, err)
	}

	// RLS check: alice sees her row, bob sees none.
	r1, err := accts.Reader(ctx, a1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := accts.Reader(ctx, a2)
	if err != nil {
		t.Fatal(err)
	}
	var c1, c2 int
	if err := r1.QueryRow(ctx, "SELECT count(*) FROM push_subscriptions").Scan(&c1); err != nil {
		t.Fatal(err)
	}
	if err := r2.QueryRow(ctx, "SELECT count(*) FROM push_subscriptions").Scan(&c2); err != nil {
		t.Fatal(err)
	}
	if c1 != 1 || c2 != 0 {
		t.Fatalf("RLS counts: alice=%d bob=%d, want 1, 0", c1, c2)
	}

	// Send succeeds and records last_sent_at.
	sent, expired, err := store.SendAccount(ctx, a1.ID, webpush.Message{Title: "Hi", Body: "Test", URL: "/"})
	if err != nil || sent != 1 || expired != 0 || hits.Load() != 1 {
		t.Fatalf("SendAccount = (%d, %d, %v), hits=%d", sent, expired, err, hits.Load())
	}
	var lastSent *time.Time
	if err := r1.QueryRow(ctx, "SELECT last_sent_at FROM push_subscriptions WHERE id = $1::uuid", id1).Scan(&lastSent); err != nil || lastSent == nil {
		t.Fatalf("last_sent_at = %v, err=%v", lastSent, err)
	}

	// 410 Gone removes the expired subscription automatically.
	code.Store(http.StatusGone)
	sent, expired, err = store.SendAccount(ctx, a1.ID, webpush.Message{Title: "Hi 2"})
	if err != nil || sent != 0 || expired != 1 {
		t.Fatalf("SendAccount expired = (%d, %d, %v)", sent, expired, err)
	}
	if err := r1.QueryRow(ctx, "SELECT count(*) FROM push_subscriptions").Scan(&c1); err != nil {
		t.Fatal(err)
	}
	if c1 != 0 {
		t.Fatalf("expired subscription was not deleted: count=%d", c1)
	}

	// SendSubscription targets only the requested subscription and ignores another account's or sibling subscription.
	code.Store(http.StatusCreated)
	hits.Store(0)
	subA := sub
	subA.Endpoint = srv.URL + "/push/phone-a"
	subB := sub
	subB.Endpoint = srv.URL + "/push/phone-b"
	idA, err := store.Upsert(ctx, a1.ID, subA, "PhoneA")
	if err != nil {
		t.Fatal(err)
	}
	idB, err := store.Upsert(ctx, a1.ID, subB, "PhoneB")
	if err != nil {
		t.Fatal(err)
	}
	ok, exp, err := store.SendSubscription(ctx, a1.ID, idA, webpush.Message{Title: "Only A"})
	if err != nil || !ok || exp || hits.Load() != 1 {
		t.Fatalf("SendSubscription(A) = (%v, %v, %v), hits=%d", ok, exp, err, hits.Load())
	}
	var sentB *time.Time
	if err := r1.QueryRow(ctx, "SELECT last_sent_at FROM push_subscriptions WHERE id = $1::uuid", idB).Scan(&sentB); err != nil || sentB != nil {
		t.Fatalf("expected phone B untouched, last_sent_at=%v err=%v", sentB, err)
	}
	// Cross-account isolation: bob cannot push to alice's subscription.
	ok, exp, err = store.SendSubscription(ctx, a2.ID, idA, webpush.Message{Title: "Wrong acct"})
	if err != nil || ok || exp || hits.Load() != 1 {
		t.Fatalf("SendSubscription cross-account = (%v, %v, %v), hits=%d", ok, exp, err, hits.Load())
	}
	// A close packet must never look like a new default notification on an old worker.
	var closeMsg webpush.Message
	if err := json.Unmarshal([]byte(`{"closeCards":["event:1"]}`), &closeMsg); err != nil {
		t.Fatal(err)
	}
	if n, _, err := store.SendAccount(ctx, a1.ID, closeMsg); err != nil || n != 0 {
		t.Fatalf("old worker got close: %d %v", n, err)
	}
	if _, err := d.Owner.Exec(ctx, "UPDATE push_subscriptions SET supports_card_close=true WHERE id=$1", idB); err != nil {
		t.Fatal(err)
	}
	if n, _, err := store.SendAccount(ctx, a1.ID, closeMsg); err != nil || n != 1 {
		t.Fatalf("capable workers=%d %v", n, err)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestAFailedPushKeepsOnlyTheInnerError: what a failed push stores (push_subscriptions.last_error) and returns,
// for the log, says what went wrong and not where the push went.
func TestAFailedPushKeepsOnlyTheInnerError(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	ctx := context.Background()
	roles := db.NewAccountRoles(d.Owner, d.Readonly)
	t.Cleanup(roles.Close)
	acct, err := accounts.New(d.Owner, roles).Create(ctx, "alice", "password-twelve-chars")
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := webpush.ParseVAPID(pub, priv, "mailto:alerts@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ua, err := ecdh.P256().GenerateKey(bytes.NewReader(bytes.Repeat([]byte{5}, 64)))
	if err != nil {
		t.Fatal(err)
	}
	const endpoint = "https://push.example.com/send/synthetic-device-1?v=2"
	answer := func(status int, body string) roundTrip {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
	}
	fails := func(err error) roundTrip {
		return func(*http.Request) (*http.Response, error) { return nil, err }
	}
	refused := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 443}, Err: errors.New("connection refused")}
	for _, tc := range []struct {
		name string
		via  roundTrip
		want string // in what is kept
		is   error
	}{
		{"connection refused", fails(refused), "connection refused", nil},
		{"no such host", fails(&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "push.example.com", Server: "192.0.2.53:53"}}), "no such host", nil},
		{"timeout", fails(context.DeadlineExceeded), "deadline exceeded", context.DeadlineExceeded},
		{"wrapped again", fails(&url.Error{Op: "Post", URL: endpoint, Err: errors.New("tls: handshake failure")}), "tls: handshake failure", nil},
		{"answer that repeats it", answer(400, "bad request for "+endpoint+" (/send/synthetic-device-1)"), "push service HTTP 400: bad request", nil},
		{"plain answer", answer(500, "try later"), "push service HTTP 500: try later", nil},
	} {
		store := &webpush.Store{DB: d.Owner, Client: &webpush.Client{VAPID: vapid, HTTP: &http.Client{Transport: tc.via}}}
		id, err := store.Upsert(ctx, acct.ID, webpush.Subscription{Endpoint: endpoint,
			P256dh: base64.RawURLEncoding.EncodeToString(ua.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{4}, 16))}, "Android Chrome")
		if err != nil {
			t.Fatal(err)
		}
		_, _, all := store.SendAccount(ctx, acct.ID, webpush.Message{Title: "Hi"})
		_, _, one := store.SendSubscription(ctx, acct.ID, id, webpush.Message{Title: "Hi"})
		var kept string
		if err := d.Owner.QueryRow(ctx, `SELECT last_error FROM push_subscriptions WHERE id = $1::uuid`, id).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if all == nil || one == nil {
			t.Fatalf("%s: the push did not fail: %v, %v", tc.name, all, one)
		}
		if tc.is != nil && !errors.Is(all, tc.is) {
			t.Errorf("%s: %v is no longer %v", tc.name, all, tc.is)
		}
		for where, got := range map[string]string{"last_error": kept, "all devices": all.Error(), "one device": one.Error()} {
			if !strings.Contains(got, tc.want) {
				t.Errorf("%s: %s = %q, want it to say %q", tc.name, where, got, tc.want)
			}
			for _, address := range []string{"https://", "push.example.com", "synthetic-device-1", "192.0.2."} {
				if strings.Contains(got, address) {
					t.Errorf("%s: %s = %q names the address (%s)", tc.name, where, got, address)
				}
			}
		}
	}
}
