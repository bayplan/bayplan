package k8s

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestValidateFluxSpec(t *testing.T) {
	ok := []FluxObjectSpec{
		{Kind: "GitRepository", Namespace: "flux-system", Name: "app", Interval: "1m", URL: "https://git.example.com/app.git", RefType: "branch", Ref: "main"},
		{Kind: "GitRepository", Namespace: "flux-system", Name: "app", Interval: "1h30m", URL: "ssh://git@git.example.com/app.git", RefType: "commit", Ref: strings.Repeat("a", 40), SecretName: "app-ssh"},
		{Kind: "OCIRepository", Namespace: "apps", Name: "web", Interval: "5m", URL: "oci://ghcr.io/org/web", RefType: "semver", Ref: ">=1.0.0"},
		{Kind: "HelmRepository", Namespace: "apps", Name: "bitnami", Interval: "1h", URL: "https://charts.example.com"},
		{Kind: "HelmRepository", Namespace: "apps", Name: "oci", Interval: "1h", URL: "oci://ghcr.io/charts", RepoType: "oci"},
		{Kind: "Kustomization", Namespace: "flux-system", Name: "app", Interval: "10m", SourceKind: "GitRepository", SourceName: "app", Path: "./deploy", Prune: true},
		{Kind: "HelmRelease", Namespace: "apps", Name: "web", Interval: "10m", SourceKind: "HelmRepository", SourceName: "bitnami", Chart: "nginx", Values: "replicaCount: 2\n"},
		{Kind: "HelmRelease", Namespace: "apps", Name: "web", Interval: "10m", SourceKind: "OCIRepository", SourceName: "web"},
	}
	for i, s := range ok {
		if err := ValidateFluxSpec(s); err != nil {
			t.Errorf("ok[%d]: %v", i, err)
		}
	}
	bad := map[string]FluxObjectSpec{
		"kind":          {Kind: "Bucket", Namespace: "a", Name: "b", Interval: "1m"},
		"name":          {Kind: "HelmRepository", Namespace: "a", Name: "B_ad", Interval: "1m", URL: "https://x.io"},
		"interval":      {Kind: "HelmRepository", Namespace: "a", Name: "b", Interval: "5", URL: "https://x.io"},
		"too short":     {Kind: "HelmRepository", Namespace: "a", Name: "b", Interval: "1s", URL: "https://x.io"},
		"userinfo":      {Kind: "GitRepository", Namespace: "a", Name: "b", Interval: "1m", URL: "https://u:p@x.io/r.git", RefType: "branch", Ref: "main"},
		"masked ssh":    {Kind: "GitRepository", Namespace: "a", Name: "b", Interval: "1m", URL: "ssh://***@x.io/r.git", RefType: "branch", Ref: "main"},
		"git scheme":    {Kind: "GitRepository", Namespace: "a", Name: "b", Interval: "1m", URL: "oci://x.io/r", RefType: "branch", Ref: "main"},
		"short commit":  {Kind: "GitRepository", Namespace: "a", Name: "b", Interval: "1m", URL: "https://x.io/r.git", RefType: "commit", Ref: "abc123"},
		"oci digest":    {Kind: "OCIRepository", Namespace: "a", Name: "b", Interval: "1m", URL: "oci://x.io/r", RefType: "digest", Ref: "abc"},
		"helm oci url":  {Kind: "HelmRepository", Namespace: "a", Name: "b", Interval: "1m", URL: "https://x.io", RepoType: "oci"},
		"no source":     {Kind: "Kustomization", Namespace: "a", Name: "b", Interval: "1m", SourceKind: "GitRepository"},
		"ks helm src":   {Kind: "Kustomization", Namespace: "a", Name: "b", Interval: "1m", SourceKind: "HelmRepository", SourceName: "x"},
		"no chart":      {Kind: "HelmRelease", Namespace: "a", Name: "b", Interval: "1m", SourceKind: "HelmRepository", SourceName: "x"},
		"bad values":    {Kind: "HelmRelease", Namespace: "a", Name: "b", Interval: "1m", SourceKind: "HelmRepository", SourceName: "x", Chart: "c", Values: "a: [1"},
		"long release":  {Kind: "HelmRelease", Namespace: "a", Name: "b", Interval: "1m", SourceKind: "HelmRepository", SourceName: "x", Chart: "c", ReleaseName: strings.Repeat("r", 54)},
		"bad target ns": {Kind: "Kustomization", Namespace: "a", Name: "b", Interval: "1m", SourceKind: "GitRepository", SourceName: "x", TargetNamespace: "Bad"},
	}
	for name, s := range bad {
		if err := ValidateFluxSpec(s); !errors.Is(err, ErrInvalidFluxSpec) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// What the form builds reads back into the same form.
func TestFluxObjectRoundTrip(t *testing.T) {
	specs := []FluxObjectSpec{
		{Kind: "GitRepository", Namespace: "flux-system", Name: "app", Interval: "1m", URL: "https://git.example.com/app.git", RefType: "tag", Ref: "v1.2.0", SecretName: "app-auth"},
		{Kind: "OCIRepository", Namespace: "apps", Name: "web", Interval: "5m", URL: "oci://ghcr.io/org/web", RefType: "digest", Ref: "sha256:" + strings.Repeat("b", 64)},
		{Kind: "HelmRepository", Namespace: "apps", Name: "oci", Interval: "1h", URL: "oci://ghcr.io/charts", RepoType: "oci"},
		{Kind: "Kustomization", Namespace: "flux-system", Name: "app", Interval: "10m", SourceKind: "GitRepository", SourceName: "app", SourceNamespace: "shared", Path: "./deploy", Prune: true, Wait: true, TargetNamespace: "apps"},
		{Kind: "HelmRelease", Namespace: "apps", Name: "web", Interval: "10m", SourceKind: "HelmRepository", SourceName: "bitnami", Chart: "nginx", Version: "1.x", ReleaseName: "web", TargetNamespace: "web", Values: "replicaCount: 2\nservice:\n  type: ClusterIP\n"},
		{Kind: "HelmRelease", Namespace: "apps", Name: "web", Interval: "10m", SourceKind: "OCIRepository", SourceName: "web"},
	}
	for _, s := range specs {
		u, err := BuildFluxObject(s, "x.toolkit.fluxcd.io/v1")
		if err != nil {
			t.Fatalf("%s: %v", s.Kind, err)
		}
		// Like the API server would return it.
		raw, _ := json.Marshal(u.Object)
		_ = json.Unmarshal(raw, &u.Object)
		got := FluxSpecFromObject(u)
		if s.Kind == "HelmRepository" && s.RepoType == "" {
			s.RepoType = "default"
		}
		if !reflect.DeepEqual(got, s) {
			t.Errorf("%s round trip:\n got %+v\nwant %+v", s.Kind, got, s)
		}
	}
}

func TestBuildFluxObjectShape(t *testing.T) {
	u, err := BuildFluxObject(FluxObjectSpec{Kind: "Kustomization", Namespace: "flux-system", Name: "app", Interval: "10m", SourceKind: "GitRepository", SourceName: "app", SourceNamespace: "flux-system"}, "kustomize.toolkit.fluxcd.io/v1")
	if err != nil {
		t.Fatal(err)
	}
	spec := u.Object["spec"].(map[string]any)
	if spec["path"] != "./" || spec["prune"] != false {
		t.Errorf("defaults: %v", spec)
	}
	if _, ok := spec["sourceRef"].(map[string]any)["namespace"]; ok {
		t.Errorf("same-namespace sourceRef should not carry a namespace: %v", spec["sourceRef"])
	}
}

func TestFluxCredentialsSecret(t *testing.T) {
	git := FluxObjectSpec{Kind: "GitRepository", Namespace: "flux-system", Name: "app", URL: "https://git.example.com/a.git", SecretName: "app-auth"}
	s, err := FluxCredentialsSecret(git, FluxCredentials{Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Object["type"] != "Opaque" || s.Object["stringData"].(map[string]any)["password"] != "p" || s.GetLabels()[FluxCredentialsLabel] != "GitRepository.app" {
		t.Errorf("git secret = %v", s.Object)
	}
	oci := FluxObjectSpec{Kind: "OCIRepository", Namespace: "apps", Name: "web", URL: "oci://ghcr.io/org/web", SecretName: "web-auth"}
	s, err = FluxCredentialsSecret(oci, FluxCredentials{Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := s.Object["stringData"].(map[string]any)[".dockerconfigjson"].(string)
	if s.Object["type"] != "kubernetes.io/dockerconfigjson" || !strings.Contains(cfg, `"ghcr.io"`) || !strings.Contains(cfg, `"auth":"dTpw"`) {
		t.Errorf("oci secret = %v", s.Object)
	}
	if _, err := FluxCredentialsSecret(git, FluxCredentials{Username: "u"}); !errors.Is(err, ErrInvalidFluxSpec) {
		t.Errorf("missing password: %v", err)
	}
}

// The form is a cluster read: credentials in a source URL never reach it.
func TestFluxSpecFromObjectMasksURLCredentials(t *testing.T) {
	for kind, url := range map[string]string{"GitRepository": "https://bot:ghp_secret@github.com/org/repo.git", "HelmRepository": "https://u:p@charts.example.com", "OCIRepository": "oci://u:p@ghcr.io/org/web"} {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "x/v1", "kind": kind, "metadata": map[string]any{"name": "a", "namespace": "b"}, "spec": map[string]any{"url": url}}}
		got := FluxSpecFromObject(u).URL
		if strings.Contains(got, "ghp_secret") || strings.Contains(got, ":p@") {
			t.Errorf("%s: url not masked: %s", kind, got)
		}
	}
	ssh := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "x/v1", "kind": "GitRepository", "metadata": map[string]any{"name": "a", "namespace": "b"}, "spec": map[string]any{"url": "ssh://git@github.com/org/repo"}}}
	if got := FluxSpecFromObject(ssh).URL; got != "ssh://git@github.com/org/repo" {
		t.Errorf("ssh user should stay: %s", got)
	}
}
