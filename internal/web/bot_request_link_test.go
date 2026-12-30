package web

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

func TestRequestRouteLinksAnOldRequest(t *testing.T) {
	t.Parallel()
	o := newOldRequests(t)
	rec := call(t, anon(o.h), http.MethodPost, "/api/bot-turns/"+o.reader.TurnID+"/reply", `{"text":"Along the river."}`, hostJSON(o.key))
	var answer bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &answer)
	o.sends(fmt.Sprintf(`{"op":"link","id":%d,"answer":%d}`, o.old[0].ID, o.old[1].ID), 400, "not a bot's answer")
	o.settles(o.old[0].ID, fmt.Sprintf(`{"op":"link","id":%d,"answer":%d}`, o.old[0].ID, answer.ID))
}
