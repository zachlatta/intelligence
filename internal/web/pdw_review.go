package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
)

// PDW's own review app in a bot's chat. The browser signs in to PDW itself (scope review) and talks to
// PDW's /mcp itself: this server relays nothing. It serves three things for it: the page the sign-in returns
// to, the empty frame the app's HTML is written into, and the policy that lets the chat reach PDW
// (docs/bots.md, PDW's review app). All of it is off without Config.PDWReviewOrigin.

//go:embed dist/pdw_signin.js
var pdwSigninJS []byte

var pdwSigninScript = asset("pdw_signin.js", "text/javascript; charset=utf-8", pdwSigninJS)

const (
	pdwSigninPath   = "/app-signin/pdw"
	pdwReviewAppURI = "ui://pdw/mutation-review"
)

// pdwReviewFor is PDW's origin when acct may use its review app here, else "".
func (a *app) pdwReviewFor(acct accounts.Account) string {
	if a.cfg.PDWAccount == "" || acct.Username != a.cfg.PDWAccount {
		return ""
	}
	return a.cfg.PDWReviewOrigin
}

// strictPolicy is the policy of every page while PDW's review app is on: scripts only from this origin's
// own files, and connections only to this origin, dictation and PDW. "" when the app is off.
func strictPolicy(cfg Config) string {
	if meta := strictMetaPolicy(cfg); meta != "" {
		return meta + "; frame-ancestors 'self'"
	}
	return ""
}

// strictMetaPolicy is strictPolicy for a page's own <meta>, where a browser takes no frame-ancestors. The
// Bots page carries it, so that one kept on a device has it too, and its script can tell.
func strictMetaPolicy(cfg Config) string {
	if cfg.PDWReviewOrigin == "" {
		return ""
	}
	connect := "'self' " + cfg.PDWReviewOrigin
	if dictationPath(cfg) != "" {
		connect += " " + assemblyAIOrigin
	}
	return strings.Join([]string{
		"default-src 'none'",
		"script-src 'self'",
		"style-src 'self' 'unsafe-inline'", // styles are written into the pages in many places, and run nothing
		"img-src 'self' data: blob: https://" + strings.Join(sharedImageHosts, " https://"),
		"media-src 'self' blob:",
		"font-src 'self'",
		"manifest-src 'self'",
		"worker-src 'self'",
		"connect-src " + connect,
		strings.TrimSpace("frame-src 'self' " + cfg.OutlinerURL), // PDW's own frame is inside pdwAppFrame, which has a policy of its own
		"form-action 'self'",
		"base-uri 'none'",
		"object-src 'none'",
	}, "; ")
}

var frameAncestorsRe = regexp.MustCompile(`frame-ancestors [^;]*`)

// setFrameAncestors lets only who frame w's page, and leaves the rest of a strict policy as it is.
func setFrameAncestors(w http.ResponseWriter, who string) {
	now := w.Header().Get("Content-Security-Policy")
	if !strings.HasPrefix(now, "default-src") {
		now = "frame-ancestors "
	}
	w.Header().Set("Content-Security-Policy", frameAncestorsRe.ReplaceAllLiteralString(now, "frame-ancestors "+who))
}

