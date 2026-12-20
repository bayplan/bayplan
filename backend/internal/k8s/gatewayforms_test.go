package k8s

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const formRoute = `
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: shop
  namespace: ns
  labels: {team: shop}
spec:
  parentRefs:
  - {group: gateway.networking.k8s.io, kind: Gateway, name: public, namespace: infra, sectionName: https}
  hostnames: [shop.example.com]
  rules:
  - name: api
    matches:
    - path: {type: PathPrefix, value: /api}
      method: GET
      headers: [{name: x-canary, value: "1"}]
      queryParams: [{type: RegularExpression, name: v, value: "^2"}]
    filters:
    - type: RequestHeaderModifier
      requestHeaderModifier: {add: [{name: x-from, value: gw}]}
    timeouts: {request: 10s}
    backendRefs:
    - {group: "", kind: Service, name: api, port: 80, weight: 90, filters: [{type: RequestMirror, requestMirror: {backendRef: {name: shadow, port: 80}}}]}
    - {name: api-canary, port: 80, weight: 10}
  - backendRefs:
    - {name: web, namespace: front, port: 8080}
    - {group: example.com, kind: Bucket, name: static}
status:
  parents: []
`

func TestHTTPRouteSpecFromObject(t *testing.T) {
	s := HTTPRouteSpecFromObject(mustUnstructured(t, formRoute))
	if s.Name != "shop" || s.Namespace != "ns" || !slices.Equal(s.Hostnames, []string{"shop.example.com"}) {
		t.Fatalf("got %+v", s)
	}
	if want := (HTTPRouteParent{Namespace: "infra", Name: "public", SectionName: "https"}); s.Parents[0] != want {
		t.Errorf("parent %+v, want %+v (the Gateway defaults read as empty)", s.Parents[0], want)
	}
	if len(s.Rules) != 2 {
		t.Fatalf("rules %+v", s.Rules)
	}
	r := s.Rules[0]
	if r.Source != 0 || !slices.Equal(r.Kept, []string{"filters", "name", "timeouts"}) {
		t.Errorf("rule 0 source %d kept %v", r.Source, r.Kept)
	}
	m := r.Matches[0]
	if m.PathType != "PathPrefix" || m.PathValue != "/api" || m.Method != "GET" || len(m.Headers) != 1 || m.QueryParams[0].Type != "RegularExpression" {
		t.Errorf("match %+v", m)
	}
	b := r.Backends[0]
	if b.Kind != "" || b.Name != "api" || b.Port != 80 || b.Weight == nil || *b.Weight != 90 || !b.HasFilters {
		t.Errorf("backend %+v", b)
	}
	if r.Backends[1].HasFilters {
		t.Error("api-canary has no filters")
	}
	other := s.Rules[1].Backends[1]
	if other.Group != "example.com" || other.Kind != "Bucket" || other.Port != 0 {
		t.Errorf("non-Service backend %+v", other)
	}
}

