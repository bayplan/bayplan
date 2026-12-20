-- +goose Up
-- +goose StatementBegin

-- Usernames are compared ignoring case (sign-in routing, creation, the
-- external upsert): without this index each of those, the unauthenticated
-- login among them, scans the users table.
CREATE INDEX users_lower_username ON users (lower(username));

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX users_lower_username;
-- +goose StatementEnd
