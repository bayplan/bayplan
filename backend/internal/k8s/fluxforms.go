package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"
)

// The Flux forms: create, edit and delete GitRepositories, OCIRepositories,
// HelmRepositories, Kustomizations and HelmReleases without writing YAML.
// FluxObjectSpec is what the form edits; BuildFluxObject turns it into the
// object (pure) and FluxSpecFromObject reads an existing one back (pure).
// Fields the form does not know are left alone: the object is written with
// server-side apply, which only touches the fields Bayplan sets.

// FluxObjectSpec is one Flux object as the form sees it. Which fields apply
// depends on Kind.
type FluxObjectSpec struct {
	Kind      string `json:"kind"` // GitRepository | OCIRepository | HelmRepository | Kustomization | HelmRelease
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Interval  string `json:"interval"`

	// Sources.
	URL string `json:"url,omitempty"`
	// RefType/Ref: GitRepository branch|tag|semver|commit; OCIRepository
	// tag|semver|digest. Empty for a HelmRepository.
	RefType string `json:"refType,omitempty"`
	Ref     string `json:"ref,omitempty"`
	// SecretName is the Secret with the credentials (spec.secretRef).
	SecretName string `json:"secretName,omitempty"`
	// RepoType: HelmRepository "default" (an index.yaml over HTTP) or "oci".
	RepoType string `json:"repoType,omitempty"`

	// Kustomization and HelmRelease.
	SourceKind      string `json:"sourceKind,omitempty"`
	SourceName      string `json:"sourceName,omitempty"`
	SourceNamespace string `json:"sourceNamespace,omitempty"`
	TargetNamespace string `json:"targetNamespace,omitempty"`

	// Kustomization.
	Path  string `json:"path,omitempty"`
	Prune bool   `json:"prune,omitempty"`
	Wait  bool   `json:"wait,omitempty"`

	// HelmRelease: Chart is the chart name in a HelmRepository or its path in
	// a GitRepository; with an OCIRepository the source is the chart.
	Chart       string `json:"chart,omitempty"`
	Version     string `json:"version,omitempty"`
	ReleaseName string `json:"releaseName,omitempty"`
	Values      string `json:"values,omitempty"` // YAML
}

// FluxCredentials creates or replaces the source's credentials Secret.
type FluxCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// FluxCredentialsLabel marks a Secret Bayplan created for a Flux source
// ("<Kind>.<name>"): deleting that source may take it along.
const FluxCredentialsLabel = "bayplan.io/flux-credentials-for"

// ErrInvalidFluxSpec: the form has a field Flux would reject.
var ErrInvalidFluxSpec = errors.New("invalid Flux object")

// fluxFormKinds maps the form's kinds to their resource and group.
var fluxFormKinds = map[string]fluxKind{}

func init() {
	for _, k := range fluxKinds {
		fluxFormKinds[k.Kind] = k
	}
}

// FluxResourceOf returns the API resource of a form kind.
func FluxResourceOf(kind string) (string, bool) {
	k, ok := fluxFormKinds[kind]
	return k.Resource, ok
}

var fluxIntervalRe = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidFluxSpec}, args...)...)
}

// ValidateFluxSpec checks what the API server's schema would and the form can
// say better. Pure.
func ValidateFluxSpec(s FluxObjectSpec) error {
	if _, ok := fluxFormKinds[s.Kind]; !ok {
		return invalid("unknown kind %q", s.Kind)
	}
	for field, v := range map[string]string{"name": s.Name, "namespace": s.Namespace} {
		if errs := validation.IsDNS1123Subdomain(v); len(errs) > 0 {
			return invalid("%s %q: %s", field, v, strings.Join(errs, "; "))
		}
	}
	if !fluxIntervalRe.MatchString(s.Interval) {
		return invalid("interval %q must be a duration such as 1m, 10m or 1h", s.Interval)
	}
	if d, _ := time.ParseDuration(s.Interval); d < 10*time.Second {
		return invalid("interval %q is too short (at least 10s)", s.Interval)
	}
	if s.SecretName != "" {
		if errs := validation.IsDNS1123Subdomain(s.SecretName); len(errs) > 0 {
			return invalid("secret %q: %s", s.SecretName, strings.Join(errs, "; "))
		}
	}
	scheme := func(allowed ...string) error {
		u, err := url.Parse(s.URL)
		if err != nil || u.Host == "" {
			return invalid("url %q is not a valid URL", s.URL)
		}
		// The edit form gets the URL with its credentials masked: saving it
		// back as is would replace the real URL with the mask (an SSH user
		// alone passes the check below, so this needs its own refusal).
		if strings.Contains(s.URL, "***@") {
			return invalid("url still has the *** mask of its credentials; remove them and use the credentials fields (a Secret)")
		}
		// ssh://git@host is the SSH user, not a credential.
		_, hasPassword := u.User.Password()
		if u.User != nil && (u.Scheme != "ssh" || hasPassword) {
			return invalid("url must not carry credentials; use the credentials fields (a Secret)")
		}
		for _, a := range allowed {
			if u.Scheme == a {
				return nil
			}
		}
		return invalid("url must start with %s://", strings.Join(allowed, ":// or "))
	}
	switch s.Kind {
	case "GitRepository":
		if err := scheme("https", "http", "ssh"); err != nil {
			return err
		}
		switch s.RefType {
		case "branch", "tag", "semver":
			if s.Ref == "" {
				return invalid("the %s is required", s.RefType)
			}
		case "commit":
			if !fullCommitRe.MatchString(s.Ref) {
				return invalid("a commit must be its full hash (40 or 64 hex characters)")
			}
		default:
			return invalid("refType must be branch, tag, semver or commit")
		}
	case "OCIRepository":
		if err := scheme("oci"); err != nil {
			return err
		}
		switch s.RefType {
		case "tag", "semver":
			if s.Ref == "" {
				return invalid("the %s is required", s.RefType)
			}
		case "digest":
			if !strings.HasPrefix(s.Ref, "sha256:") {
				return invalid("a digest looks like sha256:…")
			}
		default:
			return invalid("refType must be tag, semver or digest")
		}
	case "HelmRepository":
		switch s.RepoType {
		case "", "default":
			if err := scheme("https", "http"); err != nil {
				return err
			}
		case "oci":
			if err := scheme("oci"); err != nil {
				return err
			}
		default:
			return invalid("repoType must be default or oci")
		}
	case "Kustomization", "HelmRelease":
		if s.SourceName == "" {
			return invalid("the source is required")
		}
		allowed := map[string][]string{
			"Kustomization": {"GitRepository", "OCIRepository"},
			"HelmRelease":   {"HelmRepository", "GitRepository", "OCIRepository"},
		}[s.Kind]
		ok := false
		for _, a := range allowed {
			ok = ok || s.SourceKind == a
		}
		if !ok {
			return invalid("a %s takes a source of kind %s", s.Kind, strings.Join(allowed, ", "))
		}
		for field, v := range map[string]string{"source namespace": s.SourceNamespace, "target namespace": s.TargetNamespace} {
			if v == "" {
				continue
			}
			if errs := validation.IsDNS1123Label(v); len(errs) > 0 {
				return invalid("%s %q: %s", field, v, strings.Join(errs, "; "))
			}
		}
		if s.Kind == "HelmRelease" {
			if s.SourceKind != "OCIRepository" && s.Chart == "" {
				return invalid("the chart is required")
			}
			if s.Values != "" {
				var m map[string]any
				if err := yaml.Unmarshal([]byte(s.Values), &m); err != nil {
					return invalid("values are not valid YAML: %v", err)
				}
			}
			if s.ReleaseName != "" {
				if errs := validation.IsDNS1123Subdomain(s.ReleaseName); len(errs) > 0 || len(s.ReleaseName) > 53 {
					return invalid("release name %q is not valid (DNS name, up to 53 characters)", s.ReleaseName)
				}
			}
		}
	}
	return nil
}

