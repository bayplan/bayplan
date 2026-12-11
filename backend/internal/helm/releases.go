package helm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/downloader"
	"helm.sh/helm/v3/pkg/getter"
	"helm.sh/helm/v3/pkg/registry"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/repo"
	"helm.sh/helm/v3/pkg/storage/driver"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/bayplan/bayplan/internal/k8s"
)

// ErrReleaseNotFound: the release does not exist in that namespace.
var ErrReleaseNotFound = errors.New("helm: release not found")

// ErrInvalidInput: invalid values or chart (400, not 500).
var ErrInvalidInput = errors.New("helm: invalid input")

// actionTimeout bounds installs and upgrades. No Wait (we do not wait for the
// pods to be ready: the UI already shows the workloads' state), so this is
// only the time to apply the manifests.
const actionTimeout = 5 * time.Minute

// restGetter adapts a rest.Config (already impersonated) to what the Helm SDK
// needs to talk to the cluster. It is the piece that allows using Helm without
// a kubeconfig on disk: Helm is designed for the CLI and expects a file; here
// cluster access comes from the Manager and the user's identity.
type restGetter struct {
	cfg       *rest.Config
	namespace string
}

func (g *restGetter) ToRESTConfig() (*rest.Config, error) { return rest.CopyConfig(g.cfg), nil }

func (g *restGetter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(g.cfg)
	if err != nil {
		return nil, err
	}
	return memory.NewMemCacheClient(dc), nil
}

func (g *restGetter) ToRESTMapper() (meta.RESTMapper, error) {
	dc, err := g.ToDiscoveryClient()
	if err != nil {
		return nil, err
	}
	return restmapper.NewShortcutExpander(restmapper.NewDeferredDiscoveryRESTMapper(dc), dc, nil), nil
}

func (g *restGetter) ToRawKubeConfigLoader() clientcmd.ClientConfig {
	// Only used to resolve the default namespace: an empty kubeconfig with the
	// override is enough.
	return clientcmd.NewDefaultClientConfig(clientcmdapi.Config{}, &clientcmd.ConfigOverrides{
		Context: clientcmdapi.Context{Namespace: g.namespace},
	})
}

// Client runs Helm actions on a cluster with a specific identity.
type Client struct {
	repos  *Repos
	logger *slog.Logger
}

func NewClient(repos *Repos, logger *slog.Logger) *Client {
	return &Client{repos: repos, logger: logger}
}

func (c *Client) config(cfg *rest.Config, namespace string) (*action.Configuration, error) {
	ac := new(action.Configuration)
	getter := &restGetter{cfg: cfg, namespace: namespace}
	debug := func(format string, v ...any) { c.logger.Debug("helm: " + fmt.Sprintf(format, v...)) }
	if err := ac.Init(getter, namespace, "secrets", debug); err != nil {
		return nil, fmt.Errorf("helm: failed to initialize: %w", err)
	}
	return ac, nil
}

// ReleaseSummary is the row of the release list.
type ReleaseSummary struct {
	Name        string    `json:"name"`
	Namespace   string    `json:"namespace"`
	Revision    int       `json:"revision"`
	Status      string    `json:"status"`
	Chart       string    `json:"chart"`
	Version     string    `json:"chartVersion"`
	AppVersion  string    `json:"appVersion"`
	Updated     time.Time `json:"updated"`
	Description string    `json:"description,omitempty"`
	// ManifestOwner: the Flux object named by the labels helm-controller puts
	// on the rendered objects, if any. Internal: the handler turns it into
	// Origin (k8s.HelmReleaseOrigin), which also looks at the Flux cache.
	ManifestOwner *k8s.GitOpsOwner `json:"-"`
	Origin        *k8s.Origin      `json:"origin,omitempty"`
}

func summarize(r *release.Release) ReleaseSummary {
	s := ReleaseSummary{Name: r.Name, Namespace: r.Namespace, Revision: r.Version, ManifestOwner: k8s.FluxOwnerFromManifest(r.Manifest)}
	if r.Info != nil {
		s.Status = string(r.Info.Status)
		s.Updated = r.Info.LastDeployed.Time
		s.Description = r.Info.Description
	}
	if r.Chart != nil && r.Chart.Metadata != nil {
		s.Chart = r.Chart.Metadata.Name
		s.Version = r.Chart.Metadata.Version
		s.AppVersion = r.Chart.Metadata.AppVersion
	}
	return s
}

