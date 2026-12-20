package k8s

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Topology reasons only the graph computes (it sees the Services; the
// controller's own verdict comes through RouteIssue).
const (
	// ReasonRefNotPermitted: a route points at a Service of another namespace
	// and no ReferenceGrant there allows it, so the controller will refuse it.
	ReasonRefNotPermitted = "RefNotPermitted"
)

// addGatewayAPI adds the Gateway -> route -> Service part of the graph. Same
// rules as the Ingress part of BuildTopology: edges only to nodes that exist,
// statuses from the pure issue functions plus what only the graph can tell.
func addGatewayAPI(in TopologyInput, serviceIDs map[string]bool, addNode func(TopologyNode), addEdge func(source, target, kind string), node func(id string) *TopologyNode) {
	for _, u := range in.Gateways {
		n := TopologyNode{ID: topoID("Gateway", u.GetNamespace(), u.GetName()), Kind: "Gateway", Namespace: u.GetNamespace(), Name: u.GetName(), Status: TopologyOK}
		s := SummarizeGateway(u)
		switch {
		case len(s.Addresses) > 0:
			n.Detail = s.Addresses[0]
		case s.Class != "":
			n.Detail = s.Class
		}
		applyIssue(&n, GatewayIssue(u))
		addNode(n)
	}
	warn := func(id, reason string) {
		if n := node(id); n != nil && n.Status == TopologyOK {
			n.Status, n.Reason = TopologyWarning, reason
		}
	}
	for _, rk := range []struct {
		kind   string
		routes []*unstructured.Unstructured
	}{{"HTTPRoute", in.HTTPRoutes}, {"GRPCRoute", in.GRPCRoutes}} {
		for _, u := range rk.routes {
			var r gwRoute
			if decodeGW(u, &r) != nil {
				continue
			}
			ns := u.GetNamespace()
			n := TopologyNode{ID: topoID(rk.kind, ns, u.GetName()), Kind: rk.kind, Namespace: ns, Name: u.GetName(), Status: TopologyOK}
			if len(r.Spec.Hostnames) > 0 {
				n.Detail = r.Spec.Hostnames[0]
			}
			applyIssue(&n, RouteIssue(rk.kind, u))
			addNode(n)
			for _, p := range r.Spec.ParentRefs {
				if parentIsGateway(p) {
					addEdge(topoID("Gateway", deref(p.Namespace, ns), p.Name), n.ID, EdgeAttaches)
				}
			}
			for _, rule := range r.Spec.Rules {
				for _, b := range rule.BackendRefs {
					if !backendIsService(b) {
						continue
					}
					target := topoID("Service", deref(b.Namespace, ns), b.Name)
					bns := deref(b.Namespace, ns)
					if bns != ns {
						if in.ReferenceGrantsKnown && !referenceGranted(in.ReferenceGrants, rk.kind, ns, bns, b.Name) {
							warn(n.ID, ReasonRefNotPermitted)
						}
						// A Service of another namespace may be outside the
						// namespace filter: absent is not "not found" here.
						addEdge(n.ID, target, EdgeRoutes)
						continue
					}
					if !serviceIDs[target] {
						warn(n.ID, "BackendNotFound")
						continue
					}
					addEdge(n.ID, target, EdgeRoutes)
				}
			}
		}
	}
}

// referenceGranted says whether a ReferenceGrant in the Service's namespace
// lets routes of kind `routeKind` in `fromNS` point at Service `name`. Pure.
func referenceGranted(grants []*unstructured.Unstructured, routeKind, fromNS, toNS, name string) bool {
	for _, u := range grants {
		if u.GetNamespace() != toNS {
			continue
		}
		var g gwReferenceGrant
		if decodeGW(u, &g) != nil {
			continue
		}
		fromOK := false
		for _, f := range g.Spec.From {
			if f.Group == GatewayGroup && f.Kind == routeKind && f.Namespace == fromNS {
				fromOK = true
				break
			}
		}
		if !fromOK {
			continue
		}
		for _, t := range g.Spec.To {
			if t.Group == "" && t.Kind == "Service" && (t.Name == nil || *t.Name == "" || *t.Name == name) {
				return true
			}
		}
	}
	return false
}

// gatewayTopologyInput fills the Gateway API part of the topology input from
// the cache. Routes follow the namespace filter; the Gateways they attach to
// are added wherever they live (a shared Gateway usually sits in an
// infrastructure namespace the filter does not name), so a route never shows
// up without its entry point.
func (m *Manager) gatewayTopologyInput(conn *clusterConn, namespaces []string, in *TopologyInput, unavailable map[string]string) {
	st := conn.gateway.Load()
	if st == nil {
		return
	}
	read := func(resource string, nss []string) ([]*unstructured.Unstructured, bool) {
		// A kind the cluster's Gateway API does not include (GRPCRoute on
		// v1.0 CRDs) is simply absent, not "unavailable"; without the
		// ReferenceGrant type no grant can exist, so "none" is known.
		if _, served := st.informers[resource]; !served {
			return nil, true
		}
		inf, err := conn.gatewayInformer(resource)
		if err != nil {
			if resource != kindReferenceGrants {
				unavailable[resource] = err.Error()
			}
			return nil, false
		}
		return listUnstructured(inf, nss), true
	}
	in.HTTPRoutes, _ = read(KindHTTPRoutes, namespaces)
	in.GRPCRoutes, _ = read(KindGRPCRoutes, namespaces)
	in.ReferenceGrants, in.ReferenceGrantsKnown = read(kindReferenceGrants, nil)
	gateways, ok := read(KindGateways, nil)
	if !ok {
		return
	}
	keep := map[string]bool{}
	for _, ns := range namespaces {
		keep[ns] = true
	}
	referenced := map[string]bool{}
	for _, routes := range [][]*unstructured.Unstructured{in.HTTPRoutes, in.GRPCRoutes} {
		for _, u := range routes {
			var r gwRoute
			if decodeGW(u, &r) != nil {
				continue
			}
			for _, p := range r.Spec.ParentRefs {
				if parentIsGateway(p) {
					referenced[deref(p.Namespace, u.GetNamespace())+"/"+p.Name] = true
				}
			}
		}
	}
	for _, g := range gateways {
		if len(keep) == 0 || keep[g.GetNamespace()] || referenced[g.GetNamespace()+"/"+g.GetName()] {
			in.Gateways = append(in.Gateways, g)
		}
	}
}
