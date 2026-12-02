// Package gitops syncs manifests from a git repository to a cluster: it clones
// (depth 1) the branch, reads the YAML files under the path and applies them
// with server-side apply through k8s.Manager.Apply, with an identity of its own
// per source (bayplan:gitops:<name>) and the editors group. It is "lightweight"
// GitOps: periodic or by webhook, with optional prune and without health or
// sync waves.
package gitops

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/yaml"

	"github.com/bayplan/bayplan/internal/crypto"
	"github.com/bayplan/bayplan/internal/k8s"
	"github.com/bayplan/bayplan/internal/netguard"
	"github.com/bayplan/bayplan/internal/notify"
	"github.com/bayplan/bayplan/internal/privdir"
)

var ErrSourceNotFound = errors.New("gitops: source not found")

// ErrInvalidSource wraps the validation errors of Update that depend on the
// stored row (the handler cannot see the encrypted credential): a 400.
var ErrInvalidSource = errors.New("gitops: invalid source")

// maxManifestBytes bounds the total YAML read from a repo in one sync. A huge
// repo must not turn into hundreds of MB in memory.
const maxManifestBytes = 8 << 20

// cloneTimeout bounds the clone: an unreachable repo cannot leave the
// reconciler goroutine hanging.
const cloneTimeout = 2 * time.Minute

// Source is a GitOps source as stored.
type Source struct {
	ID        int64  `json:"id"`
	ClusterID int64  `json:"clusterId"`
	Name      string `json:"name"`
	RepoURL   string `json:"repoUrl"`
	// Branch is the ref the source follows: a branch name, a tag name or a
	// full commit hash, depending on RefType.
	Branch string `json:"branch"`
	// RefType: branch (follows its head), tag or commit (pinned: the same
	// content at every sync, for reproducible deploys and rollbacks).
	RefType   string `json:"refType"`
	Path      string `json:"path"`
	Namespace string `json:"namespace,omitempty"`
	Username  string `json:"username,omitempty"`
	HasToken  bool   `json:"hasToken"`
	// AuthType: https (token) or ssh (private key in token_encrypted).
	AuthType   string `json:"authType"`
	HasHostKey bool   `json:"hasHostKey"`
	Prune      bool   `json:"prune"`
	Kustomize  bool   `json:"kustomize"`
	// ApplyAsAdmin applies with the admins group instead of editors (CRDs and
	// other cluster-wide objects); only a cluster admin can set it or edit a
	// source that has it.
	ApplyAsAdmin bool `json:"applyAsAdmin"`
	// CommitStatus reports each sync's result on the commit in the git host
	// (github | gitlab | gitea | bitbucket; "" = off). HTTPS with a token only.
	CommitStatus      string `json:"commitStatus,omitempty"`
	CommitStatusError string `json:"commitStatusError,omitempty"`
	// SyncMode: auto applies at every interval and webhook; manual only
	// checks for drift then, and applies when someone presses sync.
	SyncMode string `json:"syncMode"`
	// Drift is the result of the last check against Git (nil = unknown).
	Drift           *DriftState     `json:"drift,omitempty"`
	LastPruned      json.RawMessage `json:"lastPruned,omitempty"`
	IntervalSeconds int             `json:"intervalSeconds"`
	Enabled         bool            `json:"enabled"`
	LastSyncAt      *time.Time      `json:"lastSyncAt,omitempty"`
	LastCommit      string          `json:"lastCommit,omitempty"`
	LastStatus      string          `json:"lastStatus"`
	LastError       string          `json:"lastError,omitempty"`
	LastApplied     json.RawMessage `json:"lastApplied,omitempty"`
	CreatedBy       string          `json:"createdBy,omitempty"`
	CreatedAt       time.Time       `json:"createdAt"`

	tokenEncrypted []byte
	keyID          string
	sshKnownHosts  string
	// inventoryInitialized: the inventory was seeded (sources created before
	// it existed seed it once from last_applied).
	inventoryInitialized bool
	// commitStatusSent is "<context>@<commit>:<state>" of the last report that
	// worked (before 0.2.0 it was "<commit>:<state>", which never matches now).
	commitStatusSent string
}

const (
	SyncModeAuto   = "auto"
	SyncModeManual = "manual"
)

// DriftState compares the cluster with the branch: what a sync would create,
// change or prune, found with a server-side dry run (the same apply, not
// persisted), so defaults and webhooks do not show up as differences.
type DriftState struct {
	CheckedAt time.Time `json:"checkedAt"`
	// Commit is the head of the branch at the check; it differs from the
	// source's lastCommit when there are commits not applied yet.
	Commit string `json:"commit,omitempty"`
	// OutOfSync: a new commit, an object to create or change, or one to prune.
	OutOfSync bool `json:"outOfSync"`
	// Objects are the ones a sync would create (operation created or
	// pendingCRD) or change (changes lists the fields).
	Objects      []k8s.ApplyResult `json:"objects,omitempty"`
	Prune        []k8s.ObjectRef   `json:"prune,omitempty"`
	InvalidFiles []InvalidFile     `json:"invalidFiles,omitempty"`
	// Error: the check itself failed (clone, render, dry run).
	Error string `json:"error,omitempty"`
}

// Reconciler keeps one goroutine per enabled source and runs the syncs
// (periodic, by webhook or manual).
type Reconciler struct {
	pool    *pgxpool.Pool
	keyring *crypto.Keyring
	k8s     *k8s.Manager
	logger  *slog.Logger
	workDir string

	// base is the server's lifetime (set by Start): the periodic loops stop
	// and an in-flight scheduled sync is cancelled on shutdown.
	base context.Context

	mu       sync.Mutex
	loops    map[int64]chan struct{} // stop channel per source
	running  map[int64]bool          // sync in progress per source
	checking map[int64]bool          // drift check in progress per source
	// pending marks a source that was asked to sync while a sync was already
	// running: the running one repeats once at the end, so a webhook for a new
	// commit is not lost until the next interval (which may be 24 h away).
	pending map[int64]bool

	// syncFn replaces syncAndRecord in the tests (nil in production).
	syncFn func(ctx context.Context, id int64, trigger string) (SyncResult, error)

	// PublicURL returns the panel's public URL (server settings), the link of
	// a commit status; nil or "" = no link.
	PublicURL func(ctx context.Context) string
}

func NewReconciler(pool *pgxpool.Pool, keyring *crypto.Keyring, mgr *k8s.Manager, logger *slog.Logger) (*Reconciler, error) {
	installGuardedTransports()
	dir := filepath.Join(os.TempDir(), "bayplan-gitops")
	if err := privdir.Ensure(dir); err != nil {
		return nil, fmt.Errorf("gitops: %w", err)
	}
	return &Reconciler{pool: pool, keyring: keyring, k8s: mgr, logger: logger, workDir: dir, base: context.Background(), loops: map[int64]chan struct{}{}, running: map[int64]bool{}, checking: map[int64]bool{}, pending: map[int64]bool{}}, nil
}

const sourceColumns = `id, cluster_id, name, repo_url, branch, path, namespace, username, token_encrypted, key_id, auth_type, ssh_known_hosts, prune, kustomize, apply_as_admin, last_pruned,
	interval_seconds, enabled, last_sync_at, last_commit, last_status, last_error, last_applied, created_by, created_at, inventory_initialized,
	commit_status, commit_status_sent, commit_status_error, sync_mode, drift, ref_type`

func scanSource(row pgx.Row) (Source, error) {
	var s Source
	var ns, user, keyID, lastCommit, lastErr, createdBy, knownHosts, csProvider, csSent, csErr *string
	var applied, pruned, drift []byte
	if err := row.Scan(&s.ID, &s.ClusterID, &s.Name, &s.RepoURL, &s.Branch, &s.Path, &ns, &user, &s.tokenEncrypted, &keyID,
		&s.AuthType, &knownHosts, &s.Prune, &s.Kustomize, &s.ApplyAsAdmin, &pruned,
		&s.IntervalSeconds, &s.Enabled, &s.LastSyncAt, &lastCommit, &s.LastStatus, &lastErr, &applied, &createdBy, &s.CreatedAt, &s.inventoryInitialized,
		&csProvider, &csSent, &csErr, &s.SyncMode, &drift, &s.RefType); err != nil {
		return Source{}, err
	}
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	s.Namespace, s.Username, s.keyID, s.LastCommit, s.LastError, s.CreatedBy = deref(ns), deref(user), deref(keyID), deref(lastCommit), deref(lastErr), deref(createdBy)
	s.HasToken = len(s.tokenEncrypted) > 0
	s.sshKnownHosts = deref(knownHosts)
	s.CommitStatus, s.commitStatusSent, s.CommitStatusError = deref(csProvider), deref(csSent), deref(csErr)
	s.HasHostKey = strings.TrimSpace(s.sshKnownHosts) != ""
	if len(applied) > 0 {
		s.LastApplied = json.RawMessage(applied)
	}
	if len(pruned) > 0 {
		s.LastPruned = json.RawMessage(pruned)
	}
	if len(drift) > 0 {
		var d DriftState
		if json.Unmarshal(drift, &d) == nil {
			s.Drift = &d
		}
	}
	return s, nil
}

