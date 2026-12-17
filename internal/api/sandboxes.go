package api

import (
	"net/http"
	"orchestrator/internal/artifact"
	"orchestrator/internal/sandbox"
)

// sandboxesHandler serves /v1/sandbox. Warm pools are operator-only capacity
// and are selected transparently from the complete requested pod shape.
//
// Exec and files are deliberately absent: they are served by the sandbox image
// at the sandbox's own URL, which keeps this control plane off the data path.
type sandboxesHandler struct {
	svc *sandbox.Service
}

// registerSandboxRoutes mounts the sandbox routes.
func registerSandboxRoutes(mux *http.ServeMux, auth func(http.Handler) http.Handler, svc *sandbox.Service) {
	h := &sandboxesHandler{svc: svc}
	mux.Handle("POST /v1/sandbox", auth(http.HandlerFunc(h.create)))
	mux.Handle("GET /v1/sandbox", auth(http.HandlerFunc(h.list)))
	mux.Handle("GET /v1/sandbox/{id}", auth(http.HandlerFunc(h.get)))
	mux.Handle("DELETE /v1/sandbox/{id}", auth(http.HandlerFunc(h.remove)))
	mux.Handle("POST /v1/sandbox/{id}/stop", auth(http.HandlerFunc(h.stop)))
	mux.Handle("POST /v1/sandbox/{id}/save", auth(http.HandlerFunc(h.save)))
}

// create handles POST /v1/sandbox. Synchronous by design: a claim is
// sub-second, and the response carries the sandbox's URL — which is live when
// it is returned, since there is no per-sandbox gateway route to wait on.
func (h *sandboxesHandler) create(w http.ResponseWriter, r *http.Request) {
	req, ok := parseBody(w, r, parseSandbox)
	if !ok {
		return
	}
	status, err := h.svc.Create(r.Context(), req)
	if err != nil {
		handleServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, status)
}

// parseSandbox decodes a create body, rejecting unknown fields — a typo'd
// field must fail loudly, not silently create a sandbox with defaults.
func parseSandbox(data []byte) (*sandbox.Request, error) {
	var req sandbox.Request
	if err := artifact.UnmarshalStrict(data, &req); err != nil {
		return nil, err
	}
	return &req, nil
}

func (h *sandboxesHandler) list(w http.ResponseWriter, r *http.Request) {
	sandboxes, err := h.svc.List(r.Context())
	if err != nil {
		handleServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, sandbox.ListResponse{Sandboxes: sandboxes})
}

func (h *sandboxesHandler) get(w http.ResponseWriter, r *http.Request) {
	status, err := h.svc.Status(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// remove handles DELETE /v1/sandbox/{id}: the sandbox is torn down without a
// save.
func (h *sandboxesHandler) remove(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Delete(r.Context(), r.PathValue("id")); err != nil {
		handleServiceError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// stop handles POST /v1/sandbox/{id}/stop: the sandbox's filesystem is saved
// to its persist destination, then it is torn down, and the answer carries
// what was saved. A save that fails leaves the sandbox running.
//
// With ?wait=false it answers 202 as soon as the stop is accepted, and the
// save runs behind it: its end comes as the sandbox.stopped callback.
func (h *sandboxesHandler) stop(w http.ResponseWriter, r *http.Request) {
	wait := r.URL.Query().Get("wait") != "false"
	saved, err := h.svc.Stop(r.Context(), r.PathValue("id"), wait)
	if err != nil {
		handleServiceError(w, r, err)
		return
	}
	if !wait {
		writeJSON(w, http.StatusAccepted, map[string]string{"state": sandbox.StateStopping})
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

// save handles POST /v1/sandbox/{id}/save: the sandbox's filesystem is saved
// to its persist destination while it keeps running, and the answer carries
// what was saved. It is how a sandbox is forked: the persist object then
// holds its current state for a new sandbox to start from.
func (h *sandboxesHandler) save(w http.ResponseWriter, r *http.Request) {
	saved, err := h.svc.Save(r.Context(), r.PathValue("id"))
	if err != nil {
		handleServiceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}
