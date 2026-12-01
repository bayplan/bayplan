package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/bayplan/bayplan/internal/k8s"
	"github.com/bayplan/bayplan/internal/middleware"
	"github.com/bayplan/bayplan/internal/rbac"
)

// The boundary with Flux. Where Flux runs it is the only deployment engine:
// what it applies is reverted to Git at its next reconciliation, so a manual
// scale, rollback, YAML edit or delete from the panel "works" for a few
// minutes and then silently disappears. Every mutating route on an object
// Flux manages goes through fluxGuard: refused with 409 for editors, allowed
// for cluster admins only with ?fluxOverride=true unless the cluster's
// override policy locks it for everyone (Origin.Locked), and audited as
// flux.override on top of the action's own entry. It lives in the handlers,
// not in the UI, because the MCP server and API tokens go through the same
// routes. Rollout restart, logs and exec are deliberately not guarded: a
// restart only touches an annotation Git does not carry, and nothing else
// writes the object.

// fluxOverrideParam is the explicit confirmation. A query parameter rather
// than a body field so it is the same for POST, PUT and DELETE routes.
const fluxOverrideParam = "fluxOverride"

func fluxOverrideRequested(r *http.Request) bool {
	return r.URL.Query().Get(fluxOverrideParam) == "true"
}

// fluxRefusal is the 409 body: the message, a stable code the UI keys on to
// offer the override, and the owner(s).
type fluxRefusal struct {
	Error       string                  `json:"error"`
	Code        string                  `json:"code"`
	CanOverride bool                    `json:"canOverride"`
	Origin      k8s.Origin              `json:"origin"`
	Objects     []k8s.FluxManagedObject `json:"objects,omitempty"`
}

const fluxManagedCode = "flux_managed"

// fluxGuard applies k8s.FluxGuardVerdict to a write. managed lists what Flux
// owns among the targets (empty = not managed). It returns ok=false when the
// response has already been written (refused); override=true when the write
// goes ahead under an admin's override, which the caller records in its own
// audit entry's detail. The refusal and the override are audited here, with
// the action of the write they concern.
func fluxGuard(w http.ResponseWriter, r *http.Request, log func(action string, err error, detail map[string]any), action string, managed []k8s.FluxManagedObject) (override, ok bool) {
	role, _ := middleware.RoleFromContext(r.Context())
	return decideFluxGuard(w, role, fluxOverrideRequested(r), log, action, managed)
}

// decideFluxGuard is fluxGuard with the role and the flag already read, so it
// can be tested without the middleware chain (flux_test.go).
func decideFluxGuard(w http.ResponseWriter, role rbac.Role, overrideRequested bool, log func(action string, err error, detail map[string]any), action string, managed []k8s.FluxManagedObject) (override, ok bool) {
	if len(managed) == 0 {
		return false, true
	}
	// The callers only list what the guard covers (managedOne,
	// FluxManagedForApply), so a non-empty list is managed by definition.
	first := managed[0]
	// The cluster's override policy may lock some of them for everyone.
	locked := false
	for _, m := range managed {
		if m.Origin.Locked {
			locked, first = true, m
			break
		}
	}
	canOverride := role.IsAdmin() && !locked
	switch k8s.FluxDecision(true, role, overrideRequested && !locked) {
	case k8s.FluxOverride:
		log("flux.override", nil, map[string]any{"action": action, "objects": managed})
		return true, true
	case k8s.FluxAllow:
		return false, true
	}
	refusal := &k8s.FluxManagedError{Object: first.Object, Origin: first.Origin, CanOverride: canOverride}
	log(action, refusal, map[string]any{"reason": fluxManagedCode, "objects": managed})
	writeJSON(w, http.StatusConflict, fluxRefusal{
		Error: refusal.Error(), Code: fluxManagedCode, CanOverride: refusal.CanOverride, Origin: first.Origin, Objects: managed,
	})
	return false, false
}

// managedOne wraps one target for fluxGuard: nothing when Flux would not
// revert it (no Flux origin, an unconfirmed label or an inherited origin).
func managedOne(object, namespace string, origin *k8s.Origin) []k8s.FluxManagedObject {
	if !origin.Guarded() {
		return nil
	}
	return []k8s.FluxManagedObject{{Object: object, Namespace: namespace, Origin: *origin}}
}

