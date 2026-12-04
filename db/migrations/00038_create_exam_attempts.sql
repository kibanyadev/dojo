-- +goose Up
-- Exam attempts (design 3.13, R49 to R57, R67, R68, M6a). One row per attempt at a role's work-day exam. The API
-- writes the clock and the moves it may make; the publication columns and the moves into published and voided
-- belong to the definer functions and the guard trigger of migration 00039, so until then nothing but the grants
-- below keeps them out of dojo_api's hands. def_snapshot and the rubric copy are taken at Start and never change
-- (R67); the rubrics stay in a table no service role can read.
CREATE TABLE exam_attempts (
    id                uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id            uuid NOT NULL REFERENCES orgs (id),
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    learner_id        uuid NOT NULL REFERENCES learners (id) ON DELETE CASCADE,
    role_id           uuid NOT NULL REFERENCES roles (id),
    variant_id        text REFERENCES exam_variants (id),
    def_snapshot      jsonb CHECK (jsonb_typeof(def_snapshot) = 'object'),
    def_version       text CHECK (def_version ~ '^[0-9a-f]{12}$'),
    state             text NOT NULL DEFAULT 'preflight'
                      CHECK (state IN ('preflight', 'preparing', 'running', 'paused', 'submitted', 'grade_pending',
                                       'published', 'appealed', 'voided', 'lost')),
    test_out          boolean NOT NULL DEFAULT false,
    preflight         jsonb CHECK (jsonb_typeof(preflight) = 'object'),
    access            text NOT NULL DEFAULT 'open' CHECK (access IN ('open', 'closed')),
    time_factor       numeric(2, 1) NOT NULL DEFAULT 1.0 CHECK (time_factor IN (1.0, 1.5)),
    started_at        timestamptz,
    deadline          timestamptz,
    paused_at         timestamptz,
    pause_used        boolean NOT NULL DEFAULT false,
    paused_s          integer NOT NULL DEFAULT 0 CHECK (paused_s >= 0),
    submitted_at      timestamptz,
    submit_reason     text CHECK (submit_reason IN ('learner', 'deadline')),
    defend_skipped    boolean NOT NULL DEFAULT false,
    defend_closed_at  timestamptz,
    score_tries       smallint NOT NULL DEFAULT 0 CHECK (score_tries BETWEEN 0 AND 5),
    score_next_at     timestamptz,
    provisional_result jsonb CHECK (jsonb_typeof(provisional_result) = 'object'),
    grade_status      text NOT NULL DEFAULT 'pending' CHECK (grade_status IN ('pending', 'published')),
    result            text CHECK (result IN ('passed', 'not_yet')),
    items_passed      smallint CHECK (items_passed BETWEEN 0 AND 8),
    published_at      timestamptz,
    retry_after       timestamptz,
    voided_at         timestamptz,
    lost_at           timestamptz,
    CONSTRAINT exam_attempts_passed_key UNIQUE (id, learner_id, role_id, result),
    -- The clock is set or unset as a pair, and by state: not yet started in preflight and preparing, started from
    -- running on, either when voided (as it was when voided).
    CONSTRAINT exam_attempts_clock_pair CHECK ((started_at IS NULL) = (deadline IS NULL)),
    CONSTRAINT exam_attempts_clock_state CHECK (
        CASE WHEN state IN ('preflight', 'preparing') THEN started_at IS NULL
             WHEN state = 'voided' THEN true
             ELSE started_at IS NOT NULL END),
    CONSTRAINT exam_attempts_paused_at CHECK ((paused_at IS NOT NULL) = (state = 'paused')),
    CONSTRAINT exam_attempts_submitted_at CHECK (
        CASE WHEN state IN ('submitted', 'grade_pending', 'published', 'appealed') THEN submitted_at IS NOT NULL
             WHEN state = 'voided' THEN true
             ELSE submitted_at IS NULL END),
    CONSTRAINT exam_attempts_voided_at CHECK ((voided_at IS NOT NULL) = (state = 'voided')),
    -- R68: a lost attempt has no result, retry date or provisional score, and its access is closed.
    CONSTRAINT exam_attempts_lost_at CHECK ((lost_at IS NOT NULL) = (state = 'lost')),
    CONSTRAINT exam_attempts_lost_empty CHECK (state <> 'lost' OR (result IS NULL AND retry_after IS NULL
                                               AND provisional_result IS NULL AND access = 'closed')),
    -- R67: the variant and its snapshot are set together, and from preparing on (a preflight attempt sent back
    -- by R50 keeps them; a voided one may never have had them).
    CONSTRAINT exam_attempts_snapshot_pair CHECK ((variant_id IS NULL) = (def_snapshot IS NULL)),
    CONSTRAINT exam_attempts_snapshot_state CHECK (
        state IN ('preflight', 'voided') OR variant_id IS NOT NULL)
);

-- One open attempt per learner (R50): an appeal, a voided or a lost row never blocks a retry.
CREATE UNIQUE INDEX exam_attempts_one_open_idx ON exam_attempts (learner_id)
    WHERE state IN ('preflight', 'preparing', 'running', 'paused', 'submitted', 'grade_pending');
CREATE INDEX exam_attempts_learner_role_idx ON exam_attempts (learner_id, role_id, created_at DESC);
CREATE INDEX exam_attempts_variant_idx ON exam_attempts (variant_id) WHERE variant_id IS NOT NULL;

-- The variant's rubrics, copied at Start (R67). No common columns, no grant to any role: only the copy trigger
-- writes it and only exam_rubrics() (migration 00039) reads it.
CREATE TABLE exam_attempt_rubrics (
    attempt_id uuid PRIMARY KEY REFERENCES exam_attempts (id) ON DELETE CASCADE,
    rubrics    jsonb NOT NULL CHECK (jsonb_typeof(rubrics) = 'object')
);

-- +goose StatementBegin
CREATE FUNCTION exam_attempts_copy_rubrics() RETURNS trigger
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    INSERT INTO exam_attempt_rubrics (attempt_id, rubrics)
    SELECT NEW.id, rubrics FROM exam_variants WHERE id = NEW.variant_id;
    RETURN NULL;
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION exam_attempts_copy_rubrics() FROM PUBLIC;

CREATE TRIGGER exam_attempts_copy_rubrics
    AFTER UPDATE OF variant_id ON exam_attempts
    FOR EACH ROW
    WHEN (OLD.variant_id IS NULL AND NEW.variant_id IS NOT NULL)
    EXECUTE FUNCTION exam_attempts_copy_rubrics();

-- The learner's replies (R57). The guard refuses a write unless the attempt is running and before its deadline,
-- by the database clock, whatever the API or a slow request does.
CREATE TABLE exam_artifacts (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id     uuid NOT NULL REFERENCES orgs (id),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    attempt_id uuid NOT NULL REFERENCES exam_attempts (id) ON DELETE CASCADE,
    item_code  text NOT NULL CHECK (item_code ~ '^[a-z][a-z0-9-]{0,23}$'),
    body       text NOT NULL DEFAULT '' CHECK (char_length(body) <= 20000),
    saved_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT exam_artifacts_attempt_item_key UNIQUE (attempt_id, item_code)
);

-- +goose StatementBegin
CREATE FUNCTION exam_artifacts_guard() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    -- FOR SHARE: a pause or submit that has not committed yet blocks this write until it does, and the
    -- re-read then sees the new state, so a slow autosave cannot land after the move.
    PERFORM 1 FROM exam_attempts
    WHERE id = NEW.attempt_id AND state = 'running' AND clock_timestamp() < deadline
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'exam answers are closed' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

CREATE TRIGGER exam_artifacts_guard
    BEFORE INSERT OR UPDATE ON exam_artifacts
    FOR EACH ROW EXECUTE FUNCTION exam_artifacts_guard();

-- Defend (R59): three rows written at submit from the snapshot; feedback only, never scored.
CREATE TABLE exam_defense (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id     uuid NOT NULL REFERENCES orgs (id),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    attempt_id uuid NOT NULL REFERENCES exam_attempts (id) ON DELETE CASCADE,
    position   smallint NOT NULL CHECK (position BETWEEN 1 AND 3),
    question   text NOT NULL CHECK (char_length(question) BETWEEN 1 AND 300),
    answer     text NOT NULL DEFAULT '' CHECK (char_length(answer) <= 2000),
    saved_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT exam_defense_attempt_position_key UNIQUE (attempt_id, position)
);

-- Learners: extra time applies to every exam (R54).
ALTER TABLE learners ADD COLUMN extra_time boolean NOT NULL DEFAULT false;

-- Machines (R17, R51): an exam machine belongs to an attempt. SET NULL keeps a canceled attempt's row held until
-- its destroy (R20); the "has an attempt" CHECK never meets it because dojo_api deletes only a preflight attempt
-- (whose machine has ended) and delete_learner deletes the machine rows first (R66).
ALTER TABLE machines
    ADD COLUMN attempt_id uuid REFERENCES exam_attempts (id) ON DELETE SET NULL,
    ADD CONSTRAINT machines_lab_no_attempt CHECK (kind <> 'lab' OR attempt_id IS NULL),
    ADD CONSTRAINT machines_exam_shape CHECK (
        kind <> 'exam'
        OR (item_id IS NULL
            AND (attempt_id IS NULL OR learner_id IS NOT NULL)
            AND (state NOT IN ('preparing', 'ready', 'running') OR attempt_id IS NOT NULL)));

CREATE UNIQUE INDEX machines_one_per_attempt_idx ON machines (attempt_id)
    WHERE state IN ('preparing', 'ready', 'running', 'paused', 'stopping');