// List returns the releases of the given namespaces (empty = all), including
// failed and in-progress ones: hiding them is exactly what must not be done.
func (c *Client) List(ctx context.Context, cfg *rest.Config, namespaces []string) ([]ReleaseSummary, error) {
	run := func(ns string) ([]*release.Release, error) {
		ac, err := c.config(cfg, ns)
		if err != nil {
			return nil, err
		}
		l := action.NewList(ac)
		l.All = true
		l.AllNamespaces = ns == ""
		l.SetStateMask()
		return l.Run()
	}
	var all []*release.Release
	if len(namespaces) == 0 {
		rs, err := run("")
		if err != nil {
			return nil, fmt.Errorf("helm: failed to list releases: %w", err)
		}
		all = rs
	} else {
		for _, ns := range namespaces {
			rs, err := run(ns)
			if err != nil {
				return nil, fmt.Errorf("helm: failed to list releases in %s: %w", ns, err)
			}
			all = append(all, rs...)
		}
	}
	out := make([]ReleaseSummary, 0, len(all))
	for _, r := range all {
		out = append(out, summarize(r))
	}
	_ = ctx
	return out, nil
}

// ReleaseDetail is what the release panel shows.
type ReleaseDetail struct {
	ReleaseSummary
	Notes    string           `json:"notes,omitempty"`
	Values   string           `json:"values"`   // user-supplied values (YAML)
	Manifest string           `json:"manifest"` // rendered manifests
	History  []ReleaseSummary `json:"history"`
}

func (c *Client) Get(ctx context.Context, cfg *rest.Config, namespace, name string) (ReleaseDetail, error) {
	ac, err := c.config(cfg, namespace)
	if err != nil {
		return ReleaseDetail{}, err
	}
	rel, err := action.NewGet(ac).Run(name)
	if err != nil {
		return ReleaseDetail{}, translateErr(err)
	}
	d := ReleaseDetail{ReleaseSummary: summarize(rel), Manifest: rel.Manifest}
	if rel.Info != nil {
		d.Notes = rel.Info.Notes
	}
	if vals, err := chartutil.Values(rel.Config).YAML(); err == nil {
		d.Values = vals
	}
	hist, err := action.NewHistory(ac).Run(name)
	if err == nil {
		for _, h := range hist {
			d.History = append(d.History, summarize(h))
		}
	}
	_ = ctx
	return d, nil
}

// ChartInfo is what the UI needs to prepare an install: the default values
// (values.yaml) and the README.
type ChartInfo struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	AppVersion    string `json:"appVersion,omitempty"`
	Description   string `json:"description,omitempty"`
	DefaultValues string `json:"defaultValues"`
	Readme        string `json:"readme,omitempty"`
}

// ChartRef identifies a chart within a repo.
type ChartRef struct {
	Repo    Repo
	Chart   string
	Version string
}

