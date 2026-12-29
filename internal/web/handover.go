package web

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// handoverTime bounds one bundle's upload or download.
const handoverTime = 10 * time.Minute

// storeHandover is PUT /api/workflow-runs/{id}/handover?command=&head=&saved=&made=&bytes=&sha256=, with
// a host key and the git bundle of the run's branch as its body: the burst devbox the run is on
// hands over its work, as its devbox_save_branch command asked (workflow.StoreHandover, which
// checks that). bytes=0 has no body: the default branch has head already.
func (a *app) storeHandover(w http.ResponseWriter, r *http.Request) {
	acct, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	size, err := strconv.ParseInt(q.Get("bytes"), 10, 64)
	if err != nil {
		workflowMessage(w, http.StatusBadRequest, "bytes must be the bundle's size")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), handoverTime)
	defer cancel()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(handoverTime)) // a stalled upload ends too
	made := strings.FieldsFunc(q.Get("made"), func(c rune) bool { return c == ',' })
	meta := hostclient.HandoverMeta{Head: q.Get("head"), SavedCommit: q.Get("saved"), Made: made, Bytes: size, SHA256: q.Get("sha256")}
	err = a.wf.StoreHandover(ctx, acct.ID, r.PathValue("id"), host, q.Get("command"), meta, r.Body)
	if errors.Is(err, workflow.ErrHandoverTooLarge) {
		workflowMessage(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	workflowResult(w, "saved", err)
}

// loadHandover is GET /api/workflow-runs/{id}/handover[?id=], with a host key: the git bundle of the
// run's branch, for the run's home host only (workflow.LoadHandover). It is an endpoint, not SQL,
// because every host key of an account can run SQL: run_handover_chunks holds it sealed.
func (a *app) loadHandover(w http.ResponseWriter, r *http.Request) {
	acct, host, ok := a.hostCaller(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), handoverTime)
	defer cancel()
	work, err := a.wf.LoadHandover(ctx, acct.ID, r.PathValue("id"), host, r.URL.Query().Get("id"))
	if err != nil {
		workflowResult(w, "", err)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(handoverTime))
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.FormatInt(work.Bytes, 10))
	h.Set(workflow.HandoverBranchHeader, work.Branch)
	h.Set(workflow.HandoverHeadHeader, work.Head)
	h.Set(workflow.HandoverSumHeader, work.SHA256)
	if err := a.wf.WriteHandover(ctx, work, w); err != nil {
		log.Printf("run handover %s: %v", work.ID, err)
		panic(http.ErrAbortHandler) // cut the answer short: a half bundle must not look whole
	}
}