var fullCommitRe = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// BuildFluxObject builds the object for a spec, in the API version the
// cluster serves (apiVersion, "group/version"). Pure.
func BuildFluxObject(s FluxObjectSpec, apiVersion string) (*unstructured.Unstructured, error) {
	if err := ValidateFluxSpec(s); err != nil {
		return nil, err
	}
	spec := map[string]any{"interval": s.Interval}
	secretRef := func() {
		if s.SecretName != "" {
			spec["secretRef"] = map[string]any{"name": s.SecretName}
		}
	}
	sourceRef := func() map[string]any {
		ref := map[string]any{"kind": s.SourceKind, "name": s.SourceName}
		if s.SourceNamespace != "" && s.SourceNamespace != s.Namespace {
			ref["namespace"] = s.SourceNamespace
		}
		return ref
	}
	switch s.Kind {
	case "GitRepository":
		spec["url"] = s.URL
		spec["ref"] = map[string]any{s.RefType: s.Ref}
		secretRef()
	case "OCIRepository":
		spec["url"] = s.URL
		spec["ref"] = map[string]any{s.RefType: s.Ref}
		secretRef()
	case "HelmRepository":
		spec["url"] = s.URL
		if s.RepoType == "oci" {
			spec["type"] = "oci"
		}
		secretRef()
	case "Kustomization":
		path := s.Path
		if path == "" {
			path = "./"
		}
		spec["path"] = path
		spec["prune"] = s.Prune
		spec["sourceRef"] = sourceRef()
		if s.Wait {
			spec["wait"] = true
		}
		if s.TargetNamespace != "" {
			spec["targetNamespace"] = s.TargetNamespace
		}
	case "HelmRelease":
		if s.SourceKind == "OCIRepository" {
			spec["chartRef"] = sourceRef()
		} else {
			chart := map[string]any{"chart": s.Chart, "sourceRef": sourceRef(), "interval": s.Interval}
			if s.Version != "" {
				chart["version"] = s.Version
			}
			spec["chart"] = map[string]any{"spec": chart}
		}
		if s.TargetNamespace != "" {
			spec["targetNamespace"] = s.TargetNamespace
		}
		if s.ReleaseName != "" {
			spec["releaseName"] = s.ReleaseName
		}
		if strings.TrimSpace(s.Values) != "" {
			var values map[string]any
			if err := yaml.Unmarshal([]byte(s.Values), &values); err != nil {
				return nil, invalid("values are not valid YAML: %v", err)
			}
			// Round-trip through JSON so numbers and nested maps have the
			// types unstructured expects.
			raw, err := json.Marshal(values)
			if err != nil {
				return nil, invalid("values: %v", err)
			}
			var clean map[string]any
			if err := json.Unmarshal(raw, &clean); err != nil {
				return nil, invalid("values: %v", err)
			}
			spec["values"] = clean
		}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion,
		"kind":       s.Kind,
		"metadata":   map[string]any{"name": s.Name, "namespace": s.Namespace},
		"spec":       spec,
	}}, nil
}

