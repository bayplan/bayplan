-- +goose Up
-- +goose StatementBegin

-- Second sign-in factor (TOTP) for password users (local and LDAP). The key is
-- sealed with the keyring like every other secret, so `bayplan reencrypt`
-- rotates it (internal/rotate lists the column). totp_last_step is the last
-- time step a code was accepted for: an older or equal one is refused, which
-- makes each code single-use.
-- One statement per column, as internal/rotate's schema test reads them.
ALTER TABLE users ADD COLUMN totp_secret_encrypted BYTEA;
ALTER TABLE users ADD COLUMN totp_key_id TEXT;
ALTER TABLE users ADD COLUMN totp_enabled_at TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN totp_last_step BIGINT NOT NULL DEFAULT 0;

-- Single-use recovery codes, stored as SHA-256 (they are random, not
-- passwords). Deleted with the user.
CREATE TABLE totp_recovery_codes (
    id         BIGSERIAL PRIMARY KEY,
    user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    code_hash  TEXT NOT NULL,
    used_at    TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (user_id, code_hash)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE totp_recovery_codes;
ALTER TABLE users
    DROP COLUMN totp_secret_encrypted,
    DROP COLUMN totp_key_id,
    DROP COLUMN totp_enabled_at,
    DROP COLUMN totp_last_step;
-- +goose StatementEnd
