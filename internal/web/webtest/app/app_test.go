package app_test

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/web/webtest/app"
)

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunWithTemplate(m))
}

func TestServerFixturesWorkEndToEnd(t *testing.T) {
	t.Parallel()
	h, d := app.DBServerVersion(t, "test-ver")
	if h.App.Workflows() == nil || h.App.Bots() == nil || h.App.BotEngine() == nil ||
		h.App.Schedules() == nil || h.App.Accounts() == nil || h.App.Registry() == nil {
		t.Fatal("TestApp accessors returned nil")
	}

	health := webtest.OKPage(t, h, "/healthz")
	if !strings.Contains(health, `"test-ver"`) {
		t.Fatalf("/healthz = %s", health)
	}

	webtest.SendReport(t, h, webtest.WorkflowReport())
	hosts := webtest.Hosts(t, d)
	if len(hosts) != 1 || hosts[0].Report.Name != "host-1" {
		t.Fatalf("Hosts = %+v", hosts)
	}

	row := webtest.OneRow(t, h, "SELECT name, online FROM host_status")
	if row[0] != "host-1" || row[1] != true {
		t.Fatalf("OneRow = %+v", row)
	}

	// Second account is isolated from host-1.
	otherCookie := webtest.OtherAccountCookie(t, h, "other")
	rec := webtest.Call(t, webtest.Anon(h), http.MethodPost, "/api/sql", webtest.SQLQuery("SELECT count(*) FROM host_status"), nil, otherCookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "[[0]]") {
		t.Fatalf("other account SQL = %d %s", rec.Code, rec.Body)
	}

	// MCP helpers work through the same server fixture.
	_, tok := webtest.MintMCP(t, h)
	out := webtest.MCPOK(t, h, tok, "query", map[string]any{"query": "SELECT name FROM host_status"})
	if !strings.Contains(out, "host-1") {
		t.Fatalf("MCP query = %s", out)
	}
	otherTok := webtest.OtherAccountMCPToken(t, h, "other-mcp")
	outOther := webtest.MCPOK(t, h, otherTok, "query", map[string]any{"query": "SELECT count(*) FROM host_status"})
	if !strings.Contains(outOther, "0") {
		t.Fatalf("other MCP query = %s", outOther)
	}
}

func TestSpecializedServerConstructors(t *testing.T) {
	t.Parallel()
	rep := app.Reported(t)
	if got := webtest.OneText(t, rep, "SELECT name FROM hosts"); got != "host-1" {
		t.Fatalf("Reported host = %q", got)
	}

	pub, _ := app.DBServerWithPublicURL(t, "https://example.test")
	if page := webtest.OKPage(t, pub, "/hosts"); !strings.Contains(page, "Intelligence") {
		t.Fatal("DBServerWithPublicURL /hosts missing title")
	}

	sec, _ := app.DBServerWithSecrets(t, webtest.SecretBox(t))
	if sec.App.Broker() == nil {
		t.Fatal("DBServerWithSecrets missing broker")
	}

	rent := app.RentalServer(t, "https://example.test")
	if rent.App.DevboxDetector() == nil {
		t.Fatal("RentalServer missing devbox detector")
	}
}
