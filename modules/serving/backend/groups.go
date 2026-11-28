package backend

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/jj-link/local-model-works/internal/deploygroup"
	"github.com/jj-link/local-model-works/internal/httpx"
)

// groupErr maps deployment group sentinels to the fragment's status codes;
// member lifecycle failures fall through to the deployment mapping.
func (m *Module) groupErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, deploygroup.ErrUnknown):
		httpx.WriteErr(w, http.StatusNotFound, "resource.not_found", err.Error())
	case errors.Is(err, deploygroup.ErrInvalid):
		httpx.WriteErr(w, http.StatusUnprocessableEntity, "resource.unprocessable", err.Error())
	case errors.Is(err, deploygroup.ErrConflict):
		httpx.WriteErr(w, http.StatusConflict, "resource.conflict", err.Error())
	default:
		m.deployErr(w, err)
	}
}

// listGroups — GET /deployment-groups.
func (m *Module) listGroups(w http.ResponseWriter, r *http.Request) {
	groups, err := m.env.Groups.List(r.Context())
	if err != nil {
		httpx.HandleErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, groups)
}

// createGroup — POST /deployment-groups: validate members and the router
// port lease, record the group, and start its router.
func (m *Module) createGroup(w http.ResponseWriter, r *http.Request) {
	var req deploygroup.CreateRequest
	if err := httpx.DecodeBody(r, &req); err != nil {
		httpx.WriteErr(w, http.StatusUnprocessableEntity, "resource.unprocessable", err.Error())
		return
	}
	group, err := m.env.Groups.Create(r.Context(), req)
	if err != nil {
		m.groupErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, group)
}

// getGroup — GET /deployment-groups/{id}.
func (m *Module) getGroup(w http.ResponseWriter, r *http.Request) {
	group, err := m.env.Groups.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		m.groupErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, group)
}

// startGroup — POST /deployment-groups/{id}/start: start stopped members,
// then the router.
func (m *Module) startGroup(w http.ResponseWriter, r *http.Request) {
	group, err := m.env.Groups.Start(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		m.groupErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, group)
}

// stopGroup — POST /deployment-groups/{id}/stop: stop the router, then the
// members.
func (m *Module) stopGroup(w http.ResponseWriter, r *http.Request) {
	group, err := m.env.Groups.Stop(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		m.groupErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, group)
}

// deleteGroup — DELETE /deployment-groups/{id}: remove the router and its
// port lease; members are untouched.
func (m *Module) deleteGroup(w http.ResponseWriter, r *http.Request) {
	if err := m.env.Groups.Delete(r.Context(), chi.URLParam(r, "id")); err != nil {
		m.groupErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
