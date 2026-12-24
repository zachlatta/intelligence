package web

import (
	"errors"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
)

const maxBotAlertRequest = 8192

type createBotAlertKeyRequest struct {
	DeviceName string `json:"deviceName"`
	TTLDays    int    `json:"ttlDays,omitempty"`
	ExpiresAt  string `json:"expiresAt,omitempty"`
}

type revokeBotAlertKeyResponse struct {
	ID      string `json:"id"`
	Revoked bool   `json:"revoked"`
}

func (a *app) botAlertRoutes(mux *http.ServeMux) {
	// Owner-only browser session routes: never accept host keys, agent approval tokens,
	// workflow API keys, SQL tokens, or device alert keys.
	mux.HandleFunc("POST /api/bots/{id}/alert-keys", a.write(a.createBotAlertKey))
	mux.HandleFunc("POST /api/bots/{id}/alert-keys/{keyId}/revoke", a.write(a.revokeBotAlertKey))
	// Scoped device alert endpoint: accepts only ibak_ keys bound to one bot and one device.
	mux.HandleFunc("POST /api/bot-alerts", a.postBotDeviceAlert)
}

func (a *app) createBotAlertKey(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req createBotAlertKeyRequest
		if !decodeBot(w, r, &req) {
			return
		}
		if req.TTLDays != 0 && strings.TrimSpace(req.ExpiresAt) != "" {
			workflowMessage(w, http.StatusBadRequest, "give either ttlDays or expiresAt, not both")
			return
		}
		var expiresAt time.Time
		switch {
		case strings.TrimSpace(req.ExpiresAt) != "":
			parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(req.ExpiresAt))
			if err != nil {
				workflowMessage(w, http.StatusBadRequest, "expiresAt must be an RFC 3339 timestamp")
				return
			}
			expiresAt = parsed.UTC()
		case req.TTLDays != 0:
			maxDays := int(bot.MaxAlertKeyTTL / (24 * time.Hour))
			if req.TTLDays < 1 || req.TTLDays > maxDays {
				workflowMessage(w, http.StatusBadRequest, "ttlDays must be between 1 and "+strconv.Itoa(maxDays))
				return
			}
			expiresAt = a.cfg.Now().UTC().Add(time.Duration(req.TTLDays) * 24 * time.Hour)
		}
		key, err := a.bots.CreateAlertKey(r.Context(), v.acct.ID, r.PathValue("id"), req.DeviceName, expiresAt)
		if err != nil {
			botAnswer(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		botJSON(w, http.StatusCreated, key)
	}
}

func (a *app) revokeBotAlertKey(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		keyID := r.PathValue("keyId")
		revoked, err := a.bots.RevokeAlertKey(r.Context(), v.acct.ID, r.PathValue("id"), keyID)
		if err != nil {
			botAnswer(w, err)
			return
		}
		if !revoked {
			workflowMessage(w, http.StatusNotFound, "no live alert key with that id for this bot")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, revokeBotAlertKeyResponse{ID: keyID, Revoked: true})
	}
}

func alertAuthFailed(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="intelligence-bot-alerts", error="invalid_token"`)
	apiError(w, http.StatusUnauthorized, bot.ErrAlertKeyInvalid.Msg)
}

func (a *app) postBotDeviceAlert(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !mcpOrigin(a.cfg, r) {
		apiError(w, http.StatusForbidden, "cross-site request refused")
		return
	}
	scheme, rawKey, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	rawKey = strings.TrimSpace(rawKey)
	if !ok || !strings.EqualFold(scheme, "Bearer") || rawKey == "" {
		alertAuthFailed(w)
		return
	}
	auth, err := a.bots.AuthenticateAlertKey(r.Context(), rawKey)
	if err != nil {
		switch {
		case errors.Is(err, bot.ErrAlertKeyInvalid):
			alertAuthFailed(w)
		case errors.Is(err, bot.ErrAlertBotUnavailable):
			apiError(w, http.StatusForbidden, err.Error())
		default:
			log.Printf("bot alerts auth: %v", err)
			apiError(w, http.StatusInternalServerError, "authentication unavailable")
		}
		return
	}
	signedInAs(r, auth.AccountID)

	if !requireJSON(w, r) {
		return
	}
	var req bot.DeviceAlertRequest
	if !decodeAPIBody(w, r, maxBotAlertRequest, &req) {
		return
	}
	res, err := a.bots.SendDeviceAlert(r.Context(), auth, req)
	if err != nil {
		var rl *bot.AlertRateLimitError
		var hb *bot.AlertHeldBackError
		var be *bot.Error
		switch {
		case errors.Is(err, bot.ErrAlertKeyInvalid):
			alertAuthFailed(w)
		case errors.Is(err, bot.ErrAlertBotUnavailable):
			apiError(w, http.StatusForbidden, err.Error())
		case errors.As(err, &rl):
			secs := max(1, int(math.Ceil(rl.RetryAfter.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			apiError(w, http.StatusTooManyRequests, rl.Error())
		case errors.As(err, &hb):
			writeJSONStatus(w, http.StatusConflict, map[string]string{
				"error": hb.Error(),
				"code":  bot.AlertHeldBackCode,
			})
		case errors.As(err, &be):
			apiError(w, be.Status, be.Msg)
		default:
			log.Printf("bot alerts send: %v", err)
			apiError(w, http.StatusInternalServerError, "could not record alert")
		}
		return
	}
	if res.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
		writeJSON(w, res)
		return
	}
	writeJSONStatus(w, http.StatusCreated, res)
}