func TestBuildHTTPRouteKeepsWhatTheFormDoesNotShow(t *testing.T) {
	existing := mustUnstructured(t, formRoute)
	s := HTTPRouteSpecFromObject(existing)
	// The canary goes to 50/50, a new rule is added, and the rules swap order.
	w := int32(50)
	s.Rules[0].Backends[0].Weight = &w
	s.Rules[0].Backends[1].Weight = &w
	s.Rules = []HTTPRouteRule{s.Rules[1], s.Rules[0], {Source: -1, Matches: []HTTPRouteMatch{{PathType: "Exact", PathValue: "/health"}}, Backends: []HTTPRouteBackend{{Name: "api", Port: 8081}}}}

	u, err := BuildHTTPRoute(s, existing)
	if err != nil {
		t.Fatal(err)
	}
	if u.GetLabels() != nil || u.Object["status"] != nil {
		t.Error("metadata and status must not be copied")
	}
	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	if len(rules) != 3 {
		t.Fatalf("rules %v", rules)
	}
	api := rules[1].(map[string]any)
	if api["name"] != "api" || api["timeouts"] == nil || api["filters"] == nil {
		t.Errorf("the moved rule lost its kept fields: %v", api)
	}
	backends := api["backendRefs"].([]any)
	first := backends[0].(map[string]any)
	if first["weight"] != int64(50) || first["filters"] == nil {
		t.Errorf("backend api %v: weight not changed or filters lost", first)
	}
	if _, ok := backends[1].(map[string]any)["filters"]; ok {
		t.Error("filters copied to the wrong backend")
	}
	// The other namespace is written; the Bucket keeps group and kind.
	web := rules[0].(map[string]any)["backendRefs"].([]any)
	if web[0].(map[string]any)["namespace"] != "front" || web[1].(map[string]any)["kind"] != "Bucket" {
		t.Errorf("rule 0 backends %v", web)
	}
	health := rules[2].(map[string]any)
	if len(health) != 2 || health["matches"].([]any)[0].(map[string]any)["path"].(map[string]any)["type"] != "Exact" {
		t.Errorf("new rule %v", health)
	}
	// Reading the result back gives the form what it sent.
	back := HTTPRouteSpecFromObject(u)
	if !reflect.DeepEqual(back.Rules[0].Backends, s.Rules[0].Backends) || back.Rules[2].Matches[0].PathValue != "/health" {
		t.Errorf("round trip %+v", back.Rules)
	}
}

