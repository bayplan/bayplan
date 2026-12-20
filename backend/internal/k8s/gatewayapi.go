package k8s

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
)

// Gateway API (gateway.networking.k8s.io): the successor of Ingress. Its types
// are CRDs that a cluster may or may not have, so they are read like Flux's,
// through dynamic informers started only when discovery finds them (see
// crdwatch.go). Only the standard channel's v1 types are supported:
// GatewayClass, Gateway, HTTPRoute and GRPCRoute, plus ReferenceGrant
// (v1beta1), which is read only to tell whether a route may point at a
// Service of another namespace. The experimental routes (TLS/TCP/UDP) are not.
//
// No dependency on the project's Go module: the few fields read here are
// decoded into the small local types below, which keeps the build light and
// does not tie Bayplan to a version of the CRDs.

// GatewayGroup is the API group of every Gateway API type.
const GatewayGroup = "gateway.networking.k8s.io"

// Path segments (and informer keys) of the Gateway API types. They join
// OptionalKinds in the API and the UI once the cluster serves them.
const (
	KindGatewayClasses  = "gatewayclasses"
	KindGateways        = "gateways"
	KindHTTPRoutes      = "httproutes"
	KindGRPCRoutes      = "grpcroutes"
	kindReferenceGrants = "referencegrants"
)

type gatewayKind struct {
	Resource   string
	Kind       string
	Version    string // the only version read: yamlKinds and apply use it
	Namespaced bool
	// Internal: read but not offered as a tab, a list route or a YAML view.
	Internal bool
}

var gatewayKinds = []gatewayKind{
	{Resource: KindGatewayClasses, Kind: "GatewayClass", Version: "v1"},
	{Resource: KindGateways, Kind: "Gateway", Version: "v1", Namespaced: true},
	{Resource: KindHTTPRoutes, Kind: "HTTPRoute", Version: "v1", Namespaced: true},
	{Resource: KindGRPCRoutes, Kind: "GRPCRoute", Version: "v1", Namespaced: true},
	{Resource: kindReferenceGrants, Kind: "ReferenceGrant", Version: "v1beta1", Namespaced: true, Internal: true},
}

func gatewayKindFor(resource string) (gatewayKind, bool) {
	for _, k := range gatewayKinds {
		if k.Resource == resource {
			return k, true
		}
	}
	return gatewayKind{}, false
}

// GatewayKinds lists the public Gateway API types (path segments).
func GatewayKinds() []string {
	var out []string
	for _, k := range gatewayKinds {
		if !k.Internal {
			out = append(out, k.Resource)
		}
	}
	return out
}

func isGatewayKind(resource string) bool {
	_, ok := gatewayKindFor(resource)
	return ok
}

func gatewayResources() []crdResource {
	out := make([]crdResource, 0, len(gatewayKinds))
	for _, k := range gatewayKinds {
		out = append(out, crdResource{Group: GatewayGroup, Resource: k.Resource})
	}
	return out
}

// gatewayLoop keeps the Gateway API informers in step with the cluster (see
// crdLoop). A cluster whose CRDs predate v1 (served only as v1beta1) is
// treated as not having them: pickGVRs would read the older version, but the
// YAML, delete and apply paths name v1.
func (m *Manager) gatewayLoop(conn *clusterConn) {
	m.crdLoop(conn, crdWatch{name: "gateway api", wanted: gatewayResources(), state: &conn.gateway, checked: &conn.gatewayChecked, kick: conn.gatewayKick, filter: keepGatewayVersions, waitPartial: true})
}

// keepGatewayVersions drops the types discovery found in a version other than
// the one Bayplan reads, and everything when there is no Gateway left (a
// cluster with ReferenceGrant alone has no Gateway API to show). Pure.
func keepGatewayVersions(gvrs map[string]schemaGVR) map[string]schemaGVR {
	out := map[string]schemaGVR{}
	for res, gvr := range gvrs {
		// ReferenceGrant is only read, never written by its version: any
		// served one will do (it may graduate to v1).
		if k, ok := gatewayKindFor(res); ok && (gvr.Version == k.Version || k.Internal) {
			out[res] = gvr
		}
	}
	if _, ok := out[KindGateways]; !ok {
		return map[string]schemaGVR{}
	}
	return out
}

