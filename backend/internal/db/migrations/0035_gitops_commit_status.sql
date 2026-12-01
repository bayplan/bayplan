-- +goose Up
-- +goose StatementBegin

-- GitOps: a source can report each sync's result as a commit status in the
-- git host (github | gitlab | gitea | bitbucket; NULL = off), with its own
-- HTTPS token. commit_status_sent is "<commit>:<state>" of the last report
-- that worked, so an unchanged repo is not reported again at every interval;
-- commit_status_error is why the last report failed (shown in the UI).
ALTER TABLE gitops_sources ADD COLUMN commit_status TEXT
    CHECK (commit_status IN ('github', 'gitlab', 'gitea', 'bitbucket'));
ALTER TABLE gitops_sources ADD COLUMN commit_status_sent TEXT;
ALTER TABLE gitops_sources ADD COLUMN commit_status_error TEXT;

-- Turning it on makes Bayplan write to the repository with the stored token:
-- it goes to the audit trail. The two bookkeeping columns do not.
DROP TRIGGER IF EXISTS trg_audit_db_gitops_sources_update ON gitops_sources;
CREATE TRIGGER trg_audit_db_gitops_sources_update
    AFTER UPDATE OF name, repo_url, branch, path, namespace, username, token_encrypted, interval_seconds, enabled, webhook_token_hash,
        auth_type, ssh_known_hosts, prune, kustomize, apply_as_admin, commit_status
    ON gitops_sources
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_audit_db_gitops_sources_update ON gitops_sources;
CREATE TRIGGER trg_audit_db_gitops_sources_update
    AFTER UPDATE OF name, repo_url, branch, path, namespace, username, token_encrypted, interval_seconds, enabled, webhook_token_hash,
        auth_type, ssh_known_hosts, prune, kustomize, apply_as_admin
    ON gitops_sources
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();
ALTER TABLE gitops_sources DROP COLUMN commit_status_error;
ALTER TABLE gitops_sources DROP COLUMN commit_status_sent;
ALTER TABLE gitops_sources DROP COLUMN commit_status;
-- +goose StatementEnd
