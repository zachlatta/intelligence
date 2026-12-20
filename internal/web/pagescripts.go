package web

import (
	_ "embed"
	"net/http"
)

//go:embed dist/proposalsbadge.js
var proposalsBadgeJS []byte

//go:embed dist/archive.js
var archiveJS []byte

//go:embed dist/email.js
var emailJS []byte

//go:embed dist/hosts.js
var hostsJS []byte

//go:embed dist/account.js
var accountJS []byte

//go:embed dist/hostresources.js
var hostResourcesJS []byte

//go:embed dist/proposals.js
var proposalsJS []byte

//go:embed dist/schedules.js
var schedulesJS []byte

//go:embed dist/spawn.js
var spawnJS []byte

//go:embed dist/transcript.js
var transcriptJS []byte

//go:embed dist/workflows_list.js
var workflowsListJS []byte

//go:embed dist/workflows_editor.js
var workflowsEditorJS []byte

//go:embed dist/workflows_run.js
var workflowsRunJS []byte

//go:embed dist/workflow_schedules.js
var workflowSchedulesJS []byte

//go:embed dist/bots.js
var botsJS []byte

var (
	proposalsBadgeScript    = asset("proposalsbadge.js", "text/javascript; charset=utf-8", proposalsBadgeJS)
	archiveScript           = asset("archive.js", "text/javascript; charset=utf-8", archiveJS)
	emailScript             = asset("email.js", "text/javascript; charset=utf-8", emailJS)
	hostsScript             = asset("hosts.js", "text/javascript; charset=utf-8", hostsJS)
	hostResourcesScript     = asset("hostresources.js", "text/javascript; charset=utf-8", hostResourcesJS)
	accountScript           = asset("account.js", "text/javascript; charset=utf-8", accountJS)
	proposalsScript         = asset("proposals.js", "text/javascript; charset=utf-8", proposalsJS)
	schedulesScript         = asset("schedules.js", "text/javascript; charset=utf-8", schedulesJS)
	spawnScript             = asset("spawn.js", "text/javascript; charset=utf-8", spawnJS)
	transcriptScript        = asset("transcript.js", "text/javascript; charset=utf-8", transcriptJS)
	workflowsListScript     = asset("workflows_list.js", "text/javascript; charset=utf-8", workflowsListJS)
	workflowsEditorScript   = asset("workflows_editor.js", "text/javascript; charset=utf-8", workflowsEditorJS)
	workflowsRunScript      = asset("workflows_run.js", "text/javascript; charset=utf-8", workflowsRunJS)
	workflowSchedulesScript = asset("workflow_schedules.js", "text/javascript; charset=utf-8", workflowSchedulesJS)
	botsScript              = asset("bots.js", "text/javascript; charset=utf-8", botsJS)
)

func pageScriptRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /proposalsbadge.js", proposalsBadgeScript)
	mux.HandleFunc("GET /archive.js", archiveScript)
	mux.HandleFunc("GET /email.js", emailScript)
	mux.HandleFunc("GET /hosts.js", hostsScript)
	mux.HandleFunc("GET /hostresources.js", hostResourcesScript)
	mux.HandleFunc("GET /account.js", accountScript)
	mux.HandleFunc("GET /proposals.js", proposalsScript)
	mux.HandleFunc("GET /schedules.js", schedulesScript)
	mux.HandleFunc("GET /spawn.js", spawnScript)
	mux.HandleFunc("GET /transcript.js", transcriptScript)
	mux.HandleFunc("GET /workflows_list.js", workflowsListScript)
	mux.HandleFunc("GET /workflows_editor.js", workflowsEditorScript)
	mux.HandleFunc("GET /workflows_run.js", workflowsRunScript)
	mux.HandleFunc("GET /workflow_schedules.js", workflowSchedulesScript)
	mux.HandleFunc("GET /bots.js", botsScript)
}
