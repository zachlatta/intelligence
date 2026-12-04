package secretbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

var ctx = context.Background()

func TestVaultEngineUnlocksAndReadsFields(t *testing.T) {
	t.Parallel()
	v := newFakeVault(t)
	v.item("item-1", "value-one", map[string]string{"API_TOKEN": "field-value"})
	e := v.engine(t)
	for _, c := range []struct{ field, want string }{
		{"password", "value-one"}, {"username", "user-item-1"}, {"notes", "notes of item-1"}, {"API_TOKEN", "field-value"},
	} {
		got, err := e.Fetch(ctx, Item{Name: "acme/X", VaultItemID: "item-1", Field: c.field})
		if err != nil {
			t.Fatalf("%s: %v", c.field, err)
		}
		if got.Reveal() != c.want {
			t.Fatalf("%s: got a different value", c.field)
		}
	}
	if v.unlocks != 1 {
		t.Fatalf("unlocked %d times, want once", v.unlocks)
	}
	if _, err := e.Fetch(ctx, Item{Name: "acme/X", VaultItemID: "item-1", Field: "MISSING"}); !errors.Is(err, ErrVaultItem) {
		t.Fatalf("missing field: %v", err)
	}
	if _, err := e.Fetch(ctx, Item{Name: "acme/X", VaultItemID: "nope", Field: "password"}); !errors.Is(err, ErrVaultItem) {
		t.Fatalf("missing item: %v", err)
	}
}

func TestVaultEngineRelocksAndResyncs(t *testing.T) {
	t.Parallel()
	v := newFakeVault(t)
	v.item("item-1", "value-one", nil)
	e := v.engine(t)
	now := time.Now()
	e.now = func() time.Time { return now }
	if _, err := e.Fetch(ctx, Item{VaultItemID: "item-1", Field: "password"}); err != nil {
		t.Fatal(err)
	}
	// bw serve locked itself (restart, timeout): the next read unlocks it again.
	v.mu.Lock()
	v.locked = true
	v.mu.Unlock()
	if _, err := e.Fetch(ctx, Item{VaultItemID: "item-1", Field: "password"}); err != nil {
		t.Fatal(err)
	}
	if v.unlocks != 2 {
		t.Fatalf("unlocks %d", v.unlocks)
	}
	syncs := v.syncs
	now = now.Add(SyncEvery + time.Minute)
	if _, err := e.Fetch(ctx, Item{VaultItemID: "item-1", Field: "password"}); err != nil {
		t.Fatal(err)
	}
	if v.syncs != syncs+1 {
		t.Fatalf("syncs %d, want %d", v.syncs, syncs+1)
	}
}

func TestVaultEngineRefusesAnotherAccountOrCollection(t *testing.T) {
	t.Parallel()
	v := newFakeVault(t)
	v.item("item-1", "value-one", nil, "col-other")
	v.item("item-2", "value-two", nil, "col-run-secrets")
	e, err := NewVaultEngine(VaultConfig{URL: v.srv.URL, Account: "someone-else@example.com", Password: v.password})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Fetch(ctx, Item{VaultItemID: "item-1", Field: "password"}); !errors.Is(err, ErrVaultAccount) {
		t.Fatalf("other account: %v", err)
	}
	e, err = NewVaultEngine(VaultConfig{URL: v.srv.URL, Account: strings.ToUpper(v.email), Password: v.password, Collection: "col-run-secrets"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Fetch(ctx, Item{VaultItemID: "item-1", Field: "password"}); !errors.Is(err, ErrVaultItem) {
		t.Fatalf("item outside the collection: %v", err)
	}
	if got, err := e.Fetch(ctx, Item{VaultItemID: "item-2", Field: "password"}); err != nil || got.Reveal() != "value-two" {
		t.Fatalf("item in the collection: %v", err)
	}
	wrong, err := NewVaultEngine(VaultConfig{URL: v.srv.URL, Account: v.email, Password: "wrong"})
	if err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	v.locked = true
	v.mu.Unlock()
	_, err = wrong.Fetch(ctx, Item{VaultItemID: "item-2", Field: "password"})
	if err == nil || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("wrong password: %v", err)
	}
}

func TestVaultConfigRefusesNonLoopback(t *testing.T) {
	t.Parallel()
	for _, u := range []string{"http://vault.example.com:8087", "http://192.0.2.1:8087", "ftp://127.0.0.1", ""} {
		if _, err := NewVaultEngine(VaultConfig{URL: u, Account: "a@example.com", Password: "p"}); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
	for _, u := range []string{"http://127.0.0.1:8087", "http://localhost:8087", "http://[::1]:8087"} {
		if _, err := NewVaultEngine(VaultConfig{URL: u, Account: "a@example.com", Password: "p"}); err != nil {
			t.Errorf("%q: %v", u, err)
		}
	}
	if _, err := NewVaultEngine(VaultConfig{URL: "http://127.0.0.1:8087", Password: "p"}); err == nil {
		t.Error("no account accepted")
	}
}

func TestValueNeverPrints(t *testing.T) {
	t.Parallel()
	v := Value{s: "hunter2-value"}
	out, _ := json.Marshal(struct{ V Value }{v})
	var buf strings.Builder
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "v", v)
	for _, s := range []string{fmt.Sprint(v), fmt.Sprintf("%v %s %+v", v, v, v), string(out), buf.String()} {
		if strings.Contains(s, "hunter2") {
			t.Fatalf("value leaked: %s", s)
		}
	}
	if v.Reveal() != "hunter2-value" {
		t.Fatal("Reveal")
	}
}
