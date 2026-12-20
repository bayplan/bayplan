package k8s

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestKeepGatewayVersions(t *testing.T) {
	gv := func(v, r string) schemaGVR { return schemaGVR{Group: GatewayGroup, Version: v, Resource: r} }
	got := keepGatewayVersions(map[string]schemaGVR{
		KindGateways:        gv("v1", KindGateways),
		KindHTTPRoutes:      gv("v1", KindHTTPRoutes),
		KindGRPCRoutes:      gv("v1alpha2", KindGRPCRoutes), // pre-1.1 CRDs: not read
		kindReferenceGrants: gv("v1", kindReferenceGrants),  // internal: any version
	})
	if len(got) != 3 || got[KindGRPCRoutes] != (schemaGVR{}) || got[kindReferenceGrants].Version != "v1" {
		t.Errorf("got %v", got)
	}
	// Only v1beta1 Gateways (CRDs older than v1.0): the family is not served.
	if got := keepGatewayVersions(map[string]schemaGVR{KindGateways: gv("v1beta1", KindGateways), KindHTTPRoutes: gv("v1", KindHTTPRoutes)}); len(got) != 0 {
		t.Errorf("without v1 Gateways nothing is kept, got %v", got)
	}
}

const testGateway = `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: public, namespace: infra}
spec:
  gatewayClassName: envoy
  listeners:
  - {name: http, protocol: HTTP, port: 80}
  - {name: https, protocol: HTTPS, port: 443, hostname: "*.example.com", tls: {mode: Terminate}}
status:
  addresses: [{type: IPAddress, value: 10.0.0.10}]
  conditions:
  - {type: Accepted, status: "True", reason: Accepted}
  - {type: Programmed, status: "True", reason: Programmed}
  listeners:
  - {name: http, attachedRoutes: 2}
  - {name: https, attachedRoutes: 1}
`

const testRoute = `
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: shop, namespace: ns}
spec:
  parentRefs: [{name: public, namespace: infra, sectionName: https}]
  hostnames: [shop.example.com]
  rules:
  - matches: [{path: {type: PathPrefix, value: /api}, method: GET}]
    backendRefs: [{name: api, port: 80, weight: 90}, {name: api-canary, port: 80, weight: 10}]
  - backendRefs: [{name: web, namespace: front, port: 8080}]
status:
  parents:
  - parentRef: {name: public, namespace: infra, sectionName: https}
    controllerName: gateway.envoyproxy.io/gatewayclass-controller
    conditions:
    - {type: Accepted, status: "True", reason: Accepted}
    - {type: ResolvedRefs, status: "False", reason: BackendNotFound, message: "service ns/api-canary not found", lastTransitionTime: "2026-12-01T10:00:00Z"}
`

func TestSummarizeGateway(t *testing.T) {
	s := SummarizeGateway(mustUnstructured(t, testGateway))
	if s.Class != "envoy" || s.Programmed != "True" || s.Accepted != "True" || s.AttachedRoutes != 3 {
		t.Errorf("got %+v", s)
	}
	want := []string{"http HTTP:80 *", "https HTTPS:443 *.example.com"}
	if !slices.Equal(s.Listeners, want) || !slices.Equal(s.Addresses, []string{"10.0.0.10"}) {
		t.Errorf("listeners %v addresses %v", s.Listeners, s.Addresses)
	}
	// No status at all: no controller picked it up yet.
	bare := SummarizeGateway(mustUnstructured(t, `{apiVersion: gateway.networking.k8s.io/v1, kind: Gateway, metadata: {name: g, namespace: n}, spec: {gatewayClassName: x}}`))
	if bare.Programmed != "Unknown" || len(bare.Addresses) != 0 || bare.Listeners == nil {
		t.Errorf("bare %+v", bare)
	}
}

func TestSummarizeRoute(t *testing.T) {
	s := SummarizeRoute("HTTPRoute", mustUnstructured(t, testRoute))
	if !slices.Equal(s.Hostnames, []string{"shop.example.com"}) {
		t.Errorf("hostnames %v", s.Hostnames)
	}
	want := []string{"GET /api -> api:80 (90%), api-canary:80 (10%)", "* -> front/web:8080"}
	if !slices.Equal(s.Rules, want) {
		t.Errorf("rules %q, want %q", s.Rules, want)
	}
	if len(s.Parents) != 1 {
		t.Fatalf("parents %+v", s.Parents)
	}
	p := s.Parents[0]
	if p.Parent != "infra/public/https" || p.Accepted != "True" || p.ResolvedRefs != "False" || p.Reason != "BackendNotFound" {
		t.Errorf("parent %+v", p)
	}

	grpc := SummarizeRoute("GRPCRoute", mustUnstructured(t, `
apiVersion: gateway.networking.k8s.io/v1
kind: GRPCRoute
metadata: {name: g, namespace: ns}
spec:
  parentRefs: [{name: public}]
  rules:
  - matches: [{method: {service: shop.Cart, method: Add}}]
    backendRefs: [{name: cart, port: 9000}]
`))
	if !slices.Equal(grpc.Rules, []string{"shop.Cart/Add -> cart:9000"}) || grpc.Parents[0].Parent != "ns/public" || grpc.Parents[0].Accepted != "Unknown" {
		t.Errorf("grpc %+v", grpc)
	}
}

func TestSummarizeGatewayClass(t *testing.T) {
	s := SummarizeGatewayClass(mustUnstructured(t, `
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata: {name: envoy}
spec: {controllerName: gateway.envoyproxy.io/gatewayclass-controller}
status:
  conditions: [{type: Accepted, status: "False", reason: InvalidParameters, message: bad config}]
`))
	if s.Controller != "gateway.envoyproxy.io/gatewayclass-controller" || s.Accepted != "False" || s.Reason != "InvalidParameters" {
		t.Errorf("got %+v", s)
	}
}

