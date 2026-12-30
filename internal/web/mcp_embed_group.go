package web

import (
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/zachlatta/intelligence/internal/workflow"
)

//go:embed mcpapp/embed_group.html
var embedGroupHTML string
var embedGroupTmpl = template.Must(template.Must(embedProposalTmpl.Clone()).New("embed_group.html").Parse(embedGroupHTML))

func groupVersion(members []workflow.BotChange) string {
	h := sha256.New()
	for _, m := range members {
		_, _ = fmt.Fprintf(h, "%s:%d\n", m.ID, m.Revision)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (a *app) groupURL(r *http.Request, account int64, id string, members []workflow.BotChange) string {
	version := groupVersion(members)
	tok := a.panelToken(r, "group:"+version, account, id)
	return embedOrigin(a.cfg) + "/embed/bot-groups/" + id + "?token=" + url.QueryEscape(tok) + "&version=" + version
}

func (a *app) embedGroup(w http.ResponseWriter, r *http.Request) {
	setEmbedPageHeaders(w)
	if !refuseEmbedAuthHeader(w, r) {
		return
	}
	id := r.PathValue("id")
	args := r.URL.Query()
	post := r.Method == http.MethodPost
	if post {
		if !a.embedFormOriginAllowed(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		if !parseEmbedForm(w, r) {
			return
		}
		args = r.PostForm
	}
	version, tok := args.Get("version"), args.Get("token")
	if version == "" {
		panelConflict(w, r)
		return
	}
	v, err := a.embedViewerFor(r, "group:"+version, id, tok)
	if err != nil {
		writeEmbedTokenError(w, err)
		return
	}
	action := r.PathValue("action")
	if post && action != "approve" && action != "reject" {
		http.NotFound(w, r)
		return
	}
	if post && !a.usePanelAction(w, r, v, "bot-groups", id, version, action) {
		return
	}
	data := struct {
		panelControls
		ID, Token, Theme, Version, Decided, Error string
		RetryURL                                  string
		Selected                                  map[string]bool
		Members                                   []workflow.BotChange
	}{ID: id, Token: tok, Theme: normalizeEmbedTheme(args.Get("theme")), Version: version}
	if !post && (args.Get("decided") == "approve" || args.Get("decided") == "reject") {
		data.Decided = args.Get("decided")
	} else {
		group, err := a.wf.BotChangeGroup(r.Context(), v.acct.ID, id)
		if err != nil {
			http.Error(w, "could not read requests", http.StatusInternalServerError)
			return
		}
		if len(group) < 2 || groupVersion(group) != version {
			panelConflict(w, r)
			return
		}
		data.Members = group
		if !post {
			data.panelControls = a.controls(r, v, "bot-groups", id, version, "approve", "reject")
		}
	}
	if post {
		var seen []workflow.SeenProposal
		for _, m := range data.Members {
			if slices.Contains(args["selected"], m.ID) {
				seen = append(seen, workflow.SeenProposal{ID: m.ID, Revision: m.Revision})
			}
		}
		if len(seen) != len(args["selected"]) {
			http.Error(w, "choose only bots in this request", http.StatusBadRequest)
			return
		}
		if len(seen) == 0 {
			err = &workflow.Refusal{Msg: "Select at least one bot."}
		} else {
			err = a.wf.DecideBotChanges(r.Context(), v.acct.ID, v.acct.Username, action, "", data.Members, seen)
		}
		if errors.Is(err, workflow.ErrNotFound) {
			panelConflict(w, r)
			return
		}
		var ref *workflow.Refusal
		if errors.As(err, &ref) && !ref.Forbidden {
			// A refusal can leave the signed group intact. Keep the same
			// choices and explain which selection the owner can change.
			latest, readErr := a.wf.BotChangeGroup(r.Context(), v.acct.ID, id)
			if readErr != nil || !slices.Equal(latest, data.Members) {
				panelConflict(w, r)
				return
			}
			data.Error = ref.Msg
			status := http.StatusBadRequest
			if ref.Conflict {
				status = http.StatusConflict
			}
			data.Selected = make(map[string]bool, len(seen))
			for _, m := range seen {
				data.Selected[m.ID] = true
			}
			// Only the new GET can give the browser buttons. Keep the explanation
			// and choices in the fragment so they stay out of the request.
			data.panelControls = a.controls(r, v, "bot-groups", id, version)
			data.RetryURL = embedRedirectURL("/embed/bot-groups/"+id, tok, data.Theme, url.Values{"version": {version}}) +
				"#" + url.Values{"error": {ref.Msg}, "selected": args["selected"]}.Encode()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
			_ = embedGroupTmpl.Execute(w, data)
			return
		}
		if err != nil {
			workflowError(w, err)
			return
		}
		http.Redirect(w, r, embedRedirectURL("/embed/bot-groups/"+id, tok, data.Theme, url.Values{"version": {version}, "decided": {action}}), http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = embedGroupTmpl.Execute(w, data)
}

// panelConflict replaces the submitted document of a request that changed, clearing all input.
func panelConflict(w http.ResponseWriter, r *http.Request) {
	panelRefused(w, r, http.StatusConflict, "")
}

func panelFields(r *http.Request) bool {
	common := "token theme compact"
	if strings.HasPrefix(r.PostForm.Get("token"), "b1.") {
		common += " " + panelActionField
	}
	fields := ""
	switch {
	case strings.HasPrefix(r.URL.Path, "/embed/form/workflow-proposals/"):
		fields = "revision"
		if !strings.HasPrefix(r.PostForm.Get("token"), "b1.") && !strings.HasSuffix(r.URL.Path, "/undo") {
			fields += " password"
		}
		if strings.HasSuffix(r.URL.Path, "/approve") {
			fields += " acceptNoLogins secret:"
		}
		if strings.HasSuffix(r.URL.Path, "/reject") {
			fields += " reason"
		}
	case strings.HasPrefix(r.URL.Path, "/embed/form/signoffs/") && r.PathValue("key") != "":
		fields = "version" // a choice is the whole answer
	case strings.HasPrefix(r.URL.Path, "/embed/form/signoffs/"):
		fields = "version password text withoutSecrets secret:"
	case strings.HasPrefix(r.URL.Path, "/embed/form/agent-tokens/"):
		fields = "version"
		if !strings.HasSuffix(r.URL.Path, "/revoke") {
			fields += " actionsShown actions workflowsShown workflows launchReposShown launchRepos ttl scope scopeValue note"
		}
	case strings.HasPrefix(r.URL.Path, "/embed/form/bot-groups/"):
		fields = "version selected"
	case strings.HasPrefix(r.URL.Path, "/embed/form/devbox/"):
		fields = "version"
		if strings.HasSuffix(r.URL.Path, "/approve") {
			fields += " idle lifetime cap"
		}
	case strings.HasPrefix(r.URL.Path, "/embed/form/standing_input/"), strings.HasPrefix(r.URL.Path, "/embed/form/run_access/"), strings.HasPrefix(r.URL.Path, "/embed/form/workflow-schedules/"):
		fields = "version"
	default:
		return false
	}
	allowed := strings.Fields(common + " " + fields)
	for key, values := range r.PostForm {
		if len(values) != 1 && !slices.Contains([]string{"actions", "workflows", "selected"}, key) {
			return false
		}
		if strings.HasPrefix(key, "secret:") && len(key) > 7 {
			key = "secret:"
		} else if key == "secret:" {
			return false
		}
		if !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}