func (r *Reconciler) List(ctx context.Context, clusterID int64) ([]Source, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+sourceColumns+` FROM gitops_sources WHERE cluster_id = $1 ORDER BY name`, clusterID)
	if err != nil {
		return nil, fmt.Errorf("gitops: failed to list sources: %w", err)
	}
	defer rows.Close()
	out := []Source{}
	for rows.Next() {
		s, err := scanSource(rows)
		if err != nil {
			return nil, fmt.Errorf("gitops: failed to read source: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *Reconciler) Get(ctx context.Context, id int64) (Source, error) {
	s, err := scanSource(r.pool.QueryRow(ctx, `SELECT `+sourceColumns+` FROM gitops_sources WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Source{}, ErrSourceNotFound
	}
	if err != nil {
		return Source{}, fmt.Errorf("gitops: failed to read source %d: %w", id, err)
	}
	return s, nil
}

// CreateInput holds the fields of a new source.
type CreateInput struct {
	ClusterID       int64
	Name            string
	RepoURL         string
	Branch          string
	Path            string
	Namespace       string
	Username        string
	Token           string // HTTPS token or SSH private key (PEM) depending on AuthType
	IntervalSeconds int
	CreatedBy       string
	AuthType        string
	SSHKnownHosts   string
	Prune           bool
	Kustomize       bool
	ApplyAsAdmin    bool
	CommitStatus    string
	SyncMode        string
	RefType         string
}

// Create stores the source and also returns the webhook token IN THE CLEAR,
// the only time it can be seen (only its hash is stored).
func (r *Reconciler) Create(ctx context.Context, in CreateInput) (Source, string, error) {
	var enc []byte
	var keyID *string
	if in.Token != "" {
		k, ct, err := r.keyring.Encrypt([]byte(in.Token))
		if err != nil {
			return Source{}, "", err
		}
		enc = ct
		s := string(k)
		keyID = &s
	}
	webhookToken, whKeyID, whEnc, err := r.newWebhookToken()
	if err != nil {
		return Source{}, "", err
	}
	var id int64
	err = r.pool.QueryRow(ctx,
		`INSERT INTO gitops_sources (cluster_id, name, repo_url, branch, path, namespace, username, token_encrypted, key_id, interval_seconds, webhook_token_hash, webhook_token_encrypted, webhook_key_id, created_by,
		   auth_type, ssh_known_hosts, prune, kustomize, apply_as_admin, commit_status, sync_mode, ref_type)
		 VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), NULLIF($7, ''), $8, $9, $10, $11, $12, $13, $14, $15, NULLIF($16, ''), $17, $18, $19, NULLIF($20, ''), $21, $22) RETURNING id`,
		in.ClusterID, in.Name, in.RepoURL, in.Branch, in.Path, in.Namespace, in.Username, enc, keyID, in.IntervalSeconds, hashToken(webhookToken), whEnc, string(whKeyID), in.CreatedBy,
		in.AuthType, strings.TrimSpace(in.SSHKnownHosts), in.Prune, in.Kustomize, in.ApplyAsAdmin, in.CommitStatus, in.SyncMode, in.RefType,
	).Scan(&id)
	if err != nil {
		return Source{}, "", err
	}
	s, err := r.Get(ctx, id)
	if err != nil {
		return Source{}, "", err
	}
	r.startLoop(s)
	return s, webhookToken, nil
}

// newWebhookToken generates a webhook token and its encrypted copy. It is
// stored encrypted in addition to the hash: HMAC verification
// (GitHub/Bitbucket) needs the cleartext token as the secret.
func (r *Reconciler) newWebhookToken() (string, crypto.KeyID, []byte, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", "", nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	keyID, enc, err := r.keyring.Encrypt([]byte(token))
	if err != nil {
		return "", "", nil, err
	}
	return token, keyID, enc, nil
}

// RotateWebhookToken replaces the webhook token and returns the new one IN
// THE CLEAR, the only time it can be seen. The old one stops working at once.
func (r *Reconciler) RotateWebhookToken(ctx context.Context, id int64) (string, error) {
	token, keyID, enc, err := r.newWebhookToken()
	if err != nil {
		return "", err
	}
	tag, err := r.pool.Exec(ctx,
		`UPDATE gitops_sources SET webhook_token_hash = $2, webhook_token_encrypted = $3, webhook_key_id = $4, updated_at = now() WHERE id = $1`,
		id, hashToken(token), enc, string(keyID))
	if err != nil {
		return "", fmt.Errorf("gitops: failed to rotate webhook token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return "", ErrSourceNotFound
	}
	return token, nil
}

// UpdateInput holds the editable fields of a source. The name is not
// editable: it is the identity the cluster sees (bayplan:gitops:<name>) and
// the source id, which the webhook URL and the prune label use, is kept.
// Token and SSHKnownHosts empty = keep the stored value (they are never sent
// to the client); ClearToken removes an HTTPS credential.
type UpdateInput struct {
	RepoURL         string
	Branch          string
	Path            string
	Namespace       string
	Username        string
	Token           string
	ClearToken      bool
	IntervalSeconds int
	AuthType        string
	SSHKnownHosts   string
	Prune           bool
	Kustomize       bool
	ApplyAsAdmin    bool
	CommitStatus    string
	SyncMode        string
	RefType         string
}

// Update changes a source in place and restarts its loop (the new interval
// applies and a sync runs shortly after, like on creation).
func (r *Reconciler) Update(ctx context.Context, id int64, in UpdateInput) (Source, error) {
	cur, err := r.Get(ctx, id)
	if err != nil {
		return Source{}, err
	}
	enc := cur.tokenEncrypted
	var keyID *string
	if cur.keyID != "" {
		k := cur.keyID
		keyID = &k
	}
	switch {
	case in.Token != "":
		k, ct, err := r.keyring.Encrypt([]byte(in.Token))
		if err != nil {
			return Source{}, err
		}
		enc = ct
		ks := string(k)
		keyID = &ks
	case in.ClearToken || in.AuthType != cur.AuthType:
		// An HTTPS token is not an SSH key and vice versa: switching the
		// authentication type without a new credential drops the old one.
		enc, keyID = nil, nil
	case len(enc) > 0 && !sameRepo(cur.RepoURL, in.RepoURL):
		// The stored credential was entered for that repository. On another
		// host, whoever edits the source (an editor who never saw the token)
		// could have it sent to a server of their own; on the same host, a
		// token usually reaches more repos than this one (org-wide read), so
		// the editor could have a private repo they cannot read applied to a
		// cluster they can. Another repository needs the credential typed
		// again; branch and path stay editable (same repository, same scope).
		return Source{}, fmt.Errorf("%w: changing the repository requires entering the credential again", ErrInvalidSource)
	}
	knownHosts := strings.TrimSpace(in.SSHKnownHosts)
	if in.AuthType == AuthSSH {
		// known_hosts identifies the old server: on another host it is not
		// reused (the sync would fail verifying it anyway).
		if knownHosts == "" && cur.AuthType == AuthSSH && sameRepoHost(cur.RepoURL, in.RepoURL) {
			knownHosts = cur.sshKnownHosts
		}
		if len(enc) == 0 {
			return Source{}, fmt.Errorf("%w: an SSH source needs the private key", ErrInvalidSource)
		}
		if strings.TrimSpace(knownHosts) == "" {
			return Source{}, fmt.Errorf("%w: an SSH source needs sshKnownHosts (the output of ssh-keyscan <host>)", ErrInvalidSource)
		}
	} else {
		knownHosts = ""
	}
	if in.CommitStatus != "" && (in.AuthType != AuthHTTPS || len(enc) == 0) {
		return Source{}, fmt.Errorf("%w: commit status needs HTTPS authentication with a token that can write commit statuses", ErrInvalidSource)
	}
	if _, err := r.pool.Exec(ctx,
		`UPDATE gitops_sources SET repo_url = $2, branch = $3, path = $4, namespace = NULLIF($5, ''), username = NULLIF($6, ''),
		   token_encrypted = $7, key_id = $8, interval_seconds = $9, auth_type = $10, ssh_known_hosts = NULLIF($11, ''),
		   prune = $12, kustomize = $13, apply_as_admin = $14, commit_status = NULLIF($15, ''),
		   commit_status_sent = NULL, commit_status_error = NULL, sync_mode = $16, drift = NULL, ref_type = $17, updated_at = now()
		 WHERE id = $1`,
		id, in.RepoURL, in.Branch, in.Path, in.Namespace, in.Username, enc, keyID, in.IntervalSeconds, in.AuthType, knownHosts, in.Prune, in.Kustomize, in.ApplyAsAdmin, in.CommitStatus, in.SyncMode, in.RefType,
	); err != nil {
		return Source{}, fmt.Errorf("gitops: failed to update source: %w", err)
	}
	s, err := r.Get(ctx, id)
	if err != nil {
		return Source{}, err
	}
	if s.Enabled {
		r.startLoop(s)
	}
	return s, nil
}

// repoHost returns scheme://host (with port, lowercased) of an http(s)/ssh
// URL, the scp form user@host:path counting as ssh; "" if it cannot be
// parsed. The scheme is part of it: https -> http on the same host would send
// the token in the clear.
func repoHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return ""
		}
		return strings.ToLower(u.Scheme + "://" + u.Host)
	}
	if at := strings.Index(raw, "@"); at >= 0 {
		raw = raw[at+1:]
	}
	if i := strings.Index(raw, ":"); i > 0 {
		return "ssh://" + strings.ToLower(raw[:i])
	}
	return ""
}

// sameRepo: same scheme + host and same repository path, ignoring a trailing
// "/" or ".git" (github.com/o/r and github.com/o/r.git are the same repo).
// The path is case-sensitive: some git servers are.
func sameRepo(a, b string) bool {
	return sameRepoHost(a, b) && repoPath(a) == repoPath(b)
}

func repoPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "://") {
		if u, err := url.Parse(raw); err == nil {
			raw = u.Path
		}
	} else if i := strings.Index(raw, ":"); i > 0 {
		raw = raw[i+1:]
	}
	raw = strings.TrimSuffix(strings.Trim(raw, "/"), ".git")
	return strings.Trim(raw, "/")
}

// sameRepoHost: an unparseable URL never counts as the same host, so the
// credential is never reused by mistake.
func sameRepoHost(a, b string) bool {
	ha := repoHost(a)
	return ha != "" && ha == repoHost(b)
}

// SetEnabled pauses or resumes a source.
func (r *Reconciler) SetEnabled(ctx context.Context, id int64, enabled bool) (Source, error) {
	if _, err := r.pool.Exec(ctx, `UPDATE gitops_sources SET enabled = $2, updated_at = now() WHERE id = $1`, id, enabled); err != nil {
		return Source{}, fmt.Errorf("gitops: failed to update source: %w", err)
	}
	s, err := r.Get(ctx, id)
	if err != nil {
		return Source{}, err
	}
	if enabled {
		r.startLoop(s)
	} else {
		r.stopLoop(id)
	}
	return s, nil
}

func (r *Reconciler) Delete(ctx context.Context, id int64) (Source, error) {
	s, err := r.Get(ctx, id)
	if err != nil {
		return Source{}, err
	}
	r.stopLoop(id)
	if _, err := r.pool.Exec(ctx, `DELETE FROM gitops_sources WHERE id = $1`, id); err != nil {
		// The source is still there: give it back its schedule.
		if s.Enabled {
			r.startLoop(s)
		}
		return Source{}, fmt.Errorf("gitops: failed to delete source: %w", err)
	}
	return s, nil
}

// VerifyWebhook authenticates a webhook call in two ways, depending on what
// the git provider allows:
//   - token in a header (X-Webhook-Token, or X-Gitlab-Token on GitLab): its
//     hash is compared with the stored one;
//   - HMAC-SHA256 signature of the body (X-Hub-Signature-256 on GitHub, also
//     Gitea/Bitbucket), using the token as the secret: it is recomputed with
//     the decrypted token.
//
// Never via query string: it would end up in the reverse proxy's access logs.
func (r *Reconciler) VerifyWebhook(ctx context.Context, id int64, headerToken, signature string, body []byte) (bool, error) {
	var hash string
	var enc []byte
	var keyID *string
	err := r.pool.QueryRow(ctx, `SELECT webhook_token_hash, webhook_token_encrypted, webhook_key_id FROM gitops_sources WHERE id = $1`, id).Scan(&hash, &enc, &keyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrSourceNotFound
	}
	if err != nil {
		return false, err
	}
	if headerToken != "" {
		return subtle.ConstantTimeCompare([]byte(hashToken(headerToken)), []byte(hash)) == 1, nil
	}
	if signature == "" || len(enc) == 0 || keyID == nil {
		return false, nil
	}
	secret, err := r.keyring.Decrypt(crypto.KeyID(*keyID), enc)
	if err != nil {
		return false, err
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(strings.ToLower(signature)), []byte(want)), nil
}

// WebhookRefs returns the refs a push webhook's body says were pushed
// ("refs/heads/main", "refs/tags/v1.2.0"), and whether the body said anything
// at all. GitHub, GitLab and Gitea send "ref"; Bitbucket Cloud sends
// push.changes[].new {type, name}. A body that says nothing (a ping, another
// event, an unknown provider) returns known=false and the caller syncs
// anyway, as before. Pure.
func WebhookRefs(body []byte) (refs []string, known bool) {
	var p struct {
		Ref  *string `json:"ref"`
		Push *struct {
			Changes []struct {
				New *struct {
					Type string `json:"type"`
					Name string `json:"name"`
				} `json:"new"`
			} `json:"changes"`
		} `json:"push"`
	}
	if json.Unmarshal(body, &p) != nil {
		return nil, false
	}
	if p.Ref != nil {
		return []string{*p.Ref}, true
	}
	if p.Push != nil {
		for _, c := range p.Push.Changes {
			if c.New == nil {
				continue
			}
			switch c.New.Type {
			case "branch":
				refs = append(refs, plumbing.NewBranchReferenceName(c.New.Name).String())
			case "tag":
				refs = append(refs, plumbing.NewTagReferenceName(c.New.Name).String())
			}
		}
		return refs, true
	}
	return nil, false
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

// Start launches the loops of every enabled source (when the binary starts).
func (r *Reconciler) Start(ctx context.Context) error {
	r.mu.Lock()
	r.base = ctx
	r.mu.Unlock()
	rows, err := r.pool.Query(ctx, `SELECT `+sourceColumns+` FROM gitops_sources WHERE enabled = TRUE`)
	if err != nil {
		return fmt.Errorf("gitops: failed to list sources: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		s, err := scanSource(rows)
		if err != nil {
			return err
		}
		r.startLoop(s)
	}
	return rows.Err()
}

func (r *Reconciler) startLoop(s Source) {
	r.mu.Lock()
	if old, ok := r.loops[s.ID]; ok {
		close(old)
	}
	stop := make(chan struct{})
	r.loops[s.ID] = stop
	base := r.base
	r.mu.Unlock()

	go func() {
		// First sync shortly after startup (not immediately: the cluster's
		// informer may still be syncing) and then every interval.
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-stop:
				return
			case <-base.Done():
				return
			case <-timer.C:
				r.Poll(base, s.ID, "schedule")
				timer.Reset(time.Duration(s.IntervalSeconds) * time.Second)
			}
		}
	}()
}

func (r *Reconciler) stopLoop(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if stop, ok := r.loops[id]; ok {
		close(stop)
		delete(r.loops, id)
	}
}

// SyncResult is what a manual sync returns.
type SyncResult struct {
	Commit  string            `json:"commit"`
	Applied []k8s.ApplyResult `json:"applied"`
	Pruned  []k8s.ObjectRef   `json:"pruned,omitempty"`
	// PruneSkipped are objects with the source label that are no longer in
	// the repo but were not deleted (see PruneCandidates).
	PruneSkipped []PruneSkip `json:"pruneSkipped,omitempty"`
	// InvalidFiles are the YAML files that look like manifests but could not
	// be parsed: they are not applied and they make the sync fail.
	InvalidFiles []InvalidFile `json:"invalidFiles,omitempty"`
	Skipped      bool          `json:"skipped"` // a sync was already in progress; it will run again when it ends
}

// InvalidFile is a repo file that looks like a manifest but does not parse.
type InvalidFile struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// Sync clones, applies and persists the result. trigger is informational
// (schedule | webhook | manual). Only one sync per source at a time: a call
// that arrives while another is running returns Skipped and the running one
// repeats once at the end, so the newest commit is always applied.
func (r *Reconciler) Sync(ctx context.Context, id int64, trigger string) (SyncResult, error) {
	r.mu.Lock()
	if r.running[id] {
		r.pending[id] = true
		r.mu.Unlock()
		return SyncResult{Skipped: true}, nil
	}
	r.running[id] = true
	r.mu.Unlock()
	for {
		run := r.syncAndRecord
		if r.syncFn != nil {
			run = r.syncFn
		}
		res, err := run(ctx, id, trigger)
		r.mu.Lock()
		if r.pending[id] && ctx.Err() == nil {
			delete(r.pending, id)
			r.mu.Unlock()
			trigger = "pending"
			continue
		}
		delete(r.pending, id)
		delete(r.running, id)
		r.mu.Unlock()
		return res, err
	}
}

func (r *Reconciler) syncAndRecord(ctx context.Context, id int64, trigger string) (SyncResult, error) {
	s, err := r.Get(ctx, id)
	if err != nil {
		return SyncResult{}, err
	}
	// A paused source only syncs on an explicit request. Without this, a
	// webhook or schedule queued (pending) before the pause would still deploy
	// when the running sync ends.
	if !s.Enabled && trigger != "manual" {
		return SyncResult{Skipped: true}, nil
	}
	started := time.Now()
	res, err := r.syncOnce(ctx, s)
	status, errText := "synced", ""
	if err != nil {
		status, errText = "error", err.Error()
		r.logger.Warn("gitops: sync failed", "source", s.Name, "trigger", trigger, "error", err)
	} else {
		r.logger.Info("gitops: sync ok", "source", s.Name, "trigger", trigger, "commit", res.Commit, "objects", len(res.Applied))
	}
	applied, _ := json.Marshal(res.Applied)
	pruned, _ := json.Marshal(res.Pruned)
	// A complete sync leaves the cluster as the commit says; a failed one
	// leaves it unknown until the next check.
	var drift []byte
	if err == nil {
		drift, _ = json.Marshal(DriftState{CheckedAt: time.Now().UTC(), Commit: res.Commit})
	}
	if _, uerr := r.pool.Exec(ctx,
		`UPDATE gitops_sources SET last_sync_at = now(), last_commit = NULLIF($2, ''), last_status = $3, last_error = NULLIF($4, ''), last_applied = $5, last_pruned = $6, drift = $7 WHERE id = $1`,
		id, res.Commit, status, errText, applied, pruned, drift,
	); uerr != nil {
		r.logger.Error("gitops: failed to save state", "error", uerr)
	}
	if herr := r.recordHistory(ctx, id, trigger, started, status, errText, res); herr != nil {
		r.logger.Error("gitops: failed to save sync history", "error", herr)
	}
	r.reportCommitStatus(ctx, s, res, err)
	return res, err
}

// FailingSources returns, per cluster, the enabled sources whose last sync
// failed, as problems for the notification engine (Kind GitOpsSource, reason
// GitOpsSyncFailed). Since is the first failure after the last success, so the
// rules' minimum duration counts from when it really started failing.
func (r *Reconciler) FailingSources(ctx context.Context) (map[int64][]k8s.Issue, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT s.cluster_id, s.name, COALESCE(s.last_error, ''),
		       (SELECT min(g.started_at) FROM gitops_syncs g
		         WHERE g.source_id = s.id AND g.status = 'error'
		           AND g.id > COALESCE((SELECT max(h.id) FROM gitops_syncs h WHERE h.source_id = s.id AND h.status = 'synced'), 0))
		  FROM gitops_sources s
		 WHERE s.enabled AND s.last_status = 'error'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]k8s.Issue{}
	for rows.Next() {
		var clusterID int64
		var name, lastErr string
		var since *time.Time
		if err := rows.Scan(&clusterID, &name, &lastErr, &since); err != nil {
			return nil, err
		}
		if len(lastErr) > 300 {
			lastErr = lastErr[:300] + "…"
		}
		is := k8s.Issue{Severity: k8s.SeverityWarning, Kind: notify.KindGitOpsSource, Name: name, Reason: notify.ReasonGitOpsSyncFailed, Detail: lastErr}
		if since != nil {
			is.Since = *since
		}
		out[clusterID] = append(out[clusterID], is)
	}
	return out, rows.Err()
}

// historyKeep is how many syncs are kept per source.
const historyKeep = 100

// SyncRecord is one sync of the history.
type SyncRecord struct {
	ID           int64           `json:"id"`
	Trigger      string          `json:"trigger"`
	StartedAt    time.Time       `json:"startedAt"`
	FinishedAt   time.Time       `json:"finishedAt"`
	Commit       string          `json:"commit,omitempty"`
	Status       string          `json:"status"`
	Error        string          `json:"error,omitempty"`
	Applied      json.RawMessage `json:"applied,omitempty"`
	Pruned       json.RawMessage `json:"pruned,omitempty"`
	PruneSkipped json.RawMessage `json:"pruneSkipped,omitempty"`
	InvalidFiles json.RawMessage `json:"invalidFiles,omitempty"`
}

func (r *Reconciler) recordHistory(ctx context.Context, id int64, trigger string, started time.Time, status, errText string, res SyncResult) error {
	asJSON := func(v any, n int) []byte {
		if n == 0 {
			return nil
		}
		b, _ := json.Marshal(v)
		return b
	}
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO gitops_syncs (source_id, trigger, started_at, commit, status, error, applied, pruned, prune_skipped, invalid_files)
		 VALUES ($1, $2, $3, NULLIF($4, ''), $5, NULLIF($6, ''), $7, $8, $9, $10)`,
		id, trigger, started, res.Commit, status, errText,
		asJSON(res.Applied, len(res.Applied)), asJSON(res.Pruned, len(res.Pruned)),
		asJSON(res.PruneSkipped, len(res.PruneSkipped)), asJSON(res.InvalidFiles, len(res.InvalidFiles)),
	); err != nil {
		return err
	}
	_, err := r.pool.Exec(ctx,
		`DELETE FROM gitops_syncs WHERE source_id = $1 AND id NOT IN (SELECT id FROM gitops_syncs WHERE source_id = $1 ORDER BY id DESC LIMIT $2)`,
		id, historyKeep)
	return err
}

// History returns the latest syncs of a source, newest first.
func (r *Reconciler) History(ctx context.Context, sourceID int64, limit int) ([]SyncRecord, error) {
	if limit <= 0 || limit > historyKeep {
		limit = historyKeep
	}
	rows, err := r.pool.Query(ctx,
		`SELECT id, trigger, started_at, finished_at, COALESCE(commit, ''), status, COALESCE(error, ''), applied, pruned, prune_skipped, invalid_files
		 FROM gitops_syncs WHERE source_id = $1 ORDER BY id DESC LIMIT $2`, sourceID, limit)
	if err != nil {
		return nil, fmt.Errorf("gitops: failed to read history: %w", err)
	}
	defer rows.Close()
	out := []SyncRecord{}
	for rows.Next() {
		var h SyncRecord
		var applied, pruned, skipped, invalid []byte
		if err := rows.Scan(&h.ID, &h.Trigger, &h.StartedAt, &h.FinishedAt, &h.Commit, &h.Status, &h.Error, &applied, &pruned, &skipped, &invalid); err != nil {
			return nil, err
		}
		h.Applied, h.Pruned, h.PruneSkipped, h.InvalidFiles = rawOrNil(applied), rawOrNil(pruned), rawOrNil(skipped), rawOrNil(invalid)
		out = append(out, h)
	}
	return out, rows.Err()
}

func rawOrNil(b []byte) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	return json.RawMessage(b)
}

