package web

import (
	_ "embed"
	"errors"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/signoff"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The presigned sign-off panel, /embed/signoffs/{run}: what the MCP App review card frames so the
// owner reads a run's sign-off ask (the run, the step, what it asks and, for a V2 run, why the
// sign-off policy needs the owner and the changed files) and answers it inside the chat.
//
// Each decision names the exact ask the panel showed. Bots checks the address, browser proof
// cookie and one-time form value. A link returned by /mcp requires the owner's password in the native form.
// Requested secrets travel only in that form and are sealed in the decision transaction.
//
// A run's question (workflow.SignoffQuestion) uses the same panel: a reply field, and a button for
// each choice the run offered, with a form and a one-time value of its own. It is answered only in
// Bots; a link of any other kind shows it with a link to the run's page.

const embedScopeSignoff = "signoff"

//go:embed mcpapp/embed_signoff.html
var embedSignoffHTML string

var embedSignoffTmpl = template.Must(template.Must(embedProposalTmpl.Clone()).New("embed_signoff.html").Parse(embedSignoffHTML))

// signoffScope is the signed scope of a link to run's ask askEventID: the link opens that ask
// only, so a card reopened in an old chat never shows a later ask or the secrets it names.
func signoffScope(askEventID int64) string {
	return embedScopeSignoff + ":" + strconv.FormatInt(askEventID, 10)
}

func (a *app) embedSignoffURL(r *http.Request, accountID int64, runID string, askEventID int64) string {
	origin := embedOrigin(a.cfg)
	if origin == "" || accountID <= 0 || !proposalIDRe.MatchString(runID) || askEventID <= 0 {
		return ""
	}
	tok := a.panelToken(r, signoffScope(askEventID), accountID, runID)
	return origin + "/embed/signoffs/" + runID + "?ask=" + strconv.FormatInt(askEventID, 10) + "&token=" + url.QueryEscape(tok)
}

// parseAsk is a positive ask event id, or 0.
func parseAsk(raw string) int64 {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != raw {
		return 0
	}
	return n
}

type embedSignoffPageData struct {
	panelControls
	NeedsPassword                  bool
	Compact                        bool
	State, Theme, Username, RunID  string
	Ask                            int64
	Token, Version, Decided, Error string

	Title, Workflow, Host, Repo string
	StepTitle, Kind, KindText   string
	Note, AskedAt               string
	Status, StatusText          string
	StatusTone                  string // ok, warn or muted
	Waiting, Decide             bool   // it waits on its ask; the panel may decide it
	PendingSecrets              []string
	Secrets                     []workflow.SignoffSecret
	OptionalSecrets             bool
	SecretsConfigured           bool
	Review                      *workflow.SignoffReview

	Question                  bool // the ask is a question: it is answered, never approved
	Choices                   []embedQuestionChoice
	BlockedBy, BlockedMeaning string
}

// SetupUnread is whether an approval waits until the setup file's change has been read.
func (d embedSignoffPageData) SetupUnread() bool {
	return d.Review != nil && d.Review.Environment.State == signoff.EnvironmentUnread
}

// embedQuestionChoice is a choice of a question, and the decision its button makes.
type embedQuestionChoice struct{ Key, Text, Decision string }

// choiceDecision names the decision of a choice's button: the end of its form's address, and what
// its one-time value is for.
func choiceDecision(key string) string { return "choice/" + key }

func signoffKindText(kind string) string {
	switch kind {
	case workflow.SignoffRequired:
		return "Required sign-off"
	case workflow.SignoffParked:
		return "Sign-off (V2, parked)"
	case workflow.SignoffQuestion:
		return "Question from a run"
	}
	return "Sign-off"
}

func signoffStatusText(s workflow.SignoffAsk) (string, string) {
	switch {
	case s.Waiting && len(s.PendingSecrets) > 0:
		return "Waiting on you · it also asks for secrets", "warn"
	case s.Waiting && s.Kind == workflow.SignoffQuestion:
		return "Waiting on your answer", "warn"
	case s.Waiting:
		return "Waiting on your sign-off", "warn"
	case s.AskEventID == 0 && (s.Status == workflow.Running || s.Status == workflow.Waiting):
		return "On its sign-off step · it has not asked yet", "muted"
	}
	switch s.Status {
	case "succeeded":
		return "Answered · the run succeeded", "ok"
	case "failed":
		return "The run failed", "muted"
	case "canceled":
		return "The run was canceled", "muted"
	}
	return "Answered · the run goes on (" + s.Status + ")", "ok"
}

func (a *app) embedSignoffPage(w http.ResponseWriter, r *http.Request) {
	setEmbedPageHeaders(w)
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	id := r.PathValue("id")
	if !proposalIDRe.MatchString(id) {
		http.Error(w, "invalid run id", http.StatusBadRequest)
		return
	}
	tok := r.URL.Query().Get("token")
	ask := parseAsk(r.URL.Query().Get("ask"))
	data := embedSignoffPageData{
		Compact: r.URL.Query().Get("compact") == "1",
		State:   "invalid",
		Theme:   normalizeEmbedTheme(r.URL.Query().Get("theme")),
		RunID:   id,
		Ask:     ask,
		Error:   signoffEmbedError(r.URL.Query().Get("err")),
	}
	vw, err := viewer{}, errEmbedTokenInvalid
	if ask > 0 {
		vw, err = a.embedViewerFor(r, signoffScope(ask), id, tok)
	}
	switch {
	case errors.Is(err, errEmbedTokenExpired):
		data.State = "expired"
	case errors.Is(err, errEmbedTokenInvalid):
		if strings.HasPrefix(tok, "b1.") {
			writeEmbedTokenError(w, err)
			return
		}
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	default:
		data.Username = vw.acct.Username
		data.NeedsPassword = vw.sessionID == ""
		if !data.NeedsPassword {
			switch r.URL.Query().Get("err") {
			case "bad_password", "locked":
				data.Error = ""
			case "password_as_secret":
				data.Error = "Nothing was sent. Keep your Intelligence password out of secrets and notes."
			}
		}
		s, err := a.wf.SignoffAskOf(r.Context(), vw.acct.ID, id, ask)
		data.Question = s.Kind == workflow.SignoffQuestion
		switch {
		case errors.Is(err, workflow.ErrNotFound):
			if vw.sessionID != "" {
				http.NotFound(w, r)
				return
			}
			data.State = "not-found"
		case errors.Is(err, workflow.ErrNotSignoff):
			data.State = "not-signoff"
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		case s.Replaced:
			// The ask this link was signed for, in its own words; nothing that came after it.
			data.State = "replaced"
			data.Title, data.Workflow = s.Title, s.Workflow
			data.StepTitle, data.Kind, data.KindText = s.StepTitle, s.Kind, signoffKindText(s.Kind)
			data.Note, data.AskedAt = s.Note, embedTime(&s.AskedAt)
			data.Version = s.Version()
			switch d := r.URL.Query().Get("decided"); d {
			case workflow.SignoffInlineApprove, workflow.SignoffInlineReply:
				data.Decided = d
			}
		default:
			data.State = "ready"
			data.Title, data.Workflow, data.Host, data.Repo = s.Title, s.Workflow, s.Host, s.Repo
			data.StepTitle, data.Kind, data.KindText = s.StepTitle, s.Kind, signoffKindText(s.Kind)
			data.Note, data.AskedAt = s.Note, embedTime(&s.AskedAt)
			data.Status = s.Status
			data.StatusText, data.StatusTone = signoffStatusText(s)
			data.Waiting, data.PendingSecrets, data.Secrets, data.Review = s.Waiting, s.PendingSecrets, s.Secrets, s.Review
			data.OptionalSecrets = len(s.Secrets) > 0 && !s.HasExplicitSecrets()
			data.SecretsConfigured = a.cfg.SecretBox != nil
			data.Version = s.Version()
			data.Decide = s.Decidable()
			var decisions []string
			switch {
			case data.Question:
				data.BlockedBy, data.BlockedMeaning = s.BlockedBy, s.BlockedMeaning
				data.Decide = data.Decide && vw.sessionID != ""
				if data.Decide {
					decisions = append(decisions, workflow.SignoffInlineReply)
					for _, c := range s.Choices {
						data.Choices = append(data.Choices, embedQuestionChoice{c.Key, c.Text, choiceDecision(c.Key)})
						decisions = append(decisions, choiceDecision(c.Key))
					}
				}
			case data.Decide:
				decisions = []string{workflow.SignoffInlineApprove, workflow.SignoffInlineReply}
			}
			data.panelControls = a.controls(r, vw, "signoffs", id, data.Version, decisions...)
			if data.Decide && !data.NeedsProof {
				data.Token = tok
			}
			switch d := r.URL.Query().Get("decided"); d {
			case workflow.SignoffInlineApprove, workflow.SignoffInlineReply:
				data.Decided = d
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = embedSignoffTmpl.Execute(w, data)
}

// signoffEmbedError is what the panel says of a refusal. It comes back empty, so it also says what is lost.
func signoffEmbedError(code string) string {
	why := ""
	switch code {
	case "bad_password":
		why = "Enter your Intelligence password to decide: it was missing or wrong."
	case "locked":
		why = "Too many wrong passwords. Wait 15 minutes, or answer it in Intelligence."
	case "changed":
		return "This ask changed since you read it: it was answered elsewhere, the run moved, or it asked again. Here it is as it is now."
	case "secrets":
		why = "Fill in every secret, or choose to answer without them."
	case "secret_in_text":
		why = "A secret’s value was also in your note."
	case "password_as_secret":
		why = "Your Intelligence password was in your note or a secret field. The agent must never get it."
	case "elsewhere":
		why = "This run waits on secrets from another ask too. Answer it on its page in Intelligence."
	case "refused":
		why = "Could not record that. A reply needs text; or open the run in Intelligence."
	default:
		return ""
	}
	return why + " Nothing was sent. Your note, reply, and choices were not kept: enter them again."
}

// askOfVersion is the ask event id a posted version names for run, or 0.
func askOfVersion(run, version string) int64 {
	rest, ok := strings.CutPrefix(version, run+":")
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// embedFormDecideSignoff: POST /embed/form/signoffs/{run}/approve or /reply, a native form post
// from the panel with the presigned token, the version (ask) shown, the password for MCP links and text
// (an optional note with an approval; the reply itself) and, for an ask for secrets, a secret:<id>
// for each or withoutSecrets=1, answered with a 303 back to the panel.
// There is deliberately no JSON route: no script handles the password.
//
// POST /embed/form/signoffs/{run}/choice/{key} is a reply with one of a question's choices. It takes
// no text: the engine reads the choice's from the ask.
func (a *app) embedFormDecideSignoff(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		choice := r.PathValue("key")
		decision, route := action, action
		if choice != "" {
			decision, route = choiceDecision(choice), "choice/{key}"
		}
		refuse := func(reason string) {
			a.recordRefusal(r, nil, "approval_link.use", "route", "POST /embed/form/signoffs/{id}/"+route, reason)
		}
		if !refuseEmbedAuthHeader(w, r) {
			refuse("authorization_header")
			return
		}
		if !a.embedFormOriginAllowed(r) {
			refuse("invalid_origin")
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		if !parseEmbedForm(w, r) {
			refuse("invalid_form")
			return
		}
		id := r.PathValue("id")
		if !proposalIDRe.MatchString(id) {
			refuse("invalid_run")
			http.Error(w, "invalid run id", http.StatusBadRequest)
			return
		}
		tok := r.PostForm.Get("token")
		version := r.PostForm.Get("version")
		// The link is signed for one ask: the version posted must name it, or the token fails.
		ask := askOfVersion(id, version)
		if ask <= 0 {
			refuse("invalid_version")
			panelConflict(w, r)
			return
		}
		v, err := a.embedViewerFor(r, signoffScope(ask), id, tok)
		if err != nil {
			writeEmbedTokenError(w, err)
			return
		}
		if !a.usePanelAction(w, r, v, "signoffs", id, version, decision) {
			return
		}
		ctx := r.Context()
		back := func(key, value string) {
			http.Redirect(w, r, embedRedirectURL("/embed/signoffs/"+id, tok, r.PostForm.Get("theme"),
				keepCompact(r, url.Values{"ask": {strconv.FormatInt(ask, 10)}, key: {value}})), http.StatusSeeOther)
		}
		record := func(outcome string, detail audit.Words) {
			if err := a.wf.RecordSignoffInlineAttempt(ctx, v.acct.ID, id, ask, action, outcome, detail); err != nil {
				log.Printf("run %s: record inline sign-off %s attempt: %v", id, action, err)
			}
		}
		var since time.Time
		var password string
		if v.sessionID == "" {
			since = a.cfg.Now().Add(-workflow.InlinePasswordFailureWindow)
			failures, err := a.wf.InlinePasswordFailures(ctx, v.acct.ID, since)
			if err != nil {
				http.Error(w, "could not check the decision", http.StatusInternalServerError)
				return
			}
			if failures >= workflow.MaxInlinePasswordFailures {
				record("locked", "too many wrong passwords")
				back("err", "locked")
				return
			}
			password = r.PostForm.Get("password")
			if password == "" {
				record("refused", "no password")
				back("err", "bad_password")
				return
			}
			if _, err := a.store.Authenticate(ctx, v.acct.Username, password); err != nil {
				if !errors.Is(err, accounts.ErrBadCredentials) {
					http.Error(w, "could not check the password", http.StatusInternalServerError)
					return
				}
				record("bad_password", "")
				back("err", "bad_password")
				return
			}
		}
		d := workflow.SignoffDecision{Version: version, Action: action, Text: formLines(r.PostForm.Get("text")), WithoutSecrets: r.PostForm.Get("withoutSecrets") == "1", Choice: choice}
		secrets := embedFormSecrets(r)
		if v.sessionID != "" && len(secrets) > workflow.MaxSignoffSecrets {
			record("refused", "too many secret fields")
			back("err", "secrets")
			return
		}
		// External cards can compare against the password just entered. In Bots, compare
		// whole values against the account hash without changing the value to be sealed.
		safe := func(value, field string) bool {
			if v.sessionID == "" {
				if !strings.Contains(value, password) {
					return true
				}
			} else {
				matched, err := a.signoffPasswordMatch(r, v, value)
				if err != nil {
					http.Error(w, "could not check the password", http.StatusInternalServerError)
					return false
				}
				if !matched {
					return true
				}
			}
			record("refused", "the account password was given "+audit.Words(field))
			back("err", "password_as_secret")
			return false
		}
		if !safe(d.Text, "in text") {
			return
		}
		for _, s := range secrets {
			if !safe(s.Value, "as a secret") {
				return
			}
			d.Secrets = append(d.Secrets, workflow.SecretSubmission{ID: s.Name, Value: s.Value})
		}
		// The decision records its own audit row in its transaction; only refusals are recorded here.
		err = a.wf.DecideSignoffInline(ctx, v.acct.ID, v.acct.Username, id, d, since)
		var refusal *workflow.Refusal
		switch {
		case err == nil:
			back("decided", action)
		case errors.Is(err, workflow.ErrInlineLocked):
			record("locked", "too many wrong passwords")
			back("err", "locked")
		case errors.Is(err, workflow.ErrSignoffAskChanged):
			record("refused", audit.ReasonOf(err))
			panelConflict(w, r)
		case errors.Is(err, workflow.ErrSignoffNeedsSecrets):
			record("refused", audit.ReasonOf(err))
			back("err", "secrets")
		case errors.Is(err, workflow.ErrSecretInText):
			record("refused", audit.ReasonOf(err))
			back("err", "secret_in_text")
		case errors.Is(err, workflow.ErrSignoffSecretsElsewhere):
			record("refused", audit.ReasonOf(err))
			back("err", "elsewhere")
		case errors.Is(err, workflow.ErrNotFound) && v.sessionID != "":
			refuse("not_found")
			http.NotFound(w, r)
		case errors.Is(err, workflow.ErrNotFound), errors.Is(err, workflow.ErrSecretsNotConfigured), errors.As(err, &refusal):
			record("refused", audit.ReasonOf(err))
			back("err", "refused")
		default:
			log.Printf("run %s: inline sign-off %s: %v", id, action, err)
			http.Error(w, "could not record the decision", http.StatusInternalServerError)
		}
	}
}

func (a *app) signoffPasswordMatch(r *http.Request, v viewer, value string) (bool, error) {
	for value != "" {
		_, err := a.store.Authenticate(r.Context(), v.acct.Username, value)
		if !errors.Is(err, accounts.ErrBadCredentials) {
			return err == nil, err
		}
		trimmed := strings.TrimSpace(value)
		if trimmed == value {
			break
		}
		value = trimmed
	}
	return false, nil
}
