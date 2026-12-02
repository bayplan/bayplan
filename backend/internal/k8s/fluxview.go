package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

// The Flux view: Kustomizations, sources and HelmReleases of a cluster, read
// from dynamic informers like any other secondary type. They are CRDs, so the
// typed factory cannot serve them, and they may not exist at all: discovery
// decides at connection time (and again every fluxDiscoveryInterval until it
// finds them) whether the informers are started. A cluster without Flux never
// lists or watches a resource it does not serve, so it never accumulates 404
// errors and the UI simply does not show the view.

// fluxDiscoveryInterval is how often a cluster is checked again for Flux:
// installing or removing Flux by hand must show up without reconnecting.
const fluxDiscoveryInterval = 5 * time.Minute

// Flux reconcile/suspend annotation and field, as the flux CLI writes them.
const fluxReconcileAnnotation = "reconcile.fluxcd.io/requestedAt"

type fluxKind struct {
	Resource string // plural: API path segment and informer key
	Group    string
	Kind     string
	Source   bool
}

// fluxKinds are the types the view reads. HelmRepository is listed with the
// other sources because a HelmRelease points at it; Buckets and HelmCharts are
// left out (rare, and a HelmChart is an internal artifact of helm-controller).
var fluxKinds = []fluxKind{
	{Resource: "kustomizations", Group: "kustomize.toolkit.fluxcd.io", Kind: "Kustomization"},
	{Resource: "gitrepositories", Group: "source.toolkit.fluxcd.io", Kind: "GitRepository", Source: true},
	{Resource: "ocirepositories", Group: "source.toolkit.fluxcd.io", Kind: "OCIRepository", Source: true},
	{Resource: "helmrepositories", Group: "source.toolkit.fluxcd.io", Kind: "HelmRepository", Source: true},
	{Resource: "helmreleases", Group: "helm.toolkit.fluxcd.io", Kind: "HelmRelease"},
}

func fluxKindFor(resource string) (fluxKind, bool) {
	for _, k := range fluxKinds {
		if k.Resource == resource {
			return k, true
		}
	}
	return fluxKind{}, false
}

// fluxState is set once Flux is detected; nil means "this cluster has no Flux
// (yet)". It is published through clusterConn.flux (an atomic pointer) because
// detection happens in the background after Connect returned.
type fluxState struct {
	gvrs      map[string]schema.GroupVersionResource
	informers map[string]cache.SharedIndexInformer
	// stop ends these informers alone: Flux can be uninstalled (or upgraded
	// with new kinds) while the connection stays up.
	stop chan struct{}

	errMu  sync.RWMutex
	errors map[string]string
}

func (s *fluxState) kindError(resource string) string {
	s.errMu.RLock()
	defer s.errMu.RUnlock()
	return s.errors[resource]
}

// DiscoveredGroupVersion is one group/version as discovery serves it, with its
// top-level resources (no subresources).
type DiscoveredGroupVersion struct {
	GroupVersion string
	Resources    []string
}

// pickFluxGVRs chooses, for every Flux kind, the first group/version of the
// list that serves it. The caller passes each group's preferred version first,
// so on Flux 2.7 an OCIRepository is read as v1 and on an older Flux, where it
// only exists in v1beta2, it is still found. Pure (fluxview_test.go).
func pickFluxGVRs(gvs []DiscoveredGroupVersion) map[string]schema.GroupVersionResource {
	out := map[string]schema.GroupVersionResource{}
	for _, k := range fluxKinds {
		for _, gv := range gvs {
			parsed, err := schema.ParseGroupVersion(gv.GroupVersion)
			if err != nil || parsed.Group != k.Group {
				continue
			}
			found := false
			for _, r := range gv.Resources {
				if r == k.Resource {
					found = true
					break
				}
			}
			if found {
				out[k.Resource] = parsed.WithResource(k.Resource)
				break
			}
		}
	}
	return out
}

