package secretbroker

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// A shell session's reach (docs/runtime-and-security.md, Shell sessions): reads of its own GitHub
// repository, and PDW and proxy secrets that are granted to its account or repository, or that the owner
// approves for the session. No value enters it, and PDW is read-only.

// errShellRoot refuses a shell's run credential wherever a value or a session would enter its container.
var errShellRoot = &DeniedError{Reason: "a shell session reaches secrets only through the gateway"}

// shellPrincipals are what grants can name of a shell: its repository. Standing PDW is not among them (v2
// stays false): the owner gave that to V2 workflows, and a shell is none.
func (b *Broker) shellPrincipals(ctx context.Context, q querier, account int64, id string) (principals, error) {
	p := principals{shell: true}
	var repo string
	err := q.QueryRow(ctx, `SELECT repo_url, created_at, box_id IS NOT NULL FROM shell_sessions WHERE id = $1::uuid AND account_id = $2 AND ended_at IS NULL`,
		id, account).Scan(&repo, &p.createdAt, &p.personal)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	if p.repos = repoPrincipals(repo); repo != "" {
		p.repos = append(p.repos, "https://"+repo) // its clone URL, which a run is known by
	}
	return p, err
}

// shellGrant is the GitHub repository name in the catalog as it is granted to rt's shell, refused when its
// grant waits on an approval: the owner opens a shell in the repository it is for.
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
	var personal bool
	err := q.QueryRow(ctx, `SELECT repo_url, box_id IS NOT NULL FROM shell_sessions WHERE id = $1::uuid AND account_id = $2 AND ended_at IS NULL`,
		rt.Owner.ShellID, rt.AccountID).Scan(&own, &personal)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || personal || own == repo {
		return err
	}
	r, err := b.shellGrant(ctx, q, rt, repo)
	if err == nil && r.Engine != "github_app" {
		err = &DeniedError{Reason: repo + " is not a repository in the secret catalog"}
	}
	return err
}

// shellAsk is the catalog entry name as rt's shell may have it: as it is granted to its repository or
// account, or else as its owner may approve it for this session alone. The owner's yes to one session is
// the whole of that grant, so it is never less than an approval, whatever the catalog asks.
func (b *Broker) shellAsk(ctx context.Context, q querier, account int64, o Owner, name string) (resolved, error) {
	p, err := b.shellPrincipals(ctx, q, account, o.ShellID)
	if err != nil {
		return resolved{}, err
	}
	r, err := b.resolve(ctx, q, account, p, Requested{Name: name, Source: "run"})
	var denied *DeniedError
	if errors.As(err, &denied) && r.ID != "" {
		ask := "per_run"
		r.delivery, r.approval, err = r.DeliveryDefault, effectiveApproval(r.Approval, r.Sensitivity, &ask), nil
	}
	switch {
	case err != nil:
		return r, err
	case r.Engine != "static" && r.Engine != "pdw":
		err = &DeniedError{Reason: name + " is not a proxy secret or PDW"}
	case r.delivery != "proxy":
		err = &DeniedError{Reason: name + " is delivered as " + r.delivery + ", which a shell never gets: only the gateway's proxy"}
	case r.Engine == "pdw" && r.approval == "per_use":
		err = &DeniedError{Reason: name + " is granted per_use, but one PDW token serves many requests: grant it none or per_run"}
	}
	return r, err
}

// shellApproved is nil once the owner approved catalog entry r for o's session, which it asks for.
func (b *Broker) shellApproved(ctx context.Context, q querier, account int64, o Owner, r resolved) error {
	id, status, err := b.runApproval(ctx, q, account, o, r.ID, "", "")
	switch {
	case err != nil:
		return err
	case status == "pending":
		return &PendingError{ApprovalID: id, Scope: "per_run"}
	case status == "denied":
		return &DeniedError{Reason: r.Name + " was denied for this shell"}
	}
	return nil
}

// shellSecret is policy for a shell: a static secret, to the gateway alone.
func (b *Broker) shellSecret(ctx context.Context, q querier, rt root, name string, gateway bool, approvalID string) (resolved, string, error) {
	if !gateway {
		return resolved{}, "", errShellRoot
	}
	r, err := b.shellAsk(ctx, q, rt.AccountID, rt.Owner, name)
	if err == nil && r.Engine != "static" {
		err = &DeniedError{Reason: name + " is not a proxy secret"}
	}
	useID := ""
	if err == nil && r.approval == "per_run" {
		err = b.shellApproved(ctx, q, rt.AccountID, rt.Owner, r)
	} else if err == nil && r.approval == "per_use" {
		useID, err = b.useApproval(ctx, q, rt, r.ID, approvalID, name, "", "")
	}
	if err != nil {
		return resolved{}, "", err
	}
	return r, useID, nil
}

// shellPDWPolicy is a shell's PDW reach: read, whatever the grant allows.
func (b *Broker) shellPDWPolicy(ctx context.Context, rt root, pol pdwPolicy) (pdwPolicy, error) {
	r, err := b.shellAsk(ctx, b.DB, rt.AccountID, rt.Owner, pol.name)
	if err == nil {
		err = b.pdwConfigured(ctx, rt.AccountID)
	}
	if err == nil && r.approval != "none" {
		err = b.shellApproved(ctx, b.DB, rt.AccountID, rt.Owner, r)
	}
	if err != nil {
		return pol, err
	}
	pol.access = "read"
	return pol, nil
}

// pdwConfigured is ErrEngine when there is no PDW engine, or no issuer of the account's behind it. The
// owner is asked for nothing then: their yes would open nothing.
func (b *Broker) pdwConfigured(ctx context.Context, account int64) error {
	if b.PDW == nil {
		return ErrEngine
	}
	_, err := b.Root(ctx, account, PDWRootName)
	if errors.Is(err, ErrNotFound) {
		return ErrEngine
	}
	return err
}

// evaluateShell is Evaluate for a shell that opens: what each secret it names comes to, asking the owner
// for those that wait. A request needs no record of its own: the session asks by using it too.
func (b *Broker) evaluateShell(ctx context.Context, account int64, o Owner, reqs []Requested) ([]Decision, error) {
	if !isUUID(o.ShellID) || o.RunID != "" || len(reqs) > maxRequests {
		return nil, ErrBadRequest
	}
	out := make([]Decision, 0, len(reqs))
	for _, req := range reqs {
		if !validName(req.Name) {
			return nil, ErrBadRequest
		}
		d := Decision{Name: req.Name, Status: "granted"}
		r, err := b.shellAsk(ctx, b.DB, account, o, req.Name)
		if err == nil && r.Engine == "pdw" {
			d.Access, err = "read", b.pdwConfigured(ctx, account)
		}
		if err == nil {
			d.Delivery, d.Approval = r.delivery, r.approval
			switch r.approval {
			case "per_run":
				err = b.shellApproved(ctx, b.DB, account, o, r)
			case "per_use":
				d.Status = "per_use"
			}
		}
		var denied *DeniedError
		var pending *PendingError
		switch {
		case errors.As(err, &pending):
			d.Status, d.ApprovalID = "awaiting_approval", pending.ApprovalID
		case errors.As(err, &denied):
			d.Status = "denied"
			if r.ID == "" {
				d.Status = "unknown"
			}
		case errors.Is(err, ErrEngine):
			d.Status = "unavailable"
		case err != nil:
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}
