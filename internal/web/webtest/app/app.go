// Package app provides ready-to-use internal/web test server fixtures built on web.NewTestApp and
// internal/web/webtest, so external domain test packages (browsertest, mcpweb, hostsweb, botsweb,
// workflowsweb) do not duplicate server, auth, or database setup.
package app

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// Server wraps a web.TestApp with a signed-in webtest.Server on its test database.
type Server struct {
	*webtest.Server
	App *web.TestApp
}

// NewServer starts a TestApp on d with no background workers, signed in as d's fixture account.
func NewServer(t *testing.T, d dbtest.DB, mod ...func(*web.Config)) *Server {
	t.Helper()
	cfg := web.Config{Context: t.Context(), Version: "v", DB: d.Owner, Readonly: d.Readonly}
	for _, m := range mod {
		m(&cfg)
	}
	a := web.NewTestApp(cfg)
	return &Server{
		App: a,
		Server: &webtest.Server{
			Handler: a,
			DB:      d,
			Fixture: webtest.FixtureFor(t, d),
			Changes: a.RunChanges,
		},
	}
}

// DBServer creates an isolated test database and returns a signed-in Server on it.
func DBServer(t *testing.T, mod ...func(*web.Config)) (*Server, dbtest.DB) {
	t.Helper()
	d := dbtest.New(t)
	return NewServer(t, d, mod...), d
}

// DBServerVersion creates an isolated test database with a custom reported server version.
func DBServerVersion(t *testing.T, version string, mod ...func(*web.Config)) (*Server, dbtest.DB) {
	t.Helper()
	opts := append([]func(*web.Config){func(c *web.Config) { c.Version = version }}, mod...)
	return DBServer(t, opts...)
}

// DBServerWithPublicURL creates an isolated test database with PublicURL and a test embed signing key.
func DBServerWithPublicURL(t *testing.T, publicURL string, mod ...func(*web.Config)) (*Server, dbtest.DB) {
	t.Helper()
	opts := append([]func(*web.Config){func(c *web.Config) {
		c.Version = "test"
		c.PublicURL = publicURL
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	}}, mod...)
	return DBServer(t, opts...)
}

// DBServerWithSecrets creates an isolated test database configured with secret box box.
func DBServerWithSecrets(t *testing.T, box *secretbox.Box, mod ...func(*web.Config)) (*Server, dbtest.DB) {
	t.Helper()
	opts := append([]func(*web.Config){func(c *web.Config) { c.SecretBox = box }}, mod...)
	return DBServer(t, opts...)
}

// Reported creates a DBServer and streams webtest.SampleReport for host-1.
func Reported(t *testing.T) *Server {
	t.Helper()
	h, _ := DBServer(t)
	webtest.SendReport(t, h, webtest.SampleReport)
	return h
}

// DictationServer creates a DBServer configured with AssemblyAI dictation settings and host-1 reported.
func DictationServer(t *testing.T, key, tokenURL string) *Server {
	t.Helper()
	h, _ := DBServer(t, func(c *web.Config) {
		c.AssemblyAIKey = key
		c.AssemblyAITokenURL = tokenURL
	})
	webtest.SendReport(t, h, webtest.SampleReport)
	return h
}

// RentalServer creates a DBServer with a fake "sample" devbox reconciler/detector and origin set.
func RentalServer(t *testing.T, origin string, mod ...func(*web.Config)) *Server {
	t.Helper()
	d := dbtest.New(t)
	fake := devbox.NewFakeProvider("sample")
	rec := &devbox.Reconciler{DB: d.Owner, Providers: map[string]devbox.Provider{"sample": fake}}
	det := &devbox.Detector{DB: d.Owner, Reconciler: rec, ProviderName: "sample"}
	opts := append([]func(*web.Config){func(c *web.Config) {
		c.Version = "test"
		c.PublicURL = origin
		c.DevboxReconciler = rec
		c.DevboxDetector = det
	}}, mod...)
	h := NewServer(t, d, opts...)
	t.Cleanup(det.Wait)
	return h
}
