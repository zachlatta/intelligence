package fleet

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

var errReleaseAuthority = errors.New("release requires a bound repository and host")

// A member host can attest to its own checkout but cannot execute a
// release. The workflow service separately verifies the live assignment.
type TrainSigner struct {
	Target runner.TrainTarget
	Key    ed25519.PrivateKey
	Member bool
}

func (s *TrainSigner) permits(a hostclient.TrainArgs) bool {
	return s != nil && len(s.Key) == ed25519.PrivateKeySize && a.Target == s.Target &&
		s.Member == (a.Inspect != nil && a.Inspect.Kind == "member")
}

func (s *TrainSigner) EnqueueTrainTx(ctx context.Context, tx pgx.Tx, raw json.RawMessage, now time.Time, deadline *time.Time) (Command, error) {
	a, err := hostclient.DecodeTrainArgs(raw)
	if err != nil || !s.permits(a) {
		return Command{}, errReleaseAuthority
	}
	t := a.Target
	var online bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM host_status h JOIN host_keys i ON i.host=h.name
 WHERE h.name=$1 AND i.account_id=$2 AND client_version=$3 AND available AND NOT ephemeral
 AND NOT intermittent AND NOT draining AND NOT archived)`, t.Host, t.Account, t.Version).Scan(&online); err != nil {
		return Command{}, err
	}
	if !online {
		return Command{}, errReleaseAuthority
	}
	ttl := a.Budget()
	if deadline != nil {
		ttl = min(ttl, deadline.Sub(now))
		if ttl <= 0 {
			return Command{}, errReleaseAuthority
		}
	}
	c, err := enqueueByTx(ctx, tx, t.Host, hostclient.MergeQueueReleaseKind, raw, ttl, nil, now)
	if err == nil && len(c.Args) > hostclient.MaxPlanBytes {
		return Command{}, errReleaseAuthority
	}
	return c, err
}

func (s *TrainSigner) Sign(a hostclient.TrainArgs, w *hostclient.Command) error {
	if w == nil || !s.permits(a) || w.Kind != hostclient.MergeQueueReleaseKind || w.Attempt < 1 ||
		w.ServerTime.Before(w.CreatedAt) || !w.ServerTime.Before(w.ExpiresAt) || w.ExpiresAt.Sub(w.CreatedAt) > a.Budget() {
		return errReleaseAuthority
	}
	w.TrainSignature = ed25519.Sign(s.Key, a.SigningBytes(*w))
	b, err := json.Marshal(hostclient.Frame{Type: hostclient.CommandFrame, Command: w})
	if err != nil || len(b) >= hostclient.MaxFrame {
		return errReleaseAuthority
	}
	return nil
}

func (s *TrainSigner) Grant(g runner.TrainGrant) (hostclient.SignedTrainGrant, error) {
	if s == nil || s.Member || g.Target != s.Target || len(s.Key) != ed25519.PrivateKeySize {
		return hostclient.SignedTrainGrant{}, errReleaseAuthority
	}
	return hostclient.SignedTrainGrant{Grant: g, Signature: ed25519.Sign(s.Key, hostclient.GrantBytes(g))}, nil
}

func trainUpdate(u hostclient.CommandUpdate, host string, raw []byte, attempts int, at, expiry time.Time) hostclient.CommandUpdate {
	u.Error = ""
	a, err := hostclient.DecodeTrainArgs(raw)
	if err == nil && a.Target.Host == host && attempts > 0 && at.Before(expiry) {
		switch u.Status {
		case hostclient.CommandRunning:
			if len(u.Result) == 0 {
				return u
			}
		case hostclient.CommandSucceeded:
			if _, err := hostclient.DecodeTrainResult(u.Result, u.ID, a); err == nil {
				return u
			}
		}
	}
	return hostclient.CommandUpdate{ID: u.ID, Status: hostclient.CommandFailed, Error: "release_invalid"}
}

func (r *Registry) FailUnsignedTrain(ctx context.Context, c Command, at time.Time) error {
	return pgx.BeginFunc(ctx, r.p, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE commands SET status='failed',error='release_unsigned',result=NULL,finished_at=$3
 WHERE host=$1 AND id=$2 AND attempts=$4 AND kind=$5 AND status IN ('running','sent')`,
			c.Host, c.ID, at, c.Attempts, hostclient.MergeQueueReleaseKind)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, notifySQL, CommandTopic(c.ID))
		return err
	})
}