// chartSegment is one component of a chart name: what Helm repo indexes and
// OCI repositories use, without anything that could read as a path ("..",
// a leading dot, separators, spaces, ':' or '@').
var chartSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*(\.[A-Za-z0-9_-]+)*$`)

// ValidateChartName rejects chart names that are not a plain name. The name
// comes from the URL and is joined into OCI references and index lookups. It
// also mattered while charts were fetched with the SDK's LocateChart, which
// looks for a LOCAL path with that name before asking the repo (Helm issue
// #7862): with "../../etc" the panel would read and return values.yaml/README
// of the server's own directories; kept as defence in depth. OCI repos
// may nest the chart ("team/chart"), so "/" is allowed there between valid
// segments.
func ValidateChartName(name string, oci bool) error {
	if name == "" || len(name) > 255 {
		return fmt.Errorf("%w: invalid chart name", ErrInvalidInput)
	}
	segs := []string{name}
	if oci {
		segs = strings.Split(name, "/")
	}
	for _, seg := range segs {
		if !chartSegment.MatchString(seg) {
			return fmt.Errorf("%w: invalid chart name %q", ErrInvalidInput, name)
		}
	}
	return nil
}

// chartFetchTimeout bounds one chart download. Helm's OCI client takes no
// context, so for OCI it is the deadline of the context its requests carry
// (see ociHTTPClient); HTTP fetches are bounded by the getter's own timeout.
const chartFetchTimeout = 2 * time.Minute

// loadChart downloads (or takes from cache) the chart and loads it.
//
// Not ChartPathOptions.LocateChart: it always fetches through getter.All,
// Helm's default HTTP getter with its own transport, so installs, upgrades
// and the chart view reached cloud metadata addresses that the index fetch
// and the connection test refuse. Same steps here with guardedProviders and,
// for OCI, the guarded registry client.
func (c *Client) loadChart(ctx context.Context, ref ChartRef) (*chart.Chart, error) {
	if err := ValidateChartName(ref.Chart, ref.Repo.IsOCI()); err != nil {
		return nil, err
	}
	entry, err := c.repos.Entry(ref.Repo)
	if err != nil {
		return nil, err
	}
	c.repos.maybePruneCache(time.Now())
	settings := c.repos.EnvSettings()
	if err := os.MkdirAll(settings.RepositoryCache, 0o700); err != nil {
		return nil, fmt.Errorf("helm: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, chartFetchTimeout)
	defer cancel()
	insecure := ref.Repo.InsecureSkipTLS
	dl := downloader.ChartDownloader{
		Out:              io.Discard,
		Getters:          guardedProviders(insecure),
		Options:          []getter.Option{getter.WithInsecureSkipVerifyTLS(insecure)},
		RepositoryConfig: settings.RepositoryConfig,
		RepositoryCache:  settings.RepositoryCache,
	}
	name := ref.Chart
	if ref.Repo.IsOCI() {
		name = strings.TrimSuffix(ref.Repo.URL, "/") + "/" + ref.Chart
		rc, err := c.repos.registryClient(ctx, ref.Repo)
		if err != nil {
			return nil, err
		}
		dl.RegistryClient = rc
		dl.Getters = append(dl.Getters, getter.Provider{Schemes: []string{registry.OCIScheme}, New: getter.NewOCIGetter})
		dl.Options = append(dl.Options, getter.WithRegistryClient(rc))
		path, _, err := dl.DownloadTo(name, ref.Version, settings.RepositoryCache)
		if err != nil {
			return nil, fmt.Errorf("%w: could not fetch %s: %v", ErrInvalidInput, name, err)
		}
		return loader.Load(path)
	}
	chartURL, err := repo.FindChartInAuthAndTLSAndPassRepoURL(ref.Repo.URL, entry.Username, entry.Password, name, ref.Version,
		"", "", "", insecure, false, dl.Getters)
	if err != nil {
		return nil, fmt.Errorf("%w: could not fetch chart %s (%s): %v", ErrInvalidInput, name, ref.Version, err)
	}
	// The index may point the archive at another host: the repo's password
	// goes only to the repo's own scheme and host (port included), the rule
	// LocateChart applied.
	if sameOrigin(ref.Repo.URL, chartURL) {
		dl.Options = append(dl.Options, getter.WithBasicAuth(entry.Username, entry.Password))
	}
	path, _, err := dl.DownloadTo(chartURL, ref.Version, settings.RepositoryCache)
	if err != nil {
		return nil, fmt.Errorf("%w: could not fetch chart %s (%s): %v", ErrInvalidInput, name, ref.Version, err)
	}
	ch, err := loader.Load(path)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid chart: %v", ErrInvalidInput, err)
	}
	return ch, nil
}

// sameOrigin reports whether two URLs share scheme and host:port.
func sameOrigin(a, b string) bool {
	u1, err1 := url.Parse(a)
	u2, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && u1.Scheme == u2.Scheme && strings.EqualFold(u1.Host, u2.Host)
}

// Chart returns a chart's metadata, default values.yaml and README.
func (c *Client) Chart(ctx context.Context, ref ChartRef) (ChartInfo, error) {
	ch, err := c.loadChart(ctx, ref)
	if err != nil {
		return ChartInfo{}, err
	}
	info := ChartInfo{Name: ch.Name(), Version: ch.Metadata.Version, AppVersion: ch.Metadata.AppVersion, Description: ch.Metadata.Description}
	for _, f := range ch.Raw {
		switch strings.ToLower(f.Name) {
		case "values.yaml":
			info.DefaultValues = string(f.Data)
		case "readme.md":
			info.Readme = string(f.Data)
		}
	}
	return info, nil
}

func parseValues(raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}, nil
	}
	vals, err := chartutil.ReadValues([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid values YAML: %v", ErrInvalidInput, err)
	}
	return vals, nil
}

// InstallOptions are the parameters of an install or upgrade.
type InstallOptions struct {
	Name            string
	Namespace       string
	Values          string // YAML
	CreateNamespace bool
	DryRun          bool
}

// Install installs the chart. With DryRun it renders and validates on the
// server without creating anything (equivalent to `helm install
// --dry-run=server`).
func (c *Client) Install(ctx context.Context, cfg *rest.Config, ref ChartRef, opts InstallOptions) (ReleaseSummary, string, error) {
	ch, err := c.loadChart(ctx, ref)
	if err != nil {
		return ReleaseSummary{}, "", err
	}
	if req := ch.Metadata.Dependencies; req != nil {
		if err := action.CheckDependencies(ch, req); err != nil {
			return ReleaseSummary{}, "", fmt.Errorf("%w: the chart has unpackaged dependencies: %v", ErrInvalidInput, err)
		}
	}
	vals, err := parseValues(opts.Values)
	if err != nil {
		return ReleaseSummary{}, "", err
	}
	ac, err := c.config(cfg, opts.Namespace)
	if err != nil {
		return ReleaseSummary{}, "", err
	}
	inst := action.NewInstall(ac)
	inst.ReleaseName = opts.Name
	inst.Namespace = opts.Namespace
	inst.CreateNamespace = opts.CreateNamespace
	inst.Timeout = actionTimeout
	inst.DryRun = opts.DryRun
	if opts.DryRun {
		inst.DryRunOption = "server"
	}
	rctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	rel, err := inst.RunWithContext(rctx, ch, vals)
	if err != nil {
		return ReleaseSummary{}, "", translateErr(err)
	}
	return summarize(rel), rel.Manifest, nil
}

