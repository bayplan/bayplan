-- +goose Up
-- +goose StatementBegin

-- Profile photos. The image is always a 256×256 PNG re-encoded by the server
-- (internal/avatar), never the uploaded bytes. 'upload' is the user's own;
-- 'directory' came from LDAP (thumbnailPhoto/jpegPhoto) and is replaced or
-- removed at each sign-in, but never over an upload.
CREATE TABLE user_avatars (
    user_id    BIGINT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    source     TEXT NOT NULL CHECK (source IN ('upload', 'directory')),
    image      BYTEA NOT NULL,
    etag       TEXT NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The OIDC "picture" claim: an https URL the browser loads itself. Bayplan
-- never fetches it (no server-side request to an address from a token).
ALTER TABLE users ADD COLUMN avatar_url TEXT;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE users DROP COLUMN avatar_url;
DROP TABLE user_avatars;
-- +goose StatementEnd
