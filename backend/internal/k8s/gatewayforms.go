package k8s

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
)

// The HTTPRoute form: create and edit an HTTPRoute without writing YAML.
// HTTPRouteSpecFromObject reads an existing route into what the form edits and
// BuildHTTPRoute turns it back into the object; both are pure.
//
// Everything the form does not show is kept, which matters more here than for
// Flux: parentRefs, hostnames, rules and backendRefs are atomic lists in the
// Gateway API CRDs, so a server-side apply replaces each list whole. A rule
// therefore remembers which rule of the existing object it came from (Source)
// and is rebuilt on top of it: its filters, timeouts, retries, session
// persistence and name survive, and so do the filters of a backend that is
// still there. The form only owns matches, backends and their weights.

// HTTPRouteSpec is an HTTPRoute as the form sees it.
type HTTPRouteSpec struct {
	Namespace string            `json:"namespace"`
	Name      string            `json:"name"`
	Parents   []HTTPRouteParent `json:"parents"`
	Hostnames []string          `json:"hostnames"`
	Rules     []HTTPRouteRule   `json:"rules"`
	// ResourceVersion is the version the form was opened on. An update is
	// built on that version or refused: the rules' Source indexes point into
	// it, and applying them to a newer rules list would attach one rule's
	// filters to another.
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// HTTPRouteParent is a parentRef. Group and Kind empty mean a Gateway.
type HTTPRouteParent struct {
	Group       string `json:"group,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Namespace   string `json:"namespace,omitempty"` // empty = the route's
	Name        string `json:"name"`
	SectionName string `json:"sectionName,omitempty"`
	Port        int32  `json:"port,omitempty"`
}

// HTTPRouteRule is one rule. Source is the index of the rule of the existing
// object it edits (-1 for a new one); Kept lists, read-only, the fields of that
// rule the form keeps without showing them, so the UI can say so.
type HTTPRouteRule struct {
	Matches  []HTTPRouteMatch   `json:"matches"`
	Backends []HTTPRouteBackend `json:"backends"`
	Source   int                `json:"source"`
	Kept     []string           `json:"kept,omitempty"`
}

// HTTPRouteMatch is the whole HTTPRouteMatch of the API: path, method,
// headers and query parameters.
type HTTPRouteMatch struct {
	PathType    string           `json:"pathType,omitempty"` // PathPrefix (default) | Exact | RegularExpression
	PathValue   string           `json:"pathValue,omitempty"`
	Method      string           `json:"method,omitempty"`
	Headers     []HTTPValueMatch `json:"headers,omitempty"`
	QueryParams []HTTPValueMatch `json:"queryParams,omitempty"`
}

// HTTPValueMatch is a header or query parameter match.
type HTTPValueMatch struct {
	Type  string `json:"type,omitempty"` // Exact (default) | RegularExpression
	Name  string `json:"name"`
	Value string `json:"value"`
}

// HTTPRouteBackend is a backendRef. Group and Kind empty mean a Service; a
// backend of another kind (an operator's) is kept as it is.
type HTTPRouteBackend struct {
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Namespace string `json:"namespace,omitempty"` // empty = the route's
	Name      string `json:"name"`
	Port      int32  `json:"port,omitempty"`
	// Weight nil = the API's default (1). 0 sends no traffic: a backend kept
	// in the route but drained.
	Weight *int32 `json:"weight,omitempty"`
	// HasFilters: the backend carries filters the form keeps (read-only).
	HasFilters bool `json:"hasFilters,omitempty"`
}

// ErrInvalidHTTPRoute: the form has a field the API server would reject.
var ErrInvalidHTTPRoute = errors.New("invalid HTTPRoute")

func invalidRoute(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidHTTPRoute}, args...)...)
}

var (
	httpMethods     = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "DELETE": true, "CONNECT": true, "OPTIONS": true, "TRACE": true, "PATCH": true}
	pathMatchTypes  = map[string]bool{"PathPrefix": true, "Exact": true, "RegularExpression": true}
	valueMatchTypes = map[string]bool{"Exact": true, "RegularExpression": true}
)

// Limits of the CRD's schema (v1.x): checked here so the form says which
// field is wrong instead of relaying the API server's validation message.
const (
	maxParents   = 32
	maxHostnames = 16
	maxRules     = 16
	maxMatches   = 64
	maxBackends  = 16
	maxValueMs   = 16
)

// ValidateHTTPRouteSpec checks what the CRD's schema would and the form can
// say better. Pure.
func ValidateHTTPRouteSpec(s HTTPRouteSpec) error {
	if errs := validation.IsDNS1123Label(s.Namespace); len(errs) > 0 {
		return invalidRoute("namespace %q: %s", s.Namespace, strings.Join(errs, "; "))
	}
	if errs := validation.IsDNS1123Subdomain(s.Name); len(errs) > 0 {
		return invalidRoute("name %q: %s", s.Name, strings.Join(errs, "; "))
	}
	if len(s.Parents) == 0 {
		return invalidRoute("a route needs at least one Gateway")
	}
	if len(s.Parents) > maxParents || len(s.Hostnames) > maxHostnames || len(s.Rules) > maxRules {
		return invalidRoute("at most %d Gateways, %d hostnames and %d rules", maxParents, maxHostnames, maxRules)
	}
	for _, p := range s.Parents {
		if errs := validation.IsDNS1123Subdomain(p.Name); len(errs) > 0 {
			return invalidRoute("Gateway %q: %s", p.Name, strings.Join(errs, "; "))
		}
		if p.Namespace != "" {
			if errs := validation.IsDNS1123Label(p.Namespace); len(errs) > 0 {
				return invalidRoute("Gateway namespace %q: %s", p.Namespace, strings.Join(errs, "; "))
			}
		}
		if p.Port < 0 || p.Port > 65535 {
			return invalidRoute("Gateway %s: port %d out of range", p.Name, p.Port)
		}
	}
	for _, h := range s.Hostnames {
		host := strings.TrimPrefix(strings.ToLower(h), "*.")
		if errs := validation.IsDNS1123Subdomain(host); len(errs) > 0 || strings.Contains(host, "*") {
			return invalidRoute("hostname %q: a DNS name, optionally starting with *.", h)
		}
	}
	for i, r := range s.Rules {
		n := i + 1
		if len(r.Matches) > maxMatches {
			return invalidRoute("rule %d: at most %d matches", n, maxMatches)
		}
		for _, m := range r.Matches {
			if m.PathType != "" && !pathMatchTypes[m.PathType] {
				return invalidRoute("rule %d: unknown path match type %q", n, m.PathType)
			}
			if m.PathValue != "" && !strings.HasPrefix(m.PathValue, "/") && m.PathType != "RegularExpression" {
				return invalidRoute("rule %d: the path %q must start with /", n, m.PathValue)
			}
			if m.Method != "" && !httpMethods[m.Method] {
				return invalidRoute("rule %d: unknown method %q", n, m.Method)
			}
			if len(m.Headers) > maxValueMs || len(m.QueryParams) > maxValueMs {
				return invalidRoute("rule %d: at most %d headers and %d query parameters per match", n, maxValueMs, maxValueMs)
			}
			for _, v := range append(append([]HTTPValueMatch{}, m.Headers...), m.QueryParams...) {
				if strings.TrimSpace(v.Name) == "" {
					return invalidRoute("rule %d: a header or query parameter without a name", n)
				}
				if v.Type != "" && !valueMatchTypes[v.Type] {
					return invalidRoute("rule %d: unknown match type %q", n, v.Type)
				}
			}
		}
		if len(r.Backends) > maxBackends {
			return invalidRoute("rule %d: at most %d backends", n, maxBackends)
		}
		for _, b := range r.Backends {
			if errs := validation.IsDNS1123Subdomain(b.Name); len(errs) > 0 {
				return invalidRoute("rule %d: backend %q: %s", n, b.Name, strings.Join(errs, "; "))
			}
			if b.Namespace != "" {
				if errs := validation.IsDNS1123Label(b.Namespace); len(errs) > 0 {
					return invalidRoute("rule %d: backend namespace %q: %s", n, b.Namespace, strings.Join(errs, "; "))
				}
			}
			// A Service needs its port; another kind may not have one.
			if isServiceRef(b.Group, b.Kind) && (b.Port < 1 || b.Port > 65535) {
				return invalidRoute("rule %d: the Service %s needs a port (1-65535)", n, b.Name)
			}
			if b.Weight != nil && (*b.Weight < 0 || *b.Weight > 1000000) {
				return invalidRoute("rule %d: the weight of %s must be between 0 and 1000000", n, b.Name)
			}
		}
	}
	return nil
}

func isServiceRef(group, kind string) bool {
	return group == "" && (kind == "" || kind == "Service")
}

// HTTPRouteSpecFromObject reads an HTTPRoute into the form. Pure.
func HTTPRouteSpecFromObject(u *unstructured.Unstructured) HTTPRouteSpec {
	s := HTTPRouteSpec{Namespace: u.GetNamespace(), Name: u.GetName(), ResourceVersion: u.GetResourceVersion(), Parents: []HTTPRouteParent{}, Hostnames: []string{}, Rules: []HTTPRouteRule{}}
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	num := func(m map[string]any, k string) int32 { return jsonInt32(m[k]) }
	parents, _, _ := unstructured.NestedSlice(u.Object, "spec", "parentRefs")
	for _, p := range parents {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		hp := HTTPRouteParent{Group: str(pm, "group"), Kind: str(pm, "kind"), Namespace: str(pm, "namespace"), Name: str(pm, "name"), SectionName: str(pm, "sectionName"), Port: num(pm, "port")}
		// The defaults spelled out by the API server read as "a Gateway".
		if hp.Group == GatewayGroup && hp.Kind == "Gateway" {
			hp.Group, hp.Kind = "", ""
		}
		s.Parents = append(s.Parents, hp)
	}
	hosts, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "hostnames")
	s.Hostnames = append(s.Hostnames, hosts...)
	rules, _, _ := unstructured.NestedSlice(u.Object, "spec", "rules")
	for i, r := range rules {
		rm, ok := r.(map[string]any)
		if !ok {
			continue
		}
		rule := HTTPRouteRule{Source: i, Matches: []HTTPRouteMatch{}, Backends: []HTTPRouteBackend{}}
		for k := range rm {
			if k != "matches" && k != "backendRefs" {
				rule.Kept = append(rule.Kept, k)
			}
		}
		sort.Strings(rule.Kept)
		matches, _ := rm["matches"].([]any)
		for _, m := range matches {
			mm, ok := m.(map[string]any)
			if !ok {
				continue
			}
			hm := HTTPRouteMatch{Method: str(mm, "method")}
			if path, ok := mm["path"].(map[string]any); ok {
				hm.PathType, hm.PathValue = str(path, "type"), str(path, "value")
			}
			hm.Headers = valueMatches(mm["headers"])
			hm.QueryParams = valueMatches(mm["queryParams"])
			rule.Matches = append(rule.Matches, hm)
		}
		backends, _ := rm["backendRefs"].([]any)
		for _, b := range backends {
			bm, ok := b.(map[string]any)
			if !ok {
				continue
			}
			hb := HTTPRouteBackend{Group: str(bm, "group"), Kind: str(bm, "kind"), Namespace: str(bm, "namespace"), Name: str(bm, "name"), Port: num(bm, "port")}
			if hb.Group == "" && hb.Kind == "Service" {
				hb.Kind = ""
			}
			if _, ok := bm["weight"]; ok {
				w := num(bm, "weight")
				hb.Weight = &w
			}
			if f, ok := bm["filters"].([]any); ok && len(f) > 0 {
				hb.HasFilters = true
			}
			rule.Backends = append(rule.Backends, hb)
		}
		s.Rules = append(s.Rules, rule)
	}
	return s
}

// jsonInt32 reads a number of an unstructured object: int64 from the API
// server's decoder, float64 from plain JSON.
func jsonInt32(v any) int32 {
	switch n := v.(type) {
	case int64:
		return int32(n)
	case float64:
		return int32(n)
	case int32:
		return n
	case int:
		return int32(n)
	}
	return 0
}

func valueMatches(v any) []HTTPValueMatch {
	list, _ := v.([]any)
	var out []HTTPValueMatch
	for _, x := range list {
		m, ok := x.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := m["type"].(string)
		name, _ := m["name"].(string)
		value, _ := m["value"].(string)
		out = append(out, HTTPValueMatch{Type: typ, Name: name, Value: value})
	}
	return out
}

// BuildHTTPRoute turns the form into the object to apply. existing is the
// current route (nil when creating): the rules the form edits are rebuilt on
// top of their source rule, and the spec fields the form does not know are
// copied, so a server-side apply (which replaces the atomic lists whole)
// loses nothing. Metadata is never copied: labels and annotations stay owned
// by whoever set them. Pure.
func BuildHTTPRoute(s HTTPRouteSpec, existing *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if err := ValidateHTTPRouteSpec(s); err != nil {
		return nil, err
	}
	spec := map[string]any{}
	var oldRules []any
	if existing != nil {
		if old, ok, _ := unstructured.NestedMap(existing.Object, "spec"); ok {
			for k, v := range old {
				if k != "parentRefs" && k != "hostnames" && k != "rules" {
					spec[k] = v
				}
			}
		}
		oldRules, _, _ = unstructured.NestedSlice(existing.Object, "spec", "rules")
	}

	parents := make([]any, 0, len(s.Parents))
	for _, p := range s.Parents {
		pm := map[string]any{"name": p.Name}
		if p.Group != "" || p.Kind != "" {
			pm["group"], pm["kind"] = p.Group, p.Kind
		}
		if p.Namespace != "" && p.Namespace != s.Namespace {
			pm["namespace"] = p.Namespace
		}
		if p.SectionName != "" {
			pm["sectionName"] = p.SectionName
		}
		if p.Port != 0 {
			pm["port"] = int64(p.Port)
		}
		parents = append(parents, pm)
	}
	spec["parentRefs"] = parents
	// An empty list is sent when editing: hostnames is an atomic list, and
	// leaving it out would keep the ones another field manager (kubectl,
	// Flux) set, while the form reports them removed.
	if len(s.Hostnames) > 0 || existing != nil {
		hosts := make([]any, 0, len(s.Hostnames))
		for _, h := range s.Hostnames {
			hosts = append(hosts, strings.ToLower(h))
		}
		spec["hostnames"] = hosts
	}

	rules := make([]any, 0, len(s.Rules))
	for _, r := range s.Rules {
		rule := map[string]any{}
		var oldBackends []any
		if r.Source >= 0 && r.Source < len(oldRules) {
			if old, ok := oldRules[r.Source].(map[string]any); ok {
				for k, v := range old {
					if k != "matches" && k != "backendRefs" {
						rule[k] = v
					}
				}
				oldBackends, _ = old["backendRefs"].([]any)
			}
		}
		if len(r.Matches) > 0 {
			matches := make([]any, 0, len(r.Matches))
			for _, m := range r.Matches {
				matches = append(matches, buildMatch(m))
			}
			rule["matches"] = matches
		}
		if len(r.Backends) > 0 {
			backends := make([]any, 0, len(r.Backends))
			for _, b := range r.Backends {
				backends = append(backends, buildBackend(b, s.Namespace, oldBackends))
			}
			rule["backendRefs"] = backends
		}
		rules = append(rules, rule)
	}
	// Like hostnames: when editing, an empty list is sent so the atomic list
	// is taken over and emptied, not left to another field manager.
	if len(rules) > 0 || existing != nil {
		spec["rules"] = rules
	}

	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": GatewayGroup + "/v1",
		"kind":       "HTTPRoute",
		"metadata":   map[string]any{"name": s.Name, "namespace": s.Namespace},
		"spec":       spec,
	}}
	return u, nil
}

func buildMatch(m HTTPRouteMatch) map[string]any {
	out := map[string]any{}
	if m.PathValue != "" || m.PathType != "" {
		typ := m.PathType
		if typ == "" {
			typ = "PathPrefix"
		}
		value := m.PathValue
		if value == "" {
			value = "/"
		}
		out["path"] = map[string]any{"type": typ, "value": value}
	}
	if m.Method != "" {
		out["method"] = m.Method
	}
	values := func(list []HTTPValueMatch) []any {
		res := make([]any, 0, len(list))
		for _, v := range list {
			vm := map[string]any{"name": strings.TrimSpace(v.Name), "value": v.Value}
			if v.Type != "" && v.Type != "Exact" {
				vm["type"] = v.Type
			}
			res = append(res, vm)
		}
		return res
	}
	if len(m.Headers) > 0 {
		out["headers"] = values(m.Headers)
	}
	if len(m.QueryParams) > 0 {
		out["queryParams"] = values(m.QueryParams)
	}
	return out
}

// buildBackend writes a backendRef, keeping the filters of the same backend
// (same kind, namespace, name and port) in the source rule.
func buildBackend(b HTTPRouteBackend, routeNS string, old []any) map[string]any {
	out := map[string]any{"name": b.Name}
	if !isServiceRef(b.Group, b.Kind) {
		out["group"], out["kind"] = b.Group, b.Kind
	}
	ns := b.Namespace
	if ns == routeNS {
		ns = ""
	}
	if ns != "" {
		out["namespace"] = ns
	}
	if b.Port != 0 {
		out["port"] = int64(b.Port)
	}
	if b.Weight != nil {
		out["weight"] = int64(*b.Weight)
	}
	for _, o := range old {
		om, ok := o.(map[string]any)
		if !ok {
			continue
		}
		prev := HTTPRouteBackend{}
		prev.Group, _ = om["group"].(string)
		prev.Kind, _ = om["kind"].(string)
		prev.Namespace, _ = om["namespace"].(string)
		prev.Name, _ = om["name"].(string)
		prev.Port = jsonInt32(om["port"])
		if isServiceRef(prev.Group, prev.Kind) != isServiceRef(b.Group, b.Kind) || (!isServiceRef(b.Group, b.Kind) && (prev.Group != b.Group || prev.Kind != b.Kind)) {
			continue
		}
		prevNS := prev.Namespace
		if prevNS == routeNS {
			prevNS = ""
		}
		if prevNS == ns && prev.Name == b.Name && prev.Port == b.Port {
			if f, ok := om["filters"]; ok {
				out["filters"] = f
			}
			break
		}
	}
	return out
}

// HTTPRouteObject returns a route from the cache (a deep copy), with its origin.
func (m *Manager) HTTPRouteObject(id int64, namespace, name string) (*unstructured.Unstructured, *Origin, error) {
	conn, err := m.getOptionalConn(id, KindHTTPRoutes)
	if err != nil {
		return nil, nil, err
	}
	obj, err := conn.gatewayGet(KindHTTPRoutes, namespace, name)
	if err != nil {
		return nil, nil, err
	}
	u := obj.(*unstructured.Unstructured)
	return u.DeepCopy(), conn.originOf(m.originIndex(conn), u, GatewayGroup, "HTTPRoute"), nil
}

// ErrHTTPRouteExists: a create found a route with that name.
var ErrHTTPRouteExists = errors.New("k8s: the HTTPRoute already exists")

// ErrHTTPRouteChanged: the route changed since the form read it.
var ErrHTTPRouteChanged = errors.New("k8s: the HTTPRoute changed since the form was opened")

// BuildHTTPRouteFor builds the object of a form against the cluster's current
// state: a create refuses an existing name, an update must be on the version
// the form was opened on (ErrHTTPRouteChanged otherwise) and carries it, so a
// change made by someone else in between fails with a conflict instead of
// being overwritten or mixed into the form's rules.
func (m *Manager) BuildHTTPRouteFor(id int64, s HTTPRouteSpec, create bool) (*unstructured.Unstructured, error) {
	existing, _, err := m.HTTPRouteObject(id, s.Namespace, s.Name)
	switch {
	case err == nil && create:
		return nil, fmt.Errorf("%w: %s/%s", ErrHTTPRouteExists, s.Namespace, s.Name)
	case errors.Is(err, ErrResourceNotFound) && create:
		existing = nil
	case err != nil:
		return nil, err
	}
	if existing != nil && s.ResourceVersion != "" && s.ResourceVersion != existing.GetResourceVersion() {
		return nil, fmt.Errorf("%w: %s/%s", ErrHTTPRouteChanged, s.Namespace, s.Name)
	}
	obj, err := BuildHTTPRoute(s, existing)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		rv := s.ResourceVersion
		if rv == "" {
			rv = existing.GetResourceVersion()
		}
		obj.SetResourceVersion(rv)
	}
	return obj, nil
}

// CheckHTTPRouteFree asks the cluster itself, as the acting identity, whether
// a route with that name exists: the create check of BuildHTTPRouteFor only
// sees the informer cache, which lags behind a route just applied by someone
// else (another editor, kubectl, Flux), and the forced apply would take that
// route over. ErrHTTPRouteExists when it exists.
func (m *Manager) CheckHTTPRouteFree(ctx context.Context, id int64, namespace, name, actingUser, actingGroup string) error {
	conn, err := m.getConn(id)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(boundedConfig(conn.impersonatedRestConfig(actingUser, actingGroup)))
	if err != nil {
		return fmt.Errorf("k8s: failed to create dynamic client: %w", err)
	}
	gvr := schema.GroupVersionResource{Group: GatewayGroup, Version: "v1", Resource: KindHTTPRoutes}
	_, err = dyn.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		return fmt.Errorf("%w: %s/%s", ErrHTTPRouteExists, namespace, name)
	case apierrors.IsNotFound(err):
		return nil
	default:
		return fmt.Errorf("k8s: failed to check the HTTPRoute %s/%s: %w", namespace, name, err)
	}
}
