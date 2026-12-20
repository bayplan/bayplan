package k8s

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

// Optional CRD families (Flux, Gateway API) are read through dynamic informers
// started only when discovery says the cluster serves them. The typed factory
// cannot serve a CRD, and a cluster without it must never list or watch a
// resource it does not have: that would only pile up 404 errors. This file is
// the part both families share; each one keeps its own kinds, its loop's
// atomic state and what it does with the objects.

// crdDiscoveryInterval is how often a cluster is checked again for a CRD
// family: installing or removing one by hand must show up without reconnecting.
const crdDiscoveryInterval = 5 * time.Minute

// crdResource is one type of a family as discovery names it.
type crdResource struct {
	Group    string
	Resource string // plural: API path segment and informer key
}

// crdState holds a family's informers once discovery found it; a nil pointer
// means "this cluster does not serve it (yet)".
type crdState struct {
	gvrs      map[string]schema.GroupVersionResource
	informers map[string]cache.SharedIndexInformer
	// stop ends these informers alone: the CRDs can be uninstalled (or
	// upgraded with new kinds) while the connection stays up.
	stop chan struct{}

	errMu  sync.RWMutex
	errors map[string]string
}

func (s *crdState) kindError(resource string) string {
	s.errMu.RLock()
	defer s.errMu.RUnlock()
	return s.errors[resource]
}

// synced says whether every informer of the family has synced.
func (s *crdState) synced() bool { return s.syncedExcept(nil) }

// syncedExcept is synced ignoring the resources skip returns true for.
func (s *crdState) syncedExcept(skip func(resource string) bool) bool {
	for res, inf := range s.informers {
		if skip != nil && skip(res) {
			continue
		}
		if !inf.HasSynced() {
			return false
		}
	}
	return true
}

// DiscoveredGroupVersion is one group/version as discovery serves it, with its
// top-level resources (no subresources).
type DiscoveredGroupVersion struct {
	GroupVersion string
	Resources    []string
}

// pickGVRs chooses, for every wanted resource, the first group/version of the
// list that serves it. The caller passes each group's preferred version first,
// so the newest served version wins and a type that only exists in an older
// one is still found. Pure.
func pickGVRs(wanted []crdResource, gvs []DiscoveredGroupVersion) map[string]schema.GroupVersionResource {
	out := map[string]schema.GroupVersionResource{}
	for _, k := range wanted {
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

// discoverCRDs asks the cluster which of the wanted types it serves, with the
// technical SA (discovery is allowed to every authenticated identity).
// partial: a group's preferred version could not be listed, so the answer
// may be missing that group's types (crdLoop then keeps what it has).
func discoverCRDs(conn *clusterConn, wanted []crdResource) (gvrs map[string]schema.GroupVersionResource, partial bool, err error) {
	cfg := conn.restConfig
	disc, err := discovery.NewDiscoveryClientForConfig(boundedConfig(&cfg))
	if err != nil {
		return nil, false, err
	}
	groups, err := disc.ServerGroups()
	if err != nil {
		return nil, false, err
	}
	wantedGroups := map[string]bool{}
	for _, k := range wanted {
		wantedGroups[k.Group] = true
	}
	var gvs []DiscoveredGroupVersion
	for _, g := range groups.Groups {
		if !wantedGroups[g.Name] {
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
				// Any version of the group failing makes the answer partial:
				// its kinds (GRPCRoute only at v1alpha2 on v1.0 installs, say)
				// may be missing, and the caller must not take them for
				// uninstalled (which would also resolve every open issue of
				// them, to raise them again at the next tick). The other
				// versions and groups are still tried.
				partial = true
				continue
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
	return pickGVRs(wanted, gvs), partial, nil
}

// crdWatch is one family's loop configuration: what to look for and where its
// state lives on the connection.
type crdWatch struct {
	name    string // for the logs: "flux", "gateway api"
	wanted  []crdResource
	state   *atomic.Pointer[crdState]
	checked *atomic.Bool
	kick    chan struct{}
	// filter, if set, narrows what discovery found (e.g. to the versions the
	// family supports); an empty result counts as "not served".
	filter func(map[string]schemaGVR) map[string]schemaGVR
	// waitPartial: an incomplete discovery answer is waited out (up to
	// maxPartialChecks) instead of believed. The Gateway API wants it (a
	// type served only by an older version would vanish); Flux keeps its
	// old behaviour of skipping a broken version at once.
	waitPartial bool
}

type schemaGVR = schema.GroupVersionResource

// crdLoop keeps a family's informers in step with what the cluster serves: it
// starts them when discovery finds the CRDs, restarts them when the set of
// kinds changes (an upgrade) and stops them when they are gone (an
// uninstall). It checks every crdDiscoveryInterval, or at once when kicked.
// It ends with the connection.
func (m *Manager) crdLoop(conn *clusterConn, w crdWatch) {
	defer func() {
		if st := w.state.Swap(nil); st != nil {
			close(st.stop)
		}
	}()
	// Consecutive incomplete answers. A version that keeps failing is not
	// a blip: after maxPartialChecks the answer is taken as it is, so the
	// family gets checked and later changes to its other groups still land.
	partials := 0
	// tick: a scheduled check. Only those count towards maxPartialChecks:
	// the extra checks after a kick come seconds apart and would otherwise
	// believe an incomplete answer at once.
	check := func(tick bool) {
		gvrs, partial, err := discoverCRDs(conn, w.wanted)
		// Errors leave the count alone: only a complete answer resets it.
		if err == nil && partial && w.waitPartial && tick {
			partials++
		}
		if err == nil && partial && w.waitPartial {
			if partials >= maxPartialChecks {
				// Said once at Warn; after that the same state every tick.
				level := slog.LevelDebug
				if partials == maxPartialChecks {
					level = slog.LevelWarn
				}
				m.logger.Log(context.Background(), level, "k8s: a CRD group version keeps failing discovery, going on without it", "family", w.name, "cluster", conn.displayName)
				partial = false
			}
		} else if err == nil {
			partials = 0
		}
		if err != nil {
			m.logger.Debug("k8s: crd discovery failed", "family", w.name, "cluster", conn.displayName, "error", err)
			return
		}
		if !w.waitPartial {
			partial = false
		}
		if w.filter != nil {
			gvrs = w.filter(gvrs)
		}
		// Only a complete answer that was acted on marks the family as
		// checked: the issue engine resolves the issues of types it no longer
		// sees once it is, and neither an incomplete answer nor informers
		// that could not start must resolve them.
		checked := func() {
			if !partial {
				w.checked.Store(true)
			}
		}
		cur := w.state.Load()
		// An incomplete answer never takes types away: what is running stays
		// until a full answer says otherwise. Without a state yet, what was
		// found is started (the other groups of the family are not held up).
		if partial && cur != nil {
			m.logger.Debug("k8s: crd discovery incomplete, keeping the current state", "family", w.name, "cluster", conn.displayName)
			return
		}
		if cur != nil && sameGVRs(cur.gvrs, gvrs) {
			checked()
			return
		}
		if cur != nil {
			// Not known again until the new state is in place: between the
			// two, "no state" must not read as "nothing installed". Cleared
			// first, so no reader sees checked with the state gone.
			w.checked.Store(false)
			w.state.Store(nil)
			close(cur.stop)
		}
		if len(gvrs) == 0 {
			if cur != nil {
				m.logger.Info("k8s: crds removed", "family", w.name, "cluster", conn.displayName)
			}
			checked()
			return
		}
		if st := m.startCRDInformers(conn, w.name, gvrs); st != nil {
			w.state.Store(st)
			m.logger.Info("k8s: crds detected", "family", w.name, "cluster", conn.displayName, "kinds", len(gvrs))
			checked()
		}
	}
	check(true)
	ticker := time.NewTicker(crdDiscoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-conn.stopCh:
			return
		case <-ticker.C:
			check(true)
		case <-w.kick:
			check(false)
		}
	}
}

// maxPartialChecks is how many discovery ticks in a row (crdDiscoveryInterval
// apart) an incomplete answer is waited out before it is believed.
const maxPartialChecks = 3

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

// startCRDInformers starts one dynamic informer per discovered type and
// returns their state, or nil if the client cannot be built.
func (m *Manager) startCRDInformers(conn *clusterConn, family string, gvrs map[string]schema.GroupVersionResource) *crdState {
	// The base config without Timeout: these clients watch.
	cfg := conn.restConfig
	dyn, err := dynamic.NewForConfig(&cfg)
	if err != nil {
		m.logger.Error("k8s: failed to create the dynamic client", "family", family, "cluster", conn.displayName, "error", err)
		return nil
	}
	factory := dynamicinformer.NewDynamicSharedInformerFactory(dyn, resyncPeriod)
	st := &crdState{gvrs: gvrs, informers: map[string]cache.SharedIndexInformer{}, errors: map[string]string{}, stop: make(chan struct{})}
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
	factory.Start(st.stop)
	return st
}

// listUnstructured returns the cached objects of one informer, restricted to
// the given namespaces (all if empty).
func listUnstructured(inf cache.SharedIndexInformer, namespaces []string) []*unstructured.Unstructured {
	keep := map[string]bool{}
	for _, ns := range namespaces {
		keep[ns] = true
	}
	var out []*unstructured.Unstructured
	for _, obj := range inf.GetStore().List() {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		if len(keep) > 0 && !keep[u.GetNamespace()] {
			continue
		}
		out = append(out, u)
	}
	return out
}
