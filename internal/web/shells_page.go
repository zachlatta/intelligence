package web

import (
	_ "embed"
	"html/template"
	"log"
	"net/http"
)

// The Shells page (docs/runtime-and-security.md, Shell sessions): what the account's open shells ask its
// owner for, and the yes or no to each. It reads through /api/sql and decides through
// POST /api/secret-approvals/{id}/approve|deny, as a run's page does.

//go:embed shells.html
var shellsHTML string

//go:embed dist/shells.js
var shellsJS []byte

var (
	shellsTmpl   = template.Must(template.New("shells").Funcs(localFuncs).Parse(shellsHTML + layoutHTML))
	shellsScript = asset("shells.js", "text/javascript; charset=utf-8", shellsJS)
)

func (a *app) shellPageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /shells", a.page(func(viewer) http.HandlerFunc { return shellsPage }))
	mux.HandleFunc("GET /shells.js", shellsScript)
}

func shellsPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if err := shellsTmpl.ExecuteTemplate(w, "shells", nil); err != nil {
		log.Printf("shells page: %v", err)
	}
}
