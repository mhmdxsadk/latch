// Package admin serves the owner's JSON API for change requests, only on the
// root-only admin socket (never on the agent socket). The wire format and the
// client are documented in package api.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/mhmdxsadk/latch/api"
	"github.com/mhmdxsadk/latch/internal/approval"
	"github.com/mhmdxsadk/latch/internal/audit"
)

// RecentLimit is how many requests GET /v1/requests returns.
const RecentLimit = 50

// Handler serves the admin API for store. The approver is the peer that the
// admin socket verified; a request without one is refused.
func Handler(store *approval.Store) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/requests", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("status") {
		case "":
			reply(w, http.StatusOK, api.List{Requests: store.List(false, RecentLimit)})
		case "pending":
			reply(w, http.StatusOK, api.List{Requests: store.List(true, 0)})
		default:
			reply(w, http.StatusBadRequest, api.Error{Error: "status must be empty or pending"})
		}
	})
	mux.HandleFunc("GET /v1/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseID(w, r)
		if !ok {
			return
		}
		req, err := store.Get(id)
		respond(w, req, err)
	})
	decide := func(do func(context.Context, int64, approval.Decider) (approval.Request, error)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			peer, ok := audit.PeerFromContext(r.Context())
			if !ok {
				reply(w, http.StatusForbidden, api.Error{Error: "no verified peer"})
				return
			}
			id, ok := parseID(w, r)
			if !ok {
				return
			}
			via := r.URL.Query().Get("via")
			switch via {
			case "":
				via = approval.ViaCLI
			case approval.ViaCLI, approval.ViaTelegram, approval.ViaAuto:
			default:
				reply(w, http.StatusBadRequest, api.Error{Error: "via must be cli, telegram or auto"})
				return
			}
			req, err := do(r.Context(), id, approval.Decider{UID: peer.UID, Via: via})
			respond(w, req, err)
		}
	}
	mux.HandleFunc("POST /v1/requests/{id}/approve", decide(store.Approve))
	mux.HandleFunc("POST /v1/requests/{id}/deny", decide(store.Deny))
	return mux
}

func parseID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		reply(w, http.StatusBadRequest, api.Error{Error: "invalid request id"})
		return 0, false
	}
	return id, true
}

func respond(w http.ResponseWriter, req approval.Request, err error) {
	switch {
	case err == nil:
		reply(w, http.StatusOK, req)
	case errors.Is(err, approval.ErrNotFound):
		reply(w, http.StatusNotFound, api.Error{Error: approval.ErrNotFound.Error()})
	case errors.Is(err, approval.ErrNotPending):
		reply(w, http.StatusConflict, api.Error{Error: approval.ErrNotPending.Error()})
	case errors.Is(err, approval.ErrBusy):
		reply(w, http.StatusConflict, api.Error{Error: approval.ErrBusy.Error()})
	default:
		reply(w, http.StatusInternalServerError, api.Error{Error: "internal error"})
	}
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
