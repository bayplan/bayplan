package k8s

import (
	"reflect"
	"testing"
)

func TestObjectChanges(t *testing.T) {
	live := map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "web", "resourceVersion": "10", "generation": int64(3), "managedFields": []any{"x"},
			"annotations": map[string]any{"bayplan.io/gitops-tracking": "1:apps/Deployment:ns/web"}},
		"spec":   map[string]any{"replicas": int64(5), "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"image": "web:1"}}}}},
		"status": map[string]any{"readyReplicas": int64(5)},
	}
	same := map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "web", "resourceVersion": "11", "generation": int64(4), "managedFields": []any{"y"},
			"annotations": map[string]any{"bayplan.io/gitops-tracking": "1:apps/Deployment:ns/web"}},
		"spec":   map[string]any{"replicas": int64(5), "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"image": "web:1"}}}}},
		"status": map[string]any{"readyReplicas": int64(2)},
	}
	if got := ObjectChanges(live, same); len(got) != 0 {
		t.Errorf("bookkeeping and status are not drift: %v", got)
	}
	changed := map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "web", "annotations": map[string]any{"bayplan.io/gitops-tracking": "1:apps/Deployment:ns/web", "a.b/c": "new"}},
		"spec":     map[string]any{"replicas": int64(2), "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"image": "web:2"}}}}},
	}
	want := []string{"metadata.annotations.[a.b/c]", "spec.replicas", "spec.template.spec.containers"}
	if got := ObjectChanges(live, changed); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestObjectChangesCapped(t *testing.T) {
	a, b := map[string]any{"data": map[string]any{}}, map[string]any{}
	data := map[string]any{}
	for i := 0; i < 30; i++ {
		data[string(rune('a'+i%26))+string(rune('a'+i/26))] = i
	}
	b["data"] = data
	got := ObjectChanges(a, b)
	if len(got) != maxChanges+1 || got[maxChanges] != "…" {
		t.Errorf("not capped: %d %v", len(got), got[len(got)-1])
	}
}
