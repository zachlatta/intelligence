package browsertest

import (
	"os"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// The owner sees in a real browser what two open shells ask for, however much was decided before, each request by its shell, says yes to
// one and no to another, which leaves the other shell waiting, at a phone's width and a desktop's.
func TestShellsPageBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	for _, width := range []string{"390", "1280"} {
		t.Run(width, func(t *testing.T) {
			t.Parallel()
			d := dbtest.New(t)
			h := newServer(t, d)
			admin := &secretbroker.Admin{DB: d.Owner}
			if _, err := admin.CreateCatalog(t.Context(), h.Account.ID, "owner", secretbroker.CatalogEntry{Name: "pdw", Engine: "pdw"}); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.RegisterProxySecret(t.Context(), h.Account.ID, "owner", secretbroker.ProxySecretSpec{Name: "acme/BILLING_API",
				VaultItemID: "4f1c2b8e-1d2a-4c3b-9e8f-0a1b2c3d4e5f", Host: "api.billing.example.com", PathPrefix: "/v1/invoices", Methods: []string{"GET"},
				HeaderName: "Authorization", HeaderScheme: "Bearer"}); err != nil {
				t.Fatal(err)
			}
			broker := &secretbroker.Broker{}
			webtest.ConfigurePDW(t, broker, d, h.Account.ID)
			shell := func(id, repo string, secrets ...string) []string {
				t.Helper()
				if _, err := d.Owner.Exec(t.Context(), `INSERT INTO shell_sessions (id, account_id, host, repo_url, image)
					VALUES ($1, $2, 'host-1', $3, 'example.com/runtime@sha256:x') ON CONFLICT DO NOTHING`, id, h.Account.ID, repo); err != nil {
					t.Fatal(err)
				}
				var reqs []secretbroker.Requested
				for _, s := range secrets {
					reqs = append(reqs, secretbroker.Requested{Name: s})
				}
				ds, err := broker.Evaluate(t.Context(), h.Account.ID, secretbroker.Owner{ShellID: id}, reqs)
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for _, x := range ds {
					ids = append(ids, x.ApprovalID)
				}
				return ids
			}
			const one, two = "11111111-0000-4000-8000-0000000000b1", "22222222-0000-4000-8000-0000000000b2"
			first := shell(one, "github.com/acme/app", "pdw", "acme/BILLING_API")
			second := shell(two, "", "pdw")
			// More than the page reads, all decided before the first of these was asked.
			if _, err := d.Owner.Exec(t.Context(), `INSERT INTO secret_approvals (account_id, catalog_id, shell_id, scope, status, requested_at, decided_at, decided_by, used_at)
				SELECT $1, c.id, $2, 'per_use', 'approved', now() - interval '1 hour', now() - interval '1 hour', 'owner', now() - interval '1 hour'
				FROM secret_catalog c, generate_series(1, 200) WHERE c.name = 'acme/BILLING_API'`, h.Account.ID, two); err != nil {
				t.Fatal(err)
			}
			srv := webtest.Serve(t, h)
			skipped, out, err := runner.Run(t.Context(), "testdata/shells_browser.py", srv.URL, h.Cookie.Name, h.Cookie.Value, width, first[0], first[1], second[0])
			if skipped {
				t.Skip(out)
			}
			if err != nil {
				t.Fatalf("shells page: %v: %s", err, out)
			}
			var got string
			if err := d.Owner.QueryRow(t.Context(), `SELECT string_agg(left(shell_id::text, 1) || catalog_engine || ' ' || effective_status, ', ' ORDER BY shell_id, catalog_engine)
				FROM shell_approval_status WHERE scope = 'per_run'`).Scan(&got); err != nil || got != "1pdw approved, 1static denied, 2pdw pending" {
				t.Errorf("decided %q (%v)", got, err)
			}
		})
	}
}
