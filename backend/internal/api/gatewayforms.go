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
	ns, name := r.PathValue("namespace"), r.PathValue("name")
	cached, origin, cacheErr := h.K8s.HTTPRouteObject(id, ns, name)
	// The spec (and the generation the apply will be checked against) is
	// read live, like the apply reads it: the cache may still hold the
	// version before a save made a moment ago, or not have a route just
	// created. An identity that may not read it live (readonly) gets the
	// cached one: it cannot apply the form anyway.
	a, ok := h.resolveActor(w, r, id)
	if !ok {
		return
	}
	obj, err := h.K8s.LiveHTTPRoute(r.Context(), id, ns, name, a.username, a.group)
	switch {
	case err == nil:
	case cacheErr == nil && !errors.Is(err, k8s.ErrResourceNotFound):
		// Any failure to read it live (no permission, a timeout, a dropped
		// agent tunnel) falls back to the cached route: the apply re-reads it
		// live and checks the generation anyway.
		obj = cached
	default:
		if cacheErr != nil && !errors.Is(err, k8s.ErrResourceNotFound) && h.handleOptionalErr(w, cacheErr) {
			return
		}
		h.writeErr(w, err)
		return
	}
	// The origin of the object served (the Flux labels are on it), not of the
	// cached copy, which may be missing or older.
	if obj != cached {
		origin = h.K8s.HTTPRouteOrigin(id, obj)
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
	// A new route needs a Gateway to be of any use; an existing one may be
	// detached on purpose (staged for later), and editing it keeps it so.
	if body.Create && len(s.Parents) == 0 {
		http.Error(w, "invalid HTTPRoute: a route needs at least one Gateway", http.StatusBadRequest)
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
	obj, err := h.K8s.BuildHTTPRouteFor(r.Context(), id, s, body.Create, a.username, a.group)
	if err != nil {
		// Refused before the write (no permission to read it, changed or
		// taken meanwhile): audited like a refused apply.
		h.auditAction(r, a, action, id, s.Namespace, s.Name, err, map[string]any{"dryRun": body.DryRun})
		switch {
		case errors.Is(err, k8s.ErrHTTPRouteExists):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, k8s.ErrHTTPRouteChanged):
			http.Error(w, "the route changed since the form was opened: reload it and apply again", http.StatusConflict)
		case errors.Is(err, k8s.ErrInvalidHTTPRoute):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case apierrors.IsForbidden(err):
			// The route is read live as the acting identity: a refusal is
			// reported as one, not as a gateway error.
			http.Error(w, err.Error(), http.StatusForbidden)
		case apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err):
			http.Error(w, err.Error(), http.StatusGatewayTimeout)
		default:
			h.writeErr(w, err)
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
	apply := h.K8s.Apply
	if body.Create {
		// A plain create: a route someone else wrote since the check above
		// fails with 409 instead of being taken over by a forced apply.
		apply = h.K8s.CreateNew
	}
	results, err := apply(r.Context(), id, objs, s.Namespace, a.username, a.group, body.DryRun)
	// A conflict on update is usually the controller writing the route's
	// status between the live read and the apply (the resourceVersion moved,
	// the spec did not): rebuilt on a fresh read, which re-checks the
	// generation the form was opened on, and tried once more.
	if err != nil && !body.Create && apierrors.IsConflict(err) {
		if obj2, berr := h.K8s.BuildHTTPRouteFor(r.Context(), id, s, false, a.username, a.group); berr == nil {
			results, err = apply(r.Context(), id, []*unstructured.Unstructured{obj2}, s.Namespace, a.username, a.group, body.DryRun)
		} else {
			err = berr
		}
	}
	// Like apply: a successful dry run is a preview, not worth an audit entry.
	if !body.DryRun || err != nil {
		log(action, err, withOverride(map[string]any{"rules": len(s.Rules), "parents": len(s.Parents)}, override))
	}
	if err != nil {
		if errors.Is(err, k8s.ErrAlreadyExists) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if apierrors.IsConflict(err) || errors.Is(err, k8s.ErrHTTPRouteChanged) {
			http.Error(w, "the route changed since the form was opened: reload it and apply again", http.StatusConflict)
			return
		}
		h.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": results, "dryRun": body.DryRun})
}