-- submitted and voided end destroyed: machines_destroyed_reason only excludes the four failure reasons.
ALTER TABLE machines DROP CONSTRAINT machines_end_reason_check;
ALTER TABLE machines ADD CONSTRAINT machines_end_reason_check
    CHECK (end_reason IN ('stopped', 'canceled', 'expired', 'setup', 'start_failed', 'queue_timeout', 'lost',
                          'suspended', 'rotated', 'absorbed', 'idle', 'quota', 'submitted', 'voided'));

-- Hosted sessions (R55): an exam session may run up to 36000 seconds, above the runner's 9 h 15 min backstop (R53);
-- every other session keeps 14400. close_hosted_session() clamps to the same cap so a long session still ends.
ALTER TABLE hosted_sessions DROP CONSTRAINT hosted_sessions_seconds_check;
ALTER TABLE hosted_sessions ADD CONSTRAINT hosted_sessions_seconds_check
    CHECK (seconds BETWEEN 0 AND CASE WHEN counted_as = 'exam' THEN 36000 ELSE 14400 END);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION close_hosted_session() RETURNS trigger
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
        seconds = least(CASE WHEN counted_as = 'exam' THEN 36000 ELSE 14400 END,
                        greatest(0, extract(epoch FROM greatest(v_now, started_at) - started_at)))::int,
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

-- Flags (design 3.13). Values are JSON; a missing or malformed value reads as 0 or closed.
INSERT INTO system_flags (key, value) VALUES
    ('max_exam_machines', '2'::jsonb),
    ('exam_warm_pool_size', '0'::jsonb),
    ('min_cli_version', '"0.0.0"'::jsonb);

-- Grants (design 3.7, 3.13). dojo_api inserts an attempt with four columns, so a new one is always a fresh
-- preflight, and updates every column but the keys, the publication columns and voided_at (migration 00039 moves
-- those into definer functions). It deletes only a preflight attempt: the guard trigger of 00039 enforces that.
-- exam_attempt_rubrics has no grant for anyone.
GRANT SELECT ON exam_attempts, exam_artifacts, exam_defense TO dojo_api, dojo_admin;
GRANT INSERT (org_id, learner_id, role_id, test_out) ON exam_attempts TO dojo_api;
GRANT UPDATE (updated_at, variant_id, def_snapshot, def_version, state, test_out, preflight, access, time_factor,
              started_at, deadline, paused_at, pause_used, paused_s, submitted_at, submit_reason, defend_skipped,
              defend_closed_at, score_tries, score_next_at, provisional_result, lost_at)
    ON exam_attempts TO dojo_api;
GRANT DELETE ON exam_attempts TO dojo_api;
GRANT INSERT (org_id, attempt_id, item_code, body) ON exam_artifacts TO dojo_api;
GRANT UPDATE (updated_at, body, saved_at) ON exam_artifacts TO dojo_api;
GRANT INSERT (org_id, attempt_id, position, question) ON exam_defense TO dojo_api;
GRANT UPDATE (updated_at, answer, saved_at) ON exam_defense TO dojo_api;
GRANT UPDATE (extra_time) ON learners TO dojo_api;
GRANT INSERT (attempt_id), UPDATE (attempt_id) ON machines TO dojo_api;

-- +goose Down
DELETE FROM system_flags WHERE key IN ('max_exam_machines', 'exam_warm_pool_size', 'min_cli_version');

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION close_hosted_session() RETURNS trigger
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

UPDATE hosted_sessions SET seconds = 14400 WHERE seconds > 14400;
ALTER TABLE hosted_sessions DROP CONSTRAINT hosted_sessions_seconds_check;
ALTER TABLE hosted_sessions ADD CONSTRAINT hosted_sessions_seconds_check CHECK (seconds BETWEEN 0 AND 14400);

UPDATE machines SET end_reason = 'stopped' WHERE end_reason IN ('submitted', 'voided');
ALTER TABLE machines DROP CONSTRAINT machines_end_reason_check;
ALTER TABLE machines ADD CONSTRAINT machines_end_reason_check
    CHECK (end_reason IN ('stopped', 'canceled', 'expired', 'setup', 'start_failed', 'queue_timeout', 'lost',
                          'suspended', 'rotated', 'absorbed', 'idle', 'quota'));
DROP INDEX machines_one_per_attempt_idx;
ALTER TABLE machines
    DROP CONSTRAINT machines_exam_shape,
    DROP CONSTRAINT machines_lab_no_attempt,
    DROP COLUMN attempt_id;
ALTER TABLE learners DROP COLUMN extra_time;
DROP TABLE exam_defense;
DROP TABLE exam_artifacts;
DROP FUNCTION exam_artifacts_guard();
DROP TABLE exam_attempt_rubrics;
DROP TABLE exam_attempts;
DROP FUNCTION exam_attempts_copy_rubrics();