// discoverFlux asks the cluster which Flux types it serves, with the technical
// SA (discovery is allowed to every authenticated identity).
func discoverFlux(conn *clusterConn) (map[string]schema.GroupVersionResource, error) {
	cfg := conn.restConfig
	disc, err := discovery.NewDiscoveryClientForConfig(boundedConfig(&cfg))
	if err != nil {
		return nil, err
	}
	groups, err := disc.ServerGroups()
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, k := range fluxKinds {
		wanted[k.Group] = true
	}
	var gvs []DiscoveredGroupVersion
	for _, g := range groups.Groups {
		if !wanted[g.Name] {
			continue
		}
		versions := []string{g.PreferredVersion.GroupVersion}
		for _, v := range g.Versions {
			if v.GroupVersion != g.PreferredVersion.GroupVersion {
				versions = append(versions, v.GroupVersion)
			}
		}
		for _, gv := range versions {
			list, err := disc.ServerResourcesForGroupVersion(gv)
			if err != nil {
				continue // a broken aggregated version must not hide the others
			}
			d := DiscoveredGroupVersion{GroupVersion: gv}
			for _, r := range list.APIResources {
				if !strings.Contains(r.Name, "/") {
					d.Resources = append(d.Resources, r.Name)
				}
			}
			gvs = append(gvs, d)
		}
	}
	return pickFluxGVRs(gvs), nil
}

// fluxLoop keeps the Flux informers in step with what the cluster serves:
// it starts them when discovery finds Flux, restarts them when the set of
// kinds changes (an upgrade) and stops them when Flux is gone (an uninstall).
// It checks every fluxDiscoveryInterval, or at once when kicked (KickFlux,
// after Bayplan installs or removes Flux). It ends with the connection.
func (m *Manager) fluxLoop(conn *clusterConn) {
	defer func() {
		if st := conn.flux.Swap(nil); st != nil {
			close(st.stop)
		}
	}()
	check := func() {
		gvrs, err := discoverFlux(conn)
		if err != nil {
			m.logger.Debug("k8s: flux discovery failed", "cluster", conn.displayName, "error", err)
			return
		}
		defer conn.fluxChecked.Store(true)
		cur := conn.flux.Load()
		if cur != nil && sameGVRs(cur.gvrs, gvrs) {
			return
		}
		if cur != nil {
			conn.flux.Store(nil)
			close(cur.stop)
		}
		if len(gvrs) == 0 {
			if cur != nil {
				m.logger.Info("k8s: flux removed", "cluster", conn.displayName)
			}
			return
		}
		m.startFluxInformers(conn, gvrs)
		m.logger.Info("k8s: flux detected", "cluster", conn.displayName, "kinds", len(gvrs))
	}
	check()
	ticker := time.NewTicker(fluxDiscoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-conn.stopCh:
			return
		case <-ticker.C:
			check()
		case <-conn.fluxKick:
			check()
		}
	}
}

// KickFlux asks the cluster's Flux discovery to run now instead of at the
// next interval. Non-blocking: a pending kick is enough.
func (m *Manager) KickFlux(id int64) {
	conn, err := m.getConn(id)
	if err != nil {
		return
	}
	select {
	case conn.fluxKick <- struct{}{}:
	default:
	}
}

func sameGVRs(a, b map[string]schema.GroupVersionResource) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func (m *Manager) startFluxInformers(conn *clusterConn, gvrs map[string]schema.GroupVersionResource) {
	// The base config without Timeout: these clients watch.
	cfg := conn.restConfig
	dyn, err := dynamic.NewForConfig(&cfg)
	if err != nil {
		m.logger.Error("k8s: failed to create the flux dynamic client", "cluster", conn.displayName, "error", err)
		return
	}
	factory := dynamicinformer.NewDynamicSharedInformerFactory(dyn, resyncPeriod)
	st := &fluxState{gvrs: gvrs, informers: map[string]cache.SharedIndexInformer{}, errors: map[string]string{}, stop: make(chan struct{})}
	for res, gvr := range gvrs {
		res := res
		inf := factory.ForResource(gvr).Informer()
		// managedFields are most of an object's size and nothing here reads
		// them; dropping them before they reach the cache keeps it small.
		_ = inf.SetTransform(func(obj any) (any, error) {
			if u, ok := obj.(*unstructured.Unstructured); ok {
				u.SetManagedFields(nil)
			}
			return obj, nil
		})
		_ = inf.SetWatchErrorHandler(func(_ *cache.Reflector, err error) {
			st.errMu.Lock()
			st.errors[res] = describeAPIError(err)
			st.errMu.Unlock()
		})
		st.informers[res] = inf
	}
	conn.flux.Store(st)
	factory.Start(st.stop)
}

// FluxIssuesKnown says whether the Flux problems of a cluster can be trusted:
// the first discovery answered and, where Flux runs, its informers synced.
// Right after a restart they cannot, and the notification engine must not take
// "no Flux problems yet" for "all resolved".
func (m *Manager) FluxIssuesKnown(id int64) bool {
	conn, err := m.getConn(id)
	if err != nil || !conn.fluxChecked.Load() {
		return false
	}
	st := conn.flux.Load()
	if st == nil {
		return true
	}
	for _, inf := range st.informers {
		if !inf.HasSynced() {
			return false
		}
	}
	return true
}

// FluxInstalled says whether Flux was detected in the cluster. It drives the
// Flux view in the UI and the warning on Bayplan's own GitOps screen.
func (m *Manager) FluxInstalled(id int64) bool {
	conn, err := m.getConn(id)
	if err != nil {
		return false
	}
	return conn.flux.Load() != nil
}

// FluxResource is one row of the Flux view.
type FluxResource struct {
	Kind      string `json:"kind"`
	Resource  string `json:"resource"` // API path segment of the actions
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Ready is the status of the Ready condition: True | False | Unknown.
	Ready   string `json:"ready"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// Suspended: spec.suspend; Flux neither reconciles nor reverts anything.
	Suspended bool `json:"suspended"`
	// Revisions. Kustomization/HelmRelease: the last applied and the last
	// attempted one (they differ while a revision keeps failing). Sources: the
	// revision of the artifact they serve.
	LastAppliedRevision   string `json:"lastAppliedRevision,omitempty"`
	LastAttemptedRevision string `json:"lastAttemptedRevision,omitempty"`
	Revision              string `json:"revision,omitempty"`
	Source                string `json:"source,omitempty"` // Kind/namespace/name of the sourceRef
	URL                   string `json:"url,omitempty"`
	Path                  string `json:"path,omitempty"`
	Chart                 string `json:"chart,omitempty"`
	Interval              string `json:"interval,omitempty"`
	// Prune: a Kustomization deletes what it applied when it is deleted.
	Prune bool `json:"prune,omitempty"`
	// LastHandledReconcileAt echoes the last "reconcile now" the controller
	// picked up: the UI compares it with what it requested.
	LastHandledReconcileAt string `json:"lastHandledReconcileAt,omitempty"`
	// Origin of the Flux object itself (a Kustomization applied by a parent
	// one, e.g. a distribution's).
	Origin    *Origin   `json:"origin,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// FluxOverview is GET /api/clusters/{id}/flux.
type FluxOverview struct {
	Installed bool `json:"installed"`
	// Kinds: per Flux type the cluster serves, whether its informer synced and
	// if not why (a ClusterRole without the flux rules shows here).
	Kinds          map[string]OptionalKindStatus `json:"kinds"`
	Kustomizations []FluxResource                `json:"kustomizations"`
	Sources        []FluxResource                `json:"sources"`
	HelmReleases   []FluxResource                `json:"helmReleases"`
}

// ListFlux reads the Flux view from the cache. A cluster without Flux answers
// Installed=false (not an error: the view is simply not offered).
func (m *Manager) ListFlux(id int64) (FluxOverview, error) {
	out := FluxOverview{Kinds: map[string]OptionalKindStatus{}, Kustomizations: []FluxResource{}, Sources: []FluxResource{}, HelmReleases: []FluxResource{}}
	conn, err := m.getSyncedConn(id)
	if err != nil {
		return out, err
	}
	st := conn.flux.Load()
	if st == nil {
		return out, nil
	}
	out.Installed = true
	idx := m.originIndex(conn)
	for _, k := range fluxKinds {
		inf, ok := st.informers[k.Resource]
		if !ok {
			continue
		}
		synced := inf.HasSynced()
		out.Kinds[k.Resource] = OptionalKindStatus{Synced: synced, Error: st.kindError(k.Resource)}
		if !synced {
			continue
		}
		for _, obj := range inf.GetStore().List() {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			r := SummarizeFlux(k, u)
			r.Origin = idx.Classify(u, k.Group, k.Kind)
			switch {
			case k.Source:
				out.Sources = append(out.Sources, r)
			case k.Resource == "helmreleases":
				out.HelmReleases = append(out.HelmReleases, r)
			default:
				out.Kustomizations = append(out.Kustomizations, r)
			}
		}
	}
	for _, list := range [][]FluxResource{out.Kustomizations, out.Sources, out.HelmReleases} {
		sort.Slice(list, func(i, j int) bool {
			if list[i].Namespace != list[j].Namespace {
				return list[i].Namespace < list[j].Namespace
			}
			if list[i].Kind != list[j].Kind {
				return list[i].Kind < list[j].Kind
			}
			return list[i].Name < list[j].Name
		})
	}
	return out, nil
}

// SummarizeFlux turns a Flux object into a row of the view. It reads the
// fields by path so it works across API versions (v1/v1beta2 sources, v2 and
// v2beta HelmReleases); a missing field stays empty. Pure (fluxview_test.go).
func SummarizeFlux(k fluxKind, u *unstructured.Unstructured) FluxResource {
	str := func(fields ...string) string {
		v, _, _ := unstructured.NestedString(u.Object, fields...)
		return v
	}
	r := FluxResource{
		Kind: k.Kind, Resource: k.Resource, Namespace: u.GetNamespace(), Name: u.GetName(),
		Ready: "Unknown", Interval: str("spec", "interval"),
		LastHandledReconcileAt: str("status", "lastHandledReconcileAt"),
		CreatedAt:              u.GetCreationTimestamp().Time,
	}
	r.Suspended, _, _ = unstructured.NestedBool(u.Object, "spec", "suspend")
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]any)
		if !ok || cm["type"] != "Ready" {
			continue
		}
		if s, ok := cm["status"].(string); ok && s != "" {
			r.Ready = s
		}
		r.Reason, _ = cm["reason"].(string)
		msg, _ := cm["message"].(string)
		r.Message = redactURLCredentials(msg)
	}
	ref := func(fields ...string) string {
		m, ok, _ := unstructured.NestedStringMap(u.Object, fields...)
		if !ok || m["name"] == "" {
			return ""
		}
		ns := m["namespace"]
		if ns == "" {
			ns = u.GetNamespace()
		}
		return m["kind"] + "/" + ns + "/" + m["name"]
	}
	switch {
	case k.Source:
		r.URL = redactURLCredentials(str("spec", "url"))
		r.Revision = str("status", "artifact", "revision")
	case k.Resource == "kustomizations":
		r.Source = ref("spec", "sourceRef")
		r.Path = str("spec", "path")
		r.Prune, _, _ = unstructured.NestedBool(u.Object, "spec", "prune")
		r.LastAppliedRevision = str("status", "lastAppliedRevision")
		r.LastAttemptedRevision = str("status", "lastAttemptedRevision")
	case k.Resource == "helmreleases":
		r.Source = ref("spec", "chart", "spec", "sourceRef")
		if r.Source == "" {
			r.Source = ref("spec", "chartRef")
		}
		if chart := str("spec", "chart", "spec", "chart"); chart != "" {
			r.Chart = chart
			if v := str("spec", "chart", "spec", "version"); v != "" {
				r.Chart += "@" + v
			}
		}
		r.LastAttemptedRevision = str("status", "lastAttemptedRevision")
		// v2beta1 had lastAppliedRevision; v2 keeps the release history, the
		// newest snapshot first.
		r.LastAppliedRevision = str("status", "lastAppliedRevision")
		var last map[string]any
		if hist, ok, _ := unstructured.NestedSlice(u.Object, "status", "history"); ok && len(hist) > 0 {
			last, _ = hist[0].(map[string]any)
		}
		if r.LastAppliedRevision == "" && last != nil {
			r.LastAppliedRevision, _ = last["chartVersion"].(string)
		}
		// With spec.chartRef (an OCIRepository or a HelmChart) the spec does not
		// name the chart: the last release does. Its version is already the
		// revision column.
		if r.Chart == "" && last != nil {
			r.Chart, _ = last["chartName"].(string)
		}
	}
	return r
}

