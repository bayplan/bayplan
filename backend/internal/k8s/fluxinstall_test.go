package k8s

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The embedded manifest is the official one of the pinned release.
func TestFluxManifestPinned(t *testing.T) {
	if got := FluxInstallManifestSHA256(); got != fluxInstallSHA256 {
		t.Fatalf("flux-install.yaml is not the install.yaml of Flux %s: sha256 %s", FluxVersion, got)
	}
}

func TestFluxInstallManifestSubset(t *testing.T) {
	objs, err := FluxInstallManifest()
	if err != nil {
		t.Fatal(err)
	}
	deps, crds := []string{}, 0
	for _, o := range objs {
		if strings.Contains(o.GetName(), "image") || o.GetLabels()[componentLabel] == "image-reflector-controller" {
			t.Errorf("image automation object kept: %s %s", o.GetKind(), o.GetName())
		}
		switch o.GetKind() {
		case "Deployment":
			deps = append(deps, o.GetName())
		case "CustomResourceDefinition":
			crds++
		case "Namespace":
			if o.GetAnnotations()[FluxVersionAnnotation] != FluxVersion {
				t.Errorf("namespace not annotated: %v", o.GetAnnotations())
			}
		case "ClusterRoleBinding":
			subjects, _, _ := unstructured.NestedSlice(o.Object, "subjects")
			for _, s := range subjects {
				name := s.(map[string]any)["name"].(string)
				if strings.HasPrefix(name, "image-") || name == "source-watcher" {
					t.Errorf("%s still binds %s", o.GetName(), name)
				}
			}
		}
	}
	if strings.Join(deps, ",") != "helm-controller,kustomize-controller,notification-controller,source-controller" {
		t.Errorf("deployments = %v", deps)
	}
	if crds != 11 {
		t.Errorf("crds = %d, want 11 (14 minus the 3 image ones)", crds)
	}
	// Parsing again must give the full manifest: the subset works on copies.
	all, _ := ParseManifests(fluxInstallYAML)
	if len(all) <= len(objs) {
		t.Errorf("full %d, subset %d", len(all), len(objs))
	}
}

func TestFluxControllers(t *testing.T) {
	one := int32(1)
	dep := func(name string, labels map[string]string, ready int32) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Spec:       appsv1.DeploymentSpec{Replicas: &one, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Image: "ghcr.io/fluxcd/" + name + ":v1"}}}}},
			Status:     appsv1.DeploymentStatus{ReadyReplicas: ready},
		}
	}
	got := fluxControllers([]*appsv1.Deployment{
		dep("source-controller", nil, 1),
		dep("my-app", nil, 1),
		dep("custom-controller", map[string]string{partOfLabel: "flux"}, 0),
		dep("helm-controller", nil, 0),
	})
	var names []string
	for _, c := range got {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "custom-controller,helm-controller,source-controller" {
		t.Errorf("controllers = %v", names)
	}
	if got[2].Ready != 1 || got[2].Desired != 1 || got[2].Image != "ghcr.io/fluxcd/source-controller:v1" {
		t.Errorf("source-controller = %+v", got[2])
	}
}

func TestFluxVersionOlder(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"v2.6.0", "v2.7.5", true},
		{"v2.7.5", "v2.7.5", false},
		{"v2.8.0", "v2.7.5", false},
		{"v2.7.10", "v2.7.5", false},
		{"garbage", "v2.7.5", false},
		{"v2.7.5", "garbage", false},
	}
	for _, c := range cases {
		if got := FluxVersionOlder(c.a, c.b); got != c.want {
			t.Errorf("FluxVersionOlder(%s, %s) = %v", c.a, c.b, got)
		}
	}
}