// GatewayAPIInstalled says whether the cluster serves the Gateway API. It
// drives the tabs in the UI.
func (m *Manager) GatewayAPIInstalled(id int64) bool {
	conn, err := m.getConn(id)
	if err != nil {
		return false
	}
	return conn.gateway.Load() != nil
}

// KickGateway runs the Gateway API discovery now (after its CRDs were
// applied through the panel) instead of at the next tick, and a few times
// more over the next half minute: the API server publishes new CRDs in
// discovery only once they are established, a moment after the apply.
func (m *Manager) KickGateway(id int64) {
	conn, err := m.getConn(id)
	if err != nil {
		return
	}
	kick := func() {
		select {
		case conn.gatewayKick <- struct{}{}:
		default:
		}
	}
	kick()
	go func() {
		for _, d := range []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second} {
			select {
			case <-conn.stopCh:
				return
			case <-time.After(d):
				kick()
			}
		}
	}()
}

// IssueScope is one kind and reason of issues.
type IssueScope struct {
	Kind, Reason string
}

// GatewayReasonsUnknown lists the Gateway API issues (kind and reason) whose
// source the panel cannot read right now, so the notification engine keeps
// those open instead of resolving them: all of them until the first
// discovery answered; afterwards only those of a kind whose informer has not
// synced (a type the technical SA cannot list freezes its own issues, not
// every Gateway API one). A kind the cluster does not serve is known (none).
func (m *Manager) GatewayReasonsUnknown(id int64) []IssueScope {
	routeReasons := []string{ReasonRouteNotAccepted, ReasonRouteRefsNotResolved}
	scopes := func(kind string, reasons ...string) []IssueScope {
		out := make([]IssueScope, 0, len(reasons))
		for _, r := range reasons {
			out = append(out, IssueScope{Kind: kind, Reason: r})
		}
		return out
	}
	all := append(append(scopes("Gateway", ReasonGatewayNotProgrammed), scopes("HTTPRoute", routeReasons...)...), scopes("GRPCRoute", routeReasons...)...)
	conn, err := m.getConn(id)
	if err != nil || !conn.gatewayChecked.Load() {
		return all
	}
	st := conn.gateway.Load()
	if st == nil {
		return nil
	}
	known := func(res string) bool {
		inf, served := st.informers[res]
		return !served || inf.HasSynced()
	}
	var out []IssueScope
	if !known(KindGateways) {
		out = append(out, scopes("Gateway", ReasonGatewayNotProgrammed)...)
	}
	if !known(KindHTTPRoutes) {
		out = append(out, scopes("HTTPRoute", routeReasons...)...)
	}
	if !known(KindGRPCRoutes) {
		out = append(out, scopes("GRPCRoute", routeReasons...)...)
	}
	return out
}

// gatewayInformer returns the informer of one Gateway API type, or an
// ErrInformerNotSynced error (503 in the API) saying why it cannot be read.
func (c *clusterConn) gatewayInformer(resource string) (cache.SharedIndexInformer, error) {
	st := c.gateway.Load()
	if st == nil {
		return nil, fmt.Errorf("%w: %s: the cluster does not serve the Gateway API (%s/v1)", ErrInformerNotSynced, resource, GatewayGroup)
	}
	inf, ok := st.informers[resource]
	if !ok {
		return nil, fmt.Errorf("%w: %s: the cluster's Gateway API does not include this type", ErrInformerNotSynced, resource)
	}
	if !inf.HasSynced() {
		if msg := st.kindError(resource); msg != "" {
			return nil, fmt.Errorf("%w: %s: %s", ErrInformerNotSynced, resource, msg)
		}
		return nil, fmt.Errorf("%w: %s", ErrInformerNotSynced, resource)
	}
	return inf, nil
}

// gatewayGet reads one cached object (YAML view, tags, Flux guard).
func (c *clusterConn) gatewayGet(resource, namespace, name string) (runtime.Object, error) {
	inf, err := c.gatewayInformer(resource)
	if err != nil {
		return nil, err
	}
	key := name
	if namespace != "" {
		key = namespace + "/" + name
	}
	obj, exists, err := inf.GetStore().GetByKey(key)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrResourceNotFound
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, ErrResourceNotFound
	}
	return u, nil
}

