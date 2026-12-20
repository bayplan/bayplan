-- +goose Up
-- +goose StatementBegin

-- The users trigger (0006) copies the whole row into audit_log, which is
-- append-only and exportable. Since 0041/0042/0044 that row carries:
--   - totp_secret_encrypted: the sealed TOTP seed. In an immutable log it
--     would outlive any key rotation, so it is stripped (with the WebAuthn
--     user handle and the key id beside it), like password_hash already is.
CREATE OR REPLACE FUNCTION audit_db_change() RETURNS TRIGGER AS $$
DECLARE
    secret_cols text[] := ARRAY['password_hash', 'totp_secret_encrypted', 'totp_key_id', 'webauthn_handle'];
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

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION audit_db_change() RETURNS TRIGGER AS $$
BEGIN
    INSERT INTO audit_log (user_id, actor_username, action, result, detail)
    VALUES (
        NULL,
        session_user,
        'db.' || TG_TABLE_NAME || '.' || lower(TG_OP),
        'success',
        jsonb_build_object(
            'row', (CASE WHEN TG_OP = 'DELETE' THEN to_jsonb(OLD) ELSE to_jsonb(NEW) END) - 'password_hash',
            'dbUser', session_user,
            'app', current_setting('application_name', true),
            'clientAddr', inet_client_addr()
        )
    );
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd
