-- +goose Up
-- +goose StatementBegin

-- The database audit trail (0006/0007) is there to catch changes made with
-- direct SQL. Since 0041/0042 a user's second factors live in columns the
-- users UPDATE trigger did not list and in two tables with no trigger, so
-- "UPDATE users SET totp_enabled_at = NULL" or "DELETE FROM
-- webauthn_credentials" left no trace. Now they do.
--
-- The logged row never carries a secret: the function also strips the
-- recovery code hashes (40 bits each: an offline guess away from a valid
-- code) besides what 0045 strips.
CREATE OR REPLACE FUNCTION audit_db_change() RETURNS TRIGGER AS $$
DECLARE
    secret_cols text[] := ARRAY['password_hash', 'totp_secret_encrypted', 'totp_key_id', 'webauthn_handle', 'code_hash'];
BEGIN
    INSERT INTO audit_log (user_id, actor_username, action, result, detail)
    VALUES (
        NULL,
        session_user,
        'db.' || TG_TABLE_NAME || '.' || lower(TG_OP),
        'success',
        jsonb_build_object(
            'row', (CASE WHEN TG_OP = 'DELETE' THEN to_jsonb(OLD) ELSE to_jsonb(NEW) END) - secret_cols,
            'dbUser', session_user,
            'app', current_setting('application_name', true),
            'clientAddr', inet_client_addr()
        )
    );
    RETURN NULL; -- AFTER trigger: the return value is ignored
END;
$$ LANGUAGE plpgsql;

-- users: the second-factor columns join the list (totp_last_step, written
-- at every TOTP sign-in, and identity_checked_at stay out: bookkeeping).
DROP TRIGGER trg_audit_db_users_update ON users;
CREATE TRIGGER trg_audit_db_users_update
    AFTER UPDATE OF username, password_hash, must_change_password, source, sso_subject, disabled, display_name, email,
                    totp_secret_encrypted, totp_enabled_at, webauthn_handle
    ON users
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();

-- Passkeys: added, renamed, removed. sign_count, last_used_at and the
-- backup flags change at every sign-in and stay out of the UPDATE list.
CREATE TRIGGER trg_audit_db_webauthn_credentials
    AFTER INSERT OR DELETE ON webauthn_credentials
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();
CREATE TRIGGER trg_audit_db_webauthn_credentials_update
    AFTER UPDATE OF user_id, credential_id, public_key, name ON webauthn_credentials
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();
CREATE TRIGGER trg_audit_db_webauthn_credentials_truncate
    AFTER TRUNCATE ON webauthn_credentials
    FOR EACH STATEMENT EXECUTE FUNCTION audit_db_change();

-- Recovery codes: generated, used, removed.
CREATE TRIGGER trg_audit_db_totp_recovery_codes
    AFTER INSERT OR UPDATE OR DELETE ON totp_recovery_codes
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();
CREATE TRIGGER trg_audit_db_totp_recovery_codes_truncate
    AFTER TRUNCATE ON totp_recovery_codes
    FOR EACH STATEMENT EXECUTE FUNCTION audit_db_change();

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER trg_audit_db_totp_recovery_codes_truncate ON totp_recovery_codes;
DROP TRIGGER trg_audit_db_totp_recovery_codes ON totp_recovery_codes;
DROP TRIGGER trg_audit_db_webauthn_credentials_truncate ON webauthn_credentials;
DROP TRIGGER trg_audit_db_webauthn_credentials_update ON webauthn_credentials;
DROP TRIGGER trg_audit_db_webauthn_credentials ON webauthn_credentials;
DROP TRIGGER trg_audit_db_users_update ON users;
CREATE TRIGGER trg_audit_db_users_update
    AFTER UPDATE OF username, password_hash, must_change_password, source, sso_subject, disabled, display_name, email
    ON users
    FOR EACH ROW EXECUTE FUNCTION audit_db_change();
-- +goose StatementEnd