// FluxSpecFromObject reads an object back into the form. Pure. Credentials
// in a source URL are masked like in the Flux view: the form is a cluster
// read. Saving a masked URL back is refused (userinfo), so they are moved to
// the credentials fields instead.
func FluxSpecFromObject(u *unstructured.Unstructured) FluxObjectSpec {
	str := func(fields ...string) string {
		v, _, _ := unstructured.NestedString(u.Object, fields...)
		return v
	}
	s := FluxObjectSpec{Kind: u.GetKind(), Namespace: u.GetNamespace(), Name: u.GetName(), Interval: str("spec", "interval"), SecretName: str("spec", "secretRef", "name")}
	refOf := func(order ...string) {
		ref, _, _ := unstructured.NestedStringMap(u.Object, "spec", "ref")
		for _, k := range order {
			if v := ref[k]; v != "" {
				s.RefType, s.Ref = k, v
				return
			}
		}
	}
	readSource := func(fields ...string) {
		ref, _, _ := unstructured.NestedStringMap(u.Object, fields...)
		s.SourceKind, s.SourceName, s.SourceNamespace = ref["kind"], ref["name"], ref["namespace"]
	}
	switch s.Kind {
	case "GitRepository":
		s.URL = redactURLCredentials(str("spec", "url"))
		// Flux's own precedence: commit, then semver, tag, branch.
		refOf("commit", "semver", "tag", "branch")
		if s.RefType == "" {
			s.RefType, s.Ref = "branch", "master"
		}
	case "OCIRepository":
		s.URL = redactURLCredentials(str("spec", "url"))
		refOf("digest", "semver", "tag")
		if s.RefType == "" {
			s.RefType, s.Ref = "tag", "latest"
		}
	case "HelmRepository":
		s.URL = redactURLCredentials(str("spec", "url"))
		s.RepoType = str("spec", "type")
		if s.RepoType == "" {
			s.RepoType = "default"
		}
	case "Kustomization":
		readSource("spec", "sourceRef")
		s.Path = str("spec", "path")
		s.Prune, _, _ = unstructured.NestedBool(u.Object, "spec", "prune")
		s.Wait, _, _ = unstructured.NestedBool(u.Object, "spec", "wait")
		s.TargetNamespace = str("spec", "targetNamespace")
	case "HelmRelease":
		if _, ok, _ := unstructured.NestedMap(u.Object, "spec", "chartRef"); ok {
			readSource("spec", "chartRef")
		} else {
			readSource("spec", "chart", "spec", "sourceRef")
			s.Chart = str("spec", "chart", "spec", "chart")
			s.Version = str("spec", "chart", "spec", "version")
		}
		s.TargetNamespace = str("spec", "targetNamespace")
		s.ReleaseName = str("spec", "releaseName")
		if v, ok, _ := unstructured.NestedMap(u.Object, "spec", "values"); ok && len(v) > 0 {
			if raw, err := yaml.Marshal(v); err == nil {
				s.Values = string(raw)
			}
		}
	}
	return s
}

// FluxCredentialsSecret builds the Secret a source's credentials go in: basic
// auth (username/password keys) for Git and Helm repositories, a
// dockerconfigjson for an OCIRepository (what source-controller reads for
// registries). Pure.
func FluxCredentialsSecret(s FluxObjectSpec, c FluxCredentials) (*unstructured.Unstructured, error) {
	if s.SecretName == "" {
		return nil, invalid("a secret name is required for the credentials")
	}
	if c.Username == "" || c.Password == "" {
		return nil, invalid("username and password/token are both required")
	}
	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name": s.SecretName, "namespace": s.Namespace,
			"labels": map[string]any{FluxCredentialsLabel: s.Kind + "." + s.Name},
		},
	}
	if s.Kind == "OCIRepository" {
		u, err := url.Parse(s.URL)
		if err != nil || u.Host == "" {
			return nil, invalid("url %q is not a valid URL", s.URL)
		}
		auth := base64.StdEncoding.EncodeToString([]byte(c.Username + ":" + c.Password))
		cfg, _ := json.Marshal(map[string]any{"auths": map[string]any{u.Host: map[string]string{"username": c.Username, "password": c.Password, "auth": auth}}})
		obj["type"] = "kubernetes.io/dockerconfigjson"
		obj["stringData"] = map[string]any{".dockerconfigjson": string(cfg)}
	} else {
		obj["type"] = "Opaque"
		obj["stringData"] = map[string]any{"username": c.Username, "password": c.Password}
	}
	return &unstructured.Unstructured{Object: obj}, nil
}

// --- Cluster side ---

// ErrFluxNotClusterAdmin: managing Flux objects needs cluster-admin. A
// Kustomization or HelmRelease applies anything as Flux's controllers, which
// are cluster-admin: letting a scoped panel admin create one would hand them
// cluster-admin.
var ErrFluxNotClusterAdmin = errors.New("k8s: managing Flux objects needs cluster-admin")

// CheckClusterAdmin asks the cluster (SelfSubjectAccessReview as the acting
// identity) whether it holds every permission.
func (m *Manager) CheckClusterAdmin(ctx context.Context, id int64, actingUser, actingGroup string) error {
	conn, err := m.getConn(id)
	if err != nil {
		return err
	}
	client, err := conn.actionClientset(actingUser, actingGroup)
	if err != nil {
		return err
	}
	r, err := client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "*", Group: "*", Resource: "*"}},
	}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("k8s: failed to check the permissions of %s: %w", actingUser, err)
	}
	if !r.Status.Allowed {
		return fmt.Errorf("%w: %s (%s) is not cluster-admin in this cluster", ErrFluxNotClusterAdmin, actingUser, actingGroup)
	}
	return nil
}

