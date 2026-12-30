package web

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/devbox"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Request details stay inside the signed frame. The host and its model need
// only the identity, current status and ordinary signed-in page.
type reviewRequest struct {
	panelControls
	Standing                                                      *workflow.StandingInput
	Access                                                        *secretbroker.ApprovalReview
	Permission, Delivery                                          string
	InContainer                                                   bool
	Kind, ID, Version, Status, Page, Theme, Token, Decline, Error string
	Compact, Changed                                              bool
	Rental                                                        *devbox.Proposal
	Expires, RetryNotice                                          string
}

var requestTools = map[string]string{
	"standing_input": "Show the full standing input, where it applies and who asked, for the owner to approve or withdraw.",
	"run_access":     "Show the access requested by a run for the owner to approve or deny, by secret approval id. Never returns credential values.",
	"devbox":         "Show a dev box rental for the owner to approve with the same or lower limits, or deny.",
}

//go:embed ts/hosts/rental-retry.txt
var rentalRetryNotice string

//go:embed mcpapp/embed_request.html
var requestHTML string
var requestTemplate = template.Must(template.Must(embedProposalTmpl.Clone()).New("request").Parse(requestHTML))

func (a *app) readRequest(r *http.Request, account int64, kind, id string) (reviewRequest, error) {
	d := reviewRequest{ID: id, Kind: kind, Decline: "deny"}
	if !proposalIDRe.MatchString(id) {
		return d, pgx.ErrNoRows
	}
	switch kind {
	case "standing_input":
		d.Page, d.Decline = "/workflows#standing-inputs", "withdraw"
		s := new(workflow.StandingInput)
		d.Standing = s
		err := a.cfg.DB.QueryRow(r.Context(), `SELECT i.xmin::text,v.effective_status,i.text,coalesce(i.workflow_id::text,''),i.repo,i.created_by,i.expires_at
 FROM workflow_standing_inputs i JOIN workflow_standing_input_status v USING(id)
 WHERE i.account_id=$1 AND i.id=$2`, account, id).Scan(&d.Version, &d.Status, &s.Text, &s.WorkflowID, &s.Repo, &s.CreatedBy, &s.ExpiresAt)
		if err != nil {
			return d, err
		}
		d.Expires = s.ExpiresAt.UTC().Format(time.RFC3339)
	case "run_access":
		access, err := a.secretAdmin.ReviewApproval(r.Context(), account, id)
		if err != nil {
			return d, err
		}
		d.Page = "/workflow-runs/" + access.RunID
		d.Access = &access
		d.Status, d.Version = access.Status, access.Version
		d.Permission = "Use " + access.Name + " for API calls"
		if access.Engine == "pdw" {
			d.Permission = "PDW"
			switch access.Access {
			case "write":
				d.Permission += " · may read and write"
			case "read":
				d.Permission += " · read-only"
			}
		}
		switch access.Delivery {
		case "proxy":
			d.Delivery = "gateway proxy"
		case "exec_env":
			d.Delivery, d.InContainer = "environment variable (exec_env)", true
		case "tmpfs_file":
			d.Delivery, d.InContainer = "in-memory file (tmpfs_file)", true
		default:
			d.Delivery = "No matching live grant"
		}

	case "devbox":
		p := new(devbox.Proposal)
		d.Rental = p
		d.RetryNotice = strings.TrimSpace(rentalRetryNotice)
		d.Page = "/hosts#devboxes"
		err := a.cfg.DB.QueryRow(r.Context(), `SELECT xmin::text,status,provider,spec_json,hourly_usd,
 idle_timeout_min,hard_lifetime_min,spend_cap_usd,trigger_reason,repos,queued_run_ids::text[],runtime,pool,expires_at
 FROM devbox_proposals WHERE account_id=$1 AND id=$2`, account, id).Scan(&d.Version, &d.Status, &p.Provider, &p.Spec, &p.HourlyUSD,
			&p.IdleTimeoutMin, &p.HardLifetimeMin, &p.SpendCapUSD, &p.TriggerReason, &p.Repos, &p.QueuedRunIDs, &p.Runtime, &p.Pool, &p.ExpiresAt)
		if err != nil {
			return d, err
		}
		d.Expires = p.ExpiresAt.UTC().Format(time.RFC3339)
		if d.Status == "pending" && !a.cfg.Now().Before(p.ExpiresAt) {
			d.Status = "expired"
		}
	default:
		return d, pgx.ErrNoRows
	}
	return d, nil
}

func (a *app) showRequest(r *http.Request, account int64, kind, id string) (map[string]any, string, error) {
	d, err := a.readRequest(r, account, kind, id)
	if err != nil {
		return nil, "", err
	}
	pending := d.Status == "pending"
	result := map[string]any{"id": d.ID, "requestKind": kind, "reviewURL": requestOrigin(a.cfg, r) + d.Page, "status": d.Status, "needsDecision": pending}
	var address string
	if origin := embedOrigin(a.cfg); pending && origin != "" {
		tok := a.panelToken(r, kind+":"+d.Version, account, id)
		address = origin + "/embed/" + kind + "/" + id + "?token=" + url.QueryEscape(tok) + "&version=" + url.QueryEscape(d.Version)
	}
	return result, address, nil
}

