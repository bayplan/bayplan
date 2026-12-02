package gitops

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/bayplan/bayplan/internal/k8s"
)

// DeletePlan is what deleting a source together with its resources would do:
// the same rules as the prune (only what this source applied, by inventory
// and tracking annotation; never what carries bayplan.io/prune: disabled, nor
// a Namespace, PVC or PV unless it says enabled), as if every file had been
// removed from the repo.
type DeletePlan struct {
	Delete []k8s.ObjectRef `json:"delete"`
	Keep   []PruneSkip     `json:"keep,omitempty"`
}

// DeleteResult is what a delete with resources did. Failed is filled when
// some object could not be deleted: the source is then kept (with its
// inventory) so the delete can be repeated.
type DeleteResult struct {
	Deleted []k8s.ObjectRef `json:"deleted"`
	Kept    []PruneSkip     `json:"kept,omitempty"`
	Failed  []DeleteFailure `json:"failed,omitempty"`
}

type DeleteFailure struct {
	Ref   k8s.ObjectRef `json:"ref"`
	Error string        `json:"error"`
}

// ErrDeleteIncomplete: some resources could not be deleted; the source stays.
var ErrDeleteIncomplete = errors.New("gitops: some resources could not be deleted")

// Plan lists what DeleteWithResources would delete and keep.
func (r *Reconciler) Plan(ctx context.Context, s Source) (DeletePlan, error) {
	existing, err := r.k8s.ListByLabel(ctx, s.ClusterID, SourceLabel+"="+strconv.FormatInt(s.ID, 10))
	if err != nil {
		return DeletePlan{}, err
	}
	inventory, err := r.loadInventory(ctx, s.ID)
	if err != nil {
		return DeletePlan{}, fmt.Errorf("failed to read the inventory: %w", err)
	}
	del, keep := PruneCandidates(existing, nil, s.ID, inventory)
	return DeletePlan{Delete: SortForDelete(del), Keep: keep}, nil
}

// SortForDelete orders objects in reverse apply order: workloads go before
// the namespaces, CRDs and RBAC they need, so nothing is left running
// without its permissions halfway. Pure.
func SortForDelete(refs []k8s.ObjectRef) []k8s.ObjectRef {
	out := append([]k8s.ObjectRef(nil), refs...)
	sort.SliceStable(out, func(i, j int) bool { return k8s.ApplyRank(out[i].Kind) > k8s.ApplyRank(out[j].Kind) })
	return out
}

// DeleteWithResources deletes what the source applied (Plan) and then the
// source. It holds the source's sync slot the whole time, so no sync or check
// re-applies anything while it deletes. The deletes go as the acting user
// (a cluster admin: the route requires it), so the cluster's audit names
// them. If any delete fails, the source is kept and its loop restarted.
func (r *Reconciler) DeleteWithResources(ctx context.Context, id int64, actingUser, actingGroup string) (Source, DeleteResult, error) {
	r.mu.Lock()
	if r.running[id] || r.checking[id] {
		r.mu.Unlock()
		return Source{}, DeleteResult{}, ErrBusy
	}
	r.running[id] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.running, id)
		delete(r.pending, id)
		r.mu.Unlock()
	}()
	s, err := r.Get(ctx, id)
	if err != nil {
		return Source{}, DeleteResult{}, err
	}
	r.stopLoop(id)
	plan, err := r.Plan(ctx, s)
	if err != nil {
		if s.Enabled {
			r.startLoop(s)
		}
		return s, DeleteResult{}, err
	}
	res := DeleteResult{Kept: plan.Keep}
	for _, ref := range plan.Delete {
		err := r.k8s.DeleteResource(ctx, s.ClusterID, ref.KindKey, ref.Namespace, ref.Name, actingUser, actingGroup)
		if err != nil && !errors.Is(err, k8s.ErrResourceNotFound) {
			res.Failed = append(res.Failed, DeleteFailure{Ref: ref, Error: err.Error()})
			continue
		}
		res.Deleted = append(res.Deleted, ref)
	}
	if len(res.Failed) > 0 {
		// Forget what is gone, keep the rest for the retry.
		if err := r.removeInventory(ctx, s.ID, inventoryKeysOf(res.Deleted)); err != nil {
			r.logger.Error("gitops: failed to update the inventory", "source", s.Name, "error", err)
		}
		if s.Enabled {
			r.startLoop(s)
		}
		return s, res, ErrDeleteIncomplete
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM gitops_sources WHERE id = $1`, id); err != nil {
		// The source is still there: give it back its schedule.
		if s.Enabled {
			r.startLoop(s)
		}
		return s, res, fmt.Errorf("gitops: failed to delete source: %w", err)
	}
	return s, res, nil
}

func inventoryKeysOf(refs []k8s.ObjectRef) []InventoryKey {
	out := make([]InventoryKey, 0, len(refs))
	for _, ref := range refs {
		out = append(out, inventoryKeyOfRef(ref))
	}
	return out
}
