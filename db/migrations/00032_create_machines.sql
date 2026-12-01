-- +goose Up
-- Hosted machines (design 3.11, M5a): one row per machine, pool or learner's. The API writes it from the
-- runner's replies. org_id and learner_id are null together while a machine is in the pool. item_id has no
-- foreign key (like ticket_reports), so retiring an item never blocks a catalog load. attempt_id and
-- last_activity_at arrive with the milestone that first writes them (R17).
CREATE TABLE machines (
    id             uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id         uuid REFERENCES orgs (id),
    learner_id     uuid REFERENCES learners (id) ON DELETE CASCADE,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    runner_id      uuid,
    kind           text NOT NULL CHECK (kind IN ('lab', 'exam')),
    item_id        text CHECK (char_length(item_id) BETWEEN 3 AND 64),
    state          text NOT NULL CHECK (state IN ('creating', 'warm', 'queued', 'preparing', 'ready', 'running',
                                                  'paused', 'stopping', 'checking', 'destroyed', 'failed')),
    step           text CHECK (step IN ('machine', 'boot', 'setup', 'key')),
    step_at        timestamptz,
    from_pool      boolean NOT NULL DEFAULT false,
    key_authorized boolean NOT NULL DEFAULT false,
    tries          smallint NOT NULL DEFAULT 0 CHECK (tries BETWEEN 0 AND 2),
    lease_until    timestamptz,
    queued_at      timestamptz,
    assigned_at    timestamptz,
    instance_id    text,
    private_ip     inet CHECK (family(private_ip) = 4 AND masklen(private_ip) = 32),
    ready_at       timestamptz,
    expires_at     timestamptz,
    ended_at       timestamptz,
    end_reason     text CHECK (end_reason IN ('stopped', 'canceled', 'expired', 'setup', 'start_failed',
                                              'queue_timeout', 'lost', 'suspended', 'rotated', 'absorbed')),
    failure_detail text CHECK (char_length(failure_detail) <= 16384),
    CONSTRAINT machines_owner_pair CHECK ((org_id IS NULL) = (learner_id IS NULL)),
    CONSTRAINT machines_lab_has_item CHECK (kind <> 'lab' OR learner_id IS NULL OR item_id IS NOT NULL),
    -- R20: end_reason is set from stopping on and ended_at marks the final state. A queued row holds no
    -- instance and may end directly (canceled, queue_timeout).
    CONSTRAINT machines_end_reason_set CHECK ((end_reason IS NOT NULL) = (state IN ('stopping', 'destroyed', 'failed'))),
    CONSTRAINT machines_ended_at_final CHECK ((ended_at IS NOT NULL) = (state IN ('destroyed', 'failed'))),
    -- failed is final only for these four reasons; every other reason ends destroyed.
    CONSTRAINT machines_failed_reason CHECK (state <> 'failed' OR end_reason IN ('setup', 'start_failed', 'queue_timeout', 'lost')),
    CONSTRAINT machines_destroyed_reason CHECK (state <> 'destroyed' OR end_reason NOT IN ('setup', 'start_failed', 'queue_timeout', 'lost')),
    -- R19: absorbed ends a pool row, which never has a learner.
    CONSTRAINT machines_absorbed_is_pool CHECK (end_reason IS DISTINCT FROM 'absorbed' OR learner_id IS NULL)
);

-- R5: one active hosted lab per learner. stopping is left out so the next start never waits for a teardown.
CREATE UNIQUE INDEX machines_one_active_lab_idx ON machines (learner_id)
    WHERE kind = 'lab' AND state IN ('queued', 'preparing', 'ready', 'running', 'paused');
CREATE INDEX machines_queue_idx ON machines (queued_at) WHERE state = 'queued';
CREATE INDEX machines_lease_idx ON machines (lease_until) WHERE state IN ('creating', 'preparing', 'stopping');
CREATE INDEX machines_warm_idx ON machines (state, expires_at) WHERE state = 'warm';
CREATE UNIQUE INDEX machines_runner_id_key ON machines (runner_id) WHERE runner_id IS NOT NULL;
CREATE UNIQUE INDEX machines_instance_id_key ON machines (instance_id) WHERE instance_id IS NOT NULL;
CREATE INDEX machines_learner_created_idx ON machines (learner_id, created_at DESC);
CREATE INDEX machines_ended_idx ON machines (ended_at) WHERE ended_at IS NOT NULL;

-- Flags (design 3.11). Values are JSON; a missing or malformed value reads as closed or 0.
INSERT INTO system_flags (key, value) VALUES
    ('hosted_labs_open', 'false'::jsonb),
    ('max_concurrent_machines', '10'::jsonb),
    ('max_free_lab_machines', '8'::jsonb),
    ('warm_pool_size', '1'::jsonb);

-- prune_machines(): SECURITY INVOKER, run by the nightly job as the owner, EXECUTE revoked from everyone.
-- Keeps ended rows 30 days.
-- +goose StatementBegin
CREATE FUNCTION prune_machines() RETURNS bigint
    LANGUAGE sql
    SET search_path = pg_catalog, public
AS $$
    WITH deleted AS (
        DELETE FROM machines WHERE ended_at < now() - interval '30 days' RETURNING 1
    )
    SELECT count(*) FROM deleted
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION prune_machines() FROM PUBLIC;

-- Grants (design 3.7, 3.11). The API reads, inserts and updates the named columns and never deletes: an
-- absorption and every ending are updates (R19, R20), a learner's delete cascades, prune_machines() is
-- the owner's. dojo_admin reads (A2 shows a learner's machine).
GRANT SELECT ON machines TO dojo_api, dojo_admin;
GRANT INSERT (org_id, learner_id, kind, item_id, state, runner_id, step, step_at, from_pool, queued_at,
              assigned_at, expires_at)
    ON machines TO dojo_api;
GRANT UPDATE (updated_at, org_id, learner_id, item_id, state, runner_id, step, step_at, from_pool, key_authorized,
              tries, lease_until, assigned_at, instance_id, private_ip, ready_at, expires_at, ended_at, end_reason,
              failure_detail)
    ON machines TO dojo_api;

-- +goose Down
DELETE FROM system_flags WHERE key IN ('hosted_labs_open', 'max_concurrent_machines', 'max_free_lab_machines', 'warm_pool_size');
DROP FUNCTION prune_machines();
DROP TABLE machines;