// gatewayList returns the cached objects of a type, all namespaces.
func (c *clusterConn) gatewayList(resource string) ([]runtime.Object, error) {
	inf, err := c.gatewayInformer(resource)
	if err != nil {
		return nil, err
	}
	items := listUnstructured(inf, nil)
	out := make([]runtime.Object, 0, len(items))
	for _, u := range items {
		out = append(out, u)
	}
	return out, nil
}

// --- Local types: only the fields Bayplan reads -----------------------------

type gwCondition struct {
	Type               string      `json:"type"`
	Status             string      `json:"status"`
	Reason             string      `json:"reason,omitempty"`
	Message            string      `json:"message,omitempty"`
	LastTransitionTime metav1.Time `json:"lastTransitionTime,omitempty"`
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
}

type gwParentRef struct {
	Group       *string `json:"group,omitempty"`
	Kind        *string `json:"kind,omitempty"`
	Namespace   *string `json:"namespace,omitempty"`
	Name        string  `json:"name"`
	SectionName *string `json:"sectionName,omitempty"`
	Port        *int32  `json:"port,omitempty"`
}

type gwBackendRef struct {
	Group     *string `json:"group,omitempty"`
	Kind      *string `json:"kind,omitempty"`
	Namespace *string `json:"namespace,omitempty"`
	Name      string  `json:"name"`
	Port      *int32  `json:"port,omitempty"`
	Weight    *int32  `json:"weight,omitempty"`
}

type gwRule struct {
	// Matches are kept raw: HTTP and gRPC matches have different shapes.
	Matches     []json.RawMessage `json:"matches,omitempty"`
	BackendRefs []gwBackendRef    `json:"backendRefs,omitempty"`
}

type gwRoute struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		ParentRefs []gwParentRef `json:"parentRefs,omitempty"`
		Hostnames  []string      `json:"hostnames,omitempty"`
		Rules      []gwRule      `json:"rules,omitempty"`
	} `json:"spec"`
	Status struct {
		Parents []struct {
			ParentRef      gwParentRef   `json:"parentRef"`
			ControllerName string        `json:"controllerName"`
			Conditions     []gwCondition `json:"conditions,omitempty"`
		} `json:"parents,omitempty"`
	} `json:"status"`
}

type gwListener struct {
	Name     string  `json:"name"`
	Hostname *string `json:"hostname,omitempty"`
	Port     int32   `json:"port"`
	Protocol string  `json:"protocol"`
	TLS      *struct {
		Mode *string `json:"mode,omitempty"`
	} `json:"tls,omitempty"`
}

type gwGateway struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		GatewayClassName string       `json:"gatewayClassName"`
		Listeners        []gwListener `json:"listeners,omitempty"`
	} `json:"spec"`
	Status struct {
		Addresses []struct {
			Value string `json:"value"`
		} `json:"addresses,omitempty"`
		Conditions []gwCondition `json:"conditions,omitempty"`
		Listeners  []struct {
			Name           string        `json:"name"`
			AttachedRoutes int32         `json:"attachedRoutes"`
			Conditions     []gwCondition `json:"conditions,omitempty"`
		} `json:"listeners,omitempty"`
	} `json:"status"`
}

type gwClass struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		ControllerName string  `json:"controllerName"`
		Description    *string `json:"description,omitempty"`
	} `json:"spec"`
	Status struct {
		Conditions []gwCondition `json:"conditions,omitempty"`
	} `json:"status"`
}

type gwReferenceGrant struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              struct {
		From []struct {
			Group     string `json:"group"`
			Kind      string `json:"kind"`
			Namespace string `json:"namespace"`
		} `json:"from"`
		To []struct {
			Group string  `json:"group"`
			Kind  string  `json:"kind"`
			Name  *string `json:"name,omitempty"`
		} `json:"to"`
	} `json:"spec"`
}

