package secretbroker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/secretbox"
)

func sealingKey() string {
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	return base64.StdEncoding.EncodeToString(k)
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseConfigKeepsTheKeysApart(t *testing.T) {
	t.Parallel()
	base := map[string]string{"BROKER_DATABASE_URL": "postgres://broker@db/app", "BROKER_SEALING_KEY": sealingKey()}
	parse := func(m map[string]string, args ...string) (Config, error) {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		return ParseConfig(fs, args, env(m))
	}
	c, err := parse(base)
	if err != nil || c.Socket != DefaultSocket || c.Vault != nil {
		t.Fatalf("%+v %v", c, err)
	}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range base {
			m[a] = b
		}
		m[k] = v
		return m
	}
	for name, m := range map[string]map[string]string{
		"server key present": with("INTELLIGENCE_SECRETS_KEY", base["BROKER_SEALING_KEY"]),
		"no sealing key":     with("BROKER_SEALING_KEY", ""),
		"short sealing key":  with("BROKER_SEALING_KEY", base64.StdEncoding.EncodeToString([]byte("short"))),
		"no database":        with("BROKER_DATABASE_URL", ""),
		"relative socket":    with("BROKER_SOCKET", "broker.sock"),
		"vault off loopback": with("BROKER_VAULTWARDEN_URL", "http://vault.example.com:8087"),
		"vault no account":   with("BROKER_VAULTWARDEN_URL", "http://127.0.0.1:8087"),
	} {
		if _, err := parse(m); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), base["BROKER_SEALING_KEY"]) {
			t.Errorf("%s: error carries the key", name)
		}
	}
	dir := t.TempDir()
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := with("BROKER_VAULTWARDEN_URL", "http://127.0.0.1:8087")
	m["BROKER_VAULTWARDEN_ACCOUNT"] = "broker@example.com"
	m["BROKER_VAULTWARDEN_PASSWORD_FILE"] = pw
	c, err = parse(m, "-socket", filepath.Join(dir, "b.sock"))
	if err != nil || c.Vault == nil || c.Vault.Password != "from-file" || c.Socket != filepath.Join(dir, "b.sock") {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestListenMakesAPrivateSocket(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "run", "broker.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o660 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	_ = ln.Close()
	// A stale socket left by a killed broker is replaced.
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = l.Close()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("no stale socket to replace: %v", err)
	}
	ln, err = Listen(path)
	if err != nil {
		t.Fatalf("stale socket: %v", err)
	}
	_ = ln.Close()
	other := filepath.Join(dir, "file")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(other); err == nil {
		t.Fatal("listened over a regular file")
	}
}

func TestClientOverTheSocket(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, apiKey)
	f.catalog(t, 1, CatalogEntry{Name: "acme/APIFY_TOKEN", VaultItemID: "item-apify", DeliveryDefault: "exec_env", Sensitivity: "spend"})
	f.catalog(t, 1, stripe)
	for _, n := range []string{apiKey.Name, "acme/APIFY_TOKEN", stripe.Name} {
		f.grant(t, 1, GrantSpec{Catalog: n, PrincipalKind: "account_default"})
	}
	path := filepath.Join(t.TempDir(), "b.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Serve(srvCtx, f.b, ln, "test") }()
	t.Cleanup(func() { stop(); <-done })
	c := NewClient(path)
	if err := c.Healthy(ctx); err != nil {
		t.Fatal(err)
	}
	ds, err := c.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{
		{Name: apiKey.Name, Source: "workflow"}, {Name: "acme/APIFY_TOKEN", Source: "workflow"}, {Name: stripe.Name, Source: "repo"}, {Name: "acme/NONE", Source: "repo"},
	})
	if err != nil || len(ds) != 4 || ds[0].Status != "granted" || ds[1].Status != "per_use" || ds[2].Delivery != "proxy" || ds[3].Status != "unknown" {
		t.Fatalf("%+v %v", ds, err)
	}
	tok, _ := f.mint(t, 1, f.run, "c1")
	l, err := c.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: apiKey.Name})
	if err != nil || l.Value.Reveal() != "api-value-1" || l.CredentialID == "" || l.ExpiresAt.IsZero() {
		t.Fatalf("%+v %v", l, err)
	}
	var pending *PendingError
	if _, err := c.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "acme/APIFY_TOKEN"}); !errors.As(err, &pending) || pending.ApprovalID == "" {
		t.Fatalf("per_use: %v", err)
	}
	var denied *DeniedError
	if _, err := c.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: stripe.Name}); !errors.As(err, &denied) || !strings.Contains(denied.Reason, "proxy only") {
		t.Fatalf("proxy: %v", err)
	}
	if _, err := c.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c2", Name: apiKey.Name}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrong container: %v", err)
	}
	if _, err := c.Proxy(ctx, ProxyRequest{GatewayToken: "igt_x", Host: "host-a", Name: stripe.Name}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("bad gateway token: %v", err)
	}
	// The static engine switched off: 503, not a value.
	f.b.Static = nil
	f.catalog(t, 1, CatalogEntry{Name: "acme/LATER", VaultItemID: "item-api", DeliveryDefault: "exec_env", Sensitivity: "low"})
	f.grant(t, 1, GrantSpec{Catalog: "acme/LATER", PrincipalKind: "account_default"})
	if _, err := c.Evaluate(ctx, 1, Owner{RunID: f.run}, []Requested{{Name: "acme/LATER", Source: "run"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: "acme/LATER"}); !errors.Is(err, ErrEngine) {
		t.Fatalf("no engine: %v", err)
	}
}

