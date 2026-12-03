-- +goose Up
-- Hosted terminal activity and quota (design 3.12, R30, R34). last_activity_at is the latest terminal input the
-- runner reported; quota_ends_at is when the learner's free hours run out, set when a session opens. Both are
-- null until the milestone's worker writes them. idle and quota are new end reasons; both end destroyed
-- (machines_destroyed_reason only excludes the four failure reasons, so it needs no change).
ALTER TABLE machines
    ADD COLUMN last_activity_at timestamptz,
    ADD COLUMN quota_ends_at timestamptz;

ALTER TABLE machines DROP CONSTRAINT machines_end_reason_check;
ALTER TABLE machines ADD CONSTRAINT machines_end_reason_check
    CHECK (end_reason IN ('stopped', 'canceled', 'expired', 'setup', 'start_failed', 'queue_timeout', 'lost',
                          'suspended', 'rotated', 'absorbed', 'idle', 'quota'));

-- Grants (design 3.7, 3.12). dojo_api updates the two columns and never inserts them; dojo_admin keeps its
-- table-level SELECT from 00032 and gets nothing new.
GRANT UPDATE (last_activity_at, quota_ends_at) ON machines TO dojo_api;

-- +goose Down
UPDATE machines SET end_reason = 'expired' WHERE end_reason IN ('idle', 'quota');
ALTER TABLE machines DROP CONSTRAINT machines_end_reason_check;
ALTER TABLE machines ADD CONSTRAINT machines_end_reason_check
    CHECK (end_reason IN ('stopped', 'canceled', 'expired', 'setup', 'start_failed', 'queue_timeout', 'lost',
                          'suspended', 'rotated', 'absorbed'));
ALTER TABLE machines DROP COLUMN last_activity_at, DROP COLUMN quota_ends_at;
