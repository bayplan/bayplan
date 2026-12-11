-- +goose Up
-- +goose StatementBegin

-- Tags: `key` or `key=value` labels the panel keeps for clusters and for the
-- objects of their caches, to filter and search by them. They live here and
-- not on the objects (see "Tags" in docs/ARCHITECTURE.md): writing them to the
-- cluster would need write permission, drift from what GitOps/Flux declares and
-- not exist on Docker hosts. One value per key, like Kubernetes labels.
CREATE TABLE cluster_tags (
    cluster_id BIGINT NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    key TEXT NOT NULL,
    value TEXT NOT NULL DEFAULT '',
    created_by TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster_id, key)
);

-- Keyed by name, not UID: a Deployment recreated by GitOps or Helm keeps its
-- tags. namespace '' is a cluster-scoped object. missing_since is set by the
-- sweeper when the object is no longer in a synced cache; the rows are deleted
-- after a grace period (internal/tags/sweeper.go).
CREATE TABLE object_tags (
    cluster_id BIGINT NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    namespace TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    key TEXT NOT NULL,
    value TEXT NOT NULL DEFAULT '',
    missing_since TIMESTAMPTZ,
    created_by TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster_id, kind, namespace, name, key)
);
CREATE INDEX object_tags_key_value ON object_tags (key, value);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE object_tags;
DROP TABLE cluster_tags;
-- +goose StatementEnd
