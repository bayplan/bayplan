package tags

import (
	"context"
	"log/slog"
	"time"
)

const (
	sweepInterval = time.Hour
	sweepDelay    = 5 * time.Minute // let the informers sync after a restart
	// GracePeriod: how long an object may be missing before its tags go. Long
	// enough to survive a delete-and-recreate (GitOps prune, Helm reinstall,
	// restoring a backup) and a cluster that comes back after an outage.
	GracePeriod = 7 * 24 * time.Hour
)

// Cache answers whether an object is in a cluster's informer cache; an error
// means it cannot say (k8s.Manager.ObjectExists).
type Cache interface {
	ObjectExists(clusterID int64, kind, namespace, name string) (bool, error)
}

// Sweeper deletes the tags of objects that are gone. Tags are keyed by name
// and nothing tells the panel about a delete made outside it (kubectl, GitOps,
// a controller), so absence is observed: an object missing from a SYNCED
// cache is marked, cleared if it comes back, and deleted after GracePeriod.
// A cache that cannot answer (cluster down, informer without permission)
// leaves the rows untouched: an outage must not erase tags.
type Sweeper struct {
	DB     Querier
	Cache  Cache
	Logger *slog.Logger
	Now    func() time.Time // tests
}

// Start runs the sweep every hour until ctx ends.
func (s *Sweeper) Start(ctx context.Context) {
	go func() {
		timer := time.NewTimer(sweepDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()
		for {
			if err := s.Sweep(ctx); err != nil {
				s.Logger.Error("tags: sweep failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// Sweep runs one pass.
func (s *Sweeper) Sweep(ctx context.Context) error {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT cluster_id, kind, namespace, name, missing_since FROM object_tags`)
	if err != nil {
		return err
	}
	type entry struct {
		ref     ObjectRef
		missing *time.Time
	}
	var all []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.ref.ClusterID, &e.ref.Kind, &e.ref.Namespace, &e.ref.Name, &e.missing); err != nil {
			rows.Close()
			return err
		}
		all = append(all, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	t := now()
	for _, e := range all {
		exists, err := s.Cache.ObjectExists(e.ref.ClusterID, e.ref.Kind, e.ref.Namespace, e.ref.Name)
		if err != nil {
			continue
		}
		args := []any{e.ref.ClusterID, e.ref.Kind, e.ref.Namespace, e.ref.Name}
		where := ` WHERE cluster_id = $1 AND kind = $2 AND namespace = $3 AND name = $4`
		switch {
		case exists && e.missing != nil:
			_, err = s.DB.Exec(ctx, `UPDATE object_tags SET missing_since = NULL`+where, args...)
		case !exists && e.missing == nil:
			_, err = s.DB.Exec(ctx, `UPDATE object_tags SET missing_since = $5`+where+` AND missing_since IS NULL`, append(args, t)...)
		case !exists && t.Sub(*e.missing) >= GracePeriod:
			// Only rows still marked from before the cutoff: between the read
			// and this DELETE the object may have come back and been tagged
			// again (fresh rows, missing_since NULL), and those must stay.
			_, err = s.DB.Exec(ctx, `DELETE FROM object_tags`+where+` AND missing_since IS NOT NULL AND missing_since <= $5`, append(args, t.Add(-GracePeriod))...)
			if err == nil {
				s.Logger.Info("tags: removed the tags of a deleted object", "clusterId", e.ref.ClusterID,
					"kind", e.ref.Kind, "namespace", e.ref.Namespace, "name", e.ref.Name)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
