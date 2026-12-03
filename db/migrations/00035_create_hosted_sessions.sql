-- +goose Up
-- Hosted sessions and the hours quota (design 3.12, R32 to R36, M5b). One row per hosted session: the API's
-- activity poll inserts it when the runner first reports a connection, and the trigger below closes it when the
-- machine leaves ready or running. machine_id is set null (not cascaded) so prune_machines() never takes a session
-- out of its month. pack_id has no foreign key until M8 creates hour_packs. started_at never being later than the
-- database clock is the poll's job (a CHECK cannot read the clock).
CREATE TABLE hosted_sessions (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id     uuid NOT NULL REFERENCES orgs (id),
    learner_id uuid NOT NULL REFERENCES learners (id) ON DELETE CASCADE,
    machine_id uuid REFERENCES machines (id) ON DELETE SET NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    started_at timestamptz NOT NULL,
    ended_at   timestamptz,
    seconds    integer CHECK (seconds BETWEEN 0 AND 14400),
    counted_as text NOT NULL DEFAULT 'allowance' CHECK (counted_as IN ('allowance', 'pack', 'exam')),
    pack_id    uuid,
    CONSTRAINT hosted_sessions_closed_together CHECK ((ended_at IS NULL) = (seconds IS NULL)),
    CONSTRAINT hosted_sessions_ended_after_start CHECK (ended_at IS NULL OR ended_at >= started_at),
    CONSTRAINT hosted_sessions_pack_id_with_pack CHECK (pack_id IS NULL OR counted_as = 'pack')
);

-- One open session per machine (R32).
CREATE UNIQUE INDEX hosted_sessions_one_open_idx ON hosted_sessions (machine_id) WHERE ended_at IS NULL;
-- The month sum and the prune.
CREATE INDEX hosted_sessions_learner_started_idx ON hosted_sessions (learner_id, started_at);
CREATE INDEX hosted_sessions_started_idx ON hosted_sessions (started_at);

-- Flags (design 3.12). Values are JSON; a missing or malformed value reads as 0.
INSERT INTO system_flags (key, value) VALUES
    ('free_hosted_h', '10'::jsonb),
    ('supporter_soft_cap_h', '60'::jsonb),
    ('supporter_hard_cap_h', '100'::jsonb);