// Upgrade updates an existing release to the given version/values. Always
// with the given values (no ReuseValues): the UI starts from the current
// values, so what arrives is the complete truth.
func (c *Client) Upgrade(ctx context.Context, cfg *rest.Config, ref ChartRef, opts InstallOptions) (ReleaseSummary, string, error) {
	ch, err := c.loadChart(ctx, ref)
	if err != nil {
		return ReleaseSummary{}, "", err
	}
	vals, err := parseValues(opts.Values)
	if err != nil {
		return ReleaseSummary{}, "", err
	}
	ac, err := c.config(cfg, opts.Namespace)
	if err != nil {
		return ReleaseSummary{}, "", err
	}
	up := action.NewUpgrade(ac)
	up.Namespace = opts.Namespace
	up.Timeout = actionTimeout
	up.DryRun = opts.DryRun
	if opts.DryRun {
		up.DryRunOption = "server"
	}
	rctx, cancel := context.WithTimeout(ctx, actionTimeout)
	defer cancel()
	rel, err := up.RunWithContext(rctx, opts.Name, ch, vals)
	if err != nil {
		return ReleaseSummary{}, "", translateErr(err)
	}
	return summarize(rel), rel.Manifest, nil
}

// Rollback goes back to the given revision (0 = the previous one).
func (c *Client) Rollback(ctx context.Context, cfg *rest.Config, namespace, name string, revision int) error {
	ac, err := c.config(cfg, namespace)
	if err != nil {
		return err
	}
	rb := action.NewRollback(ac)
	rb.Version = revision
	rb.Timeout = actionTimeout
	_ = ctx
	return translateErr(rb.Run(name))
}

// Uninstall uninstalls the release (without keeping history).
func (c *Client) Uninstall(ctx context.Context, cfg *rest.Config, namespace, name string) error {
	ac, err := c.config(cfg, namespace)
	if err != nil {
		return err
	}
	un := action.NewUninstall(ac)
	un.Timeout = actionTimeout
	_ = ctx
	_, err = un.Run(name)
	return translateErr(err)
}

func translateErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return ErrReleaseNotFound
	}
	return err
}
