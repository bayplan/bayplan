package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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
	// Generation is the spec generation the form was opened on. An update is
	// built on that generation or refused: the rules' Source indexes point
	// into it, and applying them to a newer rules list would attach one
	// rule's filters to another. The generation, unlike the resourceVersion,
	// does not move when the gateway controller writes the route's status.
	Generation int64 `json:"generation,omitempty"`
	// ResourceVersion is informative only (kept for older clients).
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
		// An IP passes the DNS check but Gateway API forbids it.
		if errs := validation.IsDNS1123Subdomain(host); len(errs) > 0 || strings.Contains(host, "*") || net.ParseIP(host) != nil {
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
			// What the CRD's own rules refuse, said here with the rule number.
			if len(m.PathValue) > 1024 {
				return invalidRoute("rule %d: the path is longer than 1024 characters", n)
			}
			if m.PathType != "RegularExpression" {
				lower := strings.ToLower(m.PathValue)
				for _, bad := range []string{"//", "/./", "/../", "%2f", "#"} {
					if strings.Contains(lower, bad) || strings.HasSuffix(lower, "/..") || strings.HasSuffix(lower, "/.") {
						return invalidRoute("rule %d: the path %q may not contain //, /./, /../, %%2f or #", n, m.PathValue)
					}
				}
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
				if v.Value == "" {
					return invalidRoute("rule %d: the condition on %q needs a value", n, v.Name)
				}
			}
			// Each list is keyed by name (headers case-insensitively), and a
			// header name is an HTTP token.
			seenH, seenQ := map[string]bool{}, map[string]bool{}
			for _, v := range m.Headers {
				key := strings.ToLower(v.Name)
				if seenH[key] {
					return invalidRoute("rule %d: the header %q is matched twice", n, v.Name)
				}
				seenH[key] = true
				if !httpToken(v.Name) {
					return invalidRoute("rule %d: %q is not a valid header name", n, v.Name)
				}
			}
			for _, v := range m.QueryParams {
				if !httpToken(v.Name) {
					return invalidRoute("rule %d: %q is not a valid query parameter name", n, v.Name)
				}
				if seenQ[v.Name] {
					return invalidRoute("rule %d: the query parameter %q is matched twice", n, v.Name)
				}
				seenQ[v.Name] = true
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
	s := HTTPRouteSpec{Namespace: u.GetNamespace(), Name: u.GetName(), ResourceVersion: u.GetResourceVersion(), Generation: u.GetGeneration(), Parents: []HTTPRouteParent{}, Hostnames: []string{}, Rules: []HTTPRouteRule{}}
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
// top of their source rule (rules is an atomic list, replaced whole by a
// server-side apply, so each rule keeps what the form does not show).
// Labels, annotations and the other spec fields are sent only when the
// panel's field manager already owns them (panelOwned): the form applies as
// that manager, so they are neither deleted nor taken over from another
// manager, and the YAML editor can still remove what it set. Pure.
func BuildHTTPRoute(s HTTPRouteSpec, existing *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if err := ValidateHTTPRouteSpec(s); err != nil {
		return nil, err
	}
	spec := map[string]any{}
	var oldRules []any
	var keepLabels, keepAnnotations map[string]string
	if existing != nil {
		// What the panel's field manager already owns is sent again as it
		// is (panelOwned): the form applies as that manager, and leaving an
		// owned field out would delete it. Fields of other managers are not
		// sent, so they stay theirs and the YAML editor can still remove
		// what it set.
		ownLabels, ownAnnotations, ownSpec := panelOwned(existing)
		if old, ok, _ := unstructured.NestedMap(existing.Object, "spec"); ok {
			for k, v := range old {
				if set, own := ownSpec[k]; own && k != "parentRefs" && k != "hostnames" && k != "rules" {
					spec[k] = ownedPart(v, set)
				}
			}
		}
		keepLabels = pick(existing.GetLabels(), ownLabels)
		keepAnnotations = pick(existing.GetAnnotations(), ownAnnotations)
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
	if len(keepLabels) > 0 {
		u.SetLabels(keepLabels)
	}
	if len(keepAnnotations) > 0 {
		u.SetAnnotations(keepAnnotations)
	}
	return u, nil
}

// pick returns the entries of m whose keys are in keys.
func pick(m map[string]string, keys map[string]bool) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if keys[k] {
			out[k] = v
		}
	}
	return out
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

// BuildHTTPRouteFor builds the object of a form against the route as the
// cluster has it now, read live as the acting identity (the informer cache
// lags behind a route just written by someone else, and strips the
// managedFields BuildHTTPRoute reads): a create refuses an existing name, an
// update must be on the spec generation the form was opened on
// (ErrHTTPRouteChanged otherwise) and carries the live resourceVersion, so a change made by someone else in between
// fails with a conflict instead of being overwritten or mixed into the
// form's rules.
func (m *Manager) BuildHTTPRouteFor(ctx context.Context, id int64, s HTTPRouteSpec, create bool, actingUser, actingGroup string) (*unstructured.Unstructured, error) {
	existing, err := m.liveHTTPRoute(ctx, id, s.Namespace, s.Name, actingUser, actingGroup)
	switch {
	case err == nil && create:
		return nil, fmt.Errorf("%w: %s/%s", ErrHTTPRouteExists, s.Namespace, s.Name)
	case errors.Is(err, ErrResourceNotFound) && create:
		existing = nil
	case err != nil:
		return nil, err
	}
	if existing != nil && s.Generation == 0 {
		// A page from before the generation was sent (a tab open across
		// an upgrade) still has the resourceVersion it opened on.
		if s.ResourceVersion == "" {
			return nil, fmt.Errorf("%w: an update needs the generation the form was opened on", ErrInvalidHTTPRoute)
		}
		if s.ResourceVersion != existing.GetResourceVersion() {
			return nil, fmt.Errorf("%w: %s/%s", ErrHTTPRouteChanged, s.Namespace, s.Name)
		}
	} else if existing != nil && s.Generation != existing.GetGeneration() {
		return nil, fmt.Errorf("%w: %s/%s", ErrHTTPRouteChanged, s.Namespace, s.Name)
	}
	obj, err := BuildHTTPRoute(s, existing)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		// The live version: a change between this read and the apply still
		// fails with a conflict.
		obj.SetResourceVersion(existing.GetResourceVersion())
	}
	return obj, nil
}

// LiveHTTPRoute reads a route from the API server as the acting identity;
// ErrResourceNotFound when it does not exist.
func (m *Manager) LiveHTTPRoute(ctx context.Context, id int64, namespace, name, actingUser, actingGroup string) (*unstructured.Unstructured, error) {
	return m.liveHTTPRoute(ctx, id, namespace, name, actingUser, actingGroup)
}

// HTTPRouteOrigin is the origin (Flux owner, GitOps source) of a route read
// live, which the cache may not have yet.
func (m *Manager) HTTPRouteOrigin(id int64, u *unstructured.Unstructured) *Origin {
	// Not gated on the HTTPRoute informer: the origin comes from the live
	// object's own labels, which is the case the form falls back to while
	// that informer has not synced.
	conn, err := m.getConn(id)
	if err != nil || u == nil {
		return nil
	}
	return conn.originOf(m.originIndex(conn), u, GatewayGroup, "HTTPRoute")
}

func (m *Manager) liveHTTPRoute(ctx context.Context, id int64, namespace, name, actingUser, actingGroup string) (*unstructured.Unstructured, error) {
	conn, err := m.getConn(id)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(boundedConfig(conn.impersonatedRestConfig(actingUser, actingGroup)))
	if err != nil {
		return nil, fmt.Errorf("k8s: failed to create dynamic client: %w", err)
	}
	gvr := schema.GroupVersionResource{Group: GatewayGroup, Version: "v1", Resource: KindHTTPRoutes}
	u, err := dyn.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil, fmt.Errorf("%w: HTTPRoute %s/%s", ErrResourceNotFound, namespace, name)
	case err != nil:
		return nil, fmt.Errorf("k8s: failed to read the HTTPRoute %s/%s: %w", namespace, name, err)
	}
	return u, nil
}

