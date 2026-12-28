package devbox

import (
	"context"
	"hash/fnv"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// Advisory lock sharding & ordering contract:
//
// All devbox Postgres advisory locks are sharded so accounts and independent boxes never
// serialize behind a single global lock:
//   - AccountLockKey(accountID): serializes per-account proposals, approvals, denials,
//     provisions, spend-limit/max-active updates and per-account reconciliation ticks.
//   - BoxLockKey(boxID): serializes state transitions on a single devbox instance (reconciler
//     lifecycle updates, wipe recording, teardown completion, orphan deletion).
//   - OrphanSweepLockKey: serializes provider-wide orphan sweeps across server replicas; never
//     acquired while holding an account or box lock.
//
// Strict lock ordering prevents deadlocks:
//   1. Transactions that hold both an account lock and one or more box locks MUST acquire
//      AccountLockKey(accountID) FIRST, then BoxLockKey(boxID) in ascending boxID order.
//   2. Transactions that operate on a single box (wipe recording, markDeleted, orphan delete)
//      acquire ONLY BoxLockKey(boxID) and NEVER acquire AccountLockKey afterwards.

// OrphanSweepLockKey serializes provider-wide orphan sweeps across server replicas ("devboxor").
const OrphanSweepLockKey int64 = 0x646576626f786f72

// AccountLockKey returns the deterministic sharded Postgres advisory lock key for accountID.
func AccountLockKey(accountID int64) int64 {
	return shardedLockKey("devbox:account:", strconv.FormatInt(accountID, 10))
}

// BoxLockKey returns the deterministic sharded Postgres advisory lock key for a single devbox ID.
func BoxLockKey(boxID string) int64 {
	return shardedLockKey("devbox:box:", boxID)
}

func shardedLockKey(prefix, id string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(prefix))
	_, _ = h.Write([]byte(id))
	k := int64(h.Sum64())
	if k == OrphanSweepLockKey {
		k ^= 1
	}
	return k
}

func lockAccountTx(ctx context.Context, tx pgx.Tx, accountID int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, AccountLockKey(accountID))
	return err
}

func tryLockAccountTx(ctx context.Context, tx pgx.Tx, accountID int64) (bool, error) {
	var locked bool
	err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, AccountLockKey(accountID)).Scan(&locked)
	return locked, err
}

func lockBoxTx(ctx context.Context, tx pgx.Tx, boxID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, BoxLockKey(boxID))
	return err
}

func tryLockBoxTx(ctx context.Context, tx pgx.Tx, boxID string) (bool, error) {
	var locked bool
	err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, BoxLockKey(boxID)).Scan(&locked)
	return locked, err
}
