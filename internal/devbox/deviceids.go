package devbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

// DeviceIDs are the synthetic device an account's devboxes present to the providers: every box
// gets the same ones (ephemeral_host_device_ids), so the providers see one "burst workstation" that
// shares the account's leased plan credentials, not a new machine per box. Each CLI keeps the ones
// it finds and makes its own only when they are missing or malformed, so the formats are theirs.
type DeviceIDs struct {
	ClaudeMachineID           string // ~/.claude.json machineID: 64 hex
	ClaudeUserID              string // ~/.claude.json userID: 64 hex
	CodexInstallationID       string // ~/.codex/installation_id: a UUID v4
	AntigravityInstallationID string // ~/.gemini/antigravity-cli/installation_id: a UUID v4
}

// IsZero reports whether ids holds none (a request that carries no device).
func (ids DeviceIDs) IsZero() bool { return ids == DeviceIDs{} }

// NewDeviceIDs makes a random device, in each CLI's own format.
func NewDeviceIDs() (DeviceIDs, error) {
	b := make([]byte, 64+2*16)
	if _, err := rand.Read(b); err != nil {
		return DeviceIDs{}, err
	}
	return DeviceIDs{ClaudeMachineID: hex.EncodeToString(b[:32]), ClaudeUserID: hex.EncodeToString(b[32:64]),
		CodexInstallationID: uuidV4(b[64:80]), AntigravityInstallationID: uuidV4(b[80:96])}, nil
}

// uuidV4 formats 16 random bytes as a version 4, RFC 4122 variant UUID.
func uuidV4(b []byte) string {
	u := [16]byte(b)
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	h := hex.EncodeToString(u[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// DeviceIDs is account's devbox device, made (at random) the first time it is asked for and the
// same ever after.
func (r *Reconciler) DeviceIDs(ctx context.Context, account int64) (DeviceIDs, error) {
	fresh, err := NewDeviceIDs()
	if err != nil {
		return DeviceIDs{}, err
	}
	if _, err := r.DB.Exec(ctx, `INSERT INTO ephemeral_host_device_ids
		(account_id, claude_machine_id, claude_user_id, codex_installation_id, antigravity_installation_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (account_id) DO NOTHING`,
		account, fresh.ClaudeMachineID, fresh.ClaudeUserID, fresh.CodexInstallationID, fresh.AntigravityInstallationID, r.now()); err != nil {
		return DeviceIDs{}, fmt.Errorf("making the device ids: %w", err)
	}
	var ids DeviceIDs
	err = r.DB.QueryRow(ctx, `SELECT claude_machine_id, claude_user_id, codex_installation_id, antigravity_installation_id
		FROM ephemeral_host_device_ids WHERE account_id = $1`, account).
		Scan(&ids.ClaudeMachineID, &ids.ClaudeUserID, &ids.CodexInstallationID, &ids.AntigravityInstallationID)
	return ids, err
}
