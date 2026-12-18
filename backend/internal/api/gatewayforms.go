package api

import (
	"encoding/json"
	"errors"
	"net/http"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/bayplan/bayplan/internal/k8s"
)

// HTTPRouteForm reads an HTTPRoute into the form, with its origin (the UI
// warns when Flux or a GitOps source applies it).
// GET /api/clusters/{id}/httproutes/{namespace}/{name}/form.
func (h *ResourceHandler) HTTPRouteForm(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	obj, origin, err := h.K8s.HTTPRouteObject(id, r.PathValue("namespace"), r.PathValue("name"))
	if h.handleOptionalErr(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"spec": k8s.HTTPRouteSpecFromObject(obj), "origin": origin})
}

// maxRouteFormBytes bounds the form's body: 16 rules of 64 matches with their
// headers fit well under it.
const maxRouteFormBytes = 1 << 18

type httpRouteFormBody struct {
	Spec k8s.HTTPRouteSpec `json:"spec"`
	// Create refuses a name that already exists; otherwise the route must
	// exist and is rebuilt on top of its current state.
	Create bool `json:"create"`
	DryRun bool `json:"dryRun"`
}

// ApplyHTTPRouteForm writes a route from the form as the acting user: the
// same path as "apply YAML" (Flux guard, server-side apply impersonated, dry
// run, audit), with the object built by the server so nothing the form does
// not show is lost. Editors may write routes (RBAC: bayplan-impersonated-editor).
// POST /api/clusters/{id}/httproutes/form {spec, create, dryRun}.
func (h *ResourceHandler) ApplyHTTPRouteForm(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	var body httpRouteFormBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRouteFormBytes)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	s := body.Spec
	if err := k8s.ValidateHTTPRouteSpec(s); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a, ok := h.resolveActor(w, r, id)
	if !ok {
		return
	}
	action := "httproute.update"
	if body.Create {
		action = "httproute.create"
	}
	obj, err := h.K8s.BuildHTTPRouteFor(id, s, body.Create)
	if err == nil && body.Create {
		err = h.K8s.CheckHTTPRouteFree(r.Context(), id, s.Namespace, s.Name, a.username, a.group)
	}
	if err != nil {
		switch {
		case errors.Is(err, k8s.ErrHTTPRouteExists):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, k8s.ErrHTTPRouteChanged):
			http.Error(w, "the route changed since the form was opened: reload it and apply again", http.StatusConflict)
		case errors.Is(err, k8s.ErrInvalidHTTPRoute):
			http.Error(w, err.Error(), http.StatusBadRequest)
		default:
			h.handleOptionalErr(w, err)
		}
		return
	}
	objs := []*unstructured.Unstructured{obj}
	log := func(act string, err error, detail map[string]any) {
		detail["dryRun"] = body.DryRun
		h.auditAction(r, a, act, id, s.Namespace, s.Name, err, detail)
	}
	managed, err := h.K8s.FluxManagedForApply(r.Context(), id, objs, s.Namespace, a.username, a.group)
	if err != nil {
		log(action, err, map[string]any{})
		h.writeErr(w, err)
		return
	}
	override, ok := fluxGuard(w, r, log, action, managed)
	if !ok {
		return
	}
	results, err := h.K8s.Apply(r.Context(), id, objs, s.Namespace, a.username, a.group, body.DryRun)
	// Like apply: a successful dry run is a preview, not worth an audit entry.
	if !body.DryRun || err != nil {
		log(action, err, withOverride(map[string]any{"rules": len(s.Rules), "parents": len(s.Parents)}, override))
	}
	if err != nil {
		if apierrors.IsConflict(err) {
			http.Error(w, "the route changed since the form was opened: reload it and apply again", http.StatusConflict)
			return
		}
		h.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": results, "dryRun": body.DryRun})
}
