package api

import (
	"errors"
	"net/http"

	"github.com/gobackto-work/pestilence/internal/store"
	"github.com/gobackto-work/pestilence/internal/workspace"
)

func (s *Server) requireRevoker(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		assertion, ok := bearerToken(r)
		if !ok || s.cfg.RevocationVerifier.Verify(assertion) != nil {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid Town service assertion")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	var req store.Revocation
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := s.store.Revoke(r.Context(), req); err != nil {
		if errors.Is(err, store.ErrRevocationConflict) {
			writeError(w, http.StatusConflict, "revocation_id_conflict", err.Error())
			return
		}
		s.log.Error("could not commit workspace revocation", "id", req.ID, "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "could not record workspace revocation")
		return
	}
	w.Header().Set("Location", "/api/revocations/"+req.ID)
	writeJSON(w, http.StatusAccepted, revocationReceipt{Revocation: req, Status: "accepted"})
}

type revocationReceipt struct {
	store.Revocation
	Status string `json:"status"`
}

func (s *Server) handleGetRevocation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !workspace.ValidTownID(id) {
		writeError(w, http.StatusBadRequest, "invalid_request", "id must be a canonical non-zero UUID")
		return
	}
	rev, affected, err := s.store.GetRevocation(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such revocation")
		return
	}
	if err != nil {
		s.log.Error("could not read workspace revocation", "id", id, "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "could not read workspace revocation")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		revocationReceipt
		Execution  string               `json:"execution"`
		Workspaces []store.WorkspaceRef `json:"workspaces"`
	}{revocationReceipt{Revocation: rev, Status: "accepted"}, "unconfirmed", affected})
}
