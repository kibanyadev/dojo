-- +goose Up
-- Teardown jobs (design 3.14, R82, M6b): one row per kept resource that the API must delete, today a submitted exam
-- machine's detached disk (resource_id is the machine's runner_id; snapshots arrive in M0b). A platform queue, like
-- system_flags: no org_id and no learner id, so a deleted learner leaves nothing on it. Deleting the attempt nulls
-- attempt_id, which makes the disk due at once (R82); delete_learner() needs no new step.
CREATE TABLE teardown_jobs (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    kind        text NOT NULL CHECK (kind IN ('disk')),
    resource_id text NOT NULL CHECK (char_length(resource_id) BETWEEN 1 AND 128),
    attempt_id  uuid REFERENCES exam_attempts (id) ON DELETE SET NULL,
    detached_at timestamptz,
    tries       integer NOT NULL DEFAULT 0 CHECK (tries >= 0),
    next_at     timestamptz,
    last_error  text CHECK (char_length(last_error) <= 500),
    done_at     timestamptz,
    CONSTRAINT teardown_jobs_kind_resource_key UNIQUE (kind, resource_id),
    CONSTRAINT teardown_jobs_done_not_scheduled CHECK (done_at IS NULL OR next_at IS NULL)
);

-- The worker's scan: open rows by lease or retry time (null first); the due rule itself joins the attempt.
CREATE INDEX teardown_jobs_open_idx ON teardown_jobs (next_at NULLS FIRST) WHERE done_at IS NULL;
-- The foreign key's delete action and the attempt guard (R78) look rows up by attempt.
CREATE INDEX teardown_jobs_attempt_idx ON teardown_jobs (attempt_id) WHERE attempt_id IS NOT NULL;
CREATE INDEX teardown_jobs_done_idx ON teardown_jobs (done_at) WHERE done_at IS NOT NULL;

-- prune_teardown_jobs(): SECURITY INVOKER, run by the nightly job as the owner; EXECUTE is revoked from PUBLIC and
-- granted to no service role (as prune_machines). Keeps done rows 30 days.
-- +goose StatementBegin
CREATE FUNCTION prune_teardown_jobs() RETURNS bigint
    LANGUAGE sql
    SET search_path = pg_catalog, public
AS $$
    WITH deleted AS (
        DELETE FROM teardown_jobs WHERE done_at < now() - interval '30 days' RETURNING 1
    )
    SELECT count(*) FROM deleted
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION prune_teardown_jobs() FROM PUBLIC;

-- The API reads, inserts the identity of a row (the submit transaction and the orphan sweep) and updates the
-- worker's columns; it never deletes (prune is the owner's). dojo_admin reads (A2, A3).
GRANT SELECT ON teardown_jobs TO dojo_api, dojo_admin;
GRANT INSERT (kind, resource_id, attempt_id) ON teardown_jobs TO dojo_api;
GRANT UPDATE (detached_at, tries, next_at, last_error, done_at, updated_at) ON teardown_jobs TO dojo_api;

-- +goose Down
DROP FUNCTION prune_teardown_jobs();
DROP TABLE teardown_jobs;