// InventoryKey identifies an object in a source's inventory.
type InventoryKey struct{ Group, Kind, Namespace, Name string }

func inventoryKeyOfApplied(a k8s.ApplyResult) InventoryKey {
	gv, _ := schema.ParseGroupVersion(a.APIVersion)
	return InventoryKey{gv.Group, a.Kind, a.Namespace, a.Name}
}

func inventoryKeyOfRef(e k8s.ObjectRef) InventoryKey {
	return InventoryKey{e.Group, e.Kind, e.Namespace, e.Name}
}

// recordInventory adds what was just applied (even by a sync that failed
// halfway: those objects were written) to the source's inventory, seeding it
// first from last_applied if the source predates the inventory.
func (r *Reconciler) recordInventory(ctx context.Context, s Source, applied []k8s.ApplyResult) error {
	keys := make([]InventoryKey, 0, len(applied))
	if !s.inventoryInitialized {
		var prev []k8s.ApplyResult
		if s.LastStatus == "synced" && len(s.LastApplied) > 0 {
			_ = json.Unmarshal(s.LastApplied, &prev)
		}
		for _, a := range prev {
			keys = append(keys, inventoryKeyOfApplied(a))
		}
	}
	for _, a := range applied {
		keys = append(keys, inventoryKeyOfApplied(a))
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, k := range keys {
		if _, err := tx.Exec(ctx,
			`INSERT INTO gitops_inventory (source_id, grp, kind, namespace, name) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
			s.ID, k.Group, k.Kind, k.Namespace, k.Name); err != nil {
			return err
		}
	}
	if !s.inventoryInitialized {
		if _, err := tx.Exec(ctx, `UPDATE gitops_sources SET inventory_initialized = TRUE WHERE id = $1`, s.ID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (r *Reconciler) loadInventory(ctx context.Context, sourceID int64) (map[InventoryKey]bool, error) {
	rows, err := r.pool.Query(ctx, `SELECT grp, kind, namespace, name FROM gitops_inventory WHERE source_id = $1`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[InventoryKey]bool{}
	for rows.Next() {
		var k InventoryKey
		if err := rows.Scan(&k.Group, &k.Kind, &k.Namespace, &k.Name); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

func (r *Reconciler) removeInventory(ctx context.Context, sourceID int64, keys []InventoryKey) error {
	for _, k := range keys {
		if _, err := r.pool.Exec(ctx,
			`DELETE FROM gitops_inventory WHERE source_id = $1 AND grp = $2 AND kind = $3 AND namespace = $4 AND name = $5`,
			sourceID, k.Group, k.Kind, k.Namespace, k.Name); err != nil {
			return err
		}
	}
	return nil
}

// render clones the source into dir and builds what a sync would apply,
// with the same checks (Flux guard included) for a sync and a drift check.
func (r *Reconciler) render(ctx context.Context, s Source, dir string) (rendered, error) {
	cctx, cancel := context.WithTimeout(ctx, cloneTimeout)
	defer cancel()
	var auth transport.AuthMethod
	if s.HasToken {
		tok, err := r.keyring.Decrypt(crypto.KeyID(s.keyID), s.tokenEncrypted)
		if err != nil {
			return rendered{}, fmt.Errorf("failed to decrypt credential: %w", err)
		}
		if s.AuthType == AuthSSH {
			auth, err = sshAuth(s.Username, string(tok), s.sshKnownHosts, dir)
			if err != nil {
				return rendered{}, err
			}
		} else {
			user := s.Username
			if user == "" {
				user = "git" // GitHub/GitLab accept any username with a token
			}
			auth = &githttp.BasicAuth{Username: user, Password: string(tok)}
		}
	} else if s.AuthType == AuthSSH {
		return rendered{}, errors.New("an SSH source needs a private key")
	}
	commit, err := checkout(cctx, dir, s.RepoURL, s.RefType, s.Branch, auth)
	if err != nil {
		return rendered{}, err
	}

	var objs []*unstructured.Unstructured
	var invalid []InvalidFile
	if s.Kustomize {
		objs, err = buildKustomize(dir, s.Path)
	} else {
		objs, invalid, err = loadManifests(dir, s.Path)
	}
	if err != nil {
		return rendered{commit: commit}, err
	}
	if len(objs) == 0 {
		if len(invalid) > 0 {
			return rendered{commit: commit, invalid: invalid}, invalidFilesError(invalid, false)
		}
		return rendered{commit: commit}, fmt.Errorf("no YAML manifests in %q", s.Path)
	}
	labelObjects(objs, s.ID)
	actor := "gitops:" + s.Name
	group := k8s.GroupEditors
	if s.ApplyAsAdmin {
		group = k8s.GroupAdmins
	}
	// Same boundary as the panel's write routes, with no override: a source
	// that applies what Flux applies would fight it at every sync, forever.
	managed, err := r.k8s.FluxManagedForApply(ctx, s.ClusterID, objs, s.Namespace, actor, group)
	if err != nil {
		return rendered{commit: commit}, err
	}
	if len(managed) > 0 {
		return rendered{commit: commit}, fluxManagedError(managed)
	}
	// The tracking annotation is stamped once the namespace is resolved, so
	// it holds the object's real identity (see PruneCandidates).
	stamp := func(o *unstructured.Unstructured) {
		ann := o.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		ann[TrackingAnnotation] = trackingID(s.ID, o.GroupVersionKind().Group, o.GetKind(), o.GetNamespace(), o.GetName())
		o.SetAnnotations(ann)
	}
	return rendered{commit: commit, objs: objs, invalid: invalid, actor: actor, group: group, stamp: stamp}, nil
}

// rendered is a source's commit turned into the objects to apply, ready for
// a real apply (sync) or a dry run (drift check).
type rendered struct {
	commit  string
	objs    []*unstructured.Unstructured
	invalid []InvalidFile
	actor   string
	group   string
	stamp   func(*unstructured.Unstructured)
}

func (r *Reconciler) syncOnce(ctx context.Context, s Source) (SyncResult, error) {
	dir, err := os.MkdirTemp(r.workDir, fmt.Sprintf("src-%d-", s.ID))
	if err != nil {
		return SyncResult{}, fmt.Errorf("failed to create temporary directory: %w", err)
	}
	defer os.RemoveAll(dir)
	rd, err := r.render(ctx, s, dir)
	if err != nil {
		return SyncResult{Commit: rd.commit, InvalidFiles: rd.invalid}, err
	}
	commit, invalid, actor := rd.commit, rd.invalid, rd.actor
	applied, err := r.k8s.ApplyWith(ctx, s.ClusterID, rd.objs, s.Namespace, actor, rd.group, false, rd.stamp)
	if len(applied) > 0 && r.pool != nil {
		if ierr := r.recordInventory(ctx, s, applied); ierr != nil {
			// Without the inventory written, a prune now could miss what was
			// just applied (safe) but must not run on a partial view either.
			return SyncResult{Commit: commit, Applied: applied}, fmt.Errorf("failed to record the inventory: %w", ierr)
		}
	}
	if err != nil {
		return SyncResult{Commit: commit, Applied: applied}, err
	}
	res := SyncResult{Commit: commit, Applied: applied, InvalidFiles: invalid}
	// A broken manifest is not applied, so its objects are missing from
	// `applied`: pruning now would DELETE them from the cluster because of a
	// typo. The valid files are still applied, but the sync fails and does not
	// prune until the repo is fixed.
	if len(invalid) > 0 {
		return res, invalidFilesError(invalid, s.Prune)
	}
	if !s.Prune {
		return res, nil
	}
	// Prune only after a COMPLETE successful apply: if the apply failed halfway,
	// what was not applied must not be deleted for not being in the list.
	existing, err := r.k8s.ListByLabel(ctx, s.ClusterID, SourceLabel+"="+strconv.FormatInt(s.ID, 10))
	if err != nil {
		return res, fmt.Errorf("prune: %w", err)
	}
	inventory, err := r.loadInventory(ctx, s.ID)
	if err != nil {
		return res, fmt.Errorf("prune: failed to read the inventory: %w", err)
	}
	toDelete, skipped := PruneCandidates(existing, applied, s.ID, inventory)
	res.PruneSkipped = skipped
	for _, sk := range skipped {
		r.logger.Info("gitops: prune skipped", "source", s.Name, "object", sk.Ref.String(), "reason", sk.Reason)
	}
	for _, ref := range toDelete {
		if err := r.k8s.DeleteResource(ctx, s.ClusterID, ref.KindKey, ref.Namespace, ref.Name, actor, k8s.GroupAdmins); err != nil && !errors.Is(err, k8s.ErrResourceNotFound) {
			return res, fmt.Errorf("prune %s: %w", ref, err)
		}
		res.Pruned = append(res.Pruned, ref)
	}
	// Forget what was deleted, and what is gone from the cluster (deleted by
	// hand) and not applied now: if it ever reappears with forged metadata it
	// is not this source's to delete.
	if err := r.removeInventory(ctx, s.ID, StaleInventory(inventory, existing, applied, res.Pruned)); err != nil {
		r.logger.Error("gitops: failed to update the inventory", "source", s.Name, "error", err)
	}
	return res, nil
}

// StaleInventory returns the inventory entries to forget after a prune: the
// pruned objects, and those neither live (with the label) nor just applied.
// Pure, for the test.
func StaleInventory(inventory map[InventoryKey]bool, existing []k8s.ObjectRef, applied []k8s.ApplyResult, pruned []k8s.ObjectRef) []InventoryKey {
	keep := map[InventoryKey]bool{}
	for _, e := range existing {
		keep[inventoryKeyOfRef(e)] = true
	}
	for _, a := range applied {
		keep[inventoryKeyOfApplied(a)] = true
	}
	for _, p := range pruned {
		delete(keep, inventoryKeyOfRef(p))
	}
	var out []InventoryKey
	for k := range inventory {
		if !keep[k] {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return fmt.Sprint(out[i]) < fmt.Sprint(out[j]) })
	return out
}

var errLinkLocal = errors.New("the repository URL points to a link-local address (cloud metadata); not allowed")

// RejectLinkLocal rejects URLs (http, ssh or scp-like) whose host is a
// link-local IP. The check at connect time is done by guardedDialer (a URL
// with a DNS name may resolve to 169.254.169.254).
func RejectLinkLocal(raw string) error {
	host := raw
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	if i := strings.Index(host, "@"); i >= 0 {
		host = host[i+1:]
	}
	if strings.HasPrefix(host, "[") {
		if i := strings.Index(host, "]"); i >= 0 {
			host = host[1:i]
		}
	} else if i := strings.IndexAny(host, "/?#:"); i >= 0 {
		host = host[:i]
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()) {
		return errLinkLocal
	}
	return nil
}

// guardedDialer blocks the link-local range at connect time, like the notify
// webhooks and the registries validation do: DNS may point to the cloud
// metadata even if the URL does not look like it.
func guardedDialer() *net.Dialer {
	return &net.Dialer{
		Timeout: 30 * time.Second,
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			if ip := net.ParseIP(host); ip != nil && netguard.IsMetadata(ip) {
				return errLinkLocal
			}
			return nil
		},
	}
}

// installGuardedTransports registers http/https clients with the guarded
// dialer in go-git. go-git resolves the transport by scheme in a global
// registry, so it is done once when building the Reconciler.
func installGuardedTransports() {
	tr := &http.Transport{DialContext: guardedDialer().DialContext, Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 15 * time.Second}
	c := githttp.NewClient(&http.Client{Transport: tr})
	gitclient.InstallProtocol("http", c)
	gitclient.InstallProtocol("https", c)
}

const (
	AuthHTTPS = "https"
	AuthSSH   = "ssh"
	// SourceLabel marks every applied object with the source that manages it:
	// it is what allows prune without keeping an inventory in our DB (the
	// cluster is the source of truth for what exists).
	SourceLabel = "bayplan.io/gitops-source"
	// TrackingAnnotation holds the identity an object was applied with
	// (trackingID). The label only finds candidates: a label survives a copy
	// (kubectl get -o yaml | edit namespace or name | apply), the identity
	// does not match the copy, so the copy is never pruned.
	TrackingAnnotation = "bayplan.io/gitops-tracking"
	// PruneAnnotation on a live object: "disabled" keeps it out of the prune;
	// "enabled" lets a protected kind (Namespace, PVC, PV) be pruned.
	PruneAnnotation = "bayplan.io/prune"
)

// ReservedMetadataIn returns the first object that carries the GitOps label or
// tracking annotation, or "" if none does. Whoever can set them on an object
// can get it deleted by a prune source; through the YAML editor that is only
// allowed to a cluster admin (who can delete anyway), not to an editor, who
// has no delete. Pure.
func ReservedMetadataIn(objs []*unstructured.Unstructured) string {
	for _, o := range objs {
		if rawMetadataHasKey(o, "labels", SourceLabel) || rawMetadataHasKey(o, "annotations", TrackingAnnotation) {
			return o.GetKind() + "/" + o.GetName()
		}
	}
	return ""
}

// rawMetadataHasKey looks the key up in the raw metadata map, whatever the
// type of its value. GetLabels/GetAnnotations return nil as soon as ANY value
// is not a string, which would hide the reserved key next to a malformed one.
func rawMetadataHasKey(o *unstructured.Unstructured, field, key string) bool {
	meta, _ := o.Object["metadata"].(map[string]any)
	m, _ := meta[field].(map[string]any)
	_, ok := m[key]
	return ok
}

// trackingID is <source id>:<group>/<kind>:<namespace>/<name>.
func trackingID(sourceID int64, group, kind, namespace, name string) string {
	return fmt.Sprintf("%d:%s/%s:%s/%s", sourceID, group, kind, namespace, name)
}

// protectedFromPrune are the kinds whose deletion destroys more than the
// object itself (a Namespace takes everything inside; a PVC/PV, the data):
// pruned only with bayplan.io/prune: enabled. More conservative than other
// GitOps tools on purpose: removing namespace.yaml must not wipe a namespace.
var protectedFromPrune = map[string]bool{"Namespace": true, "PersistentVolumeClaim": true, "PersistentVolume": true}

// PruneSkip is a prune candidate that was kept, and why.
type PruneSkip struct {
	Ref    k8s.ObjectRef `json:"ref"`
	Reason string        `json:"reason"` // notInventoried | untracked | disabled | protected
}

// labelObjects adds the source label to every object (not to pod templates:
// a Deployment carries the label, its pods do not).
func labelObjects(objs []*unstructured.Unstructured, sourceID int64) {
	for _, o := range objs {
		labels := o.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[SourceLabel] = strconv.FormatInt(sourceID, 10)
		o.SetLabels(labels)
	}
}

// PruneCandidates splits what carries the source label in the cluster but was
// not just applied into what to delete and what to keep. Pure, for the test.
// It is kept when:
//   - notInventoried: this source never applied it according to its
//     server-side inventory (a copy, another source's object, or metadata
//     forged by someone with patch rights in the cluster);
//   - untracked: its tracking annotation is not exactly this source + its own
//     group/kind/namespace/name (a copy of an applied object keeps the label
//     but not the identity; objects applied before tracking existed get it on
//     their next apply, and those already gone from the repo are left alone);
//   - disabled: bayplan.io/prune: disabled;
//   - protected: Namespace, PVC or PV without bayplan.io/prune: enabled.
//
// An object of a kind the panel does not know is not returned by ListByLabel
// and therefore is never deleted (nor could it be).
func PruneCandidates(existing []k8s.ObjectRef, applied []k8s.ApplyResult, sourceID int64, inventory map[InventoryKey]bool) (toDelete []k8s.ObjectRef, skipped []PruneSkip) {
	keep := map[string]bool{}
	for _, a := range applied {
		gv, _ := schema.ParseGroupVersion(a.APIVersion)
		keep[gv.Group+"/"+a.Kind+"/"+a.Namespace+"/"+a.Name] = true
	}
	for _, e := range existing {
		if keep[e.Group+"/"+e.Kind+"/"+e.Namespace+"/"+e.Name] {
			continue
		}
		mode := e.Annotations[PruneAnnotation]
		switch {
		case !inventory[inventoryKeyOfRef(e)]:
			skipped = append(skipped, PruneSkip{Ref: e, Reason: "notInventoried"})
		case e.Annotations[TrackingAnnotation] != trackingID(sourceID, e.Group, e.Kind, e.Namespace, e.Name):
			skipped = append(skipped, PruneSkip{Ref: e, Reason: "untracked"})
		case mode == "disabled":
			skipped = append(skipped, PruneSkip{Ref: e, Reason: "disabled"})
		case e.Group == "" && protectedFromPrune[e.Kind] && mode != "enabled":
			skipped = append(skipped, PruneSkip{Ref: e, Reason: "protected"})
		default:
			toDelete = append(toDelete, e)
		}
	}
	return toDelete, skipped
}

// sshAuth builds go-git's SSH authentication: PEM private key (no passphrase)
// and host verification with the stored known_hosts line, which is MANDATORY:
// without it a MITM of the git server would serve manifests that would be
// applied to the cluster with the GitOps identity. The convenience of not
// pasting GitHub's key is not worth that.
func sshAuth(user, pem, knownHosts, dir string) (transport.AuthMethod, error) {
	if user == "" {
		user = "git"
	}
	auth, err := gitssh.NewPublicKeys(user, []byte(pem), "")
	if err != nil {
		return nil, fmt.Errorf("invalid SSH key: %w", err)
	}
	if strings.TrimSpace(knownHosts) == "" {
		return nil, errors.New("an SSH source needs the git server's known_hosts line (ssh-keyscan <host>)")
	}
	// go-git can only read known_hosts from a file.
	path := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(path, []byte(strings.TrimSpace(knownHosts)+"\n"), 0o600); err != nil {
		return nil, err
	}
	cb, err := gitssh.NewKnownHostsCallback(path)
	if err != nil {
		return nil, fmt.Errorf("invalid known_hosts: %w", err)
	}
	// The host key callback sees the remote address already resolved: it is
	// the place to apply the link-local block on SSH too.
	auth.HostKeyCallback = func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if tcp, ok := remote.(*net.TCPAddr); ok && netguard.IsMetadata(tcp.IP) {
			return errLinkLocal
		}
		return cb(hostname, remote, key)
	}
	return auth, nil
}

// buildKustomize runs Kustomize on path (which must contain
// kustomization.yaml) and returns the resulting objects. With the default load
// restrictions (nothing outside the directory) and no plugins: anything that
// is not pure YAML does not run on the server.
func buildKustomize(root, sub string) ([]*unstructured.Unstructured, error) {
	base, err := resolveInside(root, sub)
	if err != nil {
		return nil, err
	}
	// Kustomize reads whatever the repo files tell it to (configMapGenerator
	// files, patches…): a symlink pointing outside the clone would be an
	// arbitrary read of the server. Any symlink is rejected before building.
	if err := rejectSymlinks(base); err != nil {
		return nil, err
	}
	if err := rejectRemoteKustomize(base, base, 0); err != nil {
		return nil, err
	}
	opts := krusty.MakeDefaultOptions()
	opts.LoadRestrictions = types.LoadRestrictionsRootOnly
	res, err := krusty.MakeKustomizer(opts).Run(filesys.MakeFsOnDisk(), base)
	if err != nil {
		return nil, fmt.Errorf("kustomize build %q: %w", sub, err)
	}
	out, err := res.AsYaml()
	if err != nil {
		return nil, fmt.Errorf("kustomize build %q: %w", sub, err)
	}
	if len(out) > maxManifestBytes {
		return nil, fmt.Errorf("%w: too many manifests (more than %d MiB)", k8s.ErrInvalidManifest, maxManifestBytes>>20)
	}
	return k8s.ParseManifests(string(out))
}

// invalidFilesError describes the files that could not be parsed (only the
// first few: the message ends up in last_error and in the UI).
func invalidFilesError(invalid []InvalidFile, prune bool) error {
	const maxListed = 5
	var parts []string
	for i, f := range invalid {
		if i == maxListed {
			parts = append(parts, fmt.Sprintf("and %d more", len(invalid)-maxListed))
			break
		}
		parts = append(parts, f.Path+": "+f.Error)
	}
	msg := fmt.Sprintf("%d YAML file(s) look like manifests but could not be parsed and were not applied: %s", len(invalid), strings.Join(parts, "; "))
	if prune {
		msg += "; prune skipped so their objects are not deleted"
	}
	return errors.New(msg)
}

// looksLikeManifest reports whether some document of a YAML file has
// apiVersion or kind, i.e. whether it is meant to be a manifest (a broken one,
// if ParseManifests rejected it) rather than values.yaml or a CI config. A
// kustomization is not a manifest. A syntax error is returned as is: the file
// cannot be classified, and the caller treats it as a broken manifest.
func looksLikeManifest(data []byte) (bool, error) {
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var doc any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		m, ok := doc.(map[string]any)
		if !ok {
			continue
		}
		apiVersion, _ := m["apiVersion"].(string)
		kind, _ := m["kind"].(string)
		if strings.HasPrefix(apiVersion, "kustomize.config.k8s.io/") {
			continue
		}
		if apiVersion != "" || kind != "" {
			return true, nil
		}
	}
}

// loadManifests reads every *.yaml / *.yml under path (recursive, stable
// order by name) and parses them with the same function as the YAML editor.
// Hidden files and directories such as .git are skipped. YAML that is not a
// manifest (values.yaml, CI config) is ignored; a file that looks like a
// manifest but does not parse (syntax error, missing metadata.name...) is
// returned in invalid instead of being silently dropped: with prune, a
// dropped file would mean deleting its objects.
func loadManifests(root, sub string) (out []*unstructured.Unstructured, invalid []InvalidFile, err error) {
	base, err := resolveInside(root, sub)
	if err != nil {
		return nil, nil, err
	}
	var files []string
	err = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// A symlink in the repo may point to /proc/self/environ or to a file
		// on the server: it is neither followed nor read. WalkDir does not
		// descend into linked directories, but it does list them, and a
		// linked file would be read as-is.
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && p != base {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(p))
		if (ext == ".yaml" || ext == ".yml") && !strings.HasPrefix(d.Name(), ".") {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read %q: %w", sub, err)
	}
	sort.Strings(files)
	var total int64
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, nil, err
		}
		total += int64(len(data))
		if total > maxManifestBytes {
			return nil, nil, fmt.Errorf("%w: too many manifests (more than %d MiB)", k8s.ErrInvalidManifest, maxManifestBytes>>20)
		}
		objs, perr := k8s.ParseManifests(string(data))
		if perr != nil {
			if manifest, cerr := looksLikeManifest(data); cerr == nil && !manifest {
				continue // values.yaml, CI config, empty file
			}
			rel, _ := filepath.Rel(base, f)
			invalid = append(invalid, InvalidFile{Path: filepath.ToSlash(rel), Error: perr.Error()})
			continue
		}
		out = append(out, objs...)
	}
	return out, invalid, nil
}

// rejectRemoteKustomize walks the kustomizations from dir and rejects every
// resources/bases/components entry that is not a local file or directory:
// Kustomize treats any nonexistent path as a git URL and would clone it from
// the server (SSRF and third-party code in the build). Local references are
// followed recursively.
func rejectRemoteKustomize(root, dir string, depth int) error {
	if depth > 20 {
		return fmt.Errorf("%w: too many nested kustomizations", k8s.ErrInvalidManifest)
	}
	var data []byte
	for _, name := range []string{"kustomization.yaml", "kustomization.yml", "Kustomization"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			data = b
			break
		}
	}
	if data == nil {
		return nil // no kustomization: krusty will give its own error
	}
	// First a generic sweep of ALL the scalars in the file: not only
	// resources/bases/components can point outside (helmCharts.repo,
	// openapi.path, future fields). Any string that looks like a remote URL
	// invalidates the source, wherever it is.
	var tree any
	if err := yaml.Unmarshal(data, &tree); err != nil {
		return fmt.Errorf("%w: kustomization in %s: %v", k8s.ErrInvalidManifest, dir, err)
	}
	if ref, ok := findRemoteRef(tree); ok {
		return fmt.Errorf("%w: kustomize does not allow remote references (%s)", k8s.ErrInvalidManifest, ref)
	}
	var k struct {
		Resources  []string `yaml:"resources"`
		Bases      []string `yaml:"bases"`
		Components []string `yaml:"components"`
	}
	if err := yaml.Unmarshal(data, &k); err != nil {
		return fmt.Errorf("%w: kustomization in %s: %v", k8s.ErrInvalidManifest, dir, err)
	}
	for _, ref := range append(append(k.Resources, k.Bases...), k.Components...) {
		p := filepath.Clean(filepath.Join(dir, ref))
		if p != root && !strings.HasPrefix(p, root+string(os.PathSeparator)) {
			return fmt.Errorf("%w: %s escapes the kustomize directory", k8s.ErrInvalidManifest, ref)
		}
		st, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("%w: kustomize does not allow remote resources or nonexistent paths (%s)", k8s.ErrInvalidManifest, ref)
		}
		if st.IsDir() {
			if err := rejectRemoteKustomize(root, p, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// findRemoteRef searches a decoded YAML tree for any scalar that looks like
// a remote reference (URL with scheme, scp-like, kustomize's ?ref=, or the
// github.com/org/repo shortcut kustomize understands without a scheme). It
// returns the first one found.
func findRemoteRef(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		if looksRemote(t) {
			return t, true
		}
	case map[string]any:
		for _, x := range t {
			if r, ok := findRemoteRef(x); ok {
				return r, true
			}
		}
	case []any:
		for _, x := range t {
			if r, ok := findRemoteRef(x); ok {
				return r, true
			}
		}
	}
	return "", false
}

// Hosts kustomize accepts without a scheme (git.NewRepoSpecFromURL). A generic
// domain is no good as a criterion: label keys (app.kubernetes.io/name) have
// the same shape. Any other nonexistent path is rejected anyway by the
// existence check.
var remoteHostRe = regexp.MustCompile(`^(?:github\.com|gitlab\.com|bitbucket\.org|dev\.azure\.com|ssh\.dev\.azure\.com|visualstudio\.com)/`)

func looksRemote(s string) bool {
	s = strings.TrimSpace(s)
	return strings.Contains(s, "://") || strings.HasPrefix(s, "git@") || strings.Contains(s, "?ref=") ||
		strings.HasPrefix(s, "git::") || strings.HasPrefix(s, "hg::") || remoteHostRe.MatchString(s)
}

// resolveInside returns the real path of root/sub checking, with symlinks
// already resolved, that it is still inside the clone. The prefix comparison
// includes the separator: "/tmp/src-1" must not accept "/tmp/src-10/x".
func resolveInside(root, sub string) (string, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	base, err := filepath.EvalSymlinks(filepath.Join(realRoot, sub))
	if err != nil {
		return "", fmt.Errorf("%w: path %q does not exist in the repository", k8s.ErrInvalidManifest, sub)
	}
	if base != realRoot && !strings.HasPrefix(base, realRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: path %q escapes the repository", k8s.ErrInvalidManifest, sub)
	}
	return base, nil
}

// rejectSymlinks fails if there is any symbolic link under dir.
func rejectSymlinks(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			rel, _ := filepath.Rel(dir, p)
			return fmt.Errorf("%w: the repository contains a symbolic link (%s); they are not allowed with Kustomize", k8s.ErrInvalidManifest, rel)
		}
		return nil
	})
}

// fluxManagedError says which objects of a source Flux already applies, and
// that nothing was applied: they are changed through Flux's repository, or
// removed from this source.
func fluxManagedError(managed []k8s.FluxManagedObject) error {
	names := make([]string, 0, len(managed))
	for _, m := range managed {
		n := m.Object
		if m.Namespace != "" {
			n = m.Namespace + "/" + n
		}
		if m.Origin.Owner != nil {
			n += " (" + m.Origin.Owner.Kind + " " + m.Origin.Owner.Namespace + "/" + m.Origin.Owner.Name + ")"
		}
		names = append(names, n)
	}
	return fmt.Errorf("nothing applied: Flux manages %s; change them in Flux's repository or remove them from this source", strings.Join(names, ", "))
}

// Poll is what the interval and the webhook do: a sync in auto mode, a drift
// check in manual mode (a manual source only applies when someone asks).
func (r *Reconciler) Poll(ctx context.Context, id int64, trigger string) {
	s, err := r.Get(ctx, id)
	if err != nil {
		return
	}
	// A paused source neither syncs nor checks on its own: pausing is how an
	// operator stops deployments (e.g. during an incident), and a webhook
	// must not get around it. A manual sync still works (Sync).
	if !s.Enabled {
		return
	}
	if s.SyncMode == SyncModeManual {
		_, _ = r.Check(ctx, id)
		return
	}
	_, _ = r.Sync(ctx, id, trigger)
}

// ErrBusy: a check was asked while another check or a sync of the same
// source was running.
var ErrBusy = errors.New("gitops: a sync or check of this source is running")

// Check compares the cluster with the branch without changing anything: it
// renders the commit, dry-runs the apply as the source's identity and
// previews the prune, then stores the result as the source's drift. Checks
// are not part of the sync history (a manual source checks at every
// interval); a sync that finishes meanwhile wins over the check's result.
func (r *Reconciler) Check(ctx context.Context, id int64) (DriftState, error) {
	r.mu.Lock()
	if r.running[id] || r.checking[id] {
		r.mu.Unlock()
		return DriftState{}, ErrBusy
	}
	r.checking[id] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.checking, id)
		r.mu.Unlock()
	}()
	s, err := r.Get(ctx, id)
	if err != nil {
		return DriftState{}, err
	}
	d := r.checkOnce(ctx, s)
	if d.Error != "" {
		r.logger.Warn("gitops: drift check failed", "source", s.Name, "error", d.Error)
	}
	raw, _ := json.Marshal(d)
	// Only if no sync ran since the check read the source: a sync writes the
	// fresher state itself.
	if _, err := r.pool.Exec(ctx,
		`UPDATE gitops_sources SET drift = $2 WHERE id = $1 AND last_sync_at IS NOT DISTINCT FROM $3`,
		id, raw, s.LastSyncAt,
	); err != nil {
		return d, fmt.Errorf("gitops: failed to save the drift check: %w", err)
	}
	return d, nil
}

func (r *Reconciler) checkOnce(ctx context.Context, s Source) DriftState {
	d := DriftState{CheckedAt: time.Now().UTC()}
	dir, err := os.MkdirTemp(r.workDir, fmt.Sprintf("chk-%d-", s.ID))
	if err != nil {
		d.Error = "failed to create temporary directory: " + err.Error()
		return d
	}
	defer os.RemoveAll(dir)
	rd, err := r.render(ctx, s, dir)
	d.Commit, d.InvalidFiles = rd.commit, rd.invalid
	if err != nil {
		d.Error = err.Error()
		d.OutOfSync = d.Commit != "" && d.Commit != s.LastCommit
		return d
	}
	results, err := r.k8s.ApplyWith(ctx, s.ClusterID, rd.objs, s.Namespace, rd.actor, rd.group, true, rd.stamp)
	if err != nil {
		d.Error = err.Error()
		d.OutOfSync = d.Commit != s.LastCommit
		return d
	}
	d.Objects = DriftedObjects(results)
	if s.Prune && len(rd.invalid) == 0 {
		// The same candidates a sync would delete; nothing is deleted here.
		existing, err := r.k8s.ListByLabel(ctx, s.ClusterID, SourceLabel+"="+strconv.FormatInt(s.ID, 10))
		if err == nil {
			var inventory map[InventoryKey]bool
			if inventory, err = r.loadInventory(ctx, s.ID); err == nil {
				d.Prune, _ = PruneCandidates(existing, results, s.ID, inventory)
			}
		}
		if err != nil {
			d.Error = "prune preview: " + err.Error()
		}
	}
	d.OutOfSync = d.Commit != s.LastCommit || len(d.Objects) > 0 || len(d.Prune) > 0
	return d
}

// DriftedObjects keeps the dry-run results a sync would act on: objects
// missing from the cluster and objects with fields to change. Pure.
func DriftedObjects(results []k8s.ApplyResult) []k8s.ApplyResult {
	var out []k8s.ApplyResult
	for _, a := range results {
		if a.Operation != "configured" || len(a.Changes) > 0 {
			out = append(out, a)
		}
	}
	return out
}
