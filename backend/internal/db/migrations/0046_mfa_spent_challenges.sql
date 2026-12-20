-- +goose Up
-- +goose StatementBegin

-- Two-step challenges already completed, until they expire. They used to be
-- kept in memory only, but the challenge cookie is sealed with the
-- persistent keyring and outlives a restart (5 to 10 minutes): a rolling
-- upgrade would otherwise make a spent setup or step-up challenge usable
-- again with a copied cookie. Rows past expires_at are deleted as new ones
-- are written.
CREATE TABLE mfa_spent_challenges (
    nonce      TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE mfa_spent_challenges;
-- +goose StatementEnd
