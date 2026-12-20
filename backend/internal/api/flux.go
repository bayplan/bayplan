package api

import (
	"context"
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
	case "gatewayclasses":
		return "gatewayclass"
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

// --- Installing Flux ---

// FluxInstallState: GET /api/clusters/{id}/flux/install. What is installed
// (controllers, the release Bayplan installed, whether it is bootstrapped)
// and the release this Bayplan installs.
func (h *ResourceHandler) FluxInstallState(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	out, err := h.K8s.FluxInstallState(id)
	if h.handleClusterErr(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// FluxInstallManifest serves what InstallFlux applies, to apply it with
// kubectl when the panel may not. GET /api/clusters/{id}/flux/install/manifest.
func (h *ResourceHandler) FluxInstallManifest(w http.ResponseWriter, r *http.Request) {
	y, err := k8s.FluxInstallManifestYAML()
	if err != nil {
		h.Logger.Error("flux: manifest", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="flux-`+k8s.FluxVersion+`.yaml"`)
	_, _ = w.Write([]byte(y))
}

// InstallFlux installs or upgrades Flux (the pinned release, FluxComponents)
// with the acting cluster admin's identity: the cluster's RBAC decides, and a
// 403 from it comes back as 502 so the UI offers the manifest instead. There
// is no dry run: the namespaced objects cannot be rehearsed before their
// Namespace exists, and applying the release again is harmless. A Flux
// installed by other means is not touched (409), nor a bootstrapped one.
// POST /api/clusters/{id}/flux/install.
func (h *ResourceHandler) InstallFlux(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	st, err := h.K8s.FluxInstallState(id)
	if h.handleClusterErr(w, err) {
		return
	}
	switch {
	case st.Bootstrapped:
		http.Error(w, k8s.ErrFluxBootstrapped.Error(), http.StatusConflict)
		return
	case st.Installed && st.Version == "":
		http.Error(w, "Flux was installed by other means; upgrade it the same way", http.StatusConflict)
		return
	case st.Newer:
		http.Error(w, "Flux "+st.Version+" is newer than the "+k8s.FluxVersion+" this Bayplan installs; leave it or upgrade Bayplan", http.StatusConflict)
		return
	case st.Installed && !st.UpgradeAvailable:
		http.Error(w, "Flux "+st.Version+" is already installed", http.StatusConflict)
		return
	}
	objs, err := k8s.FluxInstallManifest()
	if err != nil {
		h.Logger.Error("flux: manifest", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	a, ok := h.resolveActor(w, r, id)
	if !ok {
		return
	}
	if err := h.K8s.CheckFluxInstallAccess(r.Context(), id, a.username, a.group); err != nil {
		h.writeErr(w, err)
		return
	}
	action, from := "flux.install", ""
	if st.Installed {
		action, from = "flux.upgrade", st.Version
	}
	// Detached from the request: a closed tab must not leave half a release.
	results, err := h.K8s.Apply(context.WithoutCancel(r.Context()), id, objs, k8s.FluxNamespace, a.username, a.group, false)
	h.auditAction(r, a, action, id, k8s.FluxNamespace, "flux", err, map[string]any{"version": k8s.FluxVersion, "from": from, "components": k8s.FluxComponents})
	if h.writeErr(w, err) {
		return
	}
	h.K8s.KickFlux(id)
	writeJSON(w, http.StatusOK, map[string]any{"applied": results, "version": k8s.FluxVersion})
}

// UninstallFlux removes Flux like `flux uninstall`: what Flux deployed stays
// (finalizers are removed before the CRDs go). DELETE /api/clusters/{id}/flux/install.
func (h *ResourceHandler) UninstallFlux(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	a, ok := h.resolveActor(w, r, id)
	if !ok {
		return
	}
	res, err := h.K8s.UninstallFlux(context.WithoutCancel(r.Context()), id, a.username, a.group)
	h.auditAction(r, a, "flux.uninstall", id, k8s.FluxNamespace, "flux", err, map[string]any{"controllers": res.Controllers, "customResources": res.CustomResources, "crds": res.CRDs})
	if errors.Is(err, k8s.ErrFluxBootstrapped) || errors.Is(err, k8s.ErrFluxNotOurs) || errors.Is(err, k8s.ErrFluxNewer) || errors.Is(err, k8s.ErrFluxNotInstalled) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if h.writeErr(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Flux object forms ---

// fluxFormErr maps the form errors; the rest goes through writeErr.
func (h *ResourceHandler) fluxFormErr(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, k8s.ErrInvalidFluxSpec):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, k8s.ErrFluxObjectExists):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, k8s.ErrFluxNotClusterAdmin):
		http.Error(w, err.Error(), http.StatusForbidden)
	default:
		return h.writeErr(w, err)
	}
	return true
}

// FluxObjectSpec reads a Flux object into the form, with its origin (the UI
// warns when another Flux object applies it).
// GET /api/clusters/{id}/flux/{resource}/{namespace}/{name}/spec.
func (h *ResourceHandler) FluxObjectSpec(w http.ResponseWriter, r *http.Request) {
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
	obj, origin, err := h.K8s.FluxObject(id, resource, ns, name)
	if h.writeErr(w, err) {
		return
	}
	a, ok := h.resolveActor(w, r, id)
	if !ok {
		return
	}
	spec := k8s.FluxSpecFromObject(obj)
	// A HelmRelease's values are where the chart's passwords come from: the
	// same rule as a Helm release's values (api/helm.go GetRelease). Only a
	// cluster admin (not capped by a read-only token) sees them, never for the
	// panel's own namespace, and reading them is audited as secret.read.
	if spec.Values != "" {
		switch {
		case ns == h.K8s.ProtectedNamespace(id):
			spec.Values = "# values of the panel itself: not shown"
		case a.group != k8s.GroupAdmins:
			spec.Values = "# values are only shown to cluster admins"
		default:
			h.auditAction(r, a, "secret.read", id, ns, "helmrelease/"+name, nil, map[string]any{"via": "flux.spec"})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"spec": spec, "origin": origin})
}

type fluxObjectBody struct {
	Spec        k8s.FluxObjectSpec   `json:"spec"`
	Credentials *k8s.FluxCredentials `json:"credentials,omitempty"`
}

// CreateFluxObject: POST /api/clusters/{id}/flux/objects {spec, credentials?}.
func (h *ResourceHandler) CreateFluxObject(w http.ResponseWriter, r *http.Request) {
	h.writeFluxObject(w, r, true)
}

// UpdateFluxObject: PUT /api/clusters/{id}/flux/{resource}/{namespace}/{name}
// {spec, credentials?}. The path names the object; the spec must match it.
func (h *ResourceHandler) UpdateFluxObject(w http.ResponseWriter, r *http.Request) {
	h.writeFluxObject(w, r, false)
}

// writeFluxObject applies a form as the acting cluster admin. Managing Flux
// objects requires the identity to be cluster-admin in the cluster: a
// Kustomization or HelmRelease applies anything as Flux's controllers. An
// object another Flux object applies is guarded like any Flux-managed object.
func (h *ResourceHandler) writeFluxObject(w http.ResponseWriter, r *http.Request, create bool) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	var body fluxObjectBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	s := body.Spec
	resource, ok := k8s.FluxResourceOf(s.Kind)
	if !ok {
		http.Error(w, "unknown Flux kind", http.StatusBadRequest)
		return
	}
	if !create && (r.PathValue("resource") != resource || r.PathValue("namespace") != s.Namespace || r.PathValue("name") != s.Name) {
		http.Error(w, "the spec does not match the object in the path", http.StatusBadRequest)
		return
	}
	if err := k8s.ValidateFluxSpec(s); h.fluxFormErr(w, err) {
		return
	}
	a, ok := h.resolveActor(w, r, id)
	if !ok {
		return
	}
	action := "flux.create"
	override := false
	if !create {
		action = "flux.update"
		_, origin, err := h.K8s.FluxObject(id, resource, s.Namespace, s.Name)
		if h.writeErr(w, err) {
			return
		}
		log := func(act string, err error, detail map[string]any) {
			h.auditAction(r, a, act, id, s.Namespace, s.Name, err, detail)
		}
		if override, ok = fluxGuard(w, r, log, action, managedOne(s.Kind+"/"+s.Name, s.Namespace, origin)); !ok {
			return
		}
	}
	if err := h.K8s.CheckClusterAdmin(r.Context(), id, a.username, a.group); err != nil {
		h.auditAction(r, a, action, id, s.Namespace, s.Name, err, map[string]any{"kind": s.Kind})
		h.fluxFormErr(w, err)
		return
	}
	results, err := h.K8s.ApplyFluxObject(r.Context(), id, s, body.Credentials, create, a.username, a.group)
	detail := withOverride(map[string]any{"kind": s.Kind, "credentials": body.Credentials != nil}, override)
	h.auditAction(r, a, action, id, s.Namespace, s.Name, err, detail)
	if h.fluxFormErr(w, err) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": results})
}

// DeleteFluxObject: DELETE /api/clusters/{id}/flux/{resource}/{namespace}/{name}
// ?keep=true suspends a Kustomization/HelmRelease first so Flux neither prunes
// what it applied nor uninstalls its release; ?deleteSecret=true also deletes
// the credentials Secret Bayplan created for a source.
func (h *ResourceHandler) DeleteFluxObject(w http.ResponseWriter, r *http.Request) {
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
	keep, deleteSecret := r.URL.Query().Get("keep") == "true", r.URL.Query().Get("deleteSecret") == "true"
	a, ok := h.resolveActor(w, r, id)
	if !ok {
		return
	}
	obj, origin, err := h.K8s.FluxObject(id, resource, ns, name)
	if h.writeErr(w, err) {
		return
	}
	log := func(act string, err error, detail map[string]any) {
		h.auditAction(r, a, act, id, ns, name, err, detail)
	}
	override, ok := fluxGuard(w, r, log, "flux.delete", managedOne(obj.GetKind()+"/"+name, ns, origin))
	if !ok {
		return
	}
	detail := withOverride(map[string]any{"kind": resource, "keep": keep, "deleteSecret": deleteSecret}, override)
	if err := h.K8s.CheckClusterAdmin(r.Context(), id, a.username, a.group); err != nil {
		h.auditAction(r, a, "flux.delete", id, ns, name, err, detail)
		h.fluxFormErr(w, err)
		return
	}
	err = h.K8s.DeleteFluxObject(r.Context(), id, resource, ns, name, keep, deleteSecret, a.username, a.group)
	h.auditAction(r, a, "flux.delete", id, ns, name, err, detail)
	if h.fluxFormErr(w, err) {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
