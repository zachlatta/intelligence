package workflow

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

type branchAnswer func(secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error)

// fakeReleaseBroker answers about the branch, and keeps what it was asked.
type fakeReleaseBroker struct {
	mu     sync.Mutex
	asked  []secretbroker.SignedReleaseQuery
	answer branchAnswer
}

// newFakeReleaseBroker finds the branch at tip, with rules that fit.
func newFakeReleaseBroker(tip string) *fakeReleaseBroker {
	return &fakeReleaseBroker{answer: branchAt(tip)}
}

func branchAt(tip string) branchAnswer {
	return func(secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error) {
		return secretbroker.ReleaseBranch{OK: true, Tip: tip, Bypass: secretbroker.ReleaseBypassNever, Revoked: true}, nil
	}
}

func (f *fakeReleaseBroker) ReleaseBranch(_ context.Context, s secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error) {
	f.mu.Lock()
	f.asked = append(f.asked, s)
	answer := f.answer
	f.mu.Unlock()
	return answer(s)
}

func (*fakeReleaseBroker) ReleaseCheck(context.Context, secretbroker.SignedReleaseCheck) (secretbroker.ReleaseAppCheck, error) {
	return secretbroker.ReleaseAppCheck{}, errors.New("not in this test")
}

func (*fakeReleaseBroker) ReleasePush(context.Context, hostclient.SignedTrainGrant, io.Reader) (secretbroker.ReleaseResult, error) {
	return secretbroker.ReleaseResult{}, errors.New("not in this test")
}

func (f *fakeReleaseBroker) says(answer branchAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer = answer
}

func (f *fakeReleaseBroker) questions() []secretbroker.SignedReleaseQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

// unlocked is answer, once the broker has seen that nothing holds the queue's settings or its releases: the
// broker reads them itself, and must not wait for the server that waits for it.
func (s *signedRig) unlocked(answer branchAnswer) branchAnswer {
	return func(q secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error) {
		if err := pgx.BeginFunc(s.ctx, s.p, func(tx pgx.Tx) error {
			for _, table := range []string{"repo_queue_settings", "repo_merge_trains"} {
				if _, err := tx.Exec(s.ctx, "SELECT 1 FROM "+table+" FOR UPDATE NOWAIT"); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			s.t.Errorf("a transaction is open while the broker is asked: %v", err)
		}
		return answer(q)
	}
}

type refusedBranch struct {
	name, why string // why is the reason to show
	answer    branchAnswer
}

// refusedBranches are the answers that stop a release, with the branch at tip.
func refusedBranches(tip string) []refusedBranch {
	const canBypass = "The release App can get past the branch's rules, which it must not."
	const blocks = "The branch has a rule that may stop a direct push."
	const notApproved = "The secret broker did not approve the branch."
	no := func(b secretbroker.ReleaseBranch, err error) branchAnswer {
		return func(secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error) { return b, err }
	}
	never := secretbroker.ReleaseBypassNever
	return []refusedBranch{
		{"a rule blocks", blocks, no(secretbroker.ReleaseBranch{Code: "rules_block", Reason: blocks, Rules: []string{"pull_request"}}, nil)},
		{"can bypass", canBypass, no(secretbroker.ReleaseBranch{Code: "can_bypass", Reason: canBypass, Tip: tip, Bypass: secretbroker.ReleaseBypassCan}, nil)},
		{"can bypass, with a yes", canBypass, no(secretbroker.ReleaseBranch{OK: true, Tip: tip, Bypass: secretbroker.ReleaseBypassCan}, nil)},
		{"nothing of a bypass", notApproved, no(secretbroker.ReleaseBranch{OK: true, Tip: tip}, nil)},
		{"no commit", notApproved, no(secretbroker.ReleaseBranch{OK: true, Bypass: never}, nil)},
		{"no reason", notApproved, no(secretbroker.ReleaseBranch{Tip: tip, Bypass: never}, nil)},
		{"no answer", "The secret broker did not answer about the branch.", no(secretbroker.ReleaseBranch{OK: true, Tip: tip, Bypass: never}, errors.New("dial private.example.com"))},
	}
}

// TestReleaseBranch: the question is signed with the key of the release's own host, works once and for a short
// time, and only a plain yes is one.
func TestReleaseBranch(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	id := s.one("SELECT id::text FROM repo_merge_trains")
	refused := func(name string, a trainAuthority, why string) {
		t.Helper()
		_, err := s.e.releaseBranch(s.ctx, a, id)
		var refusal *Refusal
		if !errors.As(err, &refusal) || refusal == nil || refusal.Msg != why {
			t.Errorf("%s: got %v, want %q", name, err, why)
		}
	}

	bypass := func(q secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error) {
		b, err := branchAt(s.base)(q)
		b.Bypass = secretbroker.ReleaseBypassUnknown
		return b, err
	}
	s.broker.says(bypass)
	for range 2 {
		if b, err := s.e.releaseBranch(s.ctx, s.a, id); err != nil || !b.OK || b.Tip != s.base || b.Bypass != secretbroker.ReleaseBypassUnknown {
			t.Fatalf("a bypass that is not known stops nothing: %+v %v", b, err)
		}
	}
	asked := s.broker.questions()
	if len(asked) != 2 || asked[0].Query.ID == asked[1].Query.ID {
		t.Fatalf("each question has its own id: %+v", asked)
	}
	for _, got := range asked {
		q := got.Query
		if !uuidRe.MatchString(q.ID) || q.TrainID != id || q.Host != "builder" || q.Repo != s.pin.Repo || q.Branch != "stable" {
			t.Errorf("asked %+v", q)
		}
		if left := q.Expires.Sub(s.e.Now()); left <= 0 || left > secretbroker.ReleaseGrantTTL {
			t.Errorf("the question holds for %s", left)
		}
		if !ed25519.Verify(s.pub, q.SigningBytes(), got.Signature) {
			t.Error("the question has no signature of its host")
		}
	}

	for _, tc := range refusedBranches(s.base) {
		s.broker.says(tc.answer)
		refused(tc.name, s.a, tc.why)
	}
	before := len(s.broker.questions())
	member, unsigned, elsewhere := s.a, s.a, s.a
	member.signer = s.a.members["builder"]
	unsigned.signer = nil
	elsewhere.host.Name = "second"
	for name, a := range map[string]trainAuthority{"member key": member, "no key": unsigned, "another host's key": elsewhere} {
		refused(name, a, "The release has no host that the server signs for.")
	}
	s.e.ReleaseBroker = nil
	refused("no broker", s.a, "The server has no secret broker for releases.")
	if len(s.broker.questions()) != before {
		t.Error("asked the broker with no key to sign with")
	}
}

// TestReleaseBranchBeforeAssembly: no release starts before the broker has read the branch, and none on a
// branch it refuses. The release shows why, and the broker is not asked at each pass.
func TestReleaseBranchBeforeAssembly(t *testing.T) {
	t.Parallel()
	state := func(s *signedRig) string {
		return s.one("SELECT release_phase||': '||why FROM repo_merge_trains WHERE state='releasing'")
	}
	for i, tc := range refusedBranches("") {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSignedRig(t, 0)
			s.broker.says(s.unlocked(refusedBranches(s.base)[i].answer)) // the branch is where it should be
			for range 3 {
				s.pass()
			}
			if got := state(s); got != "assembling: "+tc.why {
				t.Fatalf("the release is %q", got)
			}
			if s.one("SELECT count(*)::text FROM commands WHERE args->>'op'='assemble'") != "0" {
				t.Fatal("a refused branch started a release")
			}
			if n := len(s.broker.questions()); n != 1 {
				t.Fatalf("asked %d times in three passes", n)
			}
			s.running()

			s.broker.says(s.unlocked(branchAt(s.base)))
			s.after(branchAgain + time.Second)
			if _, arg := s.next("assemble"); len(arg.Items) != 2 {
				t.Fatalf("assembles %d changes", len(arg.Items))
			}
			asked := s.broker.questions()
			if len(asked) < 2 || asked[1].Query.TrainID != s.one("SELECT id::text FROM repo_merge_trains") {
				t.Fatalf("asked %+v", asked)
			}
		})
	}
	t.Run("no broker", func(t *testing.T) {
		t.Parallel()
		s := newSignedRig(t, 0)
		s.e.ReleaseBroker = nil
		for range 3 {
			s.pass()
		}
		if got := state(s); got != "assembling: The server has no secret broker for releases." {
			t.Fatalf("the release is %q", got)
		}
		if s.one("SELECT count(*)::text FROM commands WHERE args->>'op'='assemble'") != "0" {
			t.Fatal("started with no broker")
		}
	})
}

