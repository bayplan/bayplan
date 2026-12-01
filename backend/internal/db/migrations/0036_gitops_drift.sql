-- +goose Up
-- +goose StatementBegin

-- GitOps: sync_mode 'manual' makes the interval and the webhook only check
-- for drift; the source applies when someone presses sync. drift is the last
-- comparison of the cluster with the branch (DriftState as JSON; NULL =
-- unknown), written by the reconciler like last_*, so it stays out of the
-- audit trigger; sync_mode goes in it.
ALTER TABLE gitops_sources ADD COLUMN sync_mode TEXT NOT NULL DEFAULT 'auto'
    CHECK (sync_mode IN ('auto', 'manual'));
ALTER TABLE gitops_sources ADD COLUMN drift JSONB;

DROP TRIGGER IF EXISTS trg_audit_db_gitops_sources_update ON gitops_sources;
CREATE TRIGGER trg_audit_db_gitops_sources_update
    AFTER UPDATE OF name, repo_url, branch, path, namespace, username, token_encrypted, interval_seconds, enabled, webhook_token_hash,
        auth_type, ssh_known_hosts, prune, kustomize, apply_as_admin, commit_status, sync_mode
    ON gitops_sources
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_audit_db_gitops_sources_update ON gitops_sources;
CREATE TRIGGER trg_audit_db_gitops_sources_update
    AFTER UPDATE OF name, repo_url, branch, path, namespace, username, token_encrypted, interval_seconds, enabled, webhook_token_hash,
        auth_type, ssh_known_hosts, prune, kustomize, apply_as_admin, commit_status
    ON gitops_sources
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();
ALTER TABLE gitops_sources DROP COLUMN drift;
ALTER TABLE gitops_sources DROP COLUMN sync_mode;
-- +goose StatementEnd
