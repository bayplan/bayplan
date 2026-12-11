package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/gitops"
	"github.com/bayplan/bayplan/internal/k8s"
	"github.com/bayplan/bayplan/internal/middleware"
	"github.com/bayplan/bayplan/internal/rbac"
)

// GitOpsHandler manages a cluster's GitOps sources. Creating, pausing and
// syncing is editor level (it is deploying); deleting is admin, like the rest.
type GitOpsHandler struct {
	DB     *pgxpool.Pool
	Logger *slog.Logger
	K8s    *k8s.Manager
	Rec    *gitops.Reconciler
}

var scpLikeRe = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9.-]+:[^\s]+$`)

var sourceNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (h *GitOpsHandler) audit(r *http.Request, action string, clusterID int64, name string, err error, detail map[string]any) {
	sess, _ := middleware.SessionFromContext(r.Context())
	var uid *int64
	var uname string
	if sess != nil {
		uid, uname = &sess.UserID, sess.Username
	}
	result := audit.ResultSuccess
	if err != nil {
		result = audit.ResultFailure
		if detail == nil {
			detail = map[string]any{}
		}
		detail["error"] = err.Error()
	}
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{
		UserID: uid, ActorUsername: uname, IP: middleware.ClientIP(r), Action: action,
		Cluster: h.K8s.DisplayName(clusterID), Resource: name, Result: result, Detail: detail,
	})
}

func (h *GitOpsHandler) List(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	list, err := h.Rec.List(r.Context(), id)
	if err != nil {
		h.Logger.Error("gitops.list", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

type createSourceResponse struct {
	gitops.Source
	// WebhookToken is only returned on creation: afterwards only its hash exists.
	WebhookToken string `json:"webhookToken"`
	WebhookPath  string `json:"webhookPath"`
}

// sourceSpec is the body shared by create and update. On update the name is
// ignored (it is not editable) and an empty token or sshKnownHosts keeps the
// stored value.
type sourceSpec struct {
	Name            string `json:"name"`
	RepoURL         string `json:"repoUrl"`
	Branch          string `json:"branch"`
	Path            string `json:"path"`
	Namespace       string `json:"namespace"`
	Username        string `json:"username"`
	Token           string `json:"token"`
	ClearToken      bool   `json:"clearToken"`
	IntervalSeconds int    `json:"intervalSeconds"`
	AuthType        string `json:"authType"`
	SSHKnownHosts   string `json:"sshKnownHosts"`
	Prune           bool   `json:"prune"`
	Kustomize       bool   `json:"kustomize"`
	ApplyAsAdmin    bool   `json:"applyAsAdmin"`
	CommitStatus    string `json:"commitStatus"`
	SyncMode        string `json:"syncMode"`
	RefType         string `json:"refType"`
}

// normalize trims and fills the defaults, then validates. creating requires
// the SSH key and known_hosts in the body; on update they may already be
// stored (Reconciler.Update checks the merged result). It returns the text of
// the 400, or "" if the spec is valid.
func (b *sourceSpec) normalize(creating bool) string {
	b.Name = strings.TrimSpace(b.Name)
	b.RepoURL = strings.TrimSpace(b.RepoURL)
	b.Branch = strings.TrimSpace(b.Branch)
	b.Path = strings.Trim(strings.TrimSpace(b.Path), "/")
	b.Namespace = strings.TrimSpace(b.Namespace)
	b.Username = strings.TrimSpace(b.Username)
	b.CommitStatus = strings.TrimSpace(b.CommitStatus)
	if b.SyncMode == "" {
		b.SyncMode = gitops.SyncModeAuto
	}
	if b.SyncMode != gitops.SyncModeAuto && b.SyncMode != gitops.SyncModeManual {
		return "syncMode must be auto or manual"
	}
	if b.RefType == "" {
		b.RefType = gitops.RefBranch
	}
	if b.Branch == "" && b.RefType == gitops.RefBranch {
		b.Branch = "main"
	}
	if msg := gitops.ValidateRef(b.RefType, b.Branch); msg != "" {
		return msg
	}
	if b.Path == "" {
		b.Path = "."
	}
	if b.IntervalSeconds == 0 {
		b.IntervalSeconds = 300
	}
	if creating && !sourceNameRe.MatchString(b.Name) {
		return "name must be a lowercase identifier (letters, digits and hyphens)"
	}
	if b.AuthType == "" {
		b.AuthType = gitops.AuthHTTPS
	}
	switch b.AuthType {
	case gitops.AuthHTTPS:
		u, err := url.Parse(b.RepoURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return "repoUrl must be an http(s) URL; for SSH choose that authentication type"
		}
		// The URL is shown to every reader of the cluster and goes to the
		// audit log; a token in it would leak to both. It goes in `token`.
		if u.User != nil {
			return "do not put credentials in repoUrl: use the token field"
		}
	case gitops.AuthSSH:
		// ssh://git@host/org/repo.git or the scp form git@host:org/repo.git.
		if u, err := url.Parse(b.RepoURL); !(err == nil && u.Scheme == "ssh" && u.Host != "") && !scpLikeRe.MatchString(b.RepoURL) {
			return "SSH repoUrl must be ssh://user@host/path or user@host:path"
		}
		if (creating || b.Token != "") && !strings.Contains(b.Token, "PRIVATE KEY") {
			return "an SSH source needs the private key (PEM, without passphrase) in token"
		}
		if creating && strings.TrimSpace(b.SSHKnownHosts) == "" {
			return "an SSH source needs sshKnownHosts (the output of ssh-keyscan <host>) to verify the server"
		}
		if b.ClearToken {
			return "an SSH source cannot drop its private key"
		}
	default:
		return "authType must be https or ssh"
	}
	// An editor picks the repo URL and the server clones it: the link-local
	// range (cloud metadata) is rejected here and when connecting.
	if err := gitops.RejectLinkLocal(b.RepoURL); err != nil {
		return err.Error()
	}
	if !gitops.ValidProvider(b.CommitStatus) {
		return "commitStatus must be github, gitlab, gitea, bitbucket or empty"
	}
	// The report is written with the source's token: SSH keys cannot call
	// the host's API. On update the token may already be stored
	// (Reconciler.Update checks the merged result).
	if b.CommitStatus != "" && (b.AuthType != gitops.AuthHTTPS || (creating && b.Token == "") || b.ClearToken) {
		return "commit status needs HTTPS authentication with a token that can write commit statuses"
	}
	if b.IntervalSeconds < 30 || b.IntervalSeconds > 86400 {
		return "intervalSeconds must be between 30 and 86400"
	}
	if strings.Contains(b.Path, "..") {
		return "invalid path"
	}
	return ""
}

// isClusterAdmin: prune deletes with the admins group (editors have no
// delete) and applyAsAdmin applies with it, so only an admin on the cluster
// may enable either or edit a source that has one; otherwise an editor could
// delete or deploy via GitOps what they cannot by hand (pointing the source
// at another repo or path prunes everything it deployed, or applies anything
// as admin).
func isClusterAdmin(r *http.Request) bool {
	role, ok := middleware.RoleFromContext(r.Context())
	return ok && role.AtLeast(rbac.RoleAdmin)
}

// Test: POST /api/clusters/{id}/gitops/test {the form, id?}. Lists the
// repository's refs with the form's credential and checks the ref, without
// cloning nor applying anything to the cluster (unlike Sync). With "id" (the
// source being edited) a blank credential or known_hosts means the stored
// one, only against the same repository (see conntest.go).
func (h *GitOpsHandler) Test(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	var body struct {
		sourceSpec
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	// Validated like a save; the name is not part of a connection.
	if msg := body.normalize(false); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	if body.ID == 0 && body.AuthType == gitops.AuthSSH {
		if !strings.Contains(body.Token, "PRIVATE KEY") {
			http.Error(w, "an SSH source needs the private key (PEM, without passphrase) in token", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(body.SSHKnownHosts) == "" {
			http.Error(w, "an SSH source needs sshKnownHosts (the output of ssh-keyscan <host>) to verify the server", http.StatusBadRequest)
			return
		}
	}
	in := gitops.ProbeInput{SourceID: body.ID, RepoURL: body.RepoURL, RefType: body.RefType, Ref: body.Branch, Username: body.Username,
		Token: body.Token, AuthType: body.AuthType, SSHKnownHosts: body.SSHKnownHosts}
	// A source of another cluster and a credential that would travel to
	// another repository are refused before running anything.
	if body.ID != 0 {
		src, err := h.Rec.Get(r.Context(), body.ID)
		if err != nil || src.ClusterID != id {
			http.Error(w, "source not found", http.StatusNotFound)
			return
		}
		if gitops.ReusesStoredSecretElsewhere(src, in) {
			storedSecretElsewhere(w, "repository")
			return
		}
	}
	respondConnTest(w, r, h.DB, h.Logger, "gitops.test",
		map[string]any{"cluster": h.K8s.DisplayName(id), "repoUrl": body.RepoURL, "refType": body.RefType, "ref": body.Branch}, 45*time.Second,
		func(ctx context.Context) (string, map[string]any, error) {
			commit, err := h.Rec.Probe(ctx, id, in)
			if err != nil {
				return "", nil, err
			}
			if body.RefType == gitops.RefCommit {
				return "access OK; the pinned commit is checked on sync", map[string]any{"commit": commit}, nil
			}
			return body.Branch + " @ " + commit[:min(12, len(commit))], map[string]any{"commit": commit}, nil
		})
}

func (h *GitOpsHandler) Create(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	sess, _ := middleware.SessionFromContext(r.Context())
	var body sourceSpec
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if msg := body.normalize(true); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	if (body.Prune || body.ApplyAsAdmin) && !isClusterAdmin(r) {
		http.Error(w, "enabling prune or apply as admin requires being admin on the cluster", http.StatusForbidden)
		return
	}
	var username string
	if sess != nil {
		username = sess.Username
	}
	src, token, err := h.Rec.Create(r.Context(), gitops.CreateInput{
		ClusterID: id, Name: body.Name, RepoURL: body.RepoURL, Branch: body.Branch, Path: body.Path, Namespace: body.Namespace,
		Username: body.Username, Token: body.Token, IntervalSeconds: body.IntervalSeconds, CreatedBy: username,
		AuthType: body.AuthType, SSHKnownHosts: body.SSHKnownHosts, Prune: body.Prune, Kustomize: body.Kustomize, ApplyAsAdmin: body.ApplyAsAdmin,
		CommitStatus: body.CommitStatus, SyncMode: body.SyncMode, RefType: body.RefType,
	})
	if err != nil {
		if isUniqueViolation(err) {
			http.Error(w, "a source with that name already exists in this cluster", http.StatusConflict)
			return
		}
		h.Logger.Error("gitops.create", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.audit(r, "gitops.create", id, src.Name, nil, map[string]any{"repo": src.RepoURL, "branch": src.Branch, "path": src.Path, "authType": src.AuthType, "prune": src.Prune, "kustomize": src.Kustomize, "applyAsAdmin": src.ApplyAsAdmin, "commitStatus": src.CommitStatus, "syncMode": src.SyncMode, "refType": src.RefType})
	writeJSON(w, http.StatusCreated, createSourceResponse{Source: src, WebhookToken: token, WebhookPath: webhookPath(src.ID)})
}

func webhookPath(id int64) string {
	return "/api/gitops/webhook/" + strconv.FormatInt(id, 10)
}

// Update edits a source in place: same id, webhook URL, token and prune label,
// so nothing has to be reconfigured in the git provider and nothing is left
// orphaned. The name is not editable.
func (h *GitOpsHandler) Update(w http.ResponseWriter, r *http.Request) {
	src, ok := h.sourceFor(w, r)
	if !ok {
		return
	}
	var body sourceSpec
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if msg := body.normalize(false); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	if (body.Prune || src.Prune || body.ApplyAsAdmin || src.ApplyAsAdmin) && !isClusterAdmin(r) {
		http.Error(w, "editing a source with prune or apply as admin requires being admin on the cluster", http.StatusForbidden)
		return
	}
	out, err := h.Rec.Update(r.Context(), src.ID, gitops.UpdateInput{
		RepoURL: body.RepoURL, Branch: body.Branch, Path: body.Path, Namespace: body.Namespace, Username: body.Username,
		Token: body.Token, ClearToken: body.ClearToken, IntervalSeconds: body.IntervalSeconds, AuthType: body.AuthType,
		SSHKnownHosts: body.SSHKnownHosts, Prune: body.Prune, Kustomize: body.Kustomize, ApplyAsAdmin: body.ApplyAsAdmin,
		CommitStatus: body.CommitStatus, SyncMode: body.SyncMode, RefType: body.RefType,
	})
	if errors.Is(err, gitops.ErrInvalidSource) {
		h.audit(r, "gitops.update", src.ClusterID, src.Name, err, nil)
		http.Error(w, strings.TrimPrefix(err.Error(), gitops.ErrInvalidSource.Error()+": "), http.StatusBadRequest)
		return
	}
	if errors.Is(err, gitops.ErrSourceNotFound) {
		http.Error(w, "source not found", http.StatusNotFound)
		return
	}
	if err != nil {
		h.Logger.Error("gitops.update", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.audit(r, "gitops.update", src.ClusterID, src.Name, nil, sourceChanges(src, out, body.Token != "", body.SSHKnownHosts != ""))
	writeJSON(w, http.StatusOK, out)
}

// sourceChanges lists what an update changed, for the audit log: old -> new
// values, and only "changed" for the credential (never its content).
func sourceChanges(before, after gitops.Source, newToken, newKnownHosts bool) map[string]any {
	out := map[string]any{}
	diff := func(k string, a, b any) {
		if a != b {
			out[k] = map[string]any{"from": a, "to": b}
		}
	}
	diff("repo", before.RepoURL, after.RepoURL)
	diff("branch", before.Branch, after.Branch)
	diff("refType", before.RefType, after.RefType)
	diff("path", before.Path, after.Path)
	diff("namespace", before.Namespace, after.Namespace)
	diff("username", before.Username, after.Username)
	diff("intervalSeconds", before.IntervalSeconds, after.IntervalSeconds)
	diff("authType", before.AuthType, after.AuthType)
	diff("prune", before.Prune, after.Prune)
	diff("kustomize", before.Kustomize, after.Kustomize)
	diff("applyAsAdmin", before.ApplyAsAdmin, after.ApplyAsAdmin)
	diff("commitStatus", before.CommitStatus, after.CommitStatus)
	diff("syncMode", before.SyncMode, after.SyncMode)
	if newToken || before.HasToken != after.HasToken {
		out["credential"] = "changed"
	}
	if newKnownHosts {
		out["knownHosts"] = "changed"
	}
	return out
}

// History lists the latest syncs of a source (cluster read, like the list):
// what each one applied, pruned or kept, and why it failed.
func (h *GitOpsHandler) History(w http.ResponseWriter, r *http.Request) {
	src, ok := h.sourceFor(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := h.Rec.History(r.Context(), src.ID, limit)
	if err != nil {
		h.Logger.Error("gitops.history", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// RotateWebhookToken replaces the webhook token and returns the new one once:
// for a token that leaked or was not saved when the source was created.
func (h *GitOpsHandler) RotateWebhookToken(w http.ResponseWriter, r *http.Request) {
	src, ok := h.sourceFor(w, r)
	if !ok {
		return
	}
	token, err := h.Rec.RotateWebhookToken(r.Context(), src.ID)
	if errors.Is(err, gitops.ErrSourceNotFound) {
		http.Error(w, "source not found", http.StatusNotFound)
		return
	}
	if err != nil {
		h.Logger.Error("gitops.rotateWebhookToken", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.audit(r, "gitops.webhookToken", src.ClusterID, src.Name, nil, nil)
	writeJSON(w, http.StatusOK, createSourceResponse{Source: src, WebhookToken: token, WebhookPath: webhookPath(src.ID)})
}

// sourceFor checks that the source belongs to the cluster in the route: the
// middleware authorises per cluster, so a source id from another cluster cannot
// slip through here.
func (h *GitOpsHandler) sourceFor(w http.ResponseWriter, r *http.Request) (gitops.Source, bool) {
	clusterID, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return gitops.Source{}, false
	}
	sid, err := strconv.ParseInt(r.PathValue("sid"), 10, 64)
	if err != nil {
		http.Error(w, "invalid source id", http.StatusBadRequest)
		return gitops.Source{}, false
	}
	src, err := h.Rec.Get(r.Context(), sid)
	if errors.Is(err, gitops.ErrSourceNotFound) || (err == nil && src.ClusterID != clusterID) {
		http.Error(w, "source not found", http.StatusNotFound)
		return gitops.Source{}, false
	}
	if err != nil {
		h.Logger.Error("gitops.get", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return gitops.Source{}, false
	}
	return src, true
}

func (h *GitOpsHandler) SetEnabled(w http.ResponseWriter, r *http.Request) {
	src, ok := h.sourceFor(w, r)
	if !ok {
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSmallBodyBytes)).Decode(&body); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	out, err := h.Rec.SetEnabled(r.Context(), src.ID, body.Enabled)
	if err != nil {
		h.Logger.Error("gitops.setEnabled", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	action := "gitops.resume"
	if !body.Enabled {
		action = "gitops.pause"
	}
	h.audit(r, action, src.ClusterID, src.Name, nil, nil)
	writeJSON(w, http.StatusOK, out)
}

// Resources lists what deleting the source with its resources would delete
// and what it would keep (and why): the confirmation shows it. Cluster read,
// like the source's lastApplied.
func (h *GitOpsHandler) Resources(w http.ResponseWriter, r *http.Request) {
	src, ok := h.sourceFor(w, r)
	if !ok {
		return
	}
	plan, err := h.Rec.Plan(r.Context(), src)
	if err != nil {
		h.Logger.Error("gitops.resources", "error", err)
		http.Error(w, "failed to list the source's resources: "+err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// Delete removes the source. With ?resources=delete it first deletes what
// the source applied (the prune rules, as if the repo were emptied), as the
// acting cluster admin; if a delete fails the source is kept, so it can be
// repeated. Without it the resources stay in the cluster, as before.
func (h *GitOpsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	src, ok := h.sourceFor(w, r)
	if !ok {
		return
	}
	switch r.URL.Query().Get("resources") {
	case "", "keep":
	case "delete":
		user, group := actingIdentity(r)
		_, res, err := h.Rec.DeleteWithResources(context.WithoutCancel(r.Context()), src.ID, user, group)
		names := make([]string, 0, len(res.Deleted))
		for i, ref := range res.Deleted {
			if i == 100 {
				names = append(names, "…")
				break
			}
			names = append(names, ref.String())
		}
		detail := map[string]any{"resources": "delete", "deleted": len(res.Deleted), "objects": names, "kept": len(res.Kept), "failed": len(res.Failed)}
		switch {
		case errors.Is(err, gitops.ErrBusy):
			http.Error(w, "a sync or check of this source is running; try again", http.StatusConflict)
		case errors.Is(err, gitops.ErrDeleteIncomplete):
			h.audit(r, "gitops.delete", src.ClusterID, src.Name, err, detail)
			writeJSON(w, http.StatusBadGateway, res)
		case err != nil:
			h.Logger.Error("gitops.delete", "error", err)
			h.audit(r, "gitops.delete", src.ClusterID, src.Name, err, detail)
			http.Error(w, "failed to delete the source's resources: "+err.Error(), http.StatusBadGateway)
		default:
			h.audit(r, "gitops.delete", src.ClusterID, src.Name, nil, detail)
			writeJSON(w, http.StatusOK, res)
		}
		return
	default:
		http.Error(w, "resources must be keep or delete", http.StatusBadRequest)
		return
	}
	if _, err := h.Rec.Delete(r.Context(), src.ID); err != nil {
		h.Logger.Error("gitops.delete", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.audit(r, "gitops.delete", src.ClusterID, src.Name, nil, nil)
	w.WriteHeader(http.StatusNoContent)
}

// Sync: manual, synchronous sync (cloning a small repo takes seconds; the UI
// shows the result directly). The sync does not use the request's
// cancellation: closing the tab or a proxy timeout must not cut an apply (or a
// prune) halfway; the clone keeps its own timeout.
func (h *GitOpsHandler) Sync(w http.ResponseWriter, r *http.Request) {
	src, ok := h.sourceFor(w, r)
	if !ok {
		return
	}
	res, err := h.Rec.Sync(context.WithoutCancel(r.Context()), src.ID, "manual")
	h.audit(r, "gitops.sync", src.ClusterID, src.Name, err, map[string]any{"commit": res.Commit, "objects": len(res.Applied)})
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "commit": res.Commit, "applied": res.Applied})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// Check compares the cluster with the branch without applying anything (a
// server-side dry run as the source's identity, plus the prune preview) and
// stores the result as the source's drift. Synchronous, like Sync. Not
// audited: it changes nothing in the cluster.
func (h *GitOpsHandler) Check(w http.ResponseWriter, r *http.Request) {
	src, ok := h.sourceFor(w, r)
	if !ok {
		return
	}
	d, err := h.Rec.Check(context.WithoutCancel(r.Context()), src.ID)
	if errors.Is(err, gitops.ErrBusy) {
		http.Error(w, "a sync or check of this source is running", http.StatusConflict)
		return
	}
	if err != nil {
		h.Logger.Error("gitops.check", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// Webhook: POST /api/gitops/webhook/{sid}. No session: it authenticates with the
// source's token in a header (X-Webhook-Token / X-Gitlab-Token) or with the HMAC
// signature of the body (X-Hub-Signature-256, GitHub/Gitea/Bitbucket) using the
// token as secret. Never via query string: it would end up in the access logs.
// It answers 202 and syncs in the background: GitHub/GitLab cut the webhook off
// at 10 s and a clone can take longer.
func (h *GitOpsHandler) Webhook(w http.ResponseWriter, r *http.Request) {
	sid, err := strconv.ParseInt(r.PathValue("sid"), 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	token := r.Header.Get("X-Webhook-Token")
	if token == "" {
		token = r.Header.Get("X-Gitlab-Token")
	}
	ok, err := h.Rec.VerifyWebhook(r.Context(), sid, token, r.Header.Get("X-Hub-Signature-256"), body)
	if errors.Is(err, gitops.ErrSourceNotFound) || (err == nil && !ok) {
		// Same 404 for "does not exist" and "bad token": the source's existence
		// is not confirmed to whoever lacks the token.
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		h.Logger.Error("gitops.webhook", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// A push to another ref changes nothing this source applies: no clone.
	// A source pinned to a commit ignores every push (its content cannot
	// change); one pinned to a tag syncs when that tag is pushed (moved). A
	// body that does not say syncs, as before.
	if src, err := h.Rec.Get(r.Context(), sid); err == nil {
		if !src.Enabled {
			writeJSON(w, http.StatusAccepted, map[string]string{"ignored": "the source is paused"})
			return
		}
		full := gitops.FullRef(src.RefType, src.Branch)
		if full == "" {
			writeJSON(w, http.StatusAccepted, map[string]string{"ignored": "the source is pinned to commit " + src.Branch})
			return
		}
		if refs, known := gitops.WebhookRefs(body); known && !slices.Contains(refs, full) {
			writeJSON(w, http.StatusAccepted, map[string]string{"ignored": "the push is not for " + src.RefType + " " + src.Branch})
			return
		}
	}
	go h.Rec.Poll(context.WithoutCancel(r.Context()), sid, "webhook")
	w.WriteHeader(http.StatusAccepted)
}
