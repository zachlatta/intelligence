package secretbroker

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// A shell session's reach (docs/runtime-and-security.md, Shell sessions): reads of its own GitHub
// repository, and what is granted to its account or repository with no approval, asked for by using it.
// No approval is ever asked for a shell, no value enters it, and PDW is read-only.

// errShellRoot refuses a shell's run credential wherever a value or a session would enter its container.
var errShellRoot = &DeniedError{Reason: "a shell session reaches secrets only through the gateway"}

// shellPrincipals are what grants can name of a shell: its repository. Standing PDW is not among them (v2
// stays false): the owner gave that to V2 workflows, and a shell is none.
func (b *Broker) shellPrincipals(ctx context.Context, q querier, account int64, id string) (principals, error) {
	var p principals
	var repo string
	err := q.QueryRow(ctx, `SELECT repo_url, created_at FROM shell_sessions WHERE id = $1::uuid AND account_id = $2 AND ended_at IS NULL`,
		id, account).Scan(&repo, &p.createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	p.repos = repoPrincipals(repo)
	return p, err
}

// shellGrant is the catalog entry name as it is granted to rt's shell, refused when its grant waits on
// an approval.
func (b *Broker) shellGrant(ctx context.Context, q querier, rt root, name string) (resolved, error) {
	p, err := b.shellPrincipals(ctx, q, rt.AccountID, rt.Owner.ShellID)
	if err != nil {
		return resolved{}, err
	}
	r, err := b.resolve(ctx, q, rt.AccountID, p, Requested{Name: name, Source: "run"})
	var denied *DeniedError
	if errors.As(err, &denied) {
		return r, &DeniedError{Reason: name + " is not granted to this shell's repository or account"}
	}
	if err == nil && r.approval != "none" {
		err = &DeniedError{Reason: name + " needs the owner's approval, which a shell session cannot ask for"}
	}
	return r, err
}

// shellGitHub is whether rt's shell may read repo.
func (b *Broker) shellGitHub(ctx context.Context, q querier, rt root, repo string) error {
	var own string
	err := q.QueryRow(ctx, `SELECT repo_url FROM shell_sessions WHERE id = $1::uuid AND account_id = $2 AND ended_at IS NULL`,
		rt.Owner.ShellID, rt.AccountID).Scan(&own)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || own == repo {
		return err
	}
	r, err := b.shellGrant(ctx, q, rt, repo)
	if err == nil && r.Engine != "github_app" {
		err = &DeniedError{Reason: repo + " is not a repository in the secret catalog"}
	}
	return err
}

// shellSecret is policy for a shell: a static secret, to the gateway alone.
func (b *Broker) shellSecret(ctx context.Context, q querier, rt root, name string, gateway bool) (resolved, error) {
	if !gateway {
		return resolved{}, errShellRoot
	}
	r, err := b.shellGrant(ctx, q, rt, name)
	switch {
	case err != nil:
		return resolved{}, err
	case r.Engine != "static":
		return resolved{}, &DeniedError{Reason: name + " is not a proxy secret"}
	case r.delivery != "proxy":
		return resolved{}, &DeniedError{Reason: name + " is granted as " + r.delivery + ", not to the gateway"}
	}
	return r, nil
}

// shellPDWPolicy is a shell's PDW reach: read, whatever the grant allows.
func (b *Broker) shellPDWPolicy(ctx context.Context, rt root, pol pdwPolicy) (pdwPolicy, error) {
	r, err := b.shellGrant(ctx, b.DB, rt, pol.name)
	if err != nil {
		return pol, err
	}
	if r.delivery != "proxy" {
		return pol, &DeniedError{Reason: pol.name + " is granted as " + r.delivery + ": PDW goes only through the gateway's /pdw/ route"}
	}
	pol.access = "read"
	return pol, nil
}
