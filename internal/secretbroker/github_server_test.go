package secretbroker

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"io"
	"path/filepath"
	"testing"
	"time"
)

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseConfigGitHubApp(t *testing.T) {
	t.Parallel()
	parse := func(m map[string]string) (Config, error) {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		m["BROKER_DATABASE_URL"] = "postgres://broker@db/app"
		m["BROKER_SEALING_KEY"] = sealingKey()
		return ParseConfig(fs, nil, env(m))
	}
	c, err := parse(map[string]string{})
	if err != nil || c.GitHub != nil {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = parse(map[string]string{"BROKER_GITHUB_APP_ID": "123456"})
	if err != nil || c.GitHub == nil || c.GitHub.AppID != "123456" || c.GitHub.APIURL != "" {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = parse(map[string]string{"BROKER_GITHUB_APP_ID": "123456", "BROKER_GITHUB_API_URL": "https://ghe.example.com/api/v3"})
	if err != nil || c.GitHub == nil || c.GitHub.APIURL != "https://ghe.example.com/api/v3" {
		t.Fatalf("%+v %v", c, err)
	}
	for _, m := range []map[string]string{
		{"BROKER_GITHUB_APP_ID": "not-a-number"},
		{"BROKER_GITHUB_API_URL": "https://api.github.com"}, // a URL without an App
		{"BROKER_GITHUB_APP_ID": "1", "BROKER_GITHUB_API_URL": "http://api.github.com"},
	} {
		if _, err := parse(m); err == nil {
			t.Fatalf("accepted %v", m)
		}
	}
}

func TestGitHubOverTheSocket(t *testing.T) {
	t.Parallel()
	f, gh := githubSetup(t)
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
	tok, _ := f.mint(t, 1, f.run, "c1")
	got, err := c.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/app"})
	if err != nil {
		t.Fatal(err)
	}
	mints, _, _ := gh.state()
	if len(mints) != 1 || got.Token.Reveal() != mints[0].Token || got.Profile != "read" || got.Repo != "github.com/acme/app" ||
		got.CredentialID == "" || got.ExpiresAt.Before(time.Now().Add(50*time.Minute)) {
		t.Fatalf("%+v", got)
	}
	var denied *DeniedError
	if _, err := c.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/other"}); !errors.As(err, &denied) {
		t.Fatalf("ungranted: %v", err)
	}
	gw := f.gateway(t, tok, "c1", "git", "land")
	if _, err := c.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"}); !errors.As(err, &denied) {
		t.Fatalf("land without a lease: %v", err)
	}
	f.landLease(t, 1, "github.com/acme/app", f.run, 10*time.Minute)
	w, err := c.GitHubProxy(ctx, GitHubProxyRequest{GatewayToken: gw, Host: "host-a", Repo: "github.com/acme/app", Profile: "land"})
	if err != nil || w.Profile != "land" || w.Delivery != "proxy" || w.Token.Reveal() == "" {
		t.Fatalf("land: %+v %v", w, err)
	}
	// The container's route takes no profile: asking for one is a bad request, not a write token.
	if _, err := c.GitHubCredential(ctx, GitHubCredentialRequest{RunToken: tok, Host: "host-a", ContainerID: "c1", Repo: "github.com/acme/app", Profile: "land"}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("container land: %v", err)
	}
}