func privateReviewResult(w http.ResponseWriter, id json.RawMessage, result map[string]any, address string) {
	body, _ := json.Marshal(result)
	out := map[string]any{"isError": false, "structuredContent": result, "content": []any{map[string]string{"type": "text", "text": string(body)}}}
	if address != "" {
		out["_meta"] = map[string]any{"intelligence/review": map[string]string{"embedURL": address}}
	}
	mcpResult(w, id, out)
}

func (a *app) requestCall(w http.ResponseWriter, r *http.Request, id json.RawMessage, account int64, kind string, args json.RawMessage) {
	var req struct {
		ID string `json:"id"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if decodeMCP(dec, &req) != nil || !proposalIDRe.MatchString(req.ID) {
		mcpError(w, id, -32602, "expected one request id")
		return
	}
	result, address, err := a.showRequest(r, account, kind, req.ID)
	if err != nil {
		mcpResult(w, id, map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": "Request unavailable in this account."}}})
		return
	}
	privateReviewResult(w, id, result, address)
}

func ownerPanelHeaders(w http.ResponseWriter, r *http.Request) bool {
	for _, name := range []string{workflow.AgentTokenHeader, workflow.HostKeyHeader, workflow.BotTurnHeader, workflow.BotTurnKeyHeader, runTokenHeader} {
		if hasHeader(r.Header, name) {
			http.Error(w, "owner review required", http.StatusUnauthorized)
			return false
		}
	}
	return refuseEmbedAuthHeader(w, r)
}

func (a *app) requestPanel(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		setEmbedPageHeaders(w)
		if !ownerPanelHeaders(w, r) {
			return
		}
		fields := r.URL.Query()
		post := r.Method == http.MethodPost
		if post {
			if !a.embedFormOriginAllowed(r) {
				http.Error(w, "cross-site request refused", http.StatusForbidden)
				return
			}
			if !parseEmbedForm(w, r) {
				return
			}
			fields = r.PostForm
		}
		id, action := r.PathValue("id"), r.PathValue("action")
		version, tok := fields.Get("version"), fields.Get("token")
		v, err := a.embedViewerFor(r, kind+":"+version, id, tok)
		if err != nil || version == "" {
			if errors.Is(err, errEmbedTokenExpired) {
				writeEmbedTokenError(w, err)
			} else {
				writeEmbedTokenError(w, errEmbedTokenInvalid)
			}
			return
		}
		if post && !a.usePanelAction(w, r, v, kind, id, version, action) {
			return
		}
		d, err := a.readRequest(r, v.acct.ID, kind, id)
		if err != nil {
			panelConflict(w, r)
			return
		}
		d.Changed = d.Version != version
		if post {
			if d.Changed || d.Status != "pending" || action != "approve" && action != d.Decline || a.decideRequest(r, v, d, action) != nil {
				panelConflict(w, r)
				return
			}
			http.Redirect(w, r, embedRedirectURL("/embed/"+kind+"/"+id, tok, fields.Get("theme"), keepCompact(r, url.Values{"version": {version}})), http.StatusSeeOther)
			return
		}
		d.Theme = normalizeEmbedTheme(fields.Get("theme"))
		d.Compact = fields.Get("compact") == "1"
		if !d.Changed && d.Status == "pending" {
			d.panelControls = a.controls(r, v, kind, id, version, "approve", d.Decline)
			d.ReviewPage = d.Page
			if !d.NeedsProof {
				d.Token = tok
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = requestTemplate.Execute(w, d)
	}
}

func (a *app) decideRequest(r *http.Request, v viewer, d reviewRequest, action string) error {
	ctx, account, by := r.Context(), v.acct.ID, v.acct.Username
	switch d.Kind {
	case "standing_input":
		if action == "withdraw" {
			return a.wf.WithdrawShownStandingInput(ctx, account, d.ID, by, "", d.Version)
		}
		_, err := a.wf.ApproveShownStandingInput(ctx, account, d.ID, by, d.Version)
		return err
	case "run_access":
		return a.secretAdmin.DecideShownApproval(ctx, account, by, d.ID, action == "approve", d.Version)

	case "devbox":
		if a.devboxDet == nil {
			return devbox.ErrProposalNotFound
		}
		if action == "deny" {
			return a.devboxDet.DenyShownProposal(ctx, account, d.ID, by, d.Version)
		}
		p := d.Rental
		opts := devbox.ApprovalOpts{ShownVersion: d.Version}
		for key, dst := range map[string]**int{"idle": &opts.IdleTimeoutMin, "lifetime": &opts.HardLifetimeMin} {
			if r.PostForm.Has(key) {
				n, err := strconv.Atoi(r.PostForm.Get(key))
				if err != nil || n < 1 || key == "idle" && n > p.IdleTimeoutMin || key == "lifetime" && n > p.HardLifetimeMin {
					return devbox.ErrInvalidCaps
				}
				*dst = &n
			}
		}
		if r.PostForm.Has("cap") {
			capUSD, err := strconv.ParseFloat(strings.TrimSpace(r.PostForm.Get("cap")), 64)
			if err != nil || !(capUSD > 0 && capUSD <= p.SpendCapUSD) {
				return devbox.ErrInvalidCaps
			}
			opts.SpendCapUSD = &capUSD
		}
		_, err := a.devboxDet.ApproveProposal(ctx, account, d.ID, by, opts)
		return err
	}
	return pgx.ErrNoRows
}