func TestRunServesAndSealsRootsAsTheBrokersRole(t *testing.T) {
	t.Parallel()
	f := setup(t)
	f.catalog(t, 1, apiKey)
	f.grant(t, 1, GrantSpec{Catalog: apiKey.Name, PrincipalKind: "account_default"})
	key := sealingKey()
	vars := map[string]string{
		"BROKER_DATABASE_URL":         f.b.DB.Config().ConnString(),
		"BROKER_SEALING_KEY":          key,
		"BROKER_SOCKET":               filepath.Join(t.TempDir(), "b.sock"),
		"BROKER_VAULTWARDEN_URL":      f.vault.srv.URL,
		"BROKER_VAULTWARDEN_ACCOUNT":  f.vault.email,
		"BROKER_VAULTWARDEN_PASSWORD": f.vault.password,
	}
	var errs bytes.Buffer
	if err := Run(ctx, []string{"put-root", "-account", "1", "-name", "pdw_issuer"}, env(vars), strings.NewReader("issuer-material\n"), &errs, "test"); err != nil {
		t.Fatal(err)
	}
	b := &Broker{DB: f.b.DB, Box: mustBox(t, key)}
	if v, err := b.Root(ctx, 1, "pdw_issuer"); err != nil || v.Reveal() != "issuer-material" {
		t.Fatalf("root %v", err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- Run(runCtx, nil, env(vars), nil, io.Discard, "test") }()
	c := NewClient(vars["BROKER_SOCKET"])
	deadline := time.Now().Add(10 * time.Second)
	for c.Healthy(ctx) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the broker never answered")
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.request(t, 1, f.run, apiKey.Name)
	tok, _ := f.mint(t, 1, f.run, "c1")
	if l, err := c.Fetch(ctx, FetchRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Name: apiKey.Name}); err != nil || l.Value.Reveal() != "api-value-1" {
		t.Fatalf("fetch %v", err)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	// As the owner, or with the server's key beside its own, it refuses to start.
	owner := map[string]string{}
	for k, v := range vars {
		owner[k] = v
	}
	owner["BROKER_DATABASE_URL"] = f.d.OwnerURL
	if err := Run(ctx, nil, env(owner), nil, io.Discard, "test"); err == nil || !strings.Contains(err.Error(), "superuser") {
		t.Fatalf("as the owner: %v", err)
	}
	vars["INTELLIGENCE_SECRETS_KEY"] = sealingKey()
	if err := Run(ctx, nil, env(vars), nil, io.Discard, "test"); err == nil || !strings.Contains(err.Error(), "INTELLIGENCE_SECRETS_KEY") {
		t.Fatalf("with the server's key: %v", err)
	}
}

func mustBox(t *testing.T, key string) *secretbox.Box {
	t.Helper()
	b, err := secretbox.New(key)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