// decodeGW turns a cached object into one of the local types. JSON rather than
// the unstructured converter because the raw matches must survive. A field
// with an unexpected shape leaves the object half-read, never a panic.
func decodeGW(u *unstructured.Unstructured, into any) error {
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

func deref[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}

func findCondition(conds []gwCondition, typ string) *gwCondition {
	for i := range conds {
		if conds[i].Type == typ {
			return &conds[i]
		}
	}
	return nil
}

// condStatus is a condition's status, "Unknown" when it is absent: a type
// nobody (no controller) processed yet.
func condStatus(conds []gwCondition, typ string) string {
	if c := findCondition(conds, typ); c != nil && c.Status != "" {
		return c.Status
	}
	return "Unknown"
}

// parentIsGateway says whether a parentRef points at a Gateway (the defaults
// of group and kind are the Gateway's).
func parentIsGateway(p gwParentRef) bool {
	return deref(p.Group, GatewayGroup) == GatewayGroup && deref(p.Kind, "Gateway") == "Gateway"
}

// backendIsService says whether a backendRef points at a core Service (the
// default when group and kind are omitted).
func backendIsService(b gwBackendRef) bool {
	return deref(b.Group, "") == "" && deref(b.Kind, "Service") == "Service"
}

// --- Summaries (the tabs) ---------------------------------------------------

// GatewayClassSummary is a row of the GatewayClasses tab.
type GatewayClassSummary struct {
	Name        string    `json:"name"`
	Controller  string    `json:"controller"`
	Description string    `json:"description,omitempty"`
	Accepted    string    `json:"accepted"` // True | False | Unknown
	Reason      string    `json:"reason,omitempty"`
	Message     string    `json:"message,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	Origin      *Origin   `json:"origin,omitempty"`
}

// GatewaySummary is a row of the Gateways tab.
type GatewaySummary struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Class     string `json:"class"`
	// Listeners: "name PROTOCOL:port host" (host "*" when it has none).
	Listeners      []string  `json:"listeners"`
	Addresses      []string  `json:"addresses"`
	AttachedRoutes int       `json:"attachedRoutes"`
	Accepted       string    `json:"accepted"`
	Programmed     string    `json:"programmed"`
	Reason         string    `json:"reason,omitempty"`
	Message        string    `json:"message,omitempty"`
	CreatedAt      time.Time `json:"createdAt"`
	Origin         *Origin   `json:"origin,omitempty"`
}

// RouteParentStatus is how one parent (Gateway) sees a route.
type RouteParentStatus struct {
	// Parent: "namespace/name" plus "/section" when the route targets one listener.
	Parent       string `json:"parent"`
	Accepted     string `json:"accepted"`
	ResolvedRefs string `json:"resolvedRefs"`
	Reason       string `json:"reason,omitempty"`
	Message      string `json:"message,omitempty"`
}

// RouteSummary is a row of the HTTPRoutes and GRPCRoutes tabs.
type RouteSummary struct {
	Kind      string   `json:"kind"` // HTTPRoute | GRPCRoute
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	Hostnames []string `json:"hostnames"`
	// Rules: one line per rule, "match -> backend:port (weight%)…".
	Rules     []string            `json:"rules"`
	Parents   []RouteParentStatus `json:"parents"`
	CreatedAt time.Time           `json:"createdAt"`
	Origin    *Origin             `json:"origin,omitempty"`
}

// SummarizeGatewayClass is pure (gatewayapi_test.go).
func SummarizeGatewayClass(u *unstructured.Unstructured) GatewayClassSummary {
	var c gwClass
	_ = decodeGW(u, &c)
	s := GatewayClassSummary{Name: u.GetName(), Controller: c.Spec.ControllerName, Description: deref(c.Spec.Description, ""),
		Accepted: condStatus(currentConditions(c.Status.Conditions, u.GetGeneration()), "Accepted"), CreatedAt: u.GetCreationTimestamp().Time}
	if cond := findCondition(currentConditions(c.Status.Conditions, u.GetGeneration()), "Accepted"); cond != nil && cond.Status != "True" {
		s.Reason, s.Message = cond.Reason, cond.Message
	}
	return s
}

// SummarizeGateway is pure (gatewayapi_test.go).
func SummarizeGateway(u *unstructured.Unstructured) GatewaySummary {
	var g gwGateway
	_ = decodeGW(u, &g)
	s := GatewaySummary{Name: u.GetName(), Namespace: u.GetNamespace(), Class: g.Spec.GatewayClassName,
		Listeners: []string{}, Addresses: []string{}, CreatedAt: u.GetCreationTimestamp().Time,
		Accepted: condStatus(currentConditions(g.Status.Conditions, u.GetGeneration()), "Accepted"), Programmed: condStatus(currentConditions(g.Status.Conditions, u.GetGeneration()), "Programmed")}
	for _, l := range g.Spec.Listeners {
		line := fmt.Sprintf("%s %s:%d %s", l.Name, l.Protocol, l.Port, deref(l.Hostname, "*"))
		if l.TLS != nil && deref(l.TLS.Mode, "Terminate") == "Passthrough" {
			line += " (passthrough)"
		}
		s.Listeners = append(s.Listeners, line)
	}
	for _, a := range g.Status.Addresses {
		if a.Value != "" {
			s.Addresses = append(s.Addresses, a.Value)
		}
	}
	for _, l := range g.Status.Listeners {
		s.AttachedRoutes += int(l.AttachedRoutes)
	}
	// The reason shown is the first condition that is not True: Accepted
	// explains a wrong spec, Programmed a controller that could not apply it.
	for _, typ := range []string{"Accepted", "Programmed"} {
		if cond := findCondition(currentConditions(g.Status.Conditions, u.GetGeneration()), typ); cond != nil && cond.Status != "True" {
			s.Reason, s.Message = cond.Reason, cond.Message
			break
		}
	}
	return s
}

// SummarizeRoute is pure (gatewayapi_test.go).
func SummarizeRoute(kind string, u *unstructured.Unstructured) RouteSummary {
	var r gwRoute
	_ = decodeGW(u, &r)
	s := RouteSummary{Kind: kind, Name: u.GetName(), Namespace: u.GetNamespace(), Hostnames: []string{}, Rules: []string{}, Parents: []RouteParentStatus{}, CreatedAt: u.GetCreationTimestamp().Time}
	s.Hostnames = append(s.Hostnames, r.Spec.Hostnames...)
	for _, rule := range r.Spec.Rules {
		s.Rules = append(s.Rules, ruleLine(kind, u.GetNamespace(), rule))
	}
	for _, p := range r.Spec.ParentRefs {
		ps := RouteParentStatus{Parent: parentLabel(p, u.GetNamespace()), Accepted: "Unknown", ResolvedRefs: "Unknown"}
		for _, st := range r.Status.Parents {
			if !sameParent(st.ParentRef, p, u.GetNamespace()) {
				continue
			}
			// Same view as RouteIssue: a condition for an older spec is
			// pending (Unknown), not the route's state.
			conds := currentConditions(st.Conditions, u.GetGeneration())
			ps.Accepted = condStatus(conds, "Accepted")
			ps.ResolvedRefs = condStatus(conds, "ResolvedRefs")
			for _, typ := range []string{"Accepted", "ResolvedRefs"} {
				if cond := findCondition(conds, typ); cond != nil && cond.Status == "False" {
					ps.Reason, ps.Message = cond.Reason, cond.Message
					break
				}
			}
			break
		}
		s.Parents = append(s.Parents, ps)
	}
	return s
}

func parentLabel(p gwParentRef, routeNS string) string {
	out := deref(p.Namespace, routeNS) + "/" + p.Name
	if !parentIsGateway(p) {
		out = deref(p.Kind, "Gateway") + " " + out
	}
	if p.SectionName != nil && *p.SectionName != "" {
		out += "/" + *p.SectionName
	}
	return out
}

func sameParent(a, b gwParentRef, routeNS string) bool {
	return deref(a.Group, GatewayGroup) == deref(b.Group, GatewayGroup) &&
		deref(a.Kind, "Gateway") == deref(b.Kind, "Gateway") &&
		deref(a.Namespace, routeNS) == deref(b.Namespace, routeNS) &&
		a.Name == b.Name && deref(a.SectionName, "") == deref(b.SectionName, "") &&
		derefPort(a.Port) == derefPort(b.Port)
}

// derefPort: an unset parentRef port is 0 (any listener).
func derefPort(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}

// ruleLine renders a rule as "match, match -> svc:port (90%), svc2:port (10%)".
func ruleLine(kind, routeNS string, rule gwRule) string {
	var matches []string
	for _, raw := range rule.Matches {
		if m := matchLabel(kind, raw); m != "" {
			matches = append(matches, m)
		}
	}
	match := "*"
	if len(matches) > 0 {
		match = strings.Join(matches, ", ")
	}
	total := int32(0)
	for _, b := range rule.BackendRefs {
		total += deref(b.Weight, 1)
	}
	var backends []string
	for _, b := range rule.BackendRefs {
		name := b.Name
		if ns := deref(b.Namespace, routeNS); ns != routeNS {
			name = ns + "/" + name
		}
		if !backendIsService(b) {
			name = deref(b.Kind, "Service") + " " + name
		}
		if b.Port != nil {
			name += fmt.Sprintf(":%d", *b.Port)
		}
		if len(rule.BackendRefs) > 1 && total > 0 {
			name += fmt.Sprintf(" (%d%%)", deref(b.Weight, 1)*100/total)
		}
		backends = append(backends, name)
	}
	if len(backends) == 0 {
		return match + " -> (no backend)"
	}
	return match + " -> " + strings.Join(backends, ", ")
}

// matchLabel renders one HTTP or gRPC match. HTTP: "GET PathPrefix /api
// [header]"; gRPC: "service/method".
func matchLabel(kind string, raw json.RawMessage) string {
	if kind == "GRPCRoute" {
		var m struct {
			Method *struct {
				Service *string `json:"service"`
				Method  *string `json:"method"`
			} `json:"method"`
			Headers []struct{} `json:"headers"`
		}
		if json.Unmarshal(raw, &m) != nil {
			return ""
		}
		out := "*"
		if m.Method != nil {
			out = deref(m.Method.Service, "*") + "/" + deref(m.Method.Method, "*")
		}
		if len(m.Headers) > 0 {
			out += fmt.Sprintf(" [+%d headers]", len(m.Headers))
		}
		return out
	}
	var m struct {
		Path *struct {
			Type  *string `json:"type"`
			Value *string `json:"value"`
		} `json:"path"`
		Method      *string    `json:"method"`
		Headers     []struct{} `json:"headers"`
		QueryParams []struct{} `json:"queryParams"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	var parts []string
	if m.Method != nil {
		parts = append(parts, *m.Method)
	}
	path := "/"
	pathType := "PathPrefix"
	if m.Path != nil {
		path = deref(m.Path.Value, "/")
		pathType = deref(m.Path.Type, "PathPrefix")
	}
	if pathType == "PathPrefix" {
		parts = append(parts, path)
	} else {
		parts = append(parts, pathType+" "+path)
	}
	if n := len(m.Headers) + len(m.QueryParams); n > 0 {
		parts = append(parts, fmt.Sprintf("[+%d conditions]", n))
	}
	return strings.Join(parts, " ")
}

func sortByNamespaceName[T any](items []T, key func(T) (string, string)) {
	sort.Slice(items, func(i, j int) bool {
		ni, ai := key(items[i])
		nj, aj := key(items[j])
		if ni != nj {
			return ni < nj
		}
		return ai < aj
	})
}

// ListGatewayClasses is GET /api/clusters/{id}/gatewayclasses.
func (m *Manager) ListGatewayClasses(id int64) ([]GatewayClassSummary, error) {
	conn, err := m.getOptionalConn(id, KindGatewayClasses)
	if err != nil {
		return nil, err
	}
	inf, err := conn.gatewayInformer(KindGatewayClasses)
	if err != nil {
		return nil, err
	}
	idx := m.originIndex(conn)
	out := []GatewayClassSummary{}
	for _, u := range listUnstructured(inf, nil) {
		s := SummarizeGatewayClass(u)
		s.Origin = conn.originOf(idx, u, GatewayGroup, "GatewayClass")
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ListGateways is GET /api/clusters/{id}/gateways.
func (m *Manager) ListGateways(id int64, namespaces []string) ([]GatewaySummary, error) {
	conn, err := m.getOptionalConn(id, KindGateways)
	if err != nil {
		return nil, err
	}
	inf, err := conn.gatewayInformer(KindGateways)
	if err != nil {
		return nil, err
	}
	idx := m.originIndex(conn)
	out := []GatewaySummary{}
	for _, u := range listUnstructured(inf, namespaces) {
		s := SummarizeGateway(u)
		s.Origin = conn.originOf(idx, u, GatewayGroup, "Gateway")
		out = append(out, s)
	}
	sortByNamespaceName(out, func(s GatewaySummary) (string, string) { return s.Namespace, s.Name })
	return out, nil
}

// ListHTTPRoutes is GET /api/clusters/{id}/httproutes.
func (m *Manager) ListHTTPRoutes(id int64, namespaces []string) ([]RouteSummary, error) {
	return m.listRoutes(id, KindHTTPRoutes, "HTTPRoute", namespaces)
}

// ListGRPCRoutes is GET /api/clusters/{id}/grpcroutes.
func (m *Manager) ListGRPCRoutes(id int64, namespaces []string) ([]RouteSummary, error) {
	return m.listRoutes(id, KindGRPCRoutes, "GRPCRoute", namespaces)
}

func (m *Manager) listRoutes(id int64, resource, kind string, namespaces []string) ([]RouteSummary, error) {
	conn, err := m.getOptionalConn(id, resource)
	if err != nil {
		return nil, err
	}
	inf, err := conn.gatewayInformer(resource)
	if err != nil {
		return nil, err
	}
	idx := m.originIndex(conn)
	out := []RouteSummary{}
	for _, u := range listUnstructured(inf, namespaces) {
		s := SummarizeRoute(kind, u)
		s.Origin = conn.originOf(idx, u, GatewayGroup, kind)
		out = append(out, s)
	}
	sortByNamespaceName(out, func(s RouteSummary) (string, string) { return s.Namespace, s.Name })
	return out, nil
}

// --- Needs attention ------------------------------------------------------

// Reasons of the Gateway API issues (also topology node reasons).
const (
	ReasonGatewayNotProgrammed = "GatewayNotProgrammed"
	ReasonRouteNotAccepted     = "RouteNotAccepted"
	ReasonRouteRefsNotResolved = "RouteRefsNotResolved"
)

// clipDetail bounds a controller message: some quote whole objects.
func clipDetail(reason, msg string) string {
	detail := msg
	if reason != "" {
		detail = reason + ": " + msg
	}
	return strings.TrimSuffix(clipText(detail, 300), ": ")
}

// clipText cuts s to at most n bytes on a rune boundary, marking the cut:
// a byte slice could end in the middle of a multibyte character.
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// GatewayIssue returns the issue of a Gateway, or nil. Only an explicit False
// counts: Unknown is "no controller processed it yet", which right after
// creating it is normal, and a class without a controller shows in its tab.
// Pure (gatewayapi_test.go).
func GatewayIssue(u *unstructured.Unstructured) *Issue {
	var g gwGateway
	if decodeGW(u, &g) != nil {
		return nil
	}
	for _, typ := range []string{"Accepted", "Programmed"} {
		cond := findCondition(currentConditions(g.Status.Conditions, u.GetGeneration()), typ)
		if cond == nil || cond.Status != "False" {
			continue
		}
		return &Issue{Severity: SeverityWarning, Kind: "Gateway", Namespace: u.GetNamespace(), Name: u.GetName(),
			Reason: ReasonGatewayNotProgrammed, Detail: clipDetail(cond.Reason, cond.Message), Since: cond.LastTransitionTime.Time}
	}
	return nil
}

// RouteIssue returns the issue of an HTTPRoute or GRPCRoute, or nil: a parent
// that refused it (Accepted=False: hostname that matches no listener,
// namespace not allowed…) or references it cannot resolve (ResolvedRefs=False:
// a Service that does not exist, another namespace without ReferenceGrant).
// Traffic for that rule is not served, which no pod or Service status shows.
// Pure (gatewayapi_test.go).
func RouteIssue(kind string, u *unstructured.Unstructured) *Issue {
	var r gwRoute
	if decodeGW(u, &r) != nil {
		return nil
	}
	for _, p := range r.Status.Parents {
		// A parent the spec no longer names keeps its status entry until its
		// controller clears it (some never do): not a problem of the route.
		if !parentInSpec(p.ParentRef, r.Spec.ParentRefs, u.GetNamespace()) {
			continue
		}
		for _, c := range []struct{ typ, reason string }{{"Accepted", ReasonRouteNotAccepted}, {"ResolvedRefs", ReasonRouteRefsNotResolved}} {
			cond := findCondition(currentConditions(p.Conditions, u.GetGeneration()), c.typ)
			if cond == nil || cond.Status != "False" {
				continue
			}
			return &Issue{Severity: SeverityWarning, Kind: kind, Namespace: u.GetNamespace(), Name: u.GetName(),
				Reason: c.reason, Detail: clipDetail(cond.Reason, cond.Message), Since: cond.LastTransitionTime.Time}
		}
	}
	return nil
}

// gatewayPending says whether an object's problem is only pending: a False
// condition written for an older spec, which the controller has not looked
// at again yet. Such an object raises no issue, but one it already had is
// kept open (not "resolved" by an edit that may not fix anything).
func gatewayPending(kind string, u *unstructured.Unstructured) bool {
	stale := func(conds []gwCondition, types ...string) bool {
		for _, t := range types {
			if c := findCondition(conds, t); c != nil && c.Status == "False" && c.ObservedGeneration != 0 && c.ObservedGeneration < u.GetGeneration() {
				return true
			}
		}
		return false
	}
	if kind == "Gateway" {
		var g gwGateway
		return decodeGW(u, &g) == nil && stale(g.Status.Conditions, "Accepted", "Programmed")
	}
	var r gwRoute
	if decodeGW(u, &r) != nil {
		return false
	}
	for _, p := range r.Status.Parents {
		if parentInSpec(p.ParentRef, r.Spec.ParentRefs, u.GetNamespace()) && stale(p.Conditions, "Accepted", "ResolvedRefs") {
			return true
		}
	}
	return false
}

// PendingObject names one object whose problem is pending.
type PendingObject struct {
	Kind, Namespace, Name string
}

// GatewayPending lists the Gateway API objects whose problem is pending
// (gatewayPending): the notification engine keeps their open issues.
func (m *Manager) GatewayPending(id int64) []PendingObject {
	conn, err := m.getConn(id)
	if err != nil {
		return nil
	}
	st := conn.gateway.Load()
	if st == nil {
		return nil
	}
	var out []PendingObject
	for _, k := range gatewayKinds {
		if k.Internal {
			continue
		}
		inf, ok := st.informers[k.Resource]
		if !ok || !inf.HasSynced() {
			continue
		}
		for _, u := range listUnstructured(inf, nil) {
			if gatewayPending(k.Kind, u) {
				out = append(out, PendingObject{Kind: k.Kind, Namespace: u.GetNamespace(), Name: u.GetName()})
			}
		}
	}
	return out
}

// currentConditions drops the conditions a controller wrote for an older
// spec (observedGeneration below the object's generation): until it looks
// at the current one, they say nothing about it.
func currentConditions(conds []gwCondition, generation int64) []gwCondition {
	out := make([]gwCondition, 0, len(conds))
	for _, c := range conds {
		if c.ObservedGeneration == 0 || c.ObservedGeneration >= generation {
			out = append(out, c)
		}
	}
	return out
}

// parentInSpec says whether a status parentRef is one of the spec's.
func parentInSpec(p gwParentRef, spec []gwParentRef, routeNS string) bool {
	key := func(r gwParentRef) string {
		return deref(r.Group, GatewayGroup) + "/" + deref(r.Kind, "Gateway") + "/" + deref(r.Namespace, routeNS) + "/" + r.Name + "/" + deref(r.SectionName, "") + "/" + strconv.Itoa(int(derefPort(r.Port)))
	}
	k := key(p)
	for _, s := range spec {
		if key(s) == k {
			return true
		}
	}
	return false
}

// gatewayIssues collects the issues of every cached Gateway and route.
func (conn *clusterConn) gatewayIssues() []Issue {
	st := conn.gateway.Load()
	if st == nil {
		return nil
	}
	var out []Issue
	for _, k := range gatewayKinds {
		inf, ok := st.informers[k.Resource]
		if !ok || !inf.HasSynced() {
			continue
		}
		for _, u := range listUnstructured(inf, nil) {
			var is *Issue
			switch k.Resource {
			case KindGateways:
				is = GatewayIssue(u)
			case KindHTTPRoutes, KindGRPCRoutes:
				is = RouteIssue(k.Kind, u)
			}
			if is != nil {
				out = append(out, *is)
			}
		}
	}
	return out
}
