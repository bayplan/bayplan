package gitops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bayplan/bayplan/internal/crypto"

	"github.com/bayplan/bayplan/internal/netguard"
)

// Commit status: after a sync, the source can report its result on the
// commit in the git host (the check mark next to the commit in GitHub,
// GitLab, Gitea/Forgejo or Bitbucket Cloud), so whoever pushed sees whether
// it reached the cluster without opening Bayplan. It uses the source's own
// HTTPS token, which then needs permission to write commit statuses.
const (
	ProviderGitHub    = "github"
	ProviderGitLab    = "gitlab"
	ProviderGitea     = "gitea"
	ProviderBitbucket = "bitbucket"
)

// ValidProvider says whether p is a commit status provider ("" = off).
func ValidProvider(p string) bool {
	switch p {
	case "", ProviderGitHub, ProviderGitLab, ProviderGitea, ProviderBitbucket:
		return true
	}
	return false
}

// commitStatusTimeout bounds one report: a slow git host must not hold the
// source's sync slot.
const commitStatusTimeout = 15 * time.Second

// commitStatus is what is reported for one sync.
type commitStatus struct {
	SHA         string
	Success     bool
	Context     string // stable per cluster and source: a new report replaces the previous one
	Description string
	TargetURL   string
}

// commitStatusRequest builds the provider's API call. The API host is always
// the repository's host, except for github.com and bitbucket.org, whose API
// lives on a fixed host of the same provider: the token is never sent
// anywhere else, whatever the provider chosen (an editor who picks "github"
// for a GitLab repo only gets a 404 from that same GitLab). Pure.
func commitStatusRequest(provider, repoURL, username, token string, st commitStatus) (*http.Request, error) {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("commit status needs an http(s) repository URL")
	}
	path := repoPath(repoURL)
	parts := strings.Split(path, "/")
	host := strings.ToLower(u.Hostname())
	base := u.Scheme + "://" + u.Host
	if len(parts) < 2 {
		return nil, fmt.Errorf("cannot tell the owner and repository from %q", path)
	}
	var endpoint string
	var body any
	headers := map[string]string{}
	state := map[bool]string{true: "success", false: "failure"}[st.Success]
	switch provider {
	case ProviderGitHub:
		if len(parts) != 2 {
			return nil, fmt.Errorf("a GitHub repository path is owner/repo, not %q", path)
		}
		api := base + "/api/v3" // GitHub Enterprise Server
		if host == "github.com" {
			api = "https://api.github.com"
		}
		endpoint = api + "/repos/" + escapeSegments(parts) + "/statuses/" + url.PathEscape(st.SHA)
		body = map[string]string{"state": state, "context": st.Context, "description": st.Description, "target_url": st.TargetURL}
		headers["Authorization"] = "Bearer " + token
		headers["Accept"] = "application/vnd.github+json"
	case ProviderGitLab:
		// Groups nest (group/sub/repo): the project is addressed by its whole
		// path, URL-encoded as a single segment.
		project := strings.ReplaceAll(url.PathEscape(path), "/", "%2F")
		endpoint = base + "/api/v4/projects/" + project + "/statuses/" + url.PathEscape(st.SHA)
		gl := map[bool]string{true: "success", false: "failed"}[st.Success]
		body = map[string]string{"state": gl, "name": st.Context, "description": st.Description, "target_url": st.TargetURL}
		headers["PRIVATE-TOKEN"] = token
	case ProviderGitea:
		if len(parts) != 2 {
			return nil, fmt.Errorf("a Gitea repository path is owner/repo, not %q", path)
		}
		endpoint = base + "/api/v1/repos/" + escapeSegments(parts) + "/statuses/" + url.PathEscape(st.SHA)
		body = map[string]string{"state": state, "context": st.Context, "description": st.Description, "target_url": st.TargetURL}
		headers["Authorization"] = "token " + token
	case ProviderBitbucket:
		// Only Bitbucket Cloud: Bitbucket Data Center has another API.
		if host != "bitbucket.org" || len(parts) != 2 {
			return nil, errors.New("Bitbucket commit status needs a bitbucket.org/workspace/repo URL")
		}
		endpoint = "https://api.bitbucket.org/2.0/repositories/" + escapeSegments(parts) + "/commit/" + url.PathEscape(st.SHA) + "/statuses/build"
		bb := map[bool]string{true: "SUCCESSFUL", false: "FAILED"}[st.Success]
		target := st.TargetURL
		if target == "" {
			// Required by Bitbucket; without a public URL configured, the
			// repository itself.
			target = "https://bitbucket.org/" + path
		}
		body = map[string]string{"key": bitbucketKey(st.Context), "name": st.Context, "state": bb, "description": st.Description, "url": target}
		// An app password goes with its username; an access token (repository
		// or workspace) is a bearer, cloned with the x-token-auth user.
		if username != "" && username != "x-token-auth" && username != "git" {
			headers["Authorization"] = basicAuth(username, token)
		} else {
			headers["Authorization"] = "Bearer " + token
		}
	default:
		return nil, fmt.Errorf("unknown commit status provider %q", provider)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Bayplan")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req, nil
}

func escapeSegments(parts []string) string {
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = url.PathEscape(p)
	}
	return strings.Join(out, "/")
}

