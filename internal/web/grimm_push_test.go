package web

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/webpush"
)

func TestGrimmPhonePushWebAPIAndAccountToggle(t *testing.T) {
	t.Parallel()
	pubB64, privB64, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := webpush.ParseVAPID(pubB64, privB64, "mailto:alerts@example.com")
	if err != nil {
		t.Fatal(err)
	}
	pushSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer pushSrv.Close()

	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "test", func(c *Config) {
		c.VAPID = vapid
		c.PushHTTP = pushSrv.Client()
	})
	grimmRig(t, h)

	// 1. Account page has the Grimm phone notifications toggle ON by default.
	acctPage := get(t, h, "/account", nil)
	if acctPage.Code != 200 || !strings.Contains(acctPage.Body.String(), `id="grimm-phone-notify" checked`) {
		t.Fatalf("expected grimm-phone-notify checked on /account, status=%d", acctPage.Code)
	}

	// 2. Toggle off via PUT /api/account/grimm-notifications and verify via /api/sql.
	if rec := call(t, h, "PUT", "/api/account/grimm-notifications", `{"enabled":false}`, sameOriginFetch); rec.Code != 204 {
		t.Fatalf("PUT grimm-notifications false: %d %s", rec.Code, rec.Body)
	}
	sqlRec := call(t, h, "POST", "/api/sql", `{"query":"SELECT grimm_phone_notifications FROM accounts"}`, sameOriginFetch)
	if sqlRec.Code != 200 || !strings.Contains(sqlRec.Body.String(), "false") {
		t.Fatalf("sql toggle false: %d %s", sqlRec.Code, sqlRec.Body)
	}
	// Toggle back on.
	if rec := call(t, h, "PUT", "/api/account/grimm-notifications", `{"enabled":true}`, sameOriginFetch); rec.Code != 204 {
		t.Fatalf("PUT grimm-notifications true: %d %s", rec.Code, rec.Body)
	}

	// 3. Subscribe a phone push endpoint.
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = io.ReadFull(rand.Reader, authSecret)
	subBody, _ := json.Marshal(map[string]any{
		"endpoint": pushSrv.URL + "/sub/iphone",
		"keys": map[string]string{
			"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			"auth":   base64.RawURLEncoding.EncodeToString(authSecret),
		},
	})
	subRec := call(t, h, "POST", "/api/push-subscriptions", string(subBody), sameOriginFetch)
	if subRec.Code != 201 {
		t.Fatalf("subscribe: %d %s", subRec.Code, subRec.Body)
	}
	var subResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(subRec.Body.Bytes(), &subResp); err != nil || subResp.ID == "" {
		t.Fatalf("bad subscribe response: %s", subRec.Body)
	}

	// 4. Create a Grimm session and verify data-vapid and data-phone-notify on /grimm/{id}.
	createRec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","title":"Phone chat"}`, sameOriginFetch)
	if createRec.Code != 201 {
		t.Fatalf("create session: %d %s", createRec.Code, createRec.Body)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)

	page := get(t, h, "/grimm/"+created.ID, nil)
	if page.Code != 200 || !strings.Contains(page.Body.String(), `data-vapid="`+pubB64+`"`) || !strings.Contains(page.Body.String(), `data-phone-notify="true"`) {
		t.Fatalf("grimm page missing push data attributes: status=%d", page.Code)
	}

	// 5. Post a phone-origin message and verify origin columns via /api/sql.
	msgBody, _ := json.Marshal(map[string]any{
		"text":           "hello from iphone",
		"deviceId":       "iphone-dev-1",
		"subscriptionId": subResp.ID,
		"isPhone":        true,
	})
	msgRec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", string(msgBody), sameOriginFetch)
	if msgRec.Code != 202 {
		t.Fatalf("post message: %d %s", msgRec.Code, msgRec.Body)
	}

	// 6. Post a desktop-origin message (no explicit isPhone, desktop UA) -> origin_is_phone = false.
	deskHeaders := map[string]string{
		"Sec-Fetch-Site": "same-origin",
		"User-Agent":     "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Chrome/130.0.0.0",
	}
	deskRec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"hello from desktop","deviceId":"desk-1"}`, deskHeaders)
	if deskRec.Code != 202 {
		t.Fatalf("post desktop message: %d %s", deskRec.Code, deskRec.Body)
	}

	// Verify both rows via read-only SQL.
	qBody, _ := json.Marshal(map[string]any{
		"query": "SELECT body, origin_device_id, coalesce(origin_subscription_id::text, ''), origin_is_phone FROM grimm_messages WHERE session_id = '" + created.ID + "' AND kind = 'human' ORDER BY id",
	})
	qRec := call(t, h, "POST", "/api/sql", string(qBody), sameOriginFetch)
	if qRec.Code != 200 {
		t.Fatalf("sql grimm_messages: %d %s", qRec.Code, qRec.Body)
	}
	var sqlOut struct {
		Rows [][]any `json:"rows"`
	}
	if err := json.Unmarshal(qRec.Body.Bytes(), &sqlOut); err != nil || len(sqlOut.Rows) != 2 {
		t.Fatalf("expected 2 human message rows, got %s", qRec.Body)
	}
	if sqlOut.Rows[0][1] != "iphone-dev-1" || sqlOut.Rows[0][2] != subResp.ID || sqlOut.Rows[0][3] != true {
		t.Fatalf("phone row mismatch: %+v", sqlOut.Rows[0])
	}
	if sqlOut.Rows[1][1] != "desk-1" || sqlOut.Rows[1][2] != "" || sqlOut.Rows[1][3] != false {
		t.Fatalf("desktop row mismatch: %+v", sqlOut.Rows[1])
	}

	// 7. Presence heartbeat API records visible/focused and is readable via /api/sql.
	presBody, _ := json.Marshal(map[string]any{
		"subscriptionId": subResp.ID,
		"visible":        true,
		"focused":        true,
	})
	presRec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/presence", string(presBody), sameOriginFetch)
	if presRec.Code != 204 {
		t.Fatalf("presence: %d %s", presRec.Code, presRec.Body)
	}
	pqBody, _ := json.Marshal(map[string]any{
		"query": "SELECT visible, focused FROM grimm_session_presence WHERE session_id = '" + created.ID + "' AND subscription_id = '" + subResp.ID + "'",
	})
	pqRec := call(t, h, "POST", "/api/sql", string(pqBody), sameOriginFetch)
	if pqRec.Code != 200 || !strings.Contains(pqRec.Body.String(), "[true,true]") {
		t.Fatalf("sql presence: %d %s", pqRec.Code, pqRec.Body)
	}
}
