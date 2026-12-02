package k8s

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

// flux-install.yaml is the OFFICIAL install.yaml of the pinned Flux release,
// untouched: what `kubectl apply -f` of the release asset installs. It is
// embedded so an installation without internet access can install Flux from
// the panel; the pinned checksum catches a hand edit instead of a new release
// (TestFluxManifestPinned). Bayplan installs a subset of it (FluxComponents).
//
//go:embed flux-install.yaml
var fluxInstallYAML string

const (
	FluxVersion        = "v2.7.5"
	fluxInstallSHA256  = "c346a4714b8e3a3bd73bad36d48f3d690df8c7707646633a70851332253d4dbf"
	FluxNamespace      = "flux-system"
	componentLabel     = "app.kubernetes.io/component"
	partOfLabel        = "app.kubernetes.io/part-of"
	fluxCRDGroupSuffix = ".toolkit.fluxcd.io"
	// FluxVersionAnnotation marks, on the flux-system Namespace, the release
	// Bayplan installed: it tells an install Bayplan can upgrade or remove from
	// one made by other means.
	FluxVersionAnnotation = "bayplan.io/flux-version"
	// fluxBootstrapLabel is set by the kustomize-controller on what a Flux
	// Kustomization applies. On the flux-system Namespace it means Flux manages
	// itself from a git repository (bootstrap): changing it from the panel
	// would be reverted, or would fight with that repository.
	fluxBootstrapLabel = "kustomize.toolkit.fluxcd.io/name"
)

// FluxComponents are the controllers Bayplan installs: what the Flux view and
// the GitOps forms use. Image automation (image-reflector and
// image-automation controllers) is left out, like `flux install` does by
// default.
var FluxComponents = []string{"source-controller", "kustomize-controller", "helm-controller", "notification-controller"}

// fluxAllControllers are every controller a Flux release may run, the
// optional ones included: an uninstall removes all of them.
var fluxAllControllers = []string{"source-controller", "kustomize-controller", "helm-controller", "notification-controller", "image-reflector-controller", "image-automation-controller", "source-watcher"}

// FluxInstallManifestSHA256 returns the checksum of the embedded manifest.
func FluxInstallManifestSHA256() string {
	sum := sha256.Sum256([]byte(fluxInstallYAML))
	return hex.EncodeToString(sum[:])
}

// FluxInstallManifest returns the objects Bayplan installs: the official
// manifest without the components outside FluxComponents (and without their
// service accounts in the shared bindings), with the release annotated on the
// Namespace. Pure.
func FluxInstallManifest() ([]*unstructured.Unstructured, error) {
	objs, err := ParseManifests(fluxInstallYAML)
	if err != nil {
		return nil, fmt.Errorf("invalid embedded Flux manifest: %w", err)
	}
	keep := map[string]bool{}
	for _, c := range FluxComponents {
		keep[c] = true
	}
	out := make([]*unstructured.Unstructured, 0, len(objs))
	for _, o := range objs {
		if c := o.GetLabels()[componentLabel]; c != "" && !keep[c] {
			continue
		}
		switch o.GetKind() {
		case "Namespace":
			ann := o.GetAnnotations()
			if ann == nil {
				ann = map[string]string{}
			}
			ann[FluxVersionAnnotation] = FluxVersion
			o.SetAnnotations(ann)
		case "ClusterRoleBinding", "RoleBinding":
			subjects, _, _ := unstructured.NestedSlice(o.Object, "subjects")
			kept := subjects[:0]
			for _, s := range subjects {
				m, _ := s.(map[string]any)
				if m["kind"] == "ServiceAccount" && !keep[fmt.Sprint(m["name"])] {
					continue
				}
				kept = append(kept, s)
			}
			if err := unstructured.SetNestedSlice(o.Object, kept, "subjects"); err != nil {
				return nil, err
			}
		}
		out = append(out, o)
	}
	return out, nil
}

// FluxInstallManifestYAML returns FluxInstallManifest as text, to apply it
// with kubectl when the panel has no permission to.
func FluxInstallManifestYAML() (string, error) {
	objs, err := FluxInstallManifest()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, o := range objs {
		raw, err := yaml.Marshal(o.Object)
		if err != nil {
			return "", err
		}
		if i > 0 {
			b.WriteString("---\n")
		}
		b.Write(raw)
	}
	return b.String(), nil
}

// FluxController is one Flux controller running in the cluster.
type FluxController struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	Ready   int32  `json:"ready"`
	Desired int32  `json:"desired"`
}

