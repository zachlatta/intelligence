package web

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Deciding in a review panel that Bots frames takes three things: the panel's signed address, the
// browser proof cookie below, and a form token for the one decision. All three name the same live
// browser session. Every Bots panel handler goes through panelControls (on a GET) and
// usePanelAction (on a POST). Panels that other apps frame over MCP use neither.

const (
	// panelProofCookie says which signed-in browser a panel is in. A panel's frame has an opaque
	// parent, so the cookie is SameSite=None; it goes to /embed/ only, and holds no credential that
	// any other route takes.
	panelProofCookie = "intelligence_panel_proof"
	panelProofPath   = "/embed"

	panelActionTTL        = 15 * time.Minute
	panelActionField      = "once"
	maxPanelActions       = 20000
	maxPanelActionsOfUser = 512 // of one browser session
)

func panelProofCookieFor(value string, expires, now time.Time) *http.Cookie {
	c := &http.Cookie{Name: panelProofCookie, Value: value, Path: panelProofPath, HttpOnly: true, Secure: true, SameSite: http.SameSiteNoneMode, MaxAge: -1}
	if value != "" {
		c.Expires, c.MaxAge = expires, int(expires.Sub(now).Seconds())
	}
	return c
}

func clearPanelProof(w http.ResponseWriter) {
	http.SetCookie(w, panelProofCookieFor("", time.Time{}, time.Time{}))
}

func (a *app) panelProofMAC(accountID int64, session string, issued, expires int64) []byte {
	mac := hmac.New(sha256.New, a.panelProofKey)
	_, _ = fmt.Fprintf(mac, "%d:%s:%d:%d", accountID, session, issued, expires)
	return mac.Sum(nil)
}

