package runcreds

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"log/slog"
	"strings"
)

// The two token kinds. Each is the prefix and 32 random bytes as unpadded URL-safe base64 (43
// characters): opaque, with only their SHA-256 stored, and no signing key.
const (
	RunPrefix     = "irt_" // a run's (or session's) root credential, used only through agent.sock
	GatewayPrefix = "igt_" // a gateway bearer, derived from a root or scoped to a host
)

const tokenBytes = 32

var encodedLen = base64.RawURLEncoding.EncodedLen(tokenBytes)

// Secret is a token as minted. It prints, logs and marshals as its prefix only; Reveal returns the
// token, for the one response that hands it to its holder.
type Secret struct{ s string }

// Reveal is the only way to the raw token: call it where the token is handed to its holder.
func (s Secret) Reveal() string { return s.s }

func (s Secret) String() string {
	if len(s.s) < len(RunPrefix) {
		return "…"
	}
	return s.s[:len(RunPrefix)] + "…"
}

// LogValue keeps the token out of structured logs.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalText keeps the token out of JSON and other text encodings by accident.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// newToken mints a token with prefix, and its SHA-256.
func newToken(prefix string) (Secret, []byte) {
	var b [tokenBytes]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never returns an error
	tok := prefix + base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(tok))
	return Secret{tok}, sum[:]
}

// hashToken is the SHA-256 of tok when it is well formed for prefix: the prefix and exactly 32
// bytes of unpadded URL-safe base64. Anything else is refused before a lookup.
func hashToken(prefix, tok string) ([]byte, bool) {
	body, ok := strings.CutPrefix(tok, prefix)
	if !ok || len(body) != encodedLen {
		return nil, false
	}
	if b, err := base64.RawURLEncoding.Strict().DecodeString(body); err != nil || len(b) != tokenBytes {
		return nil, false
	}
	sum := sha256.Sum256([]byte(tok))
	return sum[:], true
}

// HashGatewayToken is the SHA-256 of a well-formed igt_ token, as derived_credentials keeps it.
func HashGatewayToken(tok string) ([]byte, bool) { return hashToken(GatewayPrefix, tok) }

// HashRunToken is the SHA-256 of a well-formed irt_ token, as run_credentials keeps it.
func HashRunToken(tok string) ([]byte, bool) { return hashToken(RunPrefix, tok) }