// FluxInstall is the state of Flux in a cluster as the install screen needs it.
type FluxInstall struct {
	// Installed: the cluster serves Flux kinds or runs Flux controllers.
	Installed bool `json:"installed"`
	// Version is the release Bayplan installed (from the Namespace
	// annotation); empty when Flux was installed by other means.
	Version string `json:"version,omitempty"`
	// Bootstrapped: Flux manages itself from a git repository; Bayplan
	// neither upgrades nor removes it.
	Bootstrapped bool             `json:"bootstrapped"`
	Controllers  []FluxController `json:"controllers"`
	// Bundled is the release this Bayplan installs, and its components.
	Bundled    string   `json:"bundled"`
	Components []string `json:"components"`
	// UpgradeAvailable: Bayplan installed an older release.
	UpgradeAvailable bool `json:"upgradeAvailable"`
	// Newer: a newer Bayplan installed a newer release than this one ships;
	// this one must not touch it (its CRDs would go backwards).
	Newer bool `json:"newer"`
}

// FluxInstallState reads the Flux install from the cache: the flux-system
// Namespace and the controllers' Deployments.
func (m *Manager) FluxInstallState(id int64) (FluxInstall, error) {
	out := FluxInstall{Bundled: FluxVersion, Components: FluxComponents, Controllers: []FluxController{}}
	conn, err := m.getSyncedConn(id)
	if err != nil {
		return out, err
	}
	out.Installed = conn.flux.Load() != nil
	if ns, err := conn.namespaceLister.Get(FluxNamespace); err == nil {
		out.Version = ns.Annotations[FluxVersionAnnotation]
		out.Bootstrapped = ns.Labels[fluxBootstrapLabel] != ""
	}
	deps, err := conn.deploymentLister.Deployments(FluxNamespace).List(labels.Everything())
	if err != nil {
		return out, err
	}
	out.Controllers = fluxControllers(deps)
	if len(out.Controllers) > 0 {
		out.Installed = true
	}
	// Only for a running Flux: a leftover flux-system Namespace (an uninstall
	// whose last step failed) keeps its annotation and must not block a fresh
	// install.
	out.UpgradeAvailable = out.Installed && out.Version != "" && !out.Bootstrapped && FluxVersionOlder(out.Version, FluxVersion)
	out.Newer = out.Installed && out.Version != "" && FluxVersionOlder(FluxVersion, out.Version)
	return out, nil
}