// fluxGVR returns the served GVR of a Flux resource, or an error when Flux
// (or that kind) is not served.
func (m *Manager) fluxGVR(id int64, resource string) (*clusterConn, string, error) {
	conn, err := m.getConn(id)
	if err != nil {
		return nil, "", err
	}
	st := conn.flux.Load()
	if st == nil {
		return nil, "", fmt.Errorf("%w: Flux is not installed in this cluster", ErrUnsupportedKind)
	}
	gvr, ok := st.gvrs[resource]
	if !ok {
		return nil, "", fmt.Errorf("%w: %q", ErrUnsupportedKind, resource)
	}
	return conn, gvr.GroupVersion().String(), nil
}

// FluxObject returns a Flux object from the cache, with its origin (whether
// another Flux object applies it).
func (m *Manager) FluxObject(id int64, resource, namespace, name string) (*unstructured.Unstructured, *Origin, error) {
	conn, err := m.getSyncedConn(id)
	if err != nil {
		return nil, nil, err
	}
	st := conn.flux.Load()
	if st == nil {
		return nil, nil, fmt.Errorf("%w: Flux is not installed in this cluster", ErrUnsupportedKind)
	}
	inf, ok := st.informers[resource]
	if !ok {
		return nil, nil, fmt.Errorf("%w: %q", ErrUnsupportedKind, resource)
	}
	obj, exists, err := inf.GetStore().GetByKey(namespace + "/" + name)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		return nil, nil, ErrResourceNotFound
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, nil, fmt.Errorf("k8s: unexpected object in the %s cache", resource)
	}
	k, _ := fluxKindFor(resource)
	return u.DeepCopy(), m.originIndex(conn).Classify(u, k.Group, k.Kind), nil
}

// ApplyFluxObject writes a Flux object from the form (and its credentials
// Secret first, when given) with server-side apply as the acting identity.
// create refuses an object that already exists, so a form does not silently
// overwrite one with the same name.
func (m *Manager) ApplyFluxObject(ctx context.Context, id int64, s FluxObjectSpec, creds *FluxCredentials, create bool, actingUser, actingGroup string) ([]ApplyResult, error) {
	resource, ok := FluxResourceOf(s.Kind)
	if !ok {
		return nil, invalid("unknown kind %q", s.Kind)
	}
	conn, apiVersion, err := m.fluxGVR(id, resource)
	if err != nil {
		return nil, err
	}
	obj, err := BuildFluxObject(s, apiVersion)
	if err != nil {
		return nil, err
	}
	if create {
		if _, _, err := m.FluxObject(id, resource, s.Namespace, s.Name); err == nil {
			return nil, fmt.Errorf("%w: %s %s/%s already exists", ErrFluxObjectExists, s.Kind, s.Namespace, s.Name)
		} else if !errors.Is(err, ErrResourceNotFound) {
			return nil, err
		}
	}
	objs := []*unstructured.Unstructured{}
	secretCreated := false
	if creds != nil {
		secret, err := FluxCredentialsSecret(s, *creds)
		if err != nil {
			return nil, err
		}
		// Only a Secret Bayplan created for this very source is replaced:
		// another one may be someone else's credentials, or the bootstrap
		// source's that Flux manages, and the Flux guard never sees it.
		// Guarded here too: the Secret is written before Apply, whose own
		// check would only refuse the batch after the Secret was created.
		if err := m.GuardNamespace(id, s.Namespace); err != nil {
			return nil, err
		}
		client, err := conn.actionClientset(actingUser, actingGroup)
		if err != nil {
			return nil, err
		}
		taken := invalid("the Secret %s already exists and Bayplan did not create it for this source: choose another name, or reference it without new credentials", s.SecretName)
		existing, err := client.CoreV1().Secrets(s.Namespace).Get(ctx, s.SecretName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			// Create-only: a Secret someone else creates after the Get makes
			// this fail instead of being overwritten.
			var cs corev1.Secret
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(secret.Object, &cs); err != nil {
				return nil, fmt.Errorf("k8s: failed to build the secret: %w", err)
			}
			created, err := client.CoreV1().Secrets(s.Namespace).Create(ctx, &cs, metav1.CreateOptions{FieldManager: fieldManager})
			if apierrors.IsAlreadyExists(err) {
				return nil, taken
			}
			if err != nil {
				return nil, fmt.Errorf("k8s: failed to create the secret %s/%s: %w", s.Namespace, s.SecretName, err)
			}
			existing, secretCreated = created, true
		case err != nil:
			return nil, fmt.Errorf("k8s: failed to read the secret %s/%s: %w", s.Namespace, s.SecretName, err)
		case existing.Labels[FluxCredentialsLabel] != s.Kind+"."+s.Name:
			return nil, taken
		}
		// The apply carries the resourceVersion that was checked: if the
		// Secret changed (relabelled, replaced) since, it fails with a
		// conflict instead of overwriting it.
		secret.SetResourceVersion(existing.ResourceVersion)
		objs = append(objs, secret)
	}
	objs = append(objs, obj)
	results, err := m.Apply(ctx, id, objs, s.Namespace, actingUser, actingGroup, false)
	// The Secret was created just above, so the apply sees it as existing:
	// report what really happened (the result and the audit say "created").
	if secretCreated {
		for i := range results {
			if results[i].Kind == "Secret" && results[i].Name == s.SecretName {
				results[i].Operation = "created"
			}
		}
	}
	return results, err
}