// urlCredentials matches the userinfo of a URL ("scheme://user:token@"). It
// is greedy up to the LAST '@' of the authority (bounded by '/', '?', '#' or
// whitespace): a password may contain an unescaped '@', and stopping at the
// first one would leave the rest of it in clear.
var urlCredentials = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/?#\s]*@`)

// redactURLCredentials masks credentials embedded in a URL, in a field or in
// an error message quoting it. Flux takes credentials from a secretRef, but a
// URL with "user:token@" still works, and the view is read by every role:
// same rule as the Helm and GitOps URLs, which refuse userinfo outright.
// "ssh://git@host" keeps its user, which is not a secret. Pure.
func redactURLCredentials(s string) string {
	return urlCredentials.ReplaceAllStringFunc(s, func(m string) string {
		i := strings.Index(m, "://")
		user := m[i+3 : len(m)-1]
		if !strings.Contains(user, ":") && (user == "git" || strings.HasPrefix(m, "ssh://")) {
			return m
		}
		return m[:i+3] + "***@"
	})
}

// HelmReleaseTarget returns the Helm release (namespace, name) a HelmRelease
// object manages. helm-controller v2 records it in status.history; before the
// first install (or on v2beta) it is derived like the controller does:
// spec.releaseName, else "<targetNamespace>-<name>" when there is a target
// namespace, else the object's name. Pure (fluxview_test.go).
func HelmReleaseTarget(u *unstructured.Unstructured) (string, string) {
	if hist, ok, _ := unstructured.NestedSlice(u.Object, "status", "history"); ok && len(hist) > 0 {
		if h, ok := hist[0].(map[string]any); ok {
			name, _ := h["name"].(string)
			ns, _ := h["namespace"].(string)
			if name != "" && ns != "" {
				return ns, name
			}
		}
	}
	target, _, _ := unstructured.NestedString(u.Object, "spec", "targetNamespace")
	name, _, _ := unstructured.NestedString(u.Object, "spec", "releaseName")
	if name == "" {
		name = u.GetName()
		if target != "" {
			name = target + "-" + u.GetName()
		}
	}
	ns := target
	if ns == "" {
		ns = u.GetNamespace()
	}
	return ns, name
}

