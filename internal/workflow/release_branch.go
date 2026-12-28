package workflow

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

// ReleaseBroker is the secret broker's side of releases (secretbroker/release.go). It alone holds the
// release App's key. The server signs what it asks, with the key of the host the release is on.
type ReleaseBroker interface {
	ReleaseCheck(ctx context.Context, s secretbroker.SignedReleaseCheck) (secretbroker.ReleaseAppCheck, error)
	ReleaseBranch(ctx context.Context, s secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error)
	ReleasePush(ctx context.Context, s hostclient.SignedTrainGrant, body io.Reader) (secretbroker.ReleaseResult, error)
}

const (
	// branchWait is how long the broker has to read the branch. The evidence of the pass that asks is good
	// for 15 seconds, and must outlast it.
	branchWait = 10 * time.Second
	// branchQueryTTL is how long one question holds; the broker takes 45 seconds at most.
	branchQueryTTL = 30 * time.Second
	// branchAgain is how long a refusal stands before the broker is asked again: each question opens the
	// App's key and makes a token.
	branchAgain = time.Minute
)

// releaseBranch asks the secret broker for the branch's rules and its commit now, for the release trainID
// on a's host. Any answer but a plain yes is a Refusal with a reason to show. A bypass that GitHub does not
// tell of comes with a yes. Call it with no transaction open: the broker reads the release from the
// database itself, and GitHub can be slow.
func (e *Engine) releaseBranch(ctx context.Context, a trainAuthority, trainID string) (secretbroker.ReleaseBranch, error) {
	var none secretbroker.ReleaseBranch
	if e.ReleaseBroker == nil {
		return none, conflict("The server has no secret broker for releases.")
	}
	if a.signer == nil || a.signer.Member || a.signer.Target.Host != a.host.Name || len(a.signer.Key) != ed25519.PrivateKeySize {
		return none, conflict("The release has no host that the server signs for.")
	}
	ctx, cancel := context.WithTimeout(ctx, branchWait)
	defer cancel()
	t := a.signer.Target
	q := secretbroker.ReleaseQuery{TrainID: trainID, Host: t.Host, Repo: t.Repo, Branch: t.Branch, Expires: e.Now().UTC().Add(branchQueryTTL)}
	if err := e.p.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&q.ID); err != nil {
		return none, err
	}
	b, err := e.ReleaseBroker.ReleaseBranch(ctx, secretbroker.SignedReleaseQuery{Query: q, Signature: ed25519.Sign(a.signer.Key, q.SigningBytes())})
	switch {
	case err != nil:
		return none, conflict("The secret broker did not answer about the branch.")
	case !b.OK && b.Reason != "":
		return b, conflict("%s", b.Reason)
	case b.Bypass == secretbroker.ReleaseBypassCan: // even with a yes
		return b, conflict("The release App can get past the branch's rules, which it must not.")
	case !b.OK || b.Tip == "" || b.Bypass != secretbroker.ReleaseBypassNever && b.Bypass != secretbroker.ReleaseBypassUnknown:
		return b, conflict("The secret broker did not approve the branch.")
	}
	return b, nil
}

// errBranchUnread ends a transaction that is about to start a release whose branch the broker has not read.
var errBranchUnread = errors.New("the release's branch is not read yet")

type (
	branchLookKey struct{}
	// branchLook is what the broker said of the branch for train, as it starts: why is "" when it may.
	branchLook struct{ train, why string }

	branchRefusal struct {
		why string
		at  time.Time
	}
)

// lookAtBranch is ctx with the broker's answer for the release whose evidence it carries.
func (e *Engine) lookAtBranch(ctx context.Context, k queueRepo, a trainAuthority) context.Context {
	look := branchLook{train: evidence(ctx).id}
	if v, ok := e.branchRefusals.Load(k); ok {
		if last, ok := v.(branchRefusal); ok && e.Now().Sub(last.at) < branchAgain {
			look.why = last.why
			return context.WithValue(ctx, branchLookKey{}, look)
		}
	}
	if _, err := e.releaseBranch(ctx, a, look.train); err != nil {
		look.why = "The branch's rules could not be checked."
		if refusal := (*Refusal)(nil); errors.As(err, &refusal) && refusal != nil {
			look.why = refusal.Msg
		}
		e.branchRefusals.Store(k, branchRefusal{look.why, e.Now()})
	} else {
		e.branchRefusals.Delete(k)
	}
	return context.WithValue(ctx, branchLookKey{}, look)
}

// branchLooked says why the release train may not start ("" when it may), or errBranchUnread when ctx has no
// answer of the broker for it.
func branchLooked(ctx context.Context, train string) (string, error) {
	look, ok := ctx.Value(branchLookKey{}).(branchLook)
	if !ok || look.train != train {
		return "", errBranchUnread
	}
	return look.why, nil
}