// ErrFluxObjectExists: a create found an object with that name.
var ErrFluxObjectExists = errors.New("k8s: the Flux object already exists")

// DeleteFluxObject deletes a Flux object as the acting identity. With keep,
// a Kustomization or HelmRelease is suspended first: Flux's controllers then
// remove it without pruning what it applied or uninstalling its release.
// With deleteSecret, the credentials Secret Bayplan created for a source
// (labelled for it) goes too.
func (m *Manager) DeleteFluxObject(ctx context.Context, id int64, resource, namespace, name string, keep, deleteSecret bool, actingUser, actingGroup string) error {
	if err := m.GuardNamespace(id, namespace); err != nil {
		return err
	}
	conn, _, err := m.fluxGVR(id, resource)
	if err != nil {
		return err
	}
	// Loaded again: fluxGVR checked it, but the Flux state can be dropped
	// (Flux uninstalled, connection rebuilt) in between.
	st := conn.flux.Load()
	if st == nil {
		return fmt.Errorf("%w: Flux is not installed in this cluster", ErrUnsupportedKind)
	}
	gvr, ok := st.gvrs[resource]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnsupportedKind, resource)
	}
	obj, _, err := m.FluxObject(id, resource, namespace, name)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(boundedConfig(conn.impersonatedRestConfig(actingUser, actingGroup)))
	if err != nil {
		return fmt.Errorf("k8s: failed to create dynamic client: %w", err)
	}
	res := dyn.Resource(gvr).Namespace(namespace)
	if keep && (resource == "kustomizations" || resource == "helmreleases") {
		if _, err := res.Patch(ctx, name, types.MergePatchType, FluxSuspendPatch(true, time.Now()), metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("k8s: failed to suspend %s %s/%s before deleting it: %w", resource, namespace, name, err)
		}
	}
	if err := res.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return ErrResourceNotFound
		}
		return fmt.Errorf("k8s: failed to delete %s %s/%s: %w", resource, namespace, name, err)
	}
	secretName, _, _ := unstructured.NestedString(obj.Object, "spec", "secretRef", "name")
	if !deleteSecret || secretName == "" {
		return nil
	}
	client, err := conn.actionClientset(actingUser, actingGroup)
	if err != nil {
		return err
	}
	secret, err := client.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("k8s: failed to read the credentials secret %s: %w", secretName, err)
	}
	if secret.Labels[FluxCredentialsLabel] != obj.GetKind()+"."+name {
		return nil // not the one Bayplan made for this source: left alone
	}
	if err := client.CoreV1().Secrets(namespace).Delete(ctx, secretName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("k8s: failed to delete the credentials secret %s: %w", secretName, err)
	}
	return nil
}