// panelOwned lists what the panel's own field manager already owns on obj
// (an earlier apply from the YAML editor or the form): label and annotation
// keys, and top-level spec fields. The form applies as that same manager,
// so anything it owns and leaves out would be deleted; these are sent again
// as they are. What other managers own is not sent, so it stays theirs.
func panelOwned(obj *unstructured.Unstructured) (labels, annotations map[string]bool, spec map[string]map[string]any) {
	labels, annotations, spec = map[string]bool{}, map[string]bool{}, map[string]map[string]any{}
	for _, mf := range obj.GetManagedFields() {
		if mf.Manager != fieldManager || mf.Operation != metav1.ManagedFieldsOperationApply || mf.FieldsV1 == nil {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(mf.FieldsV1.Raw, &fields) != nil {
			continue
		}
		meta, _ := fields["f:metadata"].(map[string]any)
		for into, key := range map[*map[string]bool]string{&labels: "f:labels", &annotations: "f:annotations"} {
			set, _ := meta[key].(map[string]any)
			for k := range set {
				if name, ok := strings.CutPrefix(k, "f:"); ok {
					(*into)[name] = true
				}
			}
		}
		specFields, _ := fields["f:spec"].(map[string]any)
		for k, sub := range specFields {
			if name, ok := strings.CutPrefix(k, "f:"); ok {
				subMap, _ := sub.(map[string]any)
				spec[name] = subMap
			}
		}
	}
	return labels, annotations, spec
}

// ownedPart keeps, of a value, only what the field set (managedFields
// FieldsV1, "f:" keys) lists: an object the panel owns part of is sent
// with that part alone, so the apply does not make the panel co-own what
// another manager set beside it. An empty set means the whole value; lists
// and scalars are taken whole.
func ownedPart(value any, set map[string]any) any {
	obj, isMap := value.(map[string]any)
	if len(set) == 0 || !isMap {
		return value
	}
	out := map[string]any{}
	for k, sub := range set {
		name, ok := strings.CutPrefix(k, "f:")
		if !ok {
			continue
		}
		if v, present := obj[name]; present {
			subSet, _ := sub.(map[string]any)
			out[name] = ownedPart(v, subSet)
		}
	}
	return out
}

// httpToken: an RFC 7230 token, what a header name is made of.
func httpToken(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c)) {
			return false
		}
	}
	return true
}