// isBotsPath says that path is a Bots page or a Bots API route.
func isBotsPath(path string) bool {
	for _, p := range []string{"/bots", "/api/bots", "/api/comms"} {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// issuePanelProof gives the browser that sent r its proof cookie. It is called only where v came
// from the session cookie (page and signedIn), and acts only on a Bots page or route without an
// Authorization header.
func (a *app) issuePanelProof(w http.ResponseWriter, r *http.Request, v viewer) {
	now := a.cfg.Now()
	if !isBotsPath(r.URL.Path) || hasHeader(r.Header, "Authorization") || v.sessionID == "" || !v.sessionExpires.After(now) {
		return
	}
	issued, expires := now.UnixMicro(), v.sessionExpires.Unix()
	sig := base64.RawURLEncoding.EncodeToString(a.panelProofMAC(v.acct.ID, v.sessionID, issued, expires))
	value := fmt.Sprintf("p1.%d.%s.%d.%d.%s", v.acct.ID, v.sessionID, issued, expires, sig)
	http.SetCookie(w, panelProofCookieFor(value, v.sessionExpires, now))
}

// panelProven says that r carries the proof cookie of the browser session v's address names. The
// address check (verifyEmbedToken) has read that session's row, so it is live.
func (a *app) panelProven(r *http.Request, v viewer) bool {
	if v.sessionID == "" {
		return false
	}
	for _, c := range r.CookiesNamed(panelProofCookie) {
		parts := strings.Split(c.Value, ".")
		if len(parts) != 6 || parts[0] != "p1" || parts[1] != strconv.FormatInt(v.acct.ID, 10) || parts[2] != v.sessionID {
			continue
		}
		issued, err1 := strconv.ParseInt(parts[3], 10, 64)
		expires, err2 := strconv.ParseInt(parts[4], 10, 64)
		sig, err3 := base64.RawURLEncoding.Strict().DecodeString(parts[5])
		if err1 != nil || err2 != nil || err3 != nil || !hmac.Equal(sig, a.panelProofMAC(v.acct.ID, v.sessionID, issued, expires)) {
			continue
		}
		if a.cfg.Now().Unix() < expires && !v.passwordChanged.After(time.UnixMicro(issued)) {
			return true
		}
	}
	return false
}

// panelAction is the one decision a form token is for.
type panelAction struct {
	account                                 int64
	session, kind, item, revision, decision string
}

type panelActionEntry struct {
	panelAction
	expires time.Time
}

// panelActions holds the form tokens given out and not yet used, by their SHA-256. They are in
// memory only: after a restart a panel loads again and gets new ones.
type panelActions struct {
	mu   sync.Mutex
	held map[[sha256.Size]byte]panelActionEntry
}

func (s *panelActions) mint(act panelAction, now time.Time) string {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	token := base64.RawURLEncoding.EncodeToString(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == nil {
		s.held = map[[sha256.Size]byte]panelActionEntry{}
	}
	var mine [][sha256.Size]byte
	for k, e := range s.held {
		switch {
		case !now.Before(e.expires):
			delete(s.held, k)
		case e.session == act.session:
			mine = append(mine, k)
		}
	}
	if len(mine) >= maxPanelActionsOfUser {
		delete(s.held, s.oldest(mine))
	} else if len(s.held) >= maxPanelActions {
		all := make([][sha256.Size]byte, 0, len(s.held))
		for k := range s.held {
			all = append(all, k)
		}
		delete(s.held, s.oldest(all))
	}
	s.held[sha256.Sum256([]byte(token))] = panelActionEntry{act, now.Add(panelActionTTL)}
	return token
}

func (s *panelActions) oldest(keys [][sha256.Size]byte) [sha256.Size]byte {
	return slices.MinFunc(keys, func(a, b [sha256.Size]byte) int {
		return cmp.Compare(s.held[a].expires.UnixNano(), s.held[b].expires.UnixNano())
	})
}

// use takes token out of the store, whatever it was for, and says whether it was for act.
func (s *panelActions) use(token string, act panelAction, now time.Time) bool {
	k := sha256.Sum256([]byte(token))
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.held[k]
	delete(s.held, k)
	return ok && now.Before(e.expires) && e.panelAction == act
}

// panelControls is what a panel's template draws its decision buttons with. In Bots a form names
// no address and its buttons are off until the panel's script has checked where it is framed; in
// other apps they are plain forms.
type panelControls struct {
	Bots       bool   // framed by Bots
	ReviewPage string // the signed-in page that decides the same request
	NeedsProof bool   // no decision here: the browser is not known to be the signed-in one
	base       string
	once       map[string]string // the form token of each decision
}

// reviewPages are the signed-in pages that decide each kind of panel, by its path under /embed/.
var reviewPages = map[string]string{
	"workflow-proposals": "/workflow-proposals/",
	"bot-groups":         "/workflow-proposals/",
	"workflow-schedules": "/schedules/",
	"agent-tokens":       "/agent-tokens#token-",
	"signoffs":           "/workflow-runs/",
}

// controls makes the controls of the panel kind ("workflow-proposals", say) for item as revision,
// with a form token for each decision when v is a Bots viewer in the browser that is signed in.
func (a *app) controls(r *http.Request, v viewer, kind, item, revision string, decisions ...string) panelControls {
	c := panelControls{Bots: v.sessionID != "", ReviewPage: reviewPages[kind] + item, base: "/embed/form/" + kind + "/" + item + "/"}
	if !c.Bots || len(decisions) == 0 {
		return c
	}
	if r.Method != http.MethodGet || !a.panelProven(r, v) {
		c.NeedsProof = true
		return c
	}
	c.once = map[string]string{}
	for _, d := range decisions {
		c.once[d] = a.panelActions.mint(panelAction{v.acct.ID, v.sessionID, kind, item, revision, d}, a.cfg.Now())
	}
	return c
}

// Form is the method and address of a form whose first button is decision.
func (c panelControls) Form(decision string) template.HTMLAttr {
	action := template.HTMLEscapeString(c.base + decision)
	if c.Bots {
		return template.HTMLAttr(`method="dialog" data-post="` + action + `"`) //nolint:gosec // escaped, and made of a checked UUID
	}
	return template.HTMLAttr(`method="POST" action="` + action + `"`) //nolint:gosec // as above
}

// Button is the rest of the submit button of decision.
func (c panelControls) Button(decision string) template.HTMLAttr {
	if !c.Bots {
		return ""
	}
	return template.HTMLAttr(`disabled name="` + panelActionField + `" value="` + template.HTMLEscapeString(c.once[decision]) + `"`) //nolint:gosec // escaped
}

// FormButton is Button in a form with more than one decision, so the button has the address.
func (c panelControls) FormButton(decision string) template.HTMLAttr {
	action := template.HTMLEscapeString(c.base + decision)
	if c.Bots {
		return c.Button(decision) + template.HTMLAttr(` data-post="`+action+`"`) //nolint:gosec // escaped
	}
	return template.HTMLAttr(`formaction="` + action + `"`) //nolint:gosec // escaped
}

// usePanelAction is the one check before any decision posted from a panel. A viewer from another
// app's panel passes. One from Bots needs the proof cookie and an unused form token for this very
// decision, which is used up here. Otherwise it answers r, and nothing is recorded.
func (a *app) usePanelAction(w http.ResponseWriter, r *http.Request, v viewer, kind, item, revision, decision string) bool {
	if v.sessionID == "" {
		return true
	}
	act := panelAction{v.acct.ID, v.sessionID, kind, item, revision, decision}
	if a.panelProven(r, v) && a.panelActions.use(r.PostForm.Get(panelActionField), act, a.cfg.Now()) {
		return true
	}
	panelRefused(w, r, http.StatusForbidden, reviewPages[kind]+item)
	return false
}

// panelRefused answers a press that recorded nothing with a page in the panel's place, with nothing in it to
// send. The card then shows the request as it now is, or leaves this page if the reader had changed the panel.
func panelRefused(w http.ResponseWriter, r *http.Request, status int, link string) {
	setEmbedPageHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = panelRefusedTmpl.Execute(w, struct {
		Theme, Link    string
		SignoffChanged bool
	}{
		Theme:          normalizeEmbedTheme(cmp.Or(r.PostForm.Get("theme"), r.URL.Query().Get("theme"))),
		Link:           link,
		SignoffChanged: status == http.StatusConflict && strings.HasPrefix(r.URL.Path, "/embed/form/signoffs/"),
	})
}

var panelRefusedTmpl = template.Must(template.Must(embedProposalTmpl.Clone()).New("refused").Parse(`{{template "embedhead" .}}
<body>
<div id="embed" class="panel compact" data-state="changed">
{{if .SignoffChanged}}<p>This sign-off changed or was already answered. Open the run to see what it needs now.</p>{{end}}
<p id="err" class="error" role="alert">Nothing was recorded. What you typed or chose was not kept.</p>
{{with .Link}}<p><a href="{{.}}" target="_blank" rel="noopener" data-action="open">Open in Intelligence</a></p>{{end}}
</div>
<script src="/embed/embed.js"></script>
</body></html>`))
