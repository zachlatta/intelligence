package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestGrimmStartPageMobileScrollingAndHiddenLabels(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	grimmRig(t, h)

	// Start page (no active session) must opt into the scrollable g-new-body class.
	startPage := get(t, h, "/", nil).Body.String()
	if !strings.Contains(startPage, `<body class="grimm-body g-new-body">`) {
		t.Errorf("start page should render <body class=\"grimm-body g-new-body\"> so mobile can scroll")
	}

	// Start a session and verify /?new=1 still gets g-new-body while /grimm/{id} stays fixed viewport.
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID, URL string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	newPage := get(t, h, "/?new=1", nil).Body.String()
	if !strings.Contains(newPage, `<body class="grimm-body g-new-body">`) {
		t.Errorf("/?new=1 should render <body class=\"grimm-body g-new-body\">")
	}
	sessionPage := get(t, h, created.URL, nil).Body.String()
	if !strings.Contains(sessionPage, `<body class="grimm-body">`) {
		t.Errorf("active session page should keep <body class=\"grimm-body\"> without g-new-body")
	}

	css := readWebFile(t, "grimm.css")
	for _, want := range []string{
		`.grimm-body.g-new-body`,
		`height: auto`,
		`min-height: 100dvh`,
		`overflow: visible`,
		`.g-new-form label[hidden] { display: none; }`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("grimm.css missing %q", want)
		}
	}
}

func TestGrimmStartPageThinkingSelectionJS(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_session.test.ts", "new-session form")
}

func TestGrimmStartPageThinkingEndToEndHTTP(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)

	// Invalid thinking level is rejected with 400.
	bad := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","managerThinking":"bogus"}`, sameOriginFetch)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid thinking: got %d %s, want 400", bad.Code, bad.Body)
	}

	// Valid thinking level on default model is persisted and passed to create_agent.
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","managerThinking":"high"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with thinking=high: %d %s", rec.Code, rec.Body)
	}
	ws := stream.command()
	if ws.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("first command = %+v", ws)
	}
	succeed(t, stream, ws, `{"workspaceId":"w-app"}`)
	mgr := stream.command()
	var args hostclient.CreateAgentArgs
	_ = json.Unmarshal(mgr.Args, &args)
	if mgr.Kind != hostclient.CreateAgentKind || args.Provider != "claude" || args.Model != "claude-opus-5-5" || args.Thinking != "high" {
		t.Fatalf("manager command = %s %s, want claude/claude-opus-5-5 thinking=high", mgr.Kind, mgr.Args)
	}
}

// The new-session form offers a Codex manager a speed (Ultrafast included), and the API reads
// managerServiceTier: a speed on the default Claude manager is refused with a 400.
func TestGrimmStartPageCodexSpeed(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	grimmRig(t, h)
	home := get(t, h, "/", nil).Body.String()
	for _, want := range []string{`id="g-new-speed-wrap" hidden`, `id="g-new-speed"`, `<option value="ultrafast">Ultrafast</option>`, `<option value="priority">Fast</option>`} {
		if !strings.Contains(home, want) {
			t.Errorf("new session page missing %q", want)
		}
	}
	bad := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","managerServiceTier":"ultrafast"}`, sameOriginFetch)
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "codex") {
		t.Fatalf("a speed on the Claude manager: %d %s, want 400 naming codex", bad.Code, bad.Body)
	}
}
