-- +goose Up
-- +goose StatementBegin

-- Last time the identity source vouched for an OIDC or LDAP user: an
-- interactive sign-in, or a directory check made when one of their API
-- tokens is used. A token of such a user is only honoured while this is
-- recent, so leaving the directory (or the provider) also ends token access.
ALTER TABLE users ADD COLUMN identity_checked_at TIMESTAMPTZ;
UPDATE users SET identity_checked_at = now() WHERE source <> 'local';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN identity_checked_at;
-- +goose StatementEnd
