package web

import (
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Devbox-native V2 container merge queue train routes (docs/workflows.md, Merge queue).
// A host running a `run_container_train` command calls these with its host key. Phase 2 lease
// acquisition also binds the container's ephemeral train root token (X-Intelligence-Run-Token).

func (a *app) trainRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v2/trains/{id}/credentials", a.hostWrite(a.mintTrainCredentials))
	mux.HandleFunc("POST /api/v2/trains/{id}/acquire-lease", a.hostWrite(a.acquireTrainLease))
	mux.HandleFunc("POST /api/v2/trains/{id}/revoke-credentials", a.hostWrite(a.revokeTrainCredentials))
	mux.HandleFunc("POST /api/queue/trains/{id}/bundles/{bundle}", a.hostWrite(a.downloadTrainBundle))
}

// mintTrainCredentials is POST /api/v2/trains/{id}/credentials: mints an ephemeral train root
// credential (irt_) and read-only git gateway token (igt_, routes: ["git"]) for a releasing
// container train assigned to the calling host.
func (a *app) mintTrainCredentials(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req runner.TrainCredentialRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		if req.Host != "" && req.Host != host {
			workflowMessage(w, http.StatusForbidden, "host does not match caller")
			return
		}
		if req.ImageDigest != "" && req.Image != "" {
			if _, d, ok := strings.Cut(req.Image, "@"); !ok || d != req.ImageDigest {
				workflowMessage(w, http.StatusBadRequest, "image_digest does not match image")
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		cred, err := a.wf.MintTrainCredentials(r.Context(), acct.ID, host, r.PathValue("id"), req.ContainerID, req.Image)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		writeJSONStatus(w, http.StatusCreated, cred)
	}
}

// acquireTrainLease is POST /api/v2/trains/{id}/acquire-lease: atomically re-verifies the train
// root token, DB-sealed release rules, item approvals, and free land lane, records the push
// lease, and mints a short-lived push gateway token (routes: ["git", "land"]).
func (a *app) acquireTrainLease(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req runner.TrainLeaseRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		rootToken := strings.TrimSpace(r.Header.Get(runTokenHeader))
		w.Header().Set("Cache-Control", "no-store")
		resp, err := a.wf.AcquireTrainLease(r.Context(), acct.ID, host, r.PathValue("id"), rootToken, req)
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		writeJSON(w, resp)
	}
}

// revokeTrainCredentials is POST /api/v2/trains/{id}/revoke-credentials: revokes any live
// ephemeral credentials for the container train assigned to the calling host.
func (a *app) revokeTrainCredentials(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req runner.TrainRevokeRequest
		if !decodeWorkflowJSON(w, r, &req) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if err := a.wf.RevokeTrainCredentials(r.Context(), acct.ID, host, r.PathValue("id"), req.Reason); err != nil {
			workflowResult(w, "", err)
			return
		}
		writeJSON(w, map[string]bool{"revoked": true})
	}
}

// downloadTrainBundle is POST /api/queue/trains/{id}/bundles/{bundle}: authorizes a bundle
// belonging to a releasing container train on the calling host (serving both V2 run_artifacts
// and V1 repo_change_bundles), verifies its exact byte size and SHA-256 checksum from object
// storage, and streams the raw bundle bytes with Content-Length.
func (a *app) downloadTrainBundle(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !decodeWorkflowJSON(w, r, &struct{}{}) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if strings.HasPrefix(r.PathValue("bundle"), "merge-") { // the commits of a pushed branch, which the database keeps
			data, err := a.wf.MergeBundle(r.Context(), acct.ID, host, r.PathValue("id"), r.PathValue("bundle"))
			if err != nil {
				workflowResult(w, "", err)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
			return
		}
		if a.cfg.RunCheckpoints == nil {
			workflowMessage(w, http.StatusServiceUnavailable, workflow.ErrNoBundleStore.Error())
			return
		}
		ref, err := a.wf.AuthorizeTrainBundle(r.Context(), acct.ID, host, r.PathValue("id"), r.PathValue("bundle"))
		if err != nil {
			workflowResult(w, "", err)
			return
		}
		if ref.ObjectKey == "" || ref.ExpectedBytes <= 0 || ref.ExpectedBytes > runner.MaxChangeBundle || !sha256HexRE.MatchString(ref.ExpectedSHA) {
			workflowMessage(w, http.StatusBadGateway, "stored change bundle metadata is invalid")
			return
		}
		data, err := a.cfg.RunCheckpoints.GetSmall(r.Context(), ref.ObjectKey, ref.ExpectedBytes)
		if err != nil {
			log.Printf("train %s bundle %s: reading object storage: %v", r.PathValue("id"), r.PathValue("bundle"), err)
			workflowMessage(w, http.StatusBadGateway, "could not read change bundle from object storage")
			return
		}
		sum := sha256.Sum256(data)
		if int64(len(data)) != ref.ExpectedBytes || hex.EncodeToString(sum[:]) != ref.ExpectedSHA {
			log.Printf("train %s bundle %s: integrity check failed (got %d bytes, want %d)", r.PathValue("id"), r.PathValue("bundle"), len(data), ref.ExpectedBytes)
			workflowMessage(w, http.StatusBadGateway, "change bundle integrity check failed")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(ref.ExpectedBytes, 10))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}
