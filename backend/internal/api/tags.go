package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/k8s"
	"github.com/bayplan/bayplan/internal/middleware"
	"github.com/bayplan/bayplan/internal/tags"
)

// TagsHandler serves the tags of clusters and objects (internal/tags). Tags
// only organize: they grant nothing and restrict nothing, so reads follow the
// usual visibility and writes need editor on the object's cluster (global
// admin for a cluster's own tags, like the rest of its settings).
type TagsHandler struct {
	DB     *pgxpool.Pool
	Logger *slog.Logger
	K8s    *k8s.Manager
}

// A tag set is at most 20 short pairs; 16 KiB leaves room for prefixes.
const maxTagsBody = 1 << 14

// searchLimit caps the objects of a search: enough to act on, and a selector
// that matches more is too broad to be useful in one page.
const searchLimit = 500

type tagsBody struct {
	Tags []tags.Tag `json:"tags"`
	// Before (optional): the set the client started from. When given, the
	// save is refused with 409 if the tags changed meanwhile, instead of
	// silently dropping what another user added.
	Before *[]tags.Tag `json:"before,omitempty"`
}

func (h *TagsHandler) decode(w http.ResponseWriter, r *http.Request) ([]tags.Tag, *[]tags.Tag, bool) {
	var body tagsBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTagsBody)).Decode(&body); err != nil {
		http.Error(w, "invalid body", http.StatusBadRequest)
		return nil, nil, false
	}
	ts, err := tags.Normalize(body.Tags)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil, nil, false
	}
	return ts, body.Before, true
}

const tagsConflictMsg = "the tags changed since you opened them; reopen the editor to see the current ones"

func (h *TagsHandler) audit(r *http.Request, action, cluster, namespace, resource string, detail map[string]any) {
	sess, _ := middleware.SessionFromContext(r.Context())
	e := audit.Entry{IP: middleware.ClientIP(r), Action: action, Cluster: cluster, Namespace: namespace, Resource: resource,
		Result: audit.ResultSuccess, Detail: detail}
	if sess != nil {
		e.UserID, e.ActorUsername = &sess.UserID, sess.Username
	}
	audit.Log(r.Context(), h.DB, h.Logger, e)
}

func actorName(r *http.Request) string {
	if sess, ok := middleware.SessionFromContext(r.Context()); ok {
		return sess.Username
	}
	return ""
}

