package k8s

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func obj(apiVersion, kind, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetName(name)
	return u
}

// Dependencies first whatever the file order: a Deployment listed before its
// Namespace (app/deployment.yaml sorts before namespace.yaml) used to fail
// forever; CRDs go before their custom resources; within a kind, order kept.
func TestSortForApply(t *testing.T) {
	in := []*unstructured.Unstructured{
		obj("cert-manager.io/v1", "Certificate", "cert"),
		obj("apps/v1", "Deployment", "web"),
		obj("v1", "Service", "web"),
		obj("v1", "ConfigMap", "b"),
		obj("apiextensions.k8s.io/v1", "CustomResourceDefinition", "certificates.cert-manager.io"),
		obj("v1", "Namespace", "app"),
		obj("v1", "ConfigMap", "a"),
		obj("example.io/v1", "Widget", "w"),
	}
	var got []string
	for _, o := range SortForApply(in) {
		got = append(got, o.GetKind()+"/"+o.GetName())
	}
	want := "Namespace/app ConfigMap/b ConfigMap/a CustomResourceDefinition/certificates.cert-manager.io Service/web Deployment/web Certificate/cert Widget/w"
	if strings.Join(got, " ") != want {
		t.Fatalf("order:\n got  %s\n want %s", strings.Join(got, " "), want)
	}
	if in[0].GetKind() != "Certificate" {
		t.Fatal("the input slice must not be modified")
	}
}

func TestCRDsInBatch(t *testing.T) {
	crd := obj("apiextensions.k8s.io/v1", "CustomResourceDefinition", "widgets.example.io")
	crd.Object["spec"] = map[string]any{
		"group": "example.io",
		"scope": "Cluster",
		"names": map[string]any{"kind": "Widget"},
		"versions": []any{
			map[string]any{"name": "v1", "served": true},
			map[string]any{"name": "v1alpha1", "served": false},
		},
	}
	notACRD := obj("example.io/v1", "CustomResourceDefinition", "fake")
	got, err := crdsInBatch([]*unstructured.Unstructured{crd, notACRD, obj("v1", "ConfigMap", "c")})
	if err != nil {
		t.Fatal(err)
	}
	w, ok := got[schema.GroupKind{Group: "example.io", Kind: "Widget"}]
	if len(got) != 1 || !ok {
		t.Fatalf("expected only Widget, got %v", got)
	}
	if w.namespaced || !w.versions["v1"] || w.versions["v1alpha1"] {
		t.Fatalf("scope/versions wrong: %+v", w)
	}
	// Two CRDs for the same kind: which one wins (and its scope) is ambiguous.
	dup := crd.DeepCopy()
	dup.SetName("widgets2.example.io")
	_ = unstructured.SetNestedField(dup.Object, "Namespaced", "spec", "scope")
	if _, err := crdsInBatch([]*unstructured.Unstructured{crd, dup}); err == nil {
		t.Fatal("two CRDs for the same kind must be rejected")
	}
}

// resettingMapper knows the kind only after a number of resets, like a
// discovery mapper while the CRD is being established.
type resettingMapper struct {
	meta.RESTMapper
	resets, knownAfter int
}

func (r *resettingMapper) Reset() { r.resets++ }

func (r *resettingMapper) RESTMapping(gk schema.GroupKind, _ ...string) (*meta.RESTMapping, error) {
	if r.resets >= r.knownAfter {
		return &meta.RESTMapping{}, nil
	}
	return nil, &meta.NoKindMatchError{GroupKind: gk}
}

func TestWaitForKinds(t *testing.T) {
	gvks := []schema.GroupVersionKind{{Group: "example.io", Version: "v1", Kind: "Widget"}}
	m := &resettingMapper{knownAfter: 2}
	if err := waitForKinds(context.Background(), m, gvks, 10*time.Second); err != nil {
		t.Fatalf("expected the kind to become served: %v", err)
	}
	never := &resettingMapper{knownAfter: 1 << 30}
	err := waitForKinds(context.Background(), never, gvks, 0)
	if err == nil || !strings.Contains(err.Error(), "example.io/v1/Widget") {
		t.Fatalf("expected a timeout naming the kind, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitForKinds(ctx, never, gvks, time.Minute); err == nil {
		t.Fatal("a cancelled context must stop the wait")
	}
}
