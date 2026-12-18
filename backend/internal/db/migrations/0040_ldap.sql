-- +goose Up
-- +goose StatementBegin

-- LDAP login: directory users get their own source. Their stable identifier
-- goes in sso_subject with an "ldap:" prefix, so it can never collide with an
-- OIDC subject in the same UNIQUE column.
ALTER TABLE users DROP CONSTRAINT users_source_check;
ALTER TABLE users ADD CONSTRAINT users_source_check CHECK (source IN ('local', 'oidc', 'ldap'));

-- A group mapping now says which identity source it is for. Group names are
-- not namespaced across sources: an OIDC group called "admins" must not hand
-- a role to members of a directory group with the same name. Existing rows
-- were all written for OIDC.
ALTER TABLE group_role_mappings
    ADD COLUMN provider TEXT NOT NULL DEFAULT 'oidc' CHECK (provider IN ('oidc', 'ldap'));

ALTER TABLE group_role_mappings
    DROP CONSTRAINT group_role_mappings_ad_group_id_role_scope_type_scope_ref_key;
ALTER TABLE group_role_mappings
    ADD CONSTRAINT group_role_mappings_unique UNIQUE (provider, ad_group_id, role, scope_type, scope_ref);

DROP INDEX group_role_mappings_null_scope_unique;
CREATE UNIQUE INDEX group_role_mappings_null_scope_unique
    ON group_role_mappings (provider, ad_group_id, role, scope_type) WHERE scope_ref IS NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- LDAP users cannot be kept without their source, and turning them into
-- local or OIDC users would be guesswork: refuse instead of losing them.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM users WHERE source = 'ldap') THEN
        RAISE EXCEPTION 'LDAP users exist; delete them before migrating down';
    END IF;
END $$;
DELETE FROM group_role_mappings WHERE provider = 'ldap';
DROP INDEX group_role_mappings_null_scope_unique;
CREATE UNIQUE INDEX group_role_mappings_null_scope_unique
    ON group_role_mappings (ad_group_id, role, scope_type) WHERE scope_ref IS NULL;
ALTER TABLE group_role_mappings DROP CONSTRAINT group_role_mappings_unique;
ALTER TABLE group_role_mappings
    ADD CONSTRAINT group_role_mappings_ad_group_id_role_scope_type_scope_ref_key UNIQUE (ad_group_id, role, scope_type, scope_ref);
ALTER TABLE group_role_mappings DROP COLUMN provider;

ALTER TABLE users DROP CONSTRAINT users_source_check;
ALTER TABLE users ADD CONSTRAINT users_source_check CHECK (source IN ('local', 'oidc'));
-- +goose StatementEnd