// FluxHelmReleaseOwner returns the HelmRelease that manages a Helm release,
// from the Flux cache; nil if Flux is not there or none matches. It
// complements FluxOwnerFromManifest: a release whose install failed may have
// no rendered objects to carry the labels.
func (m *Manager) FluxHelmReleaseOwner(id int64, releaseNamespace, releaseName string) *GitOpsOwner {
	return m.helmReleaseOwners(id)[releaseNamespace+"/"+releaseName]
}

// helmReleaseOwners maps "namespace/name" of every Helm release a HelmRelease
// manages to that HelmRelease, in one pass over the Flux cache.
func (m *Manager) helmReleaseOwners(id int64) map[string]*GitOpsOwner {
	conn, err := m.getConn(id)
	if err != nil {
		return nil
	}
	st := conn.flux.Load()
	if st == nil {
		return nil
	}
	inf, ok := st.informers["helmreleases"]
	if !ok || !inf.HasSynced() {
		return nil
	}
	out := map[string]*GitOpsOwner{}
	for _, obj := range inf.GetStore().List() {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		ns, name := HelmReleaseTarget(u)
		out[ns+"/"+name] = &GitOpsOwner{Kind: "HelmRelease", Namespace: u.GetNamespace(), Name: u.GetName()}
	}
	return out
}

