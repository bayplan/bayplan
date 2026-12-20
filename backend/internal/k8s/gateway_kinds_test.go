package k8s

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"strings"
	"testing"

	"k8s.io/client-go/tools/cache"
)

// A Gateway API install without some types (GRPCRoute before v1.1) must not
// report them as unavailable in the topology: they are simply not there.
func TestGatewayTopologySkipsUnservedKinds(t *testing.T) {
	conn := &clusterConn{}
	conn.gateway.Store(&crdState{informers: map[string]cache.SharedIndexInformer{}})
	unavailable := map[string]string{}
	var in TopologyInput
	(&Manager{}).gatewayTopologyInput(conn, nil, &in, unavailable)
	if len(unavailable) != 0 {
		t.Fatalf("unserved kinds reported as unavailable: %v", unavailable)
	}
}

// Every kind a backup lists must be one listAll knows how to read.
func TestDumpKindsAreListable(t *testing.T) {
	conn := &clusterConn{}
	conn.gateway.Store(&crdState{informers: map[string]cache.SharedIndexInformer{}})
	for _, kind := range dumpKinds {
		if !isGatewayKind(kind) {
			continue
		}
		if _, err := listAll(conn, kind); err != nil && strings.Contains(err.Error(), "not exportable") {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

func TestRouteIssueIgnoresStaleStatus(t *testing.T) {
	route := func(gen int64, specParent string, observed int64) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
			"metadata": map[string]any{"name": "r", "namespace": "ns", "generation": gen},
			"spec":     map[string]any{"parentRefs": []any{map[string]any{"name": specParent}}},
			"status": map[string]any{"parents": []any{map[string]any{
				"parentRef": map[string]any{"name": "old-gw"}, "controllerName": "x",
				"conditions": []any{map[string]any{"type": "ResolvedRefs", "status": "False", "reason": "BackendNotFound", "observedGeneration": observed}},
			}}},
		}}
	}
	if RouteIssue("HTTPRoute", route(2, "old-gw", 2)) == nil {
		t.Fatal("a current problem was not reported")
	}
	if RouteIssue("HTTPRoute", route(3, "old-gw", 2)) != nil {
		t.Fatal("a condition for an older generation was reported")
	}
	if !gatewayPending("HTTPRoute", route(3, "old-gw", 2)) {
		t.Fatal("a False condition for an older generation is pending (its open issue is kept)")
	}
	if gatewayPending("HTTPRoute", route(2, "old-gw", 2)) {
		t.Fatal("a current condition is not pending")
	}
	if RouteIssue("HTTPRoute", route(2, "new-gw", 2)) != nil {
		t.Fatal("a parent the spec no longer names was reported")
	}
}