// TestReleaseBranchBeforeGrant: the host gets no push grant when the broker refuses the branch, or finds it at
// another commit than the train's base. The release stays reserved, so a grant is still possible.
func TestReleaseBranchBeforeGrant(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	s.tested(s.built(), false)
	c, arg := s.next("push")
	claim := hostclient.TrainClaim{Digest: arg.Digest(), Lease: arg.Lease}
	refused := func(name string) {
		t.Helper()
		if g, err := s.e.ClaimTrain(s.ctx, 1, "builder", c.ID, claim); err == nil || len(g.Signature) != 0 {
			t.Errorf("%s: got a grant", name)
		}
		if got := s.one("SELECT release_phase FROM repo_merge_trains WHERE state='releasing'"); got != "reserved" {
			t.Fatalf("%s: the release is %s", name, got)
		}
	}
	for _, tc := range refusedBranches(s.base) {
		s.broker.says(s.unlocked(tc.answer))
		refused(tc.name)
	}
	s.broker.says(s.unlocked(branchAt(strings.Repeat("d", 40))))
	refused("the branch moved")
	s.broker.says(s.unlocked(branchAt(arg.Build.Train.Tip)))
	refused("the branch is at the release's own tip")
	s.e.ReleaseBroker = nil
	refused("no broker")
	s.e.ReleaseBroker = s.broker

	s.broker.says(s.unlocked(func(q secretbroker.SignedReleaseQuery) (secretbroker.ReleaseBranch, error) {
		if q.Query.TrainID != arg.TrainID || !ed25519.Verify(s.pub, q.Query.SigningBytes(), q.Signature) {
			t.Error("the question is not signed for this release")
		}
		return secretbroker.ReleaseBranch{OK: true, Tip: s.base, Bypass: secretbroker.ReleaseBypassUnknown}, nil
	}))
	g, err := s.e.ClaimTrain(s.ctx, 1, "builder", c.ID, claim)
	if err != nil || !arg.MatchesGrant(c.ID, g.Grant) || !ed25519.Verify(s.pub, hostclient.GrantBytes(g.Grant), g.Signature) {
		t.Fatalf("no grant for a branch at the base: %v", err)
	}
	if got := s.one("SELECT release_phase FROM repo_merge_trains WHERE state='releasing'"); got != "pushing" {
		t.Fatalf("the release is %s", got)
	}
}