// HelmReleaseOrigin classifies a Helm release: the HelmRelease that manages
// it (from its rendered objects' labels, else from the Flux cache), or Helm
// outside Flux.
func (m *Manager) HelmReleaseOrigin(id int64, namespace, name string, manifestOwner *GitOpsOwner) *Origin {
	return m.HelmReleaseOrigins(id)(namespace, name, manifestOwner)
}

// HelmReleaseOrigins returns a classifier for the Helm releases of one
// cluster that builds the origin index and the HelmRelease map once: a
// listing classifies every release with the same snapshot.
func (m *Manager) HelmReleaseOrigins(id int64) func(namespace, name string, manifestOwner *GitOpsOwner) *Origin {
	owners := m.helmReleaseOwners(id)
	var idx *OriginIndex
	return func(namespace, name string, manifestOwner *GitOpsOwner) *Origin {
		owner := manifestOwner
		if owner == nil {
			owner = owners[namespace+"/"+name]
		}
		if owner == nil {
			return &Origin{Category: OriginHelm, Release: namespace + "/" + name}
		}
		if idx == nil {
			if conn, err := m.getConn(id); err == nil {
				idx = m.originIndex(conn)
			} else {
				idx = NewOriginIndex(m.originCfg(id), nil, false, nil, false, nil)
			}
		}
		return idx.FluxOrigin(owner, "")
	}
}

// FluxReconcilePatch is the merge patch of "reconcile now": the same
// annotation `flux reconcile` sets. Pure.
func FluxReconcilePatch(now time.Time) []byte {
	b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		fluxReconcileAnnotation: now.UTC().Format(time.RFC3339Nano),
	}}})
	return b
}

// FluxSuspendPatch suspends or resumes. Resuming also requests a reconcile,
// like `flux resume`, so the object catches up at once instead of at its next
// interval. Pure.
func FluxSuspendPatch(suspend bool, now time.Time) []byte {
	p := map[string]any{"spec": map[string]any{"suspend": suspend}}
	if !suspend {
		p["metadata"] = map[string]any{"annotations": map[string]any{fluxReconcileAnnotation: now.UTC().Format(time.RFC3339Nano)}}
	}
	b, _ := json.Marshal(p)
	return b
}

// PatchFlux applies a merge patch to a Flux object with the user's
// impersonated identity (reconcile and suspend/resume are admin actions, and
// the admins group carries patch on the Flux types).
func (m *Manager) PatchFlux(ctx context.Context, id int64, resource, namespace, name string, patch []byte, actingUser, actingGroup string) error {
	if err := m.GuardNamespace(id, namespace); err != nil {
		return err
	}
	conn, err := m.getConn(id)
	if err != nil {
		return err
	}
	st := conn.flux.Load()
	if st == nil {
		return fmt.Errorf("%w: Flux is not installed in this cluster", ErrUnsupportedKind)
	}
	gvr, ok := st.gvrs[resource]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnsupportedKind, resource)
	}
	dyn, err := dynamic.NewForConfig(boundedConfig(conn.impersonatedRestConfig(actingUser, actingGroup)))
	if err != nil {
		return fmt.Errorf("k8s: failed to create dynamic client: %w", err)
	}
	if _, err := dyn.Resource(gvr).Namespace(namespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
		if apierrors.IsNotFound(err) {
			return ErrResourceNotFound
		}
		return fmt.Errorf("k8s: failed to patch %s %s/%s: %w", resource, namespace, name, err)
	}
	return nil
}

// IsFluxResource says whether a path segment is one of the Flux types.
func IsFluxResource(resource string) bool {
	_, ok := fluxKindFor(resource)
	return ok
}
