package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// fakeAssemblyAI is AssemblyAI's token endpoint: it checks the key and the request, and hands out tok.
func fakeAssemblyAI(t *testing.T, key, tok string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != key {
			http.Error(w, `{"error":"Invalid API key"}`, http.StatusUnauthorized)
			return
		}
		var body struct {
			Product    string `json:"product"`
			Expires    int    `json:"expires_in_seconds"`
			MaxSession int    `json:"max_session_duration_seconds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Product != "streaming" ||
			body.Expires < 1 || body.Expires > 600 || body.MaxSession < 60 || body.MaxSession > 10800 {
			http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "expires_in_seconds": body.Expires})
	}))
	t.Cleanup(s.Close)
	return s
}

func dictationServer(t *testing.T, key, tokenURL string) http.Handler {
	t.Helper()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = key; c.AssemblyAITokenURL = tokenURL })
	sendReport(t, h, sampleReport)
	return h
}

func TestDictationTokenIsMintedWithTheServersKey(t *testing.T) {
	t.Parallel()
	aai := fakeAssemblyAI(t, "test-key", "temp-token")
	h := dictationServer(t, "test-key", aai.URL)

	rec := post(t, h, "/api/dictation/token", "", []byte(`{}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got struct {
		Token       string `json:"token"`
		URL         string `json:"url"`
		FallbackURL string `json:"fallbackUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Token != "temp-token" {
		t.Errorf("token = %q", got.Token)
	}
	if !strings.HasPrefix(got.URL, "wss://streaming.assemblyai.com/v3/ws?") || !strings.Contains(got.URL, "speech_model="+dictationModel) {
		t.Errorf("url = %q", got.URL)
	}
	if !strings.HasPrefix(got.FallbackURL, "wss://streaming.assemblyai.com/v3/ws?") || !strings.Contains(got.FallbackURL, "speech_model="+dictationFallbackModel) {
		t.Errorf("fallbackUrl = %q", got.FallbackURL)
	}
	if strings.Contains(rec.Body.String(), "test-key") {
		t.Error("the response carries the server's key")
	}

	if rec := post(t, anon(h), "/api/dictation/token", "", []byte(`{}`)); rec.Code != http.StatusUnauthorized {
		t.Errorf("signed out: %d, want 401", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/dictation/token", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://elsewhere.example")
	signedIn(h, req)
	other := httptest.NewRecorder()
	h.ServeHTTP(other, req)
	if other.Code != http.StatusForbidden {
		t.Errorf("another site: %d, want 403", other.Code)
	}
}

func TestDictationTokenFailsClearly(t *testing.T) {
	t.Parallel()
	aai := fakeAssemblyAI(t, "right-key", "temp-token")
	d := dbtest.New(t)
	hWrong := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = "wrong-key"; c.AssemblyAITokenURL = aai.URL })
	rec := post(t, hWrong, "/api/dictation/token", "", []byte(`{}`))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "Invalid API key") {
		t.Errorf("a key AssemblyAI refuses: %d %s, want 502 with its reason", rec.Code, rec.Body)
	}
	hNone := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = ""; c.AssemblyAITokenURL = aai.URL })
	rec = post(t, hNone, "/api/dictation/token", "", []byte(`{}`))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no key: %d, want 503", rec.Code)
	}
}

func TestDictationURLConfiguresModelManualModeLanguageAndKeyterms(t *testing.T) {
	t.Parallel()
	parsed, err := url.Parse(dictationURL(nil))
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	for k, want := range map[string]string{
		"speech_model":     "assemblyai-stt-3-7-realtime-agent",
		"encoding":         "pcm_s16le",
		"mode":             "manual",
		"max_turn_silence": "10000",
		"language_codes":   `["en"]`,
	} {
		if got := q.Get(k); got != want {
			t.Errorf("primary %s = %q, want %q", k, got, want)
		}
	}
	if q.Has("prompt") {
		t.Errorf("primary url must not send paid prompt add-on, got prompt=%q", q.Get("prompt"))
	}
	var terms []string
	if err := json.Unmarshal([]byte(q.Get("keyterms_prompt")), &terms); err != nil {
		t.Fatalf("keyterms_prompt JSON: %v (%q)", err, q.Get("keyterms_prompt"))
	}
	if len(terms) == 0 || len(terms) > dictationMaxKeyterms {
		t.Fatalf("keyterms count = %d, want 1..%d", len(terms), dictationMaxKeyterms)
	}
	for _, term := range terms {
		if len(term) == 0 || len(term) > dictationMaxTermLen {
			t.Errorf("keyterm %q has invalid length %d", term, len(term))
		}
	}
	for _, want := range []string{"Intelligence", "Factory Task", "PDW", "Outliner", "Hack Club"} {
		if !slices.Contains(terms, want) {
			t.Errorf("keyterms_prompt misses %q", want)
		}
	}

	// Extra keyterms merge cleanly: trimmed, deduplicated, >50 chars dropped, capped at 100.
	extra := []string{"  CustomTerm  ", "Intelligence", "", strings.Repeat("x", 51)}
	for i := range 120 {
		extra = append(extra, "Term-"+string(rune('A'+i/26))+string(rune('a'+i%26)))
	}
	withExtra, err := url.Parse(dictationURL(extra))
	if err != nil {
		t.Fatal(err)
	}
	var merged []string
	if err := json.Unmarshal([]byte(withExtra.Query().Get("keyterms_prompt")), &merged); err != nil {
		t.Fatal(err)
	}
	if len(merged) != dictationMaxKeyterms {
		t.Errorf("merged keyterms count = %d, want %d", len(merged), dictationMaxKeyterms)
	}
	if !slices.Contains(merged, "CustomTerm") {
		t.Errorf("merged keyterms misses CustomTerm")
	}

	// Fallback URL uses universal-3-6-pro with mode=max_accuracy (manual is rejected with 3006 on 3.6).
	fb, err := url.Parse(dictationFallbackURL(nil))
	if err != nil {
		t.Fatal(err)
	}
	fbq := fb.Query()
	for k, want := range map[string]string{
		"speech_model":   "universal-3-6-pro",
		"encoding":       "pcm_s16le",
		"mode":           "max_accuracy",
		"language_codes": `["en"]`,
	} {
		if got := fbq.Get(k); got != want {
			t.Errorf("fallback %s = %q, want %q", k, got, want)
		}
	}
	if fbq.Has("prompt") {
		t.Errorf("fallback url must not send paid prompt add-on, got prompt=%q", fbq.Get("prompt"))
	}
	if fbq.Get("keyterms_prompt") != q.Get("keyterms_prompt") {
		t.Errorf("fallback keyterms_prompt differs from primary")
	}
}

func TestDictationJSFallbackAndTurnJoining(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/dictation.test.ts", "fallback on pre-Begin rejection")
}

func TestChatBoxOffersDictationOnlyWithAKey(t *testing.T) {
	t.Parallel()
	aai := fakeAssemblyAI(t, "k", "t")
	page := get(t, dictationServer(t, "k", aai.URL), "/hosts/host-1/agents/"+agentA1, nil).Body.String()
	for _, want := range []string{`data-dictation="/api/dictation/token"`, `id="dictate"`, `src="/dictation.js"`} {
		if !strings.Contains(page, want) {
			t.Errorf("with a key, the page misses %s", want)
		}
	}
	page = get(t, dictationServer(t, "", aai.URL), "/hosts/host-1/agents/"+agentA1, nil).Body.String()
	if strings.Contains(page, `id="dictate"`) {
		t.Error("without a key, the page offers dictation")
	}
}

// TestDictationCanOnlyInsert: with insertOnly, an empty box does not choose sending: dictation
// always appends at the cursor, and stopping it never calls send.
func TestDictationCanOnlyInsert(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/dictation.test.ts", "insertOnly uses Done append mode")
}

// TestDictationFocusBehavior: sending or canceling a voice note does not focus the textarea (and
// blurs it if focused), while edit, done, and empty-send still focus it.
func TestDictationFocusBehavior(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/dictation.test.ts", "focus behavior on send, cancel, edit, done, and empty send")
}

// TestDictationBarWrapsOnNarrowScreens guards cce6417: on a phone the dictation bar keeps its
// status readable and wraps its grouped buttons onto the next row when needed.
func TestDictationBarWrapsOnNarrowScreens(t *testing.T) {
	t.Parallel()
	if !strings.Contains(string(dictationJS), `<span class="dactions">`) {
		t.Error("dictation.js does not group the bar's buttons")
	}
	css := string(uiCSS)
	for _, want := range []string{`.form-actions + .dictation { margin-top: 1.4rem; }`, `.dictation { display: flex; flex-wrap: wrap;`, `.dictation .dstatus { flex: 1 1 8rem;`,
		`.dictation .dactions { display: flex; flex-wrap: wrap; justify-content: flex-end;`} {
		if !strings.Contains(css, want) {
			t.Errorf("ui.css misses %s", want)
		}
	}
}

func TestDictationScriptIsServed(t *testing.T) {
	t.Parallel()
	rec := get(t, dictationServer(t, "", ""), "/dictation.js", nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/javascript") ||
		!strings.Contains(rec.Body.String(), "AudioWorklet") || rec.Header().Get("ETag") == "" {
		t.Errorf("/dictation.js: %d %q, etag %q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("ETag"))
	}
}

// TestEveryTaskEntryPointOffersDictation: every form that creates a task or starts agent work (a
// workflow task, a workflow run, a reply to a waiting run, a proposal question, a new agent, a new
// workspace, a new or edited schedule) offers the shared dictation button, loads the engine and wires it to that form's own text box; none does without a key.
func TestEveryTaskEntryPointOffersDictation(t *testing.T) {
	t.Parallel()
	entries := []struct {
		name, path string
		script     string   // page script tag that wires dictation
		bundle     []byte   // bundled JS that holds the wiring
		pageWant   []string // markup/CSS expected in the rendered HTML
		jsWant     []string // wiring expected in the bundled JS
		absent     []string // what the page and bundle must not do
	}{
		{"workflow task", "/workflows", `src="/workflows_list.js"`, workflowsListJS,
			[]string{`<textarea id="task"`, `#task-dictation .dictation`, `.composer .task-actions[hidden] { display: none; }`},
			[]string{`text: taskText`, `send: () => taskSubmit.click()`}, nil},
		{"workflow run", "/workflows/{id}", `src="/workflows_editor.js"`, workflowsEditorJS,
			[]string{`<textarea id="s-input"`},
			[]string{`text: sInput`, `send: () => startForm.requestSubmit(start)`, `active: () => startDlg.open`,
				`onstart: clearWarning`, `startDlg.addEventListener("toggle", clearWarning)`, `error.textContent = "";`}, nil},
		{"new agent", newAgentPath, `src="/spawn.js"`, spawnJS,
			[]string{`id="spawn"`}, []string{`text: promptEl`}, nil},
		{"new workspace", "/hosts/host-1/workspaces/new", `src="/spawn.js"`, spawnJS,
			[]string{`id="spawn"`}, []string{`text: promptEl`}, nil},
		{"new schedule", "/hosts/host-1/schedules/new", `src="/schedules.js"`, schedulesJS,
			[]string{`id="schedule"`}, []string{`text: promptEl`, `send: () => form.requestSubmit()`}, nil},
		// editing a schedule, dictation only puts words in the prompt: saving stays a click on Save,
		// even when the prompt was cleared first
		{"schedule edit", "/hosts/host-1/schedules/sch-nightly", `src="/schedules.js"`, schedulesJS,
			[]string{`id="edit"`}, []string{`text: edit.elements.namedItem("prompt")`, `insertOnly: true`},
			[]string{`send: () => edit.requestSubmit()`}},
		{"reply to a waiting run", "/workflow-runs/{run}", `src="/workflows_run.js"`, workflowsRunJS,
			[]string{`<textarea id="reply"`, `.reply-host .side[hidden] { display: none; }`,
				// the bar takes its own row under the reply, so a phone keeps the reply's width while dictating
				`.reply-host { display: flex; flex-wrap: wrap;`, `.reply-host .dictation { flex: 1 1 100%;`},
			[]string{`text: reply`, `send: () => send.click()`, `active: () => reply.isConnected`,
				`reply.classList.contains("listening")`}, nil},
		{"proposal question", "/workflow-proposals/{proposal}", `src="/proposals.js"`, proposalsJS,
			[]string{`<textarea id="comment-text"`},
			[]string{`text: document.getElementById("comment-text")`, `send: () => commentForm.requestSubmit()`}, nil},
	}
	for _, key := range []string{"k", ""} {
		d := dbtest.New(t)
		h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = key })
		sendReport(t, h, sampleReport)
		sendSchedules(t, h, sampleSchedules)
		id := createWorkflow(t, h, workflow.Starting)
		proposal := proposalForQuestion(t, h)
		run := startRun(t, h, id, "Dictate everywhere")
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'waiting', step = 4, note = 'Ship it?' WHERE id = $1`, run); err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			rec := get(t, h, strings.NewReplacer("{id}", id, "{run}", run, "{proposal}", proposal).Replace(e.path), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", e.name, rec.Code, rec.Body)
			}
			page := rec.Body.String()
			if strings.Contains(page, "SpeechRecognition") {
				t.Errorf("%s uses the browser's own speech recognition, not the shared dictation", e.name)
			}
			if key == "" {
				if strings.Contains(page, `id="dictate"`) || strings.Contains(page, `/dictation.js`) || strings.Contains(page, `id="mic"`) {
					t.Errorf("%s without a key offers dictation", e.name)
				}
				continue
			}
			pageWant := append([]string{`data-dictation="/api/dictation/token"`, `id="dictate"`, `src="/dictation.js"`, e.script}, e.pageWant...)
			jsWant := append([]string{`mic: document.getElementById("dictate")`}, e.jsWant...)
			js := string(e.bundle)
			for _, w := range e.absent {
				if strings.Contains(page, w) || strings.Contains(js, w) {
					t.Errorf("%s has %s", e.name, w)
				}
			}
			for _, w := range pageWant {
				if !strings.Contains(page, w) {
					t.Errorf("%s misses %s", e.name, w)
				}
			}
			for _, w := range jsWant {
				if !strings.Contains(js, w) {
					t.Errorf("%s bundle misses %s", e.name, w)
				}
			}
			// a form's bar stands in for its .form-actions row and takes its spacing from ui.css's
			// one rule, not from a copy on each page
			if strings.Contains(page, `.dictation { margin-top:`) {
				t.Errorf("%s spaces its dictation bar itself", e.name)
			}
			if n := strings.Count(page, `id="dictate"`); n != 1 {
				t.Errorf("%s has %d dictation buttons, want 1", e.name, n)
			}
		}
	}
}