func TestBuildHTTPRouteCreate(t *testing.T) {
	u, err := BuildHTTPRoute(HTTPRouteSpec{
		Namespace: "ns", Name: "new",
		Parents:   []HTTPRouteParent{{Name: "public", Namespace: "ns"}},
		Hostnames: []string{"Shop.Example.com"},
		Rules:     []HTTPRouteRule{{Source: 3, Backends: []HTTPRouteBackend{{Name: "api", Namespace: "ns", Port: 80}}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"parentRefs": []any{map[string]any{"name": "public"}},
		"hostnames":  []any{"shop.example.com"},
		"rules":      []any{map[string]any{"backendRefs": []any{map[string]any{"name": "api", "port": int64(80)}}}},
	}
	if !reflect.DeepEqual(u.Object["spec"], want) {
		t.Errorf("spec %#v", u.Object["spec"])
	}
}

func TestValidateHTTPRouteSpec(t *testing.T) {
	ok := HTTPRouteSpec{Namespace: "ns", Name: "r", Parents: []HTTPRouteParent{{Name: "gw"}}, Hostnames: []string{"*.example.com"},
		Rules: []HTTPRouteRule{{Matches: []HTTPRouteMatch{{PathValue: "/"}}, Backends: []HTTPRouteBackend{{Name: "svc", Port: 80}}}}}
	if err := ValidateHTTPRouteSpec(ok); err != nil {
		t.Fatalf("valid spec: %v", err)
	}
	for name, mutate := range map[string]func(*HTTPRouteSpec){
		"bad host":        func(s *HTTPRouteSpec) { s.Hostnames = []string{"a.*.com"} },
		"relative path":   func(s *HTTPRouteSpec) { s.Rules[0].Matches[0].PathValue = "api" },
		"bad method":      func(s *HTTPRouteSpec) { s.Rules[0].Matches[0].Method = "FETCH" },
		"service no port": func(s *HTTPRouteSpec) { s.Rules[0].Backends[0].Port = 0 },
		"negative weight": func(s *HTTPRouteSpec) { w := int32(-1); s.Rules[0].Backends[0].Weight = &w },
		"header no name":  func(s *HTTPRouteSpec) { s.Rules[0].Matches[0].Headers = []HTTPValueMatch{{Value: "x"}} },
		"bad name":        func(s *HTTPRouteSpec) { s.Name = "Bad_Name" },
	} {
		s := ok
		s.Rules = []HTTPRouteRule{{Matches: []HTTPRouteMatch{{PathValue: "/"}}, Backends: []HTTPRouteBackend{{Name: "svc", Port: 80}}}}
		mutate(&s)
		if err := ValidateHTTPRouteSpec(s); !errors.Is(err, ErrInvalidHTTPRoute) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	// A non-Service backend needs no port.
	s := ok
	s.Rules = []HTTPRouteRule{{Backends: []HTTPRouteBackend{{Group: "example.com", Kind: "Bucket", Name: "b"}}}}
	if err := ValidateHTTPRouteSpec(s); err != nil {
		t.Errorf("bucket backend: %v", err)
	}
}

// Clearing every hostname of an existing route sends an empty list, so the
// server-side apply takes the atomic list over and empties it instead of
// keeping the hostnames another field manager set.
func TestBuildHTTPRouteClearsHostnamesOnEdit(t *testing.T) {
	existing := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
		"metadata": map[string]any{"name": "shop", "namespace": "demo", "resourceVersion": "7", "generation": int64(3)},
		"spec":     map[string]any{"hostnames": []any{"shop.example.com"}, "parentRefs": []any{map[string]any{"name": "public"}}},
	}}
	s := HTTPRouteSpecFromObject(existing)
	if s.ResourceVersion != "7" || s.Generation != 3 {
		t.Fatalf("version not carried: %q %d", s.ResourceVersion, s.Generation)
	}
	s.Hostnames = nil
	s.Rules = []HTTPRouteRule{{Source: -1, Backends: []HTTPRouteBackend{{Name: "shop", Port: 80}}}}
	obj, err := BuildHTTPRoute(s, existing)
	if err != nil {
		t.Fatal(err)
	}
	hosts, found, _ := unstructured.NestedSlice(obj.Object, "spec", "hostnames")
	if !found || len(hosts) != 0 {
		t.Fatalf("hostnames = %v (found %v), want an explicit empty list", hosts, found)
	}
	// On create nothing is sent.
	obj, _ = BuildHTTPRoute(s, nil)
	if _, found, _ := unstructured.NestedSlice(obj.Object, "spec", "hostnames"); found {
		t.Fatal("empty hostnames sent on create")
	}
}

func TestBuildHTTPRouteClearsRulesOnEdit(t *testing.T) {
	existing := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
		"metadata": map[string]any{"name": "shop", "namespace": "demo"},
		"spec": map[string]any{
			"parentRefs": []any{map[string]any{"name": "public"}},
			"rules":      []any{map[string]any{"backendRefs": []any{map[string]any{"name": "shop", "port": int64(80)}}}},
		},
	}}
	s := HTTPRouteSpecFromObject(existing)
	s.Rules = nil
	obj, err := BuildHTTPRoute(s, existing)
	if err != nil {
		t.Fatal(err)
	}
	rules, found, _ := unstructured.NestedSlice(obj.Object, "spec", "rules")
	if !found || len(rules) != 0 {
		t.Fatalf("rules = %v (found %v), want an explicit empty list", rules, found)
	}
}

func TestBuildHTTPRouteSendsOnlyTheFieldsItEdits(t *testing.T) {
	existing := mustUnstructured(t, formRoute)
	_ = unstructured.SetNestedField(existing.Object, "All", "spec", "useDefaultGateways")
	u, err := BuildHTTPRoute(HTTPRouteSpecFromObject(existing), existing)
	if err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	for k := range spec {
		if k != "parentRefs" && k != "hostnames" && k != "rules" {
			t.Errorf("spec.%s sent: the form would co-own it under its field manager", k)
		}
	}
}

