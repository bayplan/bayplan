-- +goose Up
-- +goose StatementBegin

-- GitOps sync history: one row per sync (schedule, webhook, manual), the last
-- 100 per source (the reconciler trims older ones). last_* in gitops_sources
-- stays as the quick summary for the list.
CREATE TABLE gitops_syncs (
    id            BIGSERIAL PRIMARY KEY,
    source_id     BIGINT NOT NULL REFERENCES gitops_sources(id) ON DELETE CASCADE,
    trigger       TEXT NOT NULL,
    started_at    TIMESTAMPTZ NOT NULL,
    finished_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    commit        TEXT,
    status        TEXT NOT NULL CHECK (status IN ('synced', 'error')),
    error         TEXT,
    applied       JSONB,
    pruned        JSONB,
    prune_skipped JSONB,
    invalid_files JSONB
);
CREATE INDEX gitops_syncs_source_idx ON gitops_syncs (source_id, id DESC);

-- What each source applied and has not deleted, kept server-side: prune only
-- deletes what is here AND carries the matching tracking annotation, so
-- cluster metadata alone (which anyone with patch rights can set) is never
-- enough to get an object deleted.
CREATE TABLE gitops_inventory (
    source_id BIGINT NOT NULL REFERENCES gitops_sources(id) ON DELETE CASCADE,
    grp       TEXT NOT NULL,
    kind      TEXT NOT NULL,
    namespace TEXT NOT NULL,
    name      TEXT NOT NULL,
    PRIMARY KEY (source_id, grp, kind, namespace, name)
);

-- Sources created before the inventory existed seed it once from
-- last_applied (their last sync, also server-side).
ALTER TABLE gitops_sources ADD COLUMN inventory_initialized BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE gitops_sources DROP COLUMN inventory_initialized;
DROP TABLE gitops_inventory;
DROP TABLE gitops_syncs;
-- +goose StatementEnd
