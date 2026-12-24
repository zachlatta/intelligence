package pdwtokens

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/zachlatta/intelligence/internal/devboxsecrets"
)

// MinIngestSecret is the shortest upload-only key ParseIngest takes.
const MinIngestSecret = 32

var (
	// both go into a systemd env file as they are, so nothing it would read as a quote, an escape or
	// a line of its own
	ingestSecretRe  = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)
	ingestAccountRe = regexp.MustCompile(`^[A-Za-z0-9._%+@-]+$`)
)

// ParseIngest reads what burst devboxes upload their agent sessions to PDW with:
// DEVBOXES_PDW_INGEST_SECRET, PDW's upload-only signing key (unset: nil, no uploads from boxes),
// DEVBOXES_PDW_INGEST_ACCOUNT, the account the uploads are filed under (the uploader refuses to run
// without one), and PDW's origin (URL). It refuses a short key, and one that is any other PDW token
// this server holds, since a box may only upload. An error never carries the key.
func ParseIngest(getenv func(string) string) (*devboxsecrets.PDWIngest, error) {
	secret := strings.TrimSpace(getenv("DEVBOXES_PDW_INGEST_SECRET"))
	if secret == "" {
		return nil, nil
	}
	if len(secret) < MinIngestSecret {
		return nil, fmt.Errorf("DEVBOXES_PDW_INGEST_SECRET is too short: want at least %d characters", MinIngestSecret)
	}
	if !ingestSecretRe.MatchString(secret) {
		return nil, errors.New("DEVBOXES_PDW_INGEST_SECRET must be letters, digits and . _ ~ + / = - only")
	}
	for _, name := range []string{"DEVBOXES_PDW_ISSUER_TOKEN", "PDW_SECRET_TOKEN", "PDW_API_KEY", "PDW_NOTIFY_KEY"} {
		// a PDW token may be written with its client's name, and several in one variable
		held := strings.FieldsFunc(getenv(name), func(r rune) bool { return strings.ContainsRune(":, \t\r\n", r) })
		if slices.Contains(held, secret) {
			return nil, fmt.Errorf("DEVBOXES_PDW_INGEST_SECRET is the same as %s: burst devboxes get only a key that can do nothing but upload", name)
		}
	}
	base, ok := origin(URL(getenv))
	if !ok {
		return nil, errors.New("DEVBOXES_PDW_INGEST_SECRET needs PDW's HTTPS origin in DEVBOXES_PDW_URL or PDW_URL")
	}
	account := strings.TrimSpace(getenv("DEVBOXES_PDW_INGEST_ACCOUNT"))
	if !ingestAccountRe.MatchString(account) {
		return nil, errors.New("DEVBOXES_PDW_INGEST_SECRET needs DEVBOXES_PDW_INGEST_ACCOUNT, the account (an email address) the uploads are filed under in PDW")
	}
	return &devboxsecrets.PDWIngest{BaseURL: base, Secret: secret, Account: account}, nil
}
