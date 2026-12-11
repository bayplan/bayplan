package tags

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Querier is what both *pgxpool.Pool and pgx.Tx offer.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Beginner opens a transaction (*pgxpool.Pool).
type Beginner interface {
	Querier
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ObjectRef names an object of a cluster's cache. Namespace is "" for a
// cluster-scoped object.
type ObjectRef struct {
	ClusterID int64  `json:"clusterId"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// ObjectTags is an object with its tags.
type ObjectTags struct {
	ObjectRef
	Tags []Tag `json:"tags"`
	// MissingSince: the sweeper did not find the object in the cache (it will
	// be deleted after the grace period unless it comes back).
	MissingSince *time.Time `json:"missingSince,omitempty"`
}

// ClusterTags returns the tags of the given clusters (all of them if ids is
// nil), keyed by cluster id. One query for the whole list.
func ClusterTags(ctx context.Context, q Querier, ids []int64) (map[int64][]Tag, error) {
	sql := `SELECT cluster_id, key, value FROM cluster_tags`
	args := []any{}
	if ids != nil {
		sql += ` WHERE cluster_id = ANY($1)`
		args = append(args, ids)
	}
	rows, err := q.Query(ctx, sql+` ORDER BY cluster_id, key`, args...)
	if err != nil {
		return nil, fmt.Errorf("tags: failed to list cluster tags: %w", err)
	}
	defer rows.Close()
	out := map[int64][]Tag{}
	for rows.Next() {
		var id int64
		var t Tag
		if err := rows.Scan(&id, &t.Key, &t.Value); err != nil {
			return nil, fmt.Errorf("tags: failed to read cluster tag: %w", err)
		}
		out[id] = append(out[id], t)
	}
	return out, rows.Err()
}

// ErrConflict: the tags changed since the client read them (expected).
var ErrConflict = errors.New("tags: changed meanwhile")

// checkExpected: with an expected set (what the editor started from), the
// current one must be the same, or a concurrent edit would be overwritten.
// sortByKey orders a set in Go byte order, as Normalize does: the database's
// ORDER BY follows its collation, and a linguistic one (en_US.UTF-8 on many
// managed Postgres) sorts punctuation differently, which made two equal sets
// compare unequal position by position.
func sortByKey(ts []Tag) {
	sort.Slice(ts, func(i, j int) bool { return ts[i].Key < ts[j].Key })
}

func checkExpected(expected *[]Tag, current []Tag) error {
	if expected == nil {
		return nil
	}
	exp, err := Normalize(*expected)
	if err != nil {
		return err
	}
	if !Equal(exp, current) {
		return ErrConflict
	}
	return nil
}

// SetClusterTags replaces a cluster's tags (already normalized) and returns the
// previous set, for the audit log. expected, when not nil, must match the
// current set (ErrConflict otherwise).
func SetClusterTags(ctx context.Context, db Beginner, clusterID int64, ts []Tag, expected *[]Tag, actor string) ([]Tag, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Lock the cluster row: two concurrent edits would otherwise interleave
	// their DELETE and INSERT and leave a mix of both sets.
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM clusters WHERE id = $1 FOR UPDATE`, clusterID).Scan(&one); err != nil {
		return nil, err
	}
	before, err := ClusterTags(ctx, tx, []int64{clusterID})
	if err != nil {
		return nil, err
	}
	sortByKey(before[clusterID])
	if err := checkExpected(expected, before[clusterID]); err != nil {
		return before[clusterID], err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM cluster_tags WHERE cluster_id = $1`, clusterID); err != nil {
		return nil, fmt.Errorf("tags: failed to clear cluster tags: %w", err)
	}
	for _, t := range ts {
		if _, err := tx.Exec(ctx, `INSERT INTO cluster_tags (cluster_id, key, value, created_by) VALUES ($1, $2, $3, $4)`,
			clusterID, t.Key, t.Value, actor); err != nil {
			return nil, fmt.Errorf("tags: failed to insert cluster tag: %w", err)
		}
	}
	return before[clusterID], tx.Commit(ctx)
}

// ListObjectTags returns the tagged objects of the given clusters, optionally
// of one kind ("" = all kinds).
func ListObjectTags(ctx context.Context, q Querier, clusterIDs []int64, kind string) ([]ObjectTags, error) {
	rows, err := q.Query(ctx, `SELECT cluster_id, kind, namespace, name, key, value, missing_since
		FROM object_tags
		WHERE cluster_id = ANY($1) AND ($2 = '' OR kind = $2)
		ORDER BY cluster_id, kind, namespace, name, key`, clusterIDs, kind)
	if err != nil {
		return nil, fmt.Errorf("tags: failed to list object tags: %w", err)
	}
	defer rows.Close()
	var out []ObjectTags
	for rows.Next() {
		var ref ObjectRef
		var t Tag
		var missing *time.Time
		if err := rows.Scan(&ref.ClusterID, &ref.Kind, &ref.Namespace, &ref.Name, &t.Key, &t.Value, &missing); err != nil {
			return nil, fmt.Errorf("tags: failed to read object tag: %w", err)
		}
		if n := len(out); n > 0 && out[n-1].ObjectRef == ref {
			out[n-1].Tags = append(out[n-1].Tags, t)
			continue
		}
		out = append(out, ObjectTags{ObjectRef: ref, Tags: []Tag{t}, MissingSince: missing})
	}
	return out, rows.Err()
}

// SetObjectTags replaces an object's tags (already normalized; empty removes
// them all) and returns the previous set.
func SetObjectTags(ctx context.Context, db Beginner, ref ObjectRef, ts []Tag, expected *[]Tag, actor string) ([]Tag, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialize edits of the same object: the rows may not exist yet, so there
	// is nothing to lock with FOR UPDATE.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		fmt.Sprintf("object_tags/%d/%s/%s/%s", ref.ClusterID, ref.Kind, ref.Namespace, ref.Name)); err != nil {
		return nil, err
	}
	var before []Tag
	rows, err := tx.Query(ctx, `SELECT key, value FROM object_tags
		WHERE cluster_id = $1 AND kind = $2 AND namespace = $3 AND name = $4 ORDER BY key`,
		ref.ClusterID, ref.Kind, ref.Namespace, ref.Name)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var t Tag
		if err := rows.Scan(&t.Key, &t.Value); err != nil {
			rows.Close()
			return nil, err
		}
		before = append(before, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortByKey(before)
	if err := checkExpected(expected, before); err != nil {
		return before, err
	}
	if err := deleteObject(ctx, tx, ref); err != nil {
		return nil, err
	}
	for _, t := range ts {
		if _, err := tx.Exec(ctx, `INSERT INTO object_tags (cluster_id, kind, namespace, name, key, value, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			ref.ClusterID, ref.Kind, ref.Namespace, ref.Name, t.Key, t.Value, actor); err != nil {
			return nil, fmt.Errorf("tags: failed to insert object tag: %w", err)
		}
	}
	return before, tx.Commit(ctx)
}

