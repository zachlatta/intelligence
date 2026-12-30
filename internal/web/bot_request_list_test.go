package web

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/cli"
)

// A list closes no request that is live by the time it is read, nor one that is no old request at all, though
// the turn's own bot carries both and could close them with `request done`.
func TestRequestListLeavesLiveRequestsAlone(t *testing.T) {
	t.Parallel()
	o := newOldRequests(t)
	id := o.old[0].ID
	srv := httptest.NewServer(o.h)
	defer srv.Close()
	keyFile := filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(keyFile, []byte(o.key), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": t.TempDir(), "HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile, "INTELLIGENCE_BOT_TURN_ID": o.reader.TurnID}
	row := func() (s string) {
		t.Helper()
		if err := o.d.Owner.QueryRow(t.Context(), `SELECT string_agg(r::text,' ' ORDER BY asked_message_id) FROM bot_requests r`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	send := func(when string) {
		t.Helper()
		before := row()
		var out, errOut strings.Builder
		code := cli.BotCLI(t.Context(), []string{"request", "--file", "-"}, func(k string) string { return env[k] },
			strings.NewReader(fmt.Sprintf(`[{"op":"done","id":%d,"why":"Small talk"},{"op":"drop","id":%d,"why":"Small talk"},{"op":"done","id":%d,"why":"Small talk"}]`, id, id, o.reader.ID)),
			&out, &errOut, srv.Client())
		if code != 1 || strings.Count(out.String(), ": refused: ") != 3 || row() != before {
			t.Fatalf("%s: exit %d, %s%s", when, code, out.String(), errOut.String())
		}
	}
	tx, err := o.d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	send("while the request is busy")
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	o.exec(`UPDATE bot_requests SET state='open',carrier_bot_id=b.id,opened_carrier_bot_id=b.id,settled_by_turn_id=gen_random_uuid(),settled_at=now(),settled_why='Needs work'
 FROM bots b WHERE asked_message_id=$1 AND b.slug='reader'`, id)
	send("sent again once it is live")
}