// guardObject looks up the owner of one object of a known kind and applies the
// guard. A failed lookup refuses the write (502): the guard does not wave
// through what it could not check.
func (h *ResourceHandler) guardObject(w http.ResponseWriter, r *http.Request, a actor, clusterID int64, action, kind, namespace, name string) (override, ok bool) {
	origin, err := h.K8s.OriginOf(r.Context(), clusterID, kind, namespace, name)
	if err != nil && !errors.Is(err, k8s.ErrUnsupportedKind) {
		h.auditAction(r, a, action, clusterID, namespace, name, err, nil)
		h.writeErr(w, err)
		return false, false
	}
	log := func(act string, err error, detail map[string]any) {
		h.auditAction(r, a, act, clusterID, namespace, name, err, detail)
	}
	return fluxGuard(w, r, log, action, managedOne(singularKind(kind)+"/"+name, namespace, origin))
}

// singularKind turns a route plural into the Kind-ish word of the messages
// ("deployments" -> "deployment"); "ingresses" and friends are left readable.
func singularKind(kind string) string {
	switch kind {
	case "ingresses":
		return "ingress"
	case "storageclasses":
		return "storageclass"
	default:
		return singular(kind)
	}
}

// withOverride adds the override marker to an audit detail.
func withOverride(detail map[string]any, override bool) map[string]any {
	if !override {
		return detail
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["fluxOverride"] = true
	return detail
}

// --- Flux view and its admin actions ---

// Flux: GET /api/clusters/{id}/flux.
func (h *ResourceHandler) Flux(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	out, err := h.K8s.ListFlux(id)
	if h.handleClusterErr(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// FluxReconcile: POST /api/clusters/{id}/flux/{resource}/{namespace}/{name}/reconcile.
func (h *ResourceHandler) FluxReconcile(w http.ResponseWriter, r *http.Request) {
	h.fluxAction(w, r, "flux.reconcile", func(resource, ns, name string, a actor, id int64) error {
		return h.K8s.PatchFlux(r.Context(), id, resource, ns, name, k8s.FluxReconcilePatch(time.Now()), a.username, a.group)
	})
}

// FluxSuspend: POST /api/clusters/{id}/flux/{resource}/{namespace}/{name}/suspend {suspend: bool}.
func (h *ResourceHandler) FluxSuspend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Suspend *bool `json:"suspend"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSmallBodyBytes)).Decode(&body); err != nil || body.Suspend == nil {
		http.Error(w, "invalid request body: {\"suspend\": true|false} is required", http.StatusBadRequest)
		return
	}
	action := "flux.resume"
	if *body.Suspend {
		action = "flux.suspend"
	}
	h.fluxAction(w, r, action, func(resource, ns, name string, a actor, id int64) error {
		return h.K8s.PatchFlux(r.Context(), id, resource, ns, name, k8s.FluxSuspendPatch(*body.Suspend, time.Now()), a.username, a.group)
	})
}

func (h *ResourceHandler) fluxAction(w http.ResponseWriter, r *http.Request, action string, run func(resource, ns, name string, a actor, id int64) error) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	resource, ns, name := r.PathValue("resource"), r.PathValue("namespace"), r.PathValue("name")
	if !k8s.IsFluxResource(resource) {
		http.Error(w, "not a Flux resource", http.StatusNotFound)
		return
	}
	a, ok := h.resolveActor(w, r, id)
	if !ok {
		return
	}
	err = run(resource, ns, name, a, id)
	h.auditAction(r, a, action, id, ns, name, err, map[string]any{"kind": resource})
	if h.writeErr(w, err) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// auditFn adapts an audit call with a fixed target to fluxGuard's logger.
func auditFn(r *http.Request, h *HelmHandler, a helmActor, namespace, name string) func(string, error, map[string]any) {
	return func(action string, err error, detail map[string]any) {
		h.audit(r, a, action, namespace, name, err, detail)
	}
}