// fluxControllers picks the Flux controllers out of a namespace's
// Deployments, by name order. Pure.
func fluxControllers(deps []*appsv1.Deployment) []FluxController {
	known := map[string]bool{}
	for _, c := range fluxAllControllers {
		known[c] = true
	}
	out := []FluxController{}
	for _, d := range deps {
		if !known[d.Name] && d.Labels[partOfLabel] != "flux" {
			continue
		}
		c := FluxController{Name: d.Name, Ready: d.Status.ReadyReplicas, Desired: 1}
		if d.Spec.Replicas != nil {
			c.Desired = *d.Spec.Replicas
		}
		if cs := d.Spec.Template.Spec.Containers; len(cs) > 0 {
			c.Image = cs[0].Image
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// CheckFluxInstallAccess asks the cluster (SelfSubjectAccessReview, as the
// acting identity) whether it may install Flux: create CRDs and bind
// cluster-admin to the controllers, which takes holding cluster-admin or the
// bind verb on it. Asked before applying, so a scoped cluster refuses up front
// instead of after the Namespace and NetworkPolicies are already in.
func (m *Manager) CheckFluxInstallAccess(ctx context.Context, id int64, actingUser, actingGroup string) error {
	conn, err := m.getConn(id)
	if err != nil {
		return err
	}
	client, err := conn.actionClientset(actingUser, actingGroup)
	if err != nil {
		return err
	}
	can := func(attr authorizationv1.ResourceAttributes) (bool, error) {
		r, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &attr},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, fmt.Errorf("k8s: failed to check the permissions of %s: %w", actingUser, err)
		}
		return r.Status.Allowed, nil
	}
	checks := []struct {
		attr authorizationv1.ResourceAttributes
		alt  *authorizationv1.ResourceAttributes
		what string
	}{
		{attr: authorizationv1.ResourceAttributes{Verb: "create", Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"}, what: "create CustomResourceDefinitions"},
		{attr: authorizationv1.ResourceAttributes{Verb: "create", Group: "rbac.authorization.k8s.io", Resource: "clusterrolebindings"}, what: "create ClusterRoleBindings"},
		{
			attr: authorizationv1.ResourceAttributes{Verb: "*", Group: "*", Resource: "*"},
			alt:  &authorizationv1.ResourceAttributes{Verb: "bind", Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "cluster-admin"},
			what: "bind cluster-admin to the Flux controllers",
		},
	}
	var missing []string
	for _, c := range checks {
		ok, err := can(c.attr)
		if err != nil {
			return err
		}
		if !ok && c.alt != nil {
			if ok, err = can(*c.alt); err != nil {
				return err
			}
		}
		if !ok {
			missing = append(missing, c.what)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s (%s) cannot %s in this cluster", ErrFluxNoAccess, actingUser, actingGroup, strings.Join(missing, ", "))
	}
	return nil
}

// ErrFluxNoAccess: the cluster's RBAC does not let the acting identity install
// Flux (a scoped cluster); the manifest can be applied with kubectl instead.
var ErrFluxNoAccess = errors.New("k8s: not allowed to install Flux")

// FluxVersionOlder says whether release a is older than b ("v2.7.5"). An
// unparsable version is never older, so nothing is applied over it. Pure.
func FluxVersionOlder(a, b string) bool {
	va, err := semver.NewVersion(a)
	if err != nil {
		return false
	}
	vb, err := semver.NewVersion(b)
	if err != nil {
		return false
	}
	return va.LessThan(vb)
}

// ErrFluxNotOurs: Flux was installed by other means; Bayplan only shows it.
var ErrFluxNotOurs = errors.New("k8s: Flux was installed by other means; remove it the same way")

// ErrFluxNotInstalled: there is no Flux to uninstall.
var ErrFluxNotInstalled = errors.New("k8s: Flux is not installed")

// ErrFluxNewer: Flux was installed by a newer Bayplan than this one.
var ErrFluxNewer = errors.New("k8s: Flux was installed by a newer Bayplan; upgrade Bayplan to change it")

// ErrFluxBootstrapped: Flux manages itself from git; the panel leaves it be.
var ErrFluxBootstrapped = errors.New("k8s: Flux manages itself from a git repository (bootstrap); change it there")

// FluxUninstallResult says what an uninstall removed.
type FluxUninstallResult struct {
	Controllers     int `json:"controllers"`
	CustomResources int `json:"customResources"`
	CRDs            int `json:"crds"`
}

// fluxControllersGoneTimeout bounds the wait for the controllers' pods to
// stop before their finalizers are removed.
const fluxControllersGoneTimeout = 90 * time.Second

// UninstallFlux removes Flux the way `flux uninstall` does, so that nothing
// Flux deployed is deleted with it:
//  1. it deletes the controllers (and the rest of the release but the CRDs and
//     the Namespace) and waits for their pods to stop, so none is left to
//     act on what follows;
//  2. it removes the finalizers of every Flux object: deleting a Kustomization
//     or HelmRelease with its finalizer would make its controller delete
//     what it applied, and with no controller it would never go away;
//  3. it deletes the Flux CRDs, which takes the objects with them;
//  4. it deletes the flux-system Namespace.
//
// Everything goes as the acting user (a cluster admin; the cluster's RBAC
// decides). A bootstrapped Flux is refused: its repository would put it back.
func (m *Manager) UninstallFlux(ctx context.Context, id int64, actingUser, actingGroup string) (FluxUninstallResult, error) {
	var res FluxUninstallResult
	st, err := m.FluxInstallState(id)
	if err != nil {
		return res, err
	}
	if st.Bootstrapped {
		return res, ErrFluxBootstrapped
	}
	// Nothing to remove: no controllers and no namespace left by a Bayplan
	// install (one that is left, annotated, still gets cleaned up).
	if !st.Installed && st.Version == "" {
		return res, ErrFluxNotInstalled
	}
	// Only the Flux Bayplan installed: removing one a platform team installed
	// (its chart, `flux install`) would delete every Flux CRD, and with them
	// all of that team's Kustomizations and HelmReleases.
	if st.Installed && st.Version == "" {
		return res, ErrFluxNotOurs
	}
	// A Flux installed by a newer Bayplan may have controllers and objects
	// this release does not know: removing it with this manifest would leave
	// them running while every Flux CRD goes.
	if st.Newer {
		return res, ErrFluxNewer
	}
	conn, err := m.getConn(id)
	if err != nil {
		return res, err
	}
	mapper, dyn, err := conn.restMapperFor(actingUser, actingGroup)
	if err != nil {
		return res, err
	}
	del := func(gvk schema.GroupVersionKind, ns, name string) (bool, error) {
		mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			if meta.IsNoMatchError(err) {
				return false, nil
			}
			return false, err
		}
		r := dyn.Resource(mapping.Resource)
		policy := metav1.DeletePropagationBackground
		opts := metav1.DeleteOptions{PropagationPolicy: &policy}
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			err = r.Namespace(ns).Delete(ctx, name, opts)
		} else {
			err = r.Delete(ctx, name, opts)
		}
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("%s %s: %w", gvk.Kind, name, err)
		}
		return true, nil
	}

	// 1. The release minus CRDs and Namespace (from the full manifest, so the
	// optional controllers go too), then every controller by name.
	all, err := ParseManifests(fluxInstallYAML)
	if err != nil {
		return res, err
	}
	for _, o := range all {
		if o.GetKind() == "CustomResourceDefinition" || o.GetKind() == "Namespace" {
			continue
		}
		ok, err := del(o.GroupVersionKind(), o.GetNamespace(), o.GetName())
		if err != nil {
			return res, err
		}
		if ok && o.GetKind() == "Deployment" {
			res.Controllers++
		}
	}
	for _, c := range fluxAllControllers {
		if ok, err := del(appsv1.SchemeGroupVersion.WithKind("Deployment"), FluxNamespace, c); err != nil {
			return res, err
		} else if ok {
			res.Controllers++
		}
	}
	if err := m.waitFluxPodsGone(ctx, conn); err != nil {
		return res, err
	}

	// 2 and 3. Every Flux CRD (whatever release installed it): strip the
	// finalizers of its objects, then delete it.
	crdGVR := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	crds, err := dyn.Resource(crdGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return res, fmt.Errorf("failed to list CRDs: %w", err)
	}
	unfinalize := []byte(`{"metadata":{"finalizers":null}}`)
	for _, crd := range crds.Items {
		group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
		if !strings.HasSuffix(group, fluxCRDGroupSuffix) {
			continue
		}
		plural, _, _ := unstructured.NestedString(crd.Object, "spec", "names", "plural")
		gvr := schema.GroupVersionResource{Group: group, Version: crdStorageVersion(&crd), Resource: plural}
		items, err := dyn.Resource(gvr).List(ctx, metav1.ListOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return res, fmt.Errorf("failed to list %s: %w", plural, err)
		}
		if items != nil {
			for _, it := range items.Items {
				res.CustomResources++
				if len(it.GetFinalizers()) == 0 {
					continue
				}
				_, err := dyn.Resource(gvr).Namespace(it.GetNamespace()).Patch(ctx, it.GetName(), types.MergePatchType, unfinalize, metav1.PatchOptions{})
				if err != nil && !apierrors.IsNotFound(err) {
					return res, fmt.Errorf("failed to remove the finalizers of %s %s/%s: %w", it.GetKind(), it.GetNamespace(), it.GetName(), err)
				}
			}
		}
		if err := dyn.Resource(crdGVR).Delete(ctx, crd.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return res, fmt.Errorf("failed to delete CRD %s: %w", crd.GetName(), err)
		}
		res.CRDs++
	}

	// 4. The Namespace.
	if _, err := del(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, "", FluxNamespace); err != nil {
		return res, err
	}
	m.KickFlux(id)
	return res, nil
}

// crdStorageVersion is the version a CRD stores its objects in (served too).
func crdStorageVersion(crd *unstructured.Unstructured) string {
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	first := ""
	for _, v := range versions {
		m, _ := v.(map[string]any)
		name, _ := m["name"].(string)
		if first == "" {
			first = name
		}
		if storage, _ := m["storage"].(bool); storage {
			return name
		}
	}
	return first
}

// waitFluxPodsGone waits until no Flux controller pod is left in flux-system
// (read with the technical client).
func (m *Manager) waitFluxPodsGone(ctx context.Context, conn *clusterConn) error {
	known := map[string]bool{}
	for _, c := range fluxAllControllers {
		known[c] = true
	}
	deadline := time.Now().Add(fluxControllersGoneTimeout)
	for {
		pods, err := conn.clientset.CoreV1().Pods(FluxNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("failed to list the Flux pods: %w", err)
		}
		left := 0
		for _, p := range pods.Items {
			if known[p.Labels["app"]] {
				left++
			}
		}
		if left == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("k8s: %d Flux controller pods are still running after %s; try again", left, fluxControllersGoneTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
