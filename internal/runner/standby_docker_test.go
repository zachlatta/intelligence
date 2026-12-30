package runner

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStandbyOnDocker(t *testing.T) {
	image := os.Getenv("INTELLIGENCE_BOT_GATE_IMAGE")
	if image == "" {
		t.Skip("needs a pinned local runner image")
	}
	if !imageRE.MatchString(image) {
		t.Fatal("INTELLIGENCE_BOT_GATE_IMAGE must be pinned by digest")
	}
	h := NewBotTurnsOnDocker(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	m := h.Manager
	ctx := t.Context()
	s := CreateSpec{Image: image, BotID: randomRunID(t), Branch: "bot", BotSession: true, TTL: 10 * time.Minute}
	wait := func() *standby {
		t.Helper()
		m.offerStandby(s.standbyKey())
		for deadline := time.Now().Add(40 * time.Second); time.Now().Before(deadline); {
			m.bots.mu.Lock()
			slot := m.bots.slot
			ready := slot != nil && !slot.expires.IsZero()
			m.bots.mu.Unlock()
			if ready {
				return slot
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("no ready standby")
		return nil
	}
	for _, mode := range []string{"healthy", "healthy", "dead", "damaged", "mismatch"} {
		slot := wait()
		id := slot.id
		name := standbyName(id)
		inspect := dockerT(t, "inspect", "--format", "{{json .Config.Env}} {{json .Mounts}}", name)
		if strings.Contains(inspect, s.BotID) || strings.Contains(inspect, EnvBotTurnID+"=") || strings.Contains(inspect, EnvBotID+"=") {
			t.Fatal("standby carried an identity")
		}
		dir := m.standbyDir(id)
		// A wrapper on a noexec mount is silently bypassed by PATH lookup.
		dockerT(t, "exec", name, "sh", "-ec", `for cli in claude agy; do test -x /work/providers-*/"$cli"; done`)
		home := filepath.Join("work", "home")
		for _, path := range []string{".claude/.credentials.json", ".gemini/antigravity-cli/antigravity-oauth-token"} {
			b, err := os.ReadFile(filepath.Join(dir, home, path))
			if err != nil || !strings.Contains(string(b), RelayPlaceholder) {
				t.Fatal("expected only the loopback relay placeholder")
			}
		}
		for _, path := range []string{"io/" + GatewayName, "io/" + AgentSockName, "work/bot", filepath.Join(home, ".codex", "auth.json")} {
			if _, err := os.Lstat(filepath.Join(dir, path)); !os.IsNotExist(err) {
				t.Fatalf("unexpected standby file %s", path)
			}
		}
		if got := dockerT(t, "exec", name, "sh", "-c", `if curl -fsS --max-time 1 "$INTELLIGENCE_GATEWAY_URL"; then echo connected; else echo blocked; fi`); !strings.Contains(got, "blocked") {
			t.Fatal("unclaimed egress")
		}
		physical := dockerT(t, "inspect", "--format", "{{.Id}}", name)
		switch mode {
		case "dead":
			dockerT(t, "kill", name)
		case "damaged":
			if err := os.Remove(filepath.Join(dir, "io", PaseoSockName)); err != nil {
				t.Fatal(err)
			}
		case "mismatch":
			s.PidsLimit = 2048
		}
		s.RunID, _ = h.Turn(t)
		s.BotID = randomRunID(t)
		s.ResumeBot = true
		before := len(h.Revoked())
		r, err := m.Create(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		if used := physical == dockerT(t, "inspect", "--format", "{{.Id}}", r.Container); used != (mode == "healthy") {
			t.Fatalf("%s used standby = %v", mode, used)
		}
		if st, err := ReadStatus(filepath.Join(m.record(s.RunID).dir, "io")); err != nil || st.RunID != s.RunID || st.Branch != s.Branch {
			t.Fatal("stale status")
		}
		if got := dockerT(t, "exec", r.Container, "sh", "-c", `curl -fsS --max-time 3 "$INTELLIGENCE_GATEWAY_URL" && echo connected`); !strings.Contains(got, "connected") {
			t.Fatal("claimed gateway unavailable")
		}
		bot, err := m.BotDir(s.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if files, err := os.ReadDir(bot); err != nil || len(files) != 0 {
			t.Fatal("another bot's files")
		}
		if err := os.WriteFile(filepath.Join(bot, "example"), []byte("private"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Remove(ctx, s.RunID, false); err != nil {
			t.Fatal(err)
		}
		if len(h.Revoked()) != before+1 {
			t.Fatal("wrong number of revocations")
		}
		if dockerT(t, "ps", "-aq", "--filter", "id="+physical) != "" {
			t.Fatalf("%s survived claim and removal", mode)
		}
	}
	slot := wait()
	m.Close()
	if _, err := os.Stat(m.standbyDir(slot.id)); !os.IsNotExist(err) {
		t.Fatal("shutdown leaked standby")
	}
}
