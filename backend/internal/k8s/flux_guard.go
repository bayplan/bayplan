package k8s

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// What the write guard needs to know before a write: the target's origin. The decision itself is FluxGuardVerdict (pure); the
// handlers in api/ apply it to every mutating route, so the MCP server and
// API tokens hit the same check as the UI.

// OriginOf returns the origin of an object of one of the kinds the panel
// knows (yamlKinds), from the informer cache. Only when the cache cannot answer
// (an optional informer without RBAC) does it read the object live with the
// technical SA. An object that does not exist has no owner: the write itself
// will report it. Any other read failure is returned, and the caller refuses
// the write: a guard that cannot look must not wave things through.
func (m *Manager) OriginOf(ctx context.Context, id int64, kind, namespace, name string) (*Origin, error) {
	k, ok := yamlKinds[kind]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedKind, kind)
	}
	if !k.namespaced {
		namespace = ""
	}
	gvk := schema.FromAPIVersionAndKind(k.apiVersion, k.kind)
	var conn *clusterConn
	var err error
	if k.optional != "" {
		conn, err = m.getOptionalConn(id, k.optional)
	} else {
		conn, err = m.getSyncedConn(id)
	}
	if err == nil {
		obj, err := k.get(conn, namespace, name)
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		if err == nil {
			acc, err := meta.Accessor(obj)
			if err != nil {
				return nil, fmt.Errorf("k8s: failed to read the labels of %s/%s: %w", kind, name, err)
			}
			return conn.originOf(m.originIndex(conn), acc, gvk.Group, gvk.Kind), nil
		}
	}

	conn, err = m.getConn(id)
	if err != nil {
		return nil, err
	}
	cfg := conn.restConfig
	dyn, err := dynamic.NewForConfig(boundedConfig(&cfg))
	if err != nil {
		return nil, fmt.Errorf("k8s: failed to create dynamic client: %w", err)
	}
	// yamlKinds keys are the resource plurals, so no discovery is needed.
	gvr := gvk.GroupVersion().WithResource(kind)
	var res dynamic.ResourceInterface = dyn.Resource(gvr)
	if k.namespaced {
		res = dyn.Resource(gvr).Namespace(namespace)
	}
	live, err := res.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("k8s: cannot tell whether Flux manages %s %s/%s: %w", k.kind, namespace, name, err)
	}
	return m.originIndex(conn).Classify(live, gvk.Group, gvk.Kind), nil
}

// FluxManagedObject is one target of a write that Flux would revert.
type FluxManagedObject struct {
	Object    string `json:"object"` // kind/name
	Namespace string `json:"namespace,omitempty"`
	Origin    Origin `json:"origin"`
}

// FluxManagedForApply looks up the LIVE object of every document about to be
// applied and returns the ones Flux manages. The labels of the pasted YAML are
// not trusted: removing them in the editor must not get a change past the
// guard, and a copy of a Flux object under a new name is not Flux's. It reads
// with the same impersonated identity as Apply (the RESTMapper resolves any
// CRD). A document the user may not read is looked up with the technical SA:
// RBAC can grant patch without get, and the guard must still see it.
func (m *Manager) FluxManagedForApply(ctx context.Context, id int64, objs []*unstructured.Unstructured, defaultNamespace, actingUser, actingGroup string) ([]FluxManagedObject, error) {
	conn, err := m.getConn(id)
	if err != nil {
		return nil, err
	}
	mapper, dyn, err := conn.restMapperFor(actingUser, actingGroup)
	if err != nil {
		return nil, err
	}
	idx := m.originIndex(conn)
	var techDyn dynamic.Interface // created on the first Forbidden
	var out []FluxManagedObject
	for _, obj := range objs {
		if obj.GetName() == "" {
			continue // generateName: always a new object
		}
		gvk := obj.GroupVersionKind()
		mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			continue // Apply reports the unknown kind with its own message
		}
		ns := ""
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			ns = applyNamespace(obj.GetNamespace(), defaultNamespace)
		}
		get := func(client dynamic.Interface) (*unstructured.Unstructured, error) {
			if ns != "" {
				return client.Resource(mapping.Resource).Namespace(ns).Get(ctx, obj.GetName(), metav1.GetOptions{})
			}
			return client.Resource(mapping.Resource).Get(ctx, obj.GetName(), metav1.GetOptions{})
		}
		live, err := get(dyn)
		if apierrors.IsForbidden(err) {
			if techDyn == nil {
				cfg := conn.restConfig
				if techDyn, err = dynamic.NewForConfig(boundedConfig(&cfg)); err != nil {
					return nil, fmt.Errorf("k8s: failed to create dynamic client: %w", err)
				}
			}
			live, err = get(techDyn)
		}
		switch {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return nil, fmt.Errorf("k8s: cannot tell whether Flux manages %s/%s: %w", gvk.Kind, obj.GetName(), err)
		}
		// Inherited origins count too: an edited pod of a Flux Deployment is
		// not reverted, it silently differs from its replicas until it is
		// recreated (GuardedForEdit).
		if o := conn.originOf(idx, live, gvk.Group, gvk.Kind); o.GuardedForEdit() {
			out = append(out, FluxManagedObject{Object: gvk.Kind + "/" + obj.GetName(), Namespace: ns, Origin: *o})
		}
	}
	return out, nil
}

// applyNamespace is the namespace Apply writes a namespaced document to: its
// own, else the selected one, else "default" (kubectl's rule).
func applyNamespace(own, selected string) string {
	switch {
	case own != "":
		return own
	case selected != "":
		return selected
	default:
		return "default"
	}
}
