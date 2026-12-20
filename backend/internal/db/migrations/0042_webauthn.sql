-- +goose Up
-- +goose StatementBegin

-- Passkeys (WebAuthn) as a second factor. The public keys are not secret and
-- are stored as they are. The user handle sent to authenticators is a random
-- value, not users.id, so authenticators never see Bayplan's user numbering.
ALTER TABLE users ADD COLUMN webauthn_handle BYTEA UNIQUE;

CREATE TABLE webauthn_credentials (
    id               BIGSERIAL PRIMARY KEY,
    user_id          BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credential_id    BYTEA NOT NULL UNIQUE,
    public_key       BYTEA NOT NULL,
    sign_count       BIGINT NOT NULL DEFAULT 0,
    transports       TEXT[] NOT NULL DEFAULT '{}',
    aaguid           BYTEA,
    backup_eligible  BOOLEAN NOT NULL DEFAULT false,
    backup_state     BOOLEAN NOT NULL DEFAULT false,
    attestation_type TEXT NOT NULL DEFAULT '',
    name             TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at     TIMESTAMPTZ
);
CREATE INDEX webauthn_credentials_user ON webauthn_credentials (user_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE webauthn_credentials;
ALTER TABLE users DROP COLUMN webauthn_handle;
-- +goose StatementEnd
