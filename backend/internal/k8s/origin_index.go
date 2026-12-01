package k8s

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// SetOriginConfig wires the per-cluster origin configuration (the "gitops"
// settings section; see main.go). Without it the defaults apply.
func (m *Manager) SetOriginConfig(fn func(clusterID int64) OriginConfig) {
	m.originConfig = fn
}

func (m *Manager) originCfg(id int64) OriginConfig {
	if m.originConfig == nil {
		return DefaultOriginConfig()
	}
	return m.originConfig(id)
}

// originIndex snapshots the Flux cache for one request. It is rebuilt per
// call: a cluster has a handful of Kustomizations, and a cache keyed on their
// resourceVersions would only add invalidation bugs.
func (m *Manager) originIndex(conn *clusterConn) *OriginIndex {
	cfg := m.originCfg(conn.id)
	st := conn.flux.Load()
	if st == nil {
		return NewOriginIndex(cfg, nil, false, nil, false, nil)
	}
	list := func(resource string) ([]*unstructured.Unstructured, bool) {
		inf, ok := st.informers[resource]
		if !ok || !inf.HasSynced() {
			return nil, false
		}
		var out []*unstructured.Unstructured
		for _, o := range inf.GetStore().List() {
			if u, ok := o.(*unstructured.Unstructured); ok {
				out = append(out, u)
			}
		}
		return out, true
	}
	ks, ksKnown := list("kustomizations")
	hrs, hrKnown := list("helmreleases")
	sources := map[string]string{}
	for _, res := range []string{"gitrepositories", "ocirepositories"} {
		k, _ := fluxKindFor(res)
		items, _ := list(res)
		for _, u := range items {
			if v, _, _ := unstructured.NestedString(u.Object, "spec", "url"); v != "" {
				sources[k.Kind+"/"+u.GetNamespace()+"/"+u.GetName()] = v
			}
		}
	}
	return NewOriginIndex(cfg, ks, ksKnown, hrs, hrKnown, sources)
}

// originOf classifies an object from the cache, inheriting from its top-level
// controller (pod -> ReplicaSet -> Deployment, Job -> CronJob, pod ->
// StatefulSet/DaemonSet) when its own labels say nothing better.
func (c *clusterConn) originOf(idx *OriginIndex, obj metav1.Object, group, kind string) *Origin {
	own := idx.Classify(obj, group, kind)
	if own.IsFlux() || metav1.GetControllerOfNoCopy(obj) == nil {
		return own
	}
	top, topGroup, topKind := c.topController(obj)
	if top == nil {
		return own
	}
	return Inherit(own, idx.Classify(top, topGroup, topKind), topKind, top.GetName())
}

// topController walks controller ownerReferences up to three hops through
// the kinds the cache holds. nil when the first owner is not in the cache.
func (c *clusterConn) topController(obj metav1.Object) (metav1.Object, string, string) {
	ns := obj.GetNamespace()
	var top metav1.Object
	var topGroup, topKind string
	ref := metav1.GetControllerOfNoCopy(obj)
	for depth := 0; ref != nil && depth < 3; depth++ {
		var next runtime.Object
		var err error
		group := "apps"
		switch ref.Kind {
		case "ReplicaSet":
			next, err = c.replicaSetLister.ReplicaSets(ns).Get(ref.Name)
		case "Deployment":
			next, err = c.deploymentLister.Deployments(ns).Get(ref.Name)
		case "StatefulSet":
			next, err = c.statefulSetLister.StatefulSets(ns).Get(ref.Name)
		case "DaemonSet":
			next, err = c.daemonSetLister.DaemonSets(ns).Get(ref.Name)
		case "Job":
			group = "batch"
			if c.opt == nil {
				return top, topGroup, topKind
			}
			next, err = c.opt.jobs.Jobs(ns).Get(ref.Name)
		case "CronJob":
			group = "batch"
			if c.opt == nil {
				return top, topGroup, topKind
			}
			next, err = c.opt.cronJobs.CronJobs(ns).Get(ref.Name)
		default:
			return top, topGroup, topKind
		}
		if err != nil {
			return top, topGroup, topKind
		}
		acc, ok := next.(metav1.Object)
		if !ok {
			return top, topGroup, topKind
		}
		top, topGroup, topKind = acc, group, ref.Kind
		ref = metav1.GetControllerOfNoCopy(acc)
	}
	return top, topGroup, topKind
}