func basicAuth(user, pass string) string {
	r, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	r.SetBasicAuth(user, pass)
	return r.Header.Get("Authorization")
}

// bitbucketKey: Bitbucket's key is at most 40 characters; a longer context
// is shortened to a stable hash of it.
func bitbucketKey(context string) string {
	if len(context) <= 40 {
		return context
	}
	sum := sha256.Sum256([]byte(context))
	return "bayplan-" + hex.EncodeToString(sum[:])[:24]
}

// commitStatusClient goes through the guarded dialer like the clone, and
// never follows a redirect: a custom header such as PRIVATE-TOKEN would be
// forwarded to whatever host the redirect names.
var commitStatusClient = &http.Client{
	Timeout:   commitStatusTimeout,
	Transport: &http.Transport{DialContext: guardedDialer().DialContext, Proxy: netguard.Proxy, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func sendCommitStatus(ctx context.Context, req *http.Request) error {
	resp, err := commitStatusClient.Do(req.WithContext(ctx))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	return fmt.Errorf("%s answered %d: %s", req.URL.Host, resp.StatusCode, strings.TrimSpace(string(msg)))
}

// maxStatusDescription: GitHub rejects a description over 140 characters.
const maxStatusDescription = 140

func statusDescription(success bool, applied int, cluster string) string {
	var d string
	if success {
		noun := "objects"
		if applied == 1 {
			noun = "object"
		}
		d = fmt.Sprintf("Applied %d %s to %s", applied, noun, cluster)
	} else {
		// The error text stays in Bayplan: the repository may be public, and
		// the message can name namespaces, objects or RBAC rules of the cluster.
		d = fmt.Sprintf("Sync to %s failed; see Bayplan for the details", cluster)
	}
	if len(d) > maxStatusDescription {
		d = d[:maxStatusDescription]
	}
	return d
}

// statusContext names a source's status on the git host. It uses the cluster
// id, not its display name: renaming a cluster must not start a second status
// next to a stale one (which a branch protection rule may still require).
// The description still names the cluster. Pure.
func statusContext(clusterID int64, source string) string {
	return fmt.Sprintf("bayplan/cluster-%d/%s", clusterID, source)
}

// reportCommitStatus posts the result of a sync when the source asks for it
// and it is not already reported (same commit and result as the last report:
// a periodic sync of an unchanged repo does not post again). The outcome is
// stored so the UI can show why a report fails (usually a read-only token).
func (r *Reconciler) reportCommitStatus(ctx context.Context, s Source, res SyncResult, syncErr error) {
	if s.CommitStatus == "" || res.Commit == "" || !s.HasToken || s.AuthType != AuthHTTPS {
		return
	}
	success := syncErr == nil
	statusCtx := statusContext(s.ClusterID, s.Name)
	// The context is part of the key: when it changes (an upgrade that renamed
	// it, or a renamed source) the commit already deployed is reported again
	// under the new context, so a branch rule requiring it does not wait for
	// the next push.
	sent := statusCtx + "@" + res.Commit + ":" + map[bool]string{true: "success", false: "failure"}[success]
	if sent == s.commitStatusSent {
		return
	}
	cluster := r.clusterName(ctx, s.ClusterID)
	st := commitStatus{
		SHA:         res.Commit,
		Success:     success,
		Context:     statusCtx,
		Description: statusDescription(success, len(res.Applied), cluster),
	}
	if base := r.publicURL(ctx); base != "" {
		st.TargetURL = fmt.Sprintf("%s/clusters/%d/gitops", base, s.ClusterID)
	}
	err := func() error {
		tok, err := r.keyring.Decrypt(crypto.KeyID(s.keyID), s.tokenEncrypted)
		if err != nil {
			return fmt.Errorf("failed to decrypt credential: %w", err)
		}
		req, err := commitStatusRequest(s.CommitStatus, s.RepoURL, s.Username, string(tok), st)
		if err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(ctx, commitStatusTimeout)
		defer cancel()
		return sendCommitStatus(cctx, req)
	}()
	errText, sentValue := "", sent
	if err != nil {
		r.logger.Warn("gitops: commit status failed", "source", s.Name, "provider", s.CommitStatus, "error", err)
		errText, sentValue = err.Error(), s.commitStatusSent // retried at the next sync
	}
	if _, uerr := r.pool.Exec(ctx,
		`UPDATE gitops_sources SET commit_status_sent = NULLIF($2, ''), commit_status_error = NULLIF($3, '') WHERE id = $1`,
		s.ID, sentValue, errText,
	); uerr != nil {
		r.logger.Error("gitops: failed to save commit status", "error", uerr)
	}
}

func (r *Reconciler) clusterName(ctx context.Context, id int64) string {
	var name string
	if err := r.pool.QueryRow(ctx, `SELECT display_name FROM clusters WHERE id = $1`, id).Scan(&name); err != nil || name == "" {
		return fmt.Sprintf("cluster-%d", id)
	}
	return name
}

func (r *Reconciler) publicURL(ctx context.Context) string {
	if r.PublicURL == nil {
		return ""
	}
	return strings.TrimRight(r.PublicURL(ctx), "/")
}