func TestBuildHTTPRouteKeepsWhatThePanelOwns(t *testing.T) {
	existing := mustUnstructured(t, formRoute)
	existing.SetLabels(map[string]string{"team": "web", "flux": "x"})
	existing.SetAnnotations(map[string]string{"external-dns.alpha.kubernetes.io/hostname": "a.example", "other": "y"})
	_ = unstructured.SetNestedField(existing.Object, "All", "spec", "useDefaultGateways")
	existing.SetManagedFields([]metav1.ManagedFieldsEntry{
		{Manager: "bayplan", Operation: metav1.ManagedFieldsOperationApply, FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{"f:team":{}},"f:annotations":{"f:external-dns.alpha.kubernetes.io/hostname":{}}},"f:spec":{"f:useDefaultGateways":{},"f:hostnames":{}}}`)}},
		{Manager: "flux", Operation: metav1.ManagedFieldsOperationApply, FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{"f:flux":{}}}}`)}},
	})
	u, err := BuildHTTPRoute(HTTPRouteSpecFromObject(existing), existing)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.GetLabels(); len(got) != 1 || got["team"] != "web" {
		t.Errorf("labels: %v (want only the panel's own)", got)
	}
	if got := u.GetAnnotations(); len(got) != 1 || got["external-dns.alpha.kubernetes.io/hostname"] != "a.example" {
		t.Errorf("annotations: %v", got)
	}
	if v, _, _ := unstructured.NestedString(u.Object, "spec", "useDefaultGateways"); v != "All" {
		t.Error("a spec field the panel owns was dropped")
	}
}

func TestOwnedPartKeepsOnlyThePanelsSubfields(t *testing.T) {
	v := map[string]any{"a": "mine", "b": "theirs", "nested": map[string]any{"x": 1, "y": 2}}
	set := map[string]any{"f:a": map[string]any{}, "f:nested": map[string]any{"f:x": map[string]any{}}}
	got := ownedPart(v, set).(map[string]any)
	if got["a"] != "mine" || got["b"] != nil {
		t.Fatalf("top level: %v", got)
	}
	if n := got["nested"].(map[string]any); n["x"] != 1 || n["y"] != nil {
		t.Fatalf("nested: %v", n)
	}
	if ownedPart([]any{1, 2}, set) == nil || ownedPart("s", nil) != "s" {
		t.Fatal("lists and scalars are taken whole")
	}
}

func TestClipTextKeepsRunesWhole(t *testing.T) {
	s := strings.Repeat("あ", 200) // 600 bytes
	got := clipText(s, 300)
	if !utf8.ValidString(got) || len(got) > 300+len("…") {
		t.Fatalf("cut inside a rune or too long: %d bytes", len(got))
	}
	if clipText("short", 300) != "short" {
		t.Fatal("short text changed")
	}
}

func TestValidateHTTPRouteMatchRules(t *testing.T) {
	base := func() HTTPRouteSpec {
		return HTTPRouteSpec{Namespace: "ns", Name: "r", Parents: []HTTPRouteParent{{Name: "gw"}},
			Rules: []HTTPRouteRule{{Source: -1, Matches: []HTTPRouteMatch{{PathType: "PathPrefix", PathValue: "/"}}, Backends: []HTTPRouteBackend{{Name: "svc", Port: 80}}}}}
	}
	for name, mut := range map[string]func(*HTTPRouteSpec){
		"double slash":  func(s *HTTPRouteSpec) { s.Rules[0].Matches[0].PathValue = "/a//b" },
		"dot dot":       func(s *HTTPRouteSpec) { s.Rules[0].Matches[0].PathValue = "/a/../b" },
		"encoded slash": func(s *HTTPRouteSpec) { s.Rules[0].Matches[0].PathValue = "/a%2Fb" },
		"duplicate header": func(s *HTTPRouteSpec) {
			s.Rules[0].Matches[0].Headers = []HTTPValueMatch{{Name: "X-Env", Value: "a"}, {Name: "x-env", Value: "b"}}
		},
		"bad header name": func(s *HTTPRouteSpec) { s.Rules[0].Matches[0].Headers = []HTTPValueMatch{{Name: "X Env", Value: "a"}} },
		"duplicate query": func(s *HTTPRouteSpec) {
			s.Rules[0].Matches[0].QueryParams = []HTTPValueMatch{{Name: "q", Value: "a"}, {Name: "q", Value: "b"}}
		},
	} {
		s := base()
		mut(&s)
		if err := ValidateHTTPRouteSpec(s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ValidateHTTPRouteSpec(base()); err != nil {
		t.Fatalf("a valid route refused: %v", err)
	}
}
