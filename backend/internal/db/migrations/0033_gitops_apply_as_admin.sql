-- +goose Up
-- +goose StatementBegin

-- GitOps: a source may apply with the admins group instead of editors, so it
-- can install CRDs and other cluster-wide objects when the cluster's RBAC
-- allows it to admins (cluster-admin mode, or rules added by the operator).
-- Only a cluster admin can set it or edit a source that has it (API).
ALTER TABLE gitops_sources ADD COLUMN apply_as_admin BOOLEAN NOT NULL DEFAULT FALSE;

-- The column changes who the source acts as: it goes to the audit trail.
DROP TRIGGER IF EXISTS trg_audit_db_gitops_sources_update ON gitops_sources;
CREATE TRIGGER trg_audit_db_gitops_sources_update
    AFTER UPDATE OF name, repo_url, branch, path, namespace, username, token_encrypted, interval_seconds, enabled, webhook_token_hash,
        auth_type, ssh_known_hosts, prune, kustomize, apply_as_admin
    ON gitops_sources
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_audit_db_gitops_sources_update ON gitops_sources;
CREATE TRIGGER trg_audit_db_gitops_sources_update
    AFTER UPDATE OF name, repo_url, branch, path, namespace, username, token_encrypted, interval_seconds, enabled, webhook_token_hash,
        auth_type, ssh_known_hosts, prune, kustomize
    ON gitops_sources
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();
ALTER TABLE gitops_sources DROP COLUMN apply_as_admin;
-- +goose StatementEnd
