-- +goose Up
-- +goose StatementBegin

-- Each run remembers the target its archive was uploaded to. Downloading,
-- restoring and pruning used the schedule's CURRENT target: after changing
-- it, every earlier run pointed at a bucket that does not hold its archive
-- and was never pruned. Existing runs went to the schedule's target as it is
-- now, the best there is. SET NULL: a deleted target makes its archives
-- unreachable, which the run then says instead of looking elsewhere.
ALTER TABLE backup_runs ADD COLUMN target_id BIGINT REFERENCES backup_targets(id) ON DELETE SET NULL;
UPDATE backup_runs r SET target_id = s.target_id FROM backup_schedules s WHERE s.id = r.schedule_id;
CREATE INDEX backup_runs_target_idx ON backup_runs (target_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE backup_runs DROP COLUMN target_id;
-- +goose StatementEnd