func TestGatewayAndRouteIssues(t *testing.T) {
	if is := GatewayIssue(mustUnstructured(t, testGateway)); is != nil {
		t.Errorf("healthy gateway: %+v", is)
	}
	broken := mustUnstructured(t, strings.Replace(testGateway, `{type: Programmed, status: "True", reason: Programmed}`, `{type: Programmed, status: "False", reason: AddressNotAssigned, message: no IP}`, 1))
	if is := GatewayIssue(broken); is == nil || is.Reason != ReasonGatewayNotProgrammed || is.Detail != "AddressNotAssigned: no IP" {
		t.Errorf("broken gateway: %+v", is)
	}
	is := RouteIssue("HTTPRoute", mustUnstructured(t, testRoute))
	if is == nil || is.Reason != ReasonRouteRefsNotResolved || is.Kind != "HTTPRoute" || is.Since.IsZero() {
		t.Fatalf("route: %+v", is)
	}
	if !strings.HasPrefix(is.Detail, "BackendNotFound: ") {
		t.Errorf("detail %q", is.Detail)
	}
	notAccepted := mustUnstructured(t, strings.Replace(testRoute, `{type: Accepted, status: "True", reason: Accepted}`, `{type: Accepted, status: "False", reason: NoMatchingListenerHostname}`, 1))
	if is := RouteIssue("HTTPRoute", notAccepted); is == nil || is.Reason != ReasonRouteNotAccepted {
		t.Errorf("not accepted: %+v", is)
	}
	// Not processed by any controller yet: no status, no issue.
	if is := RouteIssue("HTTPRoute", mustUnstructured(t, `{apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute, metadata: {name: r, namespace: n}}`)); is != nil {
		t.Errorf("unprocessed route: %+v", is)
	}
}

func gatewayTopologyFixture(t *testing.T) TopologyInput {
	healthy := strings.Replace(testRoute, `{type: ResolvedRefs, status: "False", reason: BackendNotFound, message: "service ns/api-canary not found", lastTransitionTime: "2026-12-01T10:00:00Z"}`, `{type: ResolvedRefs, status: "True", reason: ResolvedRefs}`, 1)
	return TopologyInput{
		Services: []*corev1.Service{
			{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "ns"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "api-canary", Namespace: "ns"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "front"}},
		},
		Gateways:             []*unstructured.Unstructured{mustUnstructured(t, testGateway)},
		HTTPRoutes:           []*unstructured.Unstructured{mustUnstructured(t, healthy)},
		ReferenceGrantsKnown: true,
	}
}

func topoNode(top Topology, id string) *TopologyNode {
	for i := range top.Nodes {
		if top.Nodes[i].ID == id {
			return &top.Nodes[i]
		}
	}
	return nil
}

func TestTopologyGatewayAPI(t *testing.T) {
	in := gatewayTopologyFixture(t)
	top := BuildTopology(in, now)

	gw := topoNode(top, "Gateway/infra/public")
	if gw == nil || gw.Status != TopologyOK || gw.Detail != "10.0.0.10" {
		t.Fatalf("gateway node %+v", gw)
	}
	for _, e := range []TopologyEdge{
		{Source: "Gateway/infra/public", Target: "HTTPRoute/ns/shop", Kind: EdgeAttaches},
		{Source: "HTTPRoute/ns/shop", Target: "Service/ns/api", Kind: EdgeRoutes},
		{Source: "HTTPRoute/ns/shop", Target: "Service/ns/api-canary", Kind: EdgeRoutes},
		{Source: "HTTPRoute/ns/shop", Target: "Service/front/web", Kind: EdgeRoutes},
	} {
		if !slices.Contains(top.Edges, e) {
			t.Errorf("missing edge %+v in %+v", e, top.Edges)
		}
	}
	// front/web is in another namespace and no ReferenceGrant allows it.
	if r := topoNode(top, "HTTPRoute/ns/shop"); r.Status != TopologyWarning || r.Reason != ReasonRefNotPermitted {
		t.Errorf("route without grant %+v", r)
	}

	// With the grant the route is fine.
	in.ReferenceGrants = []*unstructured.Unstructured{mustUnstructured(t, `
apiVersion: gateway.networking.k8s.io/v1beta1
kind: ReferenceGrant
metadata: {name: from-ns, namespace: front}
spec:
  from: [{group: gateway.networking.k8s.io, kind: HTTPRoute, namespace: ns}]
  to: [{group: "", kind: Service}]
`)}
	if r := topoNode(BuildTopology(in, now), "HTTPRoute/ns/shop"); r.Status != TopologyOK {
		t.Errorf("route with grant %+v", r)
	}

	// Grants unknown (no permission): a cross-namespace backend is not judged.
	in.ReferenceGrants, in.ReferenceGrantsKnown = nil, false
	if r := topoNode(BuildTopology(in, now), "HTTPRoute/ns/shop"); r.Status != TopologyOK {
		t.Errorf("route with grants unknown %+v", r)
	}

	// A same-namespace Service that does not exist.
	in.Services = in.Services[1:]
	if r := topoNode(BuildTopology(in, now), "HTTPRoute/ns/shop"); r.Reason != "BackendNotFound" {
		t.Errorf("missing backend %+v", r)
	}

	// The controller's verdict wins over the graph's own.
	in.HTTPRoutes = []*unstructured.Unstructured{mustUnstructured(t, testRoute)}
	if r := topoNode(BuildTopology(in, now), "HTTPRoute/ns/shop"); r.Reason != ReasonRouteRefsNotResolved {
		t.Errorf("controller verdict %+v", r)
	}
}