// SetClusterTags: PUT /api/clusters/{id}/tags {tags:[{key,value}]} replaces
// the cluster's tags.
func (h *TagsHandler) SetClusterTags(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	ts, before0, ok := h.decode(w, r)
	if !ok {
		return
	}
	var name string
	if err := h.DB.QueryRow(r.Context(), `SELECT display_name FROM clusters WHERE id = $1`, id).Scan(&name); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "cluster not found", http.StatusNotFound)
			return
		}
		h.Logger.Error("tags: failed to read cluster", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	before, err := tags.SetClusterTags(r.Context(), h.DB, id, ts, before0, actorName(r))
	if err != nil {
		if errors.Is(err, tags.ErrConflict) {
			http.Error(w, tagsConflictMsg, http.StatusConflict)
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "cluster not found", http.StatusNotFound)
			return
		}
		h.Logger.Error("tags: failed to set cluster tags", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !tags.Equal(before, ts) {
		h.audit(r, "cluster.tags.update", name, "", "", map[string]any{"before": tags.Strings(before), "after": tags.Strings(ts)})
	}
	writeJSON(w, http.StatusOK, tagsBody{Tags: ts})
}

// ListObjectTags: GET /api/clusters/{id}/object-tags?kind= returns the tagged
// objects of a cluster. The lists of each kind come from their own endpoints
// and the UI joins both: the per-kind summaries stay as they are.
func (h *TagsHandler) ListObjectTags(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	list, err := tags.ListObjectTags(r.Context(), h.DB, []int64{id}, r.URL.Query().Get("kind"))
	if err != nil {
		h.Logger.Error("tags: failed to list object tags", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if list == nil {
		list = []tags.ObjectTags{}
	}
	writeJSON(w, http.StatusOK, list)
}

// SetObjectTags: PUT /api/clusters/{id}/resources/{kind}/{namespace}/{name}/tags
// {tags} replaces an object's tags ("-" is the namespace of a cluster-scoped
// object). The object must be in the cache: tagging a typo would create rows
// the sweeper deletes a week later.
func (h *TagsHandler) SetObjectTags(w http.ResponseWriter, r *http.Request) {
	id, err := parseClusterID(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	kind, namespace, name := r.PathValue("kind"), r.PathValue("namespace"), r.PathValue("name")
	if namespace == "-" {
		namespace = ""
	}
	if !k8s.TaggableKind(kind) {
		http.Error(w, "this kind cannot be tagged", http.StatusNotFound)
		return
	}
	namespaced, _ := k8s.IsNamespaced(kind)
	if namespaced == (namespace == "") {
		http.Error(w, "namespace does not match the scope of the kind", http.StatusBadRequest)
		return
	}
	ts, before0, ok := h.decode(w, r)
	if !ok {
		return
	}
	exists, err := h.K8s.ObjectExists(id, kind, namespace, name)
	if err != nil {
		switch {
		case errors.Is(err, k8s.ErrClusterNotFound):
			http.Error(w, "cluster not found or not connected", http.StatusNotFound)
		case errors.Is(err, k8s.ErrClusterNotSynced), errors.Is(err, k8s.ErrInformerNotSynced):
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		default:
			h.Logger.Error("tags: failed to read the cache", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}
	if !exists {
		http.Error(w, "resource not found", http.StatusNotFound)
		return
	}
	ref := tags.ObjectRef{ClusterID: id, Kind: kind, Namespace: namespace, Name: name}
	before, err := tags.SetObjectTags(r.Context(), h.DB, ref, ts, before0, actorName(r))
	if err != nil {
		if errors.Is(err, tags.ErrConflict) {
			http.Error(w, tagsConflictMsg, http.StatusConflict)
			return
		}
		h.Logger.Error("tags: failed to set object tags", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !tags.Equal(before, ts) {
		h.audit(r, "resource.tags.update", h.K8s.DisplayName(id), namespace, name,
			map[string]any{"kind": kind, "before": tags.Strings(before), "after": tags.Strings(ts)})
	}
	writeJSON(w, http.StatusOK, tagsBody{Tags: ts})
}

type searchCluster struct {
	ID   int64      `json:"id"`
	Name string     `json:"name"`
	Tags []tags.Tag `json:"tags"`
}

type searchObject struct {
	tags.ObjectRef
	ClusterName string     `json:"clusterName"`
	Tags        []tags.Tag `json:"tags"`
	// Missing: the object is not in the cache (deleted, or its tags are
	// waiting for the sweeper). Unknown when the cache cannot answer.
	Missing bool `json:"missing"`
}

type searchResponse struct {
	Clusters  []searchCluster `json:"clusters"`
	Objects   []searchObject  `json:"objects"`
	Truncated bool            `json:"truncated"`
}

// Search: GET /api/tags/search?selector=env=prod,critical&kind= returns the
// clusters and objects, among those the user can see, whose tags match. A
// cluster's tags do not propagate to its objects: "env=prod" finds the objects
// tagged so, and the clusters tagged so, separately (the UI shows both).
func (h *TagsHandler) Search(w http.ResponseWriter, r *http.Request) {
	sess, ok := middleware.SessionFromContext(r.Context())
	if !ok {
		http.Error(w, "not authenticated", http.StatusUnauthorized)
		return
	}
	sel, err := tags.ParseSelector(r.URL.Query().Get("selector"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(sel) == 0 {
		http.Error(w, "selector is required", http.StatusBadRequest)
		return
	}
	kind := r.URL.Query().Get("kind")
	if kind == "cluster" {
		kind = ""
	} else if kind != "" && !k8s.TaggableKind(kind) {
		http.Error(w, "unknown kind", http.StatusBadRequest)
		return
	}
	onlyClusters := r.URL.Query().Get("kind") == "cluster"

	role, _ := middleware.RoleFromContext(r.Context())
	visible, err := visibleClusters(r.Context(), h.DB, sess.UserID, role, true)
	if err != nil {
		h.Logger.Error("tags.search: failed to query clusters", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	ids := make([]int64, 0, len(visible))
	for id := range visible {
		ids = append(ids, id)
	}

	out := searchResponse{Clusters: []searchCluster{}, Objects: []searchObject{}}
	if kind == "" {
		ct, err := tags.ClusterTags(r.Context(), h.DB, ids)
		if err != nil {
			h.Logger.Error("tags.search: failed to read cluster tags", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		// Every visible cluster, tagged or not: a negative term (!key,
		// key!=value) matches the untagged ones too, as the Dashboard does.
		for id, name := range visible {
			ts := ct[id]
			if sel.Matches(ts) {
				if ts == nil {
					ts = []tags.Tag{}
				}
				out.Clusters = append(out.Clusters, searchCluster{ID: id, Name: name, Tags: ts})
			}
		}
		sort.Slice(out.Clusters, func(i, j int) bool { return out.Clusters[i].Name < out.Clusters[j].Name })
	}
	if !onlyClusters {
		// Every tagged object of the visible clusters is read and matched here:
		// tags are written by hand, so there are thousands at most, and the
		// selector's negations would make the SQL far less obvious.
		list, err := tags.ListObjectTags(r.Context(), h.DB, ids, kind)
		if err != nil {
			h.Logger.Error("tags.search: failed to read object tags", "error", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		for _, o := range list {
			if !sel.Matches(o.Tags) {
				continue
			}
			if len(out.Objects) == searchLimit {
				out.Truncated = true
				break
			}
			exists, err := h.K8s.ObjectExists(o.ClusterID, o.Kind, o.Namespace, o.Name)
			out.Objects = append(out.Objects, searchObject{ObjectRef: o.ObjectRef, ClusterName: visible[o.ClusterID], Tags: o.Tags,
				Missing: err == nil && !exists})
		}
		sort.SliceStable(out.Objects, func(i, j int) bool {
			a, b := out.Objects[i], out.Objects[j]
			if a.ClusterName != b.ClusterName {
				return a.ClusterName < b.ClusterName
			}
			return strings.Join([]string{a.Kind, a.Namespace, a.Name}, "/") < strings.Join([]string{b.Kind, b.Namespace, b.Name}, "/")
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// Keys: GET /api/tags/keys returns {key: [values]} in use on the clusters the
// user can see, for autocompletion and the filter suggestions. ?cluster=id
// narrows to one of them and ?excludeNamespace leaves a namespace out: the
// in-panel assistant asks per cluster its gate allows, without the panel's
// own namespace (mcp list_tags).
func (h *TagsHandler) Keys(w http.ResponseWriter, r *http.Request) {
	sess, ok := middleware.SessionFromContext(r.Context())
	if !ok {
		http.Error(w, "not authenticated", http.StatusUnauthorized)
		return
	}
	role, _ := middleware.RoleFromContext(r.Context())
	visible, err := visibleClusters(r.Context(), h.DB, sess.UserID, role, true)
	if err != nil {
		h.Logger.Error("tags.keys: failed to query clusters", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	ids := make([]int64, 0, len(visible))
	for id := range visible {
		ids = append(ids, id)
	}
	if c := r.URL.Query().Get("cluster"); c != "" {
		id, err := strconv.ParseInt(c, 10, 64)
		if err != nil {
			http.Error(w, "invalid cluster", http.StatusBadRequest)
			return
		}
		// Not visible reads as nothing in use: no hint the cluster exists.
		ids = ids[:0]
		if _, ok := visible[id]; ok {
			ids = append(ids, id)
		}
	}
	kv, err := tags.KeyValues(r.Context(), h.DB, ids, r.URL.Query().Get("excludeNamespace"))
	if err != nil {
		h.Logger.Error("tags.keys: failed to read keys", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, kv)
}