// pdwSignin is GET /app-signin/pdw, where PDW sends the browser back with a code. The page is the same
// for everyone and needs no sign-in here: one that went to /login would carry the code along in its
// address. Its script takes the code out of the address before anything else.
func pdwSignin(cfg Config) http.HandlerFunc {
	page := []byte(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Signing in to PDW · Intelligence</title>
<meta name="pdw-origin" content="` + html.EscapeString(cfg.PDWReviewOrigin) + `">
<script src="/pdw_signin.js"></script>
<link rel="stylesheet" href="/ui.css"></head>
<body><main style="max-width:34rem;margin:20vh auto 0;padding:0 16px"><p id="pdw-signin" role="status">Signing in to PDW…</p><p><a id="pdw-back" href="/bots">Back to Bots</a></p></main></body></html>
`)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if cfg.PDWReviewOrigin == "" {
			http.NotFound(w, r)
			return
		}
		setFrameAncestors(w, "'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	}
}

// pdwAppFrame is an empty document with a policy of its own, for PDW's app to be written into. The
// chat reads the app's HTML from PDW and posts it here. A srcdoc or blob: frame would inherit the
// chat's policy, which lets no inline script run, and the app is one inline script. The policy also
// puts the document in an opaque origin, whoever opens it, so the app has none of this origin's storage.
// document.open keeps the document's window and policy.
const pdwAppFrame = `<!doctype html><meta charset="utf-8"><script>
(function () {
  function take(event) {
    var m = event.data;
    if (event.source !== parent || event.origin !== location.origin || !m || m.method !== "intelligence/app-html" || !m.params || typeof m.params.html !== "string") return;
    removeEventListener("message", take);
    document.open();
    document.write(m.params.html);
    document.close();
  }
  if (parent === window) return;
  addEventListener("message", take);
  parent.postMessage({ jsonrpc: "2.0", method: "intelligence/frame-ready", params: {} }, location.origin);
})();
</script>`

func servePDWAppFrame(w http.ResponseWriter, origin string) {
	w.Header().Set("Content-Security-Policy", botMCPResourceCSP([]string{origin}))
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(pdwAppFrame))
}

var (
	pdwRequestID   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	pdwRequestPath = regexp.MustCompile(`^/mutation-review/requests/([A-Za-z0-9_-]{1,100})/?$`)
)

// pdwCard is the card of one PDW request: only its id. The browser asks PDW for the rest.
func pdwCard(id, request string) botStreamCard {
	c := appCard(id, bot.MCPServerPDW, pdwReviewAppURI, "propose_mutation")
	c.StructuredContent, _ = json.Marshal(map[string]string{"request_id": request})
	return c
}

// pdwRequestLinks is the PDW requests that a message links to, each once, in order: what the chat shows
// as a link, so none in code, to exactly PDW's origin.
func pdwRequestLinks(body, origin string) []string {
	if !strings.Contains(strings.ToLower(body), "/mutation-review/requests/") {
		return nil
	}
	host := strings.TrimPrefix(origin, "https://")
	src := []byte(body)
	var ids []string
	_ = ast.Walk(md.Parser().Parse(text.NewReader(src)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		var to string
		switch n := n.(type) {
		case *ast.Link:
			to = string(n.Destination)
		case *ast.AutoLink:
			to = string(n.URL(src))
		}
		if !entering || to == "" {
			return ast.WalkContinue, nil
		}
		u, err := url.Parse(to)
		if err != nil || u.Scheme != "https" || u.User != nil || strings.TrimSuffix(strings.ToLower(u.Host), ":443") != host {
			return ast.WalkContinue, nil
		}
		if m := pdwRequestPath.FindStringSubmatch(u.EscapedPath()); m != nil && !slices.Contains(ids, m[1]) {
			ids = append(ids, m[1])
		}
		return ast.WalkContinue, nil
	})
	return ids
}

// withPDWLinks adds to cards those of the PDW requests that body links to and that have none yet, whoever
// filed them. message names the message among all.
func withPDWLinks(cards []botStreamCard, message, body, origin string) []botStreamCard {
	for _, request := range pdwRequestLinks(body, origin) {
		if !slices.ContainsFunc(cards, func(c botStreamCard) bool { return pdwRequestOf(c) == request }) {
			cards = append(cards, pdwCard(pdwLinkCard+message+"-"+request, request))
		}
	}
	return cards
}

// pdwLinkCard begins the id of a card that a link made; bots_next/chatstate.ts knows them by it too.
const pdwLinkCard = "pdw-"

// ownCards is whether a message has a card of its bot's own turn, which settles it. A link's card is only shown
// beside the message.
func ownCards(cards []botStreamCard) bool {
	return slices.ContainsFunc(cards, func(c botStreamCard) bool { return !strings.HasPrefix(c.ID, pdwLinkCard) })
}

func pdwRequestOf(c botStreamCard) string {
	if c.Server != bot.MCPServerPDW {
		return ""
	}
	var result struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(c.StructuredContent, &result)
	return result.RequestID
}

// oneCardPerPDWRequest leaves out the later cards of a request that a message's turn named more than once.
func oneCardPerPDWRequest(cards []botStreamCard) []botStreamCard {
	seen := map[string]bool{}
	return slices.DeleteFunc(cards, func(c botStreamCard) bool {
		request := pdwRequestOf(c)
		again := request != "" && seen[request]
		seen[request] = true
		return again
	})
}

// addPDWLinks is withPDWLinks for the bots' messages msgIDs of a chat, but not for talk between bots: that is not
// for the owner, and a card would take it out of its fold.
func (a *app) addPDWLinks(ctx context.Context, v viewer, msgIDs []int64, out map[int64][]botStreamCard) error {
	origin := a.pdwReviewFor(v.acct)
	if origin == "" {
		return nil
	}
	rows, err := v.pool.Query(ctx, `SELECT m.id, m.body, s.between_bots FROM bot_messages m JOIN bot_message_search s ON s.id = m.id
		WHERE m.id = ANY($1::bigint[]) AND m.role = 'bot' AND m.body ILIKE '%/mutation-review/requests/%'`, msgIDs)
	if err != nil {
		return err
	}
	var id int64
	var body string
	var between bool
	_, err = pgx.ForEachRow(rows, []any{&id, &body, &between}, func() error {
		if replyBetweenBots(v, between, body) {
			return nil
		}
		if cards := withPDWLinks(out[id], strconv.FormatInt(id, 10), body, origin); len(cards) > 0 {
			out[id] = cards
		}
		return nil
	})
	return err
}
