package web

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// proposalPrefixRe is a lowercase proposal UUID or a prefix of one.
var proposalPrefixRe = regexp.MustCompile(`^[0-9a-f-]{1,36}$`)

// mcpShowProposal answers show_proposal: the account's proposal that ref (an id or unique
// prefix) names, with its review link and, while it is still pending, a freshly presigned
// embedURL. A presigned link lasts 24 hours, and a stored transcript keeps it without its token
// (internal/redact), so reopening a proposal later needs a new one; this is that path, and unlike
// propose_mutation or workflow_prefill it writes nothing. It grants no capability an MCP token
// lacked: workflow_prefill already returns an embedURL for any of the account's proposals.
func (a *app) mcpShowProposal(r *http.Request, account int64, ref string) (map[string]string, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	switch {
	case ref == "":
		return nil, errors.New("id is required: a workflow_proposals.id or a unique prefix of one")
	case !proposalPrefixRe.MatchString(ref):
		return nil, errors.New("id must be a proposal id or a prefix of one")
	}
	rows, err := a.cfg.DB.Query(r.Context(), `SELECT id::text, effective_status FROM workflow_proposal_status
		WHERE account_id = $1 AND id::text LIKE $2 || '%'
		ORDER BY (id::text = $2) DESC, created_at DESC LIMIT 2`, account, ref)
	if err != nil {
		return nil, err
	}
	type match struct{ id, status string }
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (match, error) {
		var m match
		return m, row.Scan(&m.id, &m.status)
	})
	if err != nil {
		return nil, err
	}
	switch {
	case len(found) == 0:
		return nil, fmt.Errorf("no workflow proposal matching %q in this account", ref)
	case len(found) > 1 && found[0].id != ref:
		return nil, fmt.Errorf("id %q matches more than one proposal; use a longer prefix", ref)
	}
	p := found[0]
	res := map[string]string{"id": p.id, "status": p.status, "approvalURL": a.proposalURL(r, p.id)}
	if p.status == "pending" {
		if embedURL := a.embedProposalURL(r, account, p.id); embedURL != "" {
			res["embedURL"] = embedURL
		}
	}
	return res, nil
}