// DeleteObjectTags drops an object's tags (the object was deleted from the
// panel).
func DeleteObjectTags(ctx context.Context, q Querier, ref ObjectRef) error {
	return deleteObject(ctx, q, ref)
}

// DeleteNamespaceContents drops the tags of every object inside a namespace
// (the namespace was deleted from the panel, which takes its objects with it).
// The namespace's own tags are a cluster-scoped row: DeleteObjectTags.
func DeleteNamespaceContents(ctx context.Context, q Querier, clusterID int64, namespace string) error {
	if namespace == "" {
		return nil // "" is the cluster-scoped "namespace": never a bulk delete
	}
	if _, err := q.Exec(ctx, `DELETE FROM object_tags WHERE cluster_id = $1 AND namespace = $2`, clusterID, namespace); err != nil {
		return fmt.Errorf("tags: failed to delete the tags of a namespace: %w", err)
	}
	return nil
}

func deleteObject(ctx context.Context, q Querier, ref ObjectRef) error {
	if _, err := q.Exec(ctx, `DELETE FROM object_tags WHERE cluster_id = $1 AND kind = $2 AND namespace = $3 AND name = $4`,
		ref.ClusterID, ref.Kind, ref.Namespace, ref.Name); err != nil {
		return fmt.Errorf("tags: failed to delete object tags: %w", err)
	}
	return nil
}

// KeyValues returns every key in use on the given clusters and their objects
// with its distinct values (a plain tag contributes no value), for
// autocompletion. excludeNamespace ("" = none) leaves out the objects in that
// namespace and the Namespace object itself (the AI assistant's hidden one).
func KeyValues(ctx context.Context, q Querier, clusterIDs []int64, excludeNamespace string) (map[string][]string, error) {
	rows, err := q.Query(ctx, `SELECT key, value FROM cluster_tags WHERE cluster_id = ANY($1)
		UNION SELECT key, value FROM object_tags WHERE cluster_id = ANY($1)
			AND ($2 = '' OR (namespace <> $2 AND NOT (kind = 'namespaces' AND name = $2)))
		ORDER BY 1, 2`, clusterIDs, excludeNamespace)
	if err != nil {
		return nil, fmt.Errorf("tags: failed to list keys: %w", err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		if _, ok := out[k]; !ok {
			out[k] = []string{}
		}
		if v != "" {
			out[k] = append(out[k], v)
		}
	}
	return out, rows.Err()
}
