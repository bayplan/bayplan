-- +goose Up
-- +goose StatementBegin

-- Profile photos. The image is always a 256×256 PNG re-encoded by the server
-- (internal/avatar), never the bytes received. 'upload' is the user's own;
-- 'directory' came from the identity source (LDAP thumbnailPhoto/jpegPhoto,
-- or the OIDC picture fetched by the server) and is replaced or removed at
-- each sign-in, but never over an upload. origin is the OIDC picture URL it
-- was fetched from, so an unchanged one is not fetched again.
CREATE TABLE user_avatars (
    user_id    BIGINT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    source     TEXT NOT NULL CHECK (source IN ('upload', 'directory')),
    image      BYTEA NOT NULL,
    etag       TEXT NOT NULL,
    origin     TEXT,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE user_avatars;
-- +goose StatementEnd
