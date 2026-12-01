-- +goose Up
-- +goose StatementBegin

-- GitOps: what `branch` names. 'branch' follows its head; 'tag' and 'commit'
-- (a full hash) pin the content, so every sync applies the same thing
-- (reproducible deploys; rolling back is pointing at the previous tag).
ALTER TABLE gitops_sources ADD COLUMN ref_type TEXT NOT NULL DEFAULT 'branch'
    CHECK (ref_type IN ('branch', 'tag', 'commit'));

-- What a source deploys is audited, the kind of ref included.
DROP TRIGGER IF EXISTS trg_audit_db_gitops_sources_update ON gitops_sources;
CREATE TRIGGER trg_audit_db_gitops_sources_update
    AFTER UPDATE OF name, repo_url, branch, path, namespace, username, token_encrypted, interval_seconds, enabled, webhook_token_hash,
        auth_type, ssh_known_hosts, prune, kustomize, apply_as_admin, commit_status, sync_mode, ref_type
    ON gitops_sources
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_audit_db_gitops_sources_update ON gitops_sources;
CREATE TRIGGER trg_audit_db_gitops_sources_update
    AFTER UPDATE OF name, repo_url, branch, path, namespace, username, token_encrypted, interval_seconds, enabled, webhook_token_hash,
        auth_type, ssh_known_hosts, prune, kustomize, apply_as_admin, commit_status, sync_mode
    ON gitops_sources
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();
ALTER TABLE gitops_sources DROP COLUMN ref_type;
-- +goose StatementEnd
