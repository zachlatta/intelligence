package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runtimeimage"
)

func (a *app) runtimeImageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/runtime-images", a.hostWrite(a.runtimeImagePublish))
}

// runtimeImagePublish records a pushed intelligence-runtime build from its manifest.json (the
// body) in runtime_images, with the provider catalog captured from it. Only a permanent host
// named in RUNTIME_IMAGE_PUBLISHERS may: a burst devbox never picks what runs run in.
func (a *app) runtimeImagePublish(_ accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var ephemeral bool
		if err := a.cfg.DB.QueryRow(r.Context(), `SELECT coalesce((SELECT ephemeral FROM hosts WHERE name = $1), false)`,
			host).Scan(&ephemeral); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if ephemeral || !slices.Contains(a.cfg.RuntimeImagePublishers, host) {
			http.Error(w, host+" may not publish runtime images (RUNTIME_IMAGE_PUBLISHERS)", http.StatusForbidden)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
			return
		}
		s := &runtimeimage.Store{DB: a.cfg.DB, Now: a.cfg.Now}
		m, created, err := s.Publish(r.Context(), raw, host)
		switch {
		case errors.Is(err, runtimeimage.ErrManifest):
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		case errors.Is(err, runtimeimage.ErrExists):
			http.Error(w, err.Error(), http.StatusConflict)
			return
		case err != nil:
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if created {
			w.WriteHeader(http.StatusCreated)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"digest": m.Digest, "ref": m.Ref(), "version": m.Version, "created": created})
	}
}
