package webtest

import (
	"encoding/base64"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// ConfigurePDW gives b d's database, as the broker's role, and a PDW engine with an issuer for account,
// which no test here calls.
func ConfigurePDW(t *testing.T, b *secretbroker.Broker, d dbtest.DB, account int64) {
	t.Helper()
	box, err := secretbox.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	b.DB, b.Box, b.PDW = dbtest.SecretBroker(t, d), box, secretbroker.NewPDWEngine(secretbroker.PDWConfig{URL: "http://pdw.invalid"})
	if err := b.PutRoot(t.Context(), account, secretbroker.PDWRootName, []byte("example-issuer")); err != nil {
		t.Fatal(err)
	}
}