-- queue_hours_mail(learner, at): E4 (design 3.12, R36). Sums the learner's allowance sessions of the UTC month of
-- `at` (open ones up to now) against free_hosted_h and queues the highest threshold reached: 100 when under 60
-- seconds are left (where a start is refused, R34), else 80 at 80 percent. ref is <learner>:<YYYY-MM>:<80|100>, so
-- (kind, ref) sends each mail once. Nothing for a learner with no address or a flag that is missing, malformed or 0.
-- SECURITY INVOKER: it runs as dojo_api, which holds exactly the columns it reads and the E4 insert.
-- +goose StatementBegin
CREATE FUNCTION queue_hours_mail(p_learner uuid, p_at timestamptz) RETURNS void
    LANGUAGE plpgsql
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_flag      jsonb;
    v_allowance bigint := 0;
    v_from      timestamptz := date_trunc('month', p_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC';
    v_used      bigint;
    v_threshold int;
BEGIN
    SELECT value INTO v_flag FROM system_flags WHERE key = 'free_hosted_h';
    IF jsonb_typeof(v_flag) = 'number' AND (v_flag #>> '{}') ~ '^[0-9]{1,4}$' THEN
        v_allowance := (v_flag #>> '{}')::bigint * 3600;
    END IF;
    IF v_allowance = 0 THEN
        RETURN;
    END IF;

    SELECT coalesce(sum(coalesce(seconds, greatest(0, extract(epoch FROM clock_timestamp() - started_at))::int)), 0)
        INTO v_used
    FROM hosted_sessions
    WHERE learner_id = p_learner AND counted_as = 'allowance'
      AND started_at >= v_from AND started_at < v_from + interval '1 month';

    IF v_allowance - v_used < 60 THEN
        v_threshold := 100;
    ELSIF v_used * 100 >= v_allowance * 80 THEN
        v_threshold := 80;
    ELSE
        RETURN;
    END IF;

    INSERT INTO email_outbox (learner_id, to_address, kind, ref)
    SELECT id, email, 'E4', id::text || ':' || to_char(p_at AT TIME ZONE 'UTC', 'YYYY-MM') || ':' || v_threshold
    FROM learners WHERE id = p_learner AND email IS NOT NULL
    ON CONFLICT (kind, ref) DO NOTHING;
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION queue_hours_mail(uuid, timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION queue_hours_mail(uuid, timestamptz) TO dojo_api;

-- close_hosted_session() (design 3.12, R32): when a machine leaves ready or running for stopping, destroyed or
-- failed, closes its open session in the same statement. ended_at is never before started_at and seconds never
-- negative and capped at the CHECK's 14400, so neither a skewed started_at nor a session left open past 4 hours can
-- fail a CHECK inside the ending update and block a stop, a timer or the reconciler (ended_at stays the real
-- end). Then queues E4 for the session's month. SECURITY INVOKER (dojo_api holds the columns it writes).
-- +goose StatementBegin
CREATE FUNCTION close_hosted_session() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_now     timestamptz := clock_timestamp();
    v_learner uuid;
    v_started timestamptz;
BEGIN
    UPDATE hosted_sessions
    SET ended_at = greatest(v_now, started_at),
        seconds = least(14400, greatest(0, extract(epoch FROM greatest(v_now, started_at) - started_at)))::int,
        updated_at = now()
    WHERE machine_id = NEW.id AND ended_at IS NULL
    RETURNING learner_id, started_at INTO v_learner, v_started;
    IF FOUND THEN
        PERFORM queue_hours_mail(v_learner, v_started);
    END IF;
    RETURN NULL;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER machines_close_hosted_session
    AFTER UPDATE OF state ON machines
    FOR EACH ROW
    WHEN (OLD.state IN ('ready', 'running') AND NEW.state IN ('stopping', 'destroyed', 'failed'))
    EXECUTE FUNCTION close_hosted_session();

-- prune_hosted_sessions(): SECURITY INVOKER, run by the nightly job as the owner, EXECUTE revoked from everyone.
-- Keeps 13 months, so the current month and the last full year stay readable.
-- +goose StatementBegin
CREATE FUNCTION prune_hosted_sessions() RETURNS bigint
    LANGUAGE sql
    SET search_path = pg_catalog, public, pg_temp
AS $$
    WITH deleted AS (
        DELETE FROM hosted_sessions WHERE started_at < now() - interval '13 months' RETURNING 1
    )
    SELECT count(*) FROM deleted
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION prune_hosted_sessions() FROM PUBLIC;

-- Grants (design 3.7, 3.12). The API reads, opens (the poll) and closes (the trigger) sessions and never deletes:
-- a learner's delete cascades and the prune is the owner's. dojo_admin reads (A2 shows a learner's hours).
GRANT SELECT ON hosted_sessions TO dojo_api, dojo_admin;
GRANT INSERT (org_id, learner_id, machine_id, started_at, counted_as) ON hosted_sessions TO dojo_api;
GRANT UPDATE (updated_at, ended_at, seconds) ON hosted_sessions TO dojo_api;

-- +goose Down
DROP TRIGGER machines_close_hosted_session ON machines;
DROP FUNCTION close_hosted_session();
DROP FUNCTION queue_hours_mail(uuid, timestamptz);
DROP FUNCTION prune_hosted_sessions();
DELETE FROM system_flags WHERE key IN ('free_hosted_h', 'supporter_soft_cap_h', 'supporter_hard_cap_h');
DROP TABLE hosted_sessions;
