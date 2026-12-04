-- +goose Up
-- Exam results, role passes, the attempt guard and the definer functions (design 3.13, R47, R62, R65, R67, R68,
-- M6a). Migration 00038 left the publication columns and the moves into published and voided to this one: from
-- here the guard trigger refuses them to everyone but the migration role, which is what a SECURITY DEFINER
-- function runs as, so publish_attempt() and void_attempt() are the only way in (ADR 0002).

-- The item rows of a scored attempt: written by the scoring worker (scoring columns only) and, from M6b, overridden
-- by an operator in A1. The learner sees learner_summary, never the other columns.
CREATE TABLE exam_item_results (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id          uuid NOT NULL REFERENCES orgs (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    attempt_id      uuid NOT NULL REFERENCES exam_attempts (id) ON DELETE CASCADE,
    item_code       text NOT NULL CHECK (item_code ~ '^[a-z][a-z0-9-]{0,23}$'),
    passed          boolean NOT NULL,
    rubric_result   jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(rubric_result) = 'object'),
    learner_summary text NOT NULL CHECK (char_length(learner_summary) BETWEEN 1 AND 500),
    internal_output text NOT NULL DEFAULT '' CHECK (char_length(internal_output) <= 65536),
    override_passed boolean,
    overridden_by   uuid REFERENCES operators (id),
    override_note   text CHECK (char_length(override_note) BETWEEN 1 AND 1000),
    CONSTRAINT exam_item_results_attempt_item_key UNIQUE (attempt_id, item_code),
    -- An override is a person's decision: the boolean and who made it are set together, and a note needs one.
    CONSTRAINT exam_item_results_override_pair CHECK ((override_passed IS NULL) = (overridden_by IS NULL)),
    CONSTRAINT exam_item_results_override_note CHECK (override_note IS NULL OR override_passed IS NOT NULL)
);

-- A pass: one per learner and role, and only for a published passed attempt of the same learner and role. The
-- composite foreign key (no cascade from the attempt) also stops the attempt's result from changing while the pass
-- exists, so void_attempt() deletes the pass first. Foundations passes have no attempt and live in ticket_progress.
CREATE TABLE role_passes (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id      uuid NOT NULL REFERENCES orgs (id),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    learner_id  uuid NOT NULL REFERENCES learners (id) ON DELETE CASCADE,
    role_id     uuid NOT NULL REFERENCES roles (id),
    attempt_id  uuid NOT NULL,
    exam_result text NOT NULL CHECK (exam_result = 'passed'),
    CONSTRAINT role_passes_learner_role_key UNIQUE (learner_id, role_id),
    CONSTRAINT role_passes_attempt_fkey FOREIGN KEY (attempt_id, learner_id, role_id, exam_result)
        REFERENCES exam_attempts (id, learner_id, role_id, result)
);

CREATE INDEX role_passes_attempt_idx ON role_passes (attempt_id);

-- The inbox gets the exam kind (R62, R65, R68).
ALTER TABLE inbox_items DROP CONSTRAINT inbox_items_kind_check;
ALTER TABLE inbox_items ADD CONSTRAINT inbox_items_kind_check
    CHECK (kind IN ('mark', 'belt', 'review_ready', 'story', 'quiz', 'check', 'exam'));

-- Flag (R47): a pass waits for an operator until the flag is turned off. It seeds true in every environment, and a
-- missing or malformed value reads as true.
INSERT INTO system_flags (key, value) VALUES ('pass_review_required', 'true'::jsonb);

-- The attempt guard (design 3.7, 3.13, R67, R68). SECURITY INVOKER on purpose: current_user is the caller, and it is
-- the table's owner (the migration role) exactly when the write comes from a definer function, the catalog load, the
-- cascade of a deleted learner or a test fixture. Whoever else writes (dojo_api) gets the allowed moves only.
--
-- Race notes. A BEFORE UPDATE or DELETE trigger runs on the newest committed version of the row after any wait for
-- another writer, so OLD.state below is never stale (a DELETE of a preflight attempt that a Start has just moved to
-- preparing waits for the Start, then sees preparing and is refused). The R68 machine read takes no lock: a machine's
-- end_reason is set once, at stopping, and never changes, so a plain read cannot be invalidated. Lock order, one
-- rule for every exam transaction: learner, then attempt, then machine. A machine lock taken here would come after
-- the attempt row, which that rule allows, but the read needs none; the machine worker's R50 path (design 3.13)
-- must follow the same order and lock the attempt before the machine.
-- +goose StatementBegin
CREATE FUNCTION exam_attempts_guard() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_owner   name;
    v_priv    boolean;
    v_machine record;
BEGIN
    SELECT pg_get_userbyid(relowner) INTO v_owner FROM pg_class WHERE oid = TG_RELID;
    v_priv := current_user = v_owner;

    IF TG_OP = 'DELETE' THEN
        IF NOT v_priv AND OLD.state <> 'preflight' THEN
            RAISE EXCEPTION 'only a preflight attempt can be deleted' USING ERRCODE = 'check_violation';
        END IF;
        RETURN OLD;
    END IF;

    IF TG_OP = 'INSERT' THEN
        IF NOT v_priv AND (NEW.state <> 'preflight' OR NEW.result IS NOT NULL OR NEW.items_passed IS NOT NULL
                           OR NEW.published_at IS NOT NULL OR NEW.retry_after IS NOT NULL OR NEW.voided_at IS NOT NULL
                           OR NEW.grade_status <> 'pending') THEN
            RAISE EXCEPTION 'a new attempt starts in preflight and unpublished' USING ERRCODE = 'check_violation';
        END IF;
        RETURN NEW;
    END IF;

    -- Terminal states, for every role: lost and voided are final, and a published attempt only goes to appealed
    -- (an insert trigger on exam_appeals, M6b) or voided.
    IF OLD.state IN ('voided', 'lost') AND NEW.state <> OLD.state THEN
        RAISE EXCEPTION 'an attempt in % cannot move', OLD.state USING ERRCODE = 'check_violation';
    END IF;
    IF OLD.state = 'published' AND NEW.state NOT IN ('published', 'appealed', 'voided') THEN
        RAISE EXCEPTION 'a published attempt cannot move to %', NEW.state USING ERRCODE = 'check_violation';
    END IF;
    -- The result is set once, at publication; later it changes only by an overturn (an appealed attempt, M6b) or by
    -- voiding.
    IF OLD.result IS NOT NULL AND NEW.result IS DISTINCT FROM OLD.result
       AND NEW.state <> 'voided' AND OLD.state <> 'appealed' THEN
        RAISE EXCEPTION 'the result of a published attempt does not change' USING ERRCODE = 'check_violation';
    END IF;

    -- R67, for every role: the variant and its snapshot are written once and never change.
    IF OLD.variant_id IS NOT NULL AND (NEW.variant_id IS DISTINCT FROM OLD.variant_id
                                       OR NEW.def_snapshot IS DISTINCT FROM OLD.def_snapshot) THEN
        RAISE EXCEPTION 'the variant and snapshot of an attempt do not change' USING ERRCODE = 'check_violation';
    END IF;
    -- The variant must be one of the attempt's role (3.13: a variant belongs to the role it was authored for).
    IF OLD.variant_id IS NULL AND NEW.variant_id IS NOT NULL
       AND NOT EXISTS (SELECT 1 FROM exam_variants WHERE id = NEW.variant_id AND role_id = NEW.role_id) THEN
        RAISE EXCEPTION 'the variant does not belong to the role of the attempt' USING ERRCODE = 'check_violation';
    END IF;

    IF v_priv THEN
        RETURN NEW;
    END IF;

    -- From here the caller is a service role.
    IF NEW.result IS DISTINCT FROM OLD.result OR NEW.grade_status IS DISTINCT FROM OLD.grade_status
       OR NEW.items_passed IS DISTINCT FROM OLD.items_passed OR NEW.published_at IS DISTINCT FROM OLD.published_at
       OR NEW.retry_after IS DISTINCT FROM OLD.retry_after OR NEW.voided_at IS DISTINCT FROM OLD.voided_at THEN
        RAISE EXCEPTION 'only the publication functions write the result of an attempt' USING ERRCODE = 'check_violation';
    END IF;

    -- The snapshot is taken on the first move to preparing, and at no other time.
    IF OLD.variant_id IS NULL AND NEW.variant_id IS NOT NULL
       AND NOT (OLD.state = 'preflight' AND NEW.state = 'preparing') THEN
        RAISE EXCEPTION 'the variant is set when the attempt moves to preparing' USING ERRCODE = 'check_violation';
    END IF;

    IF NEW.state IS DISTINCT FROM OLD.state THEN
        IF NOT ((OLD.state, NEW.state) IN (('preflight', 'preparing'), ('preparing', 'preflight'),
                                           ('preparing', 'running'), ('running', 'paused'), ('running', 'submitted'),
                                           ('paused', 'running'), ('paused', 'submitted'), ('submitted', 'grade_pending'),
                                           ('running', 'lost'), ('paused', 'lost'))) THEN
            RAISE EXCEPTION 'an attempt cannot move from % to %', OLD.state, NEW.state USING ERRCODE = 'check_violation';
        END IF;

        -- R68: the machine itself must be gone for a reason that is not the learner's, and a running attempt must
        -- still be before its deadline (after it, the attempt is submitted as usual).
        IF NEW.state = 'lost' THEN
            IF OLD.state = 'running' AND NOT (clock_timestamp() < OLD.deadline) THEN
                RAISE EXCEPTION 'a running attempt past its deadline is submitted, not lost' USING ERRCODE = 'check_violation';
            END IF;
            SELECT state, end_reason INTO v_machine FROM machines
            WHERE attempt_id = OLD.id ORDER BY created_at DESC, id DESC LIMIT 1;
            IF NOT FOUND OR v_machine.state NOT IN ('stopping', 'failed', 'destroyed')
               OR v_machine.end_reason IS NULL OR v_machine.end_reason NOT IN ('lost', 'expired') THEN
                RAISE EXCEPTION 'the machine of the attempt is not lost' USING ERRCODE = 'check_violation';
            END IF;
        END IF;
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION exam_attempts_guard() FROM PUBLIC;

CREATE TRIGGER exam_attempts_guard
    BEFORE INSERT OR UPDATE OR DELETE ON exam_attempts
    FOR EACH ROW EXECUTE FUNCTION exam_attempts_guard();

-- The answer guard of 00038 now also checks the item: a reply is for a rubric item of the attempt's snapshot (R57,
-- R67). The state check keeps its FOR SHARE; the snapshot cannot change once set, so the item check needs no lock of
-- its own.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION exam_artifacts_guard() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
    PERFORM 1 FROM exam_attempts
    WHERE id = NEW.attempt_id AND state = 'running' AND clock_timestamp() < deadline
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'exam answers are closed' USING ERRCODE = 'check_violation';
    END IF;
    PERFORM 1 FROM exam_attempts a
    WHERE a.id = NEW.attempt_id AND jsonb_typeof(a.def_snapshot -> 'items') = 'array'
      AND EXISTS (SELECT 1 FROM jsonb_array_elements(a.def_snapshot -> 'items') i
                  WHERE i ->> 'kind' = 'rubric' AND i ->> 'code' = NEW.item_code);
    IF NOT FOUND THEN
        RAISE EXCEPTION 'not a rubric item of the attempt' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

-- Item rows are written while the attempt is submitted (scoring) and for an item of its snapshot. FOR SHARE for the
-- reason the answer guard has it: a publication or void that has not committed blocks the write until it does, and
-- the re-read then sees the new state.
-- +goose StatementBegin
CREATE FUNCTION exam_item_results_guard() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_owner name;
BEGIN
    SELECT pg_get_userbyid(relowner) INTO v_owner FROM pg_class WHERE oid = TG_RELID;
    IF current_user = v_owner THEN
        RETURN NEW;
    END IF;
    PERFORM 1 FROM exam_attempts WHERE id = NEW.attempt_id AND state = 'submitted' FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'the attempt is not waiting for its results' USING ERRCODE = 'check_violation';
    END IF;
    PERFORM 1 FROM exam_attempts a
    WHERE a.id = NEW.attempt_id AND jsonb_typeof(a.def_snapshot -> 'items') = 'array'
      AND EXISTS (SELECT 1 FROM jsonb_array_elements(a.def_snapshot -> 'items') i WHERE i ->> 'code' = NEW.item_code);
    IF NOT FOUND THEN
        RAISE EXCEPTION 'not an item of the attempt' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION exam_item_results_guard() FROM PUBLIC;

CREATE TRIGGER exam_item_results_guard
    BEFORE INSERT OR UPDATE ON exam_item_results
    FOR EACH ROW EXECUTE FUNCTION exam_item_results_guard();

-- publish_attempt(attempt): the one place a result is decided (R62). Returns 'published', or 'review' for a pass
-- while pass_review_required is on (nothing is written then and the API moves the attempt to grade_pending).
-- It refuses unless the attempt is submitted, defend is closed and every item of the snapshot has a row; each item
-- counts as coalesce(override_passed, passed) against the snapshot's pass_items. Lock order: the learner (FOR KEY
-- SHARE, as mark_email_sent() does, so a concurrent delete_learner cannot deadlock with the outbox insert), then the
-- attempt.
-- +goose StatementBegin
CREATE FUNCTION publish_attempt(p_attempt_id uuid) RETURNS text
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_learner  uuid;
    v_a        exam_attempts%ROWTYPE;
    v_items    int;
    v_rows     int;
    v_passed   int;
    v_need     int;
    v_pass     boolean;
    v_now      timestamptz := now();
    v_email    text;
    v_slug     text;
    v_title    text;
    v_push     boolean;
    v_a_retry  timestamptz;
    v_tz       text;
BEGIN
    SELECT learner_id INTO v_learner FROM exam_attempts WHERE id = p_attempt_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no such attempt' USING ERRCODE = 'no_data_found';
    END IF;
    PERFORM 1 FROM learners WHERE id = v_learner FOR KEY SHARE;
    SELECT * INTO v_a FROM exam_attempts WHERE id = p_attempt_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no such attempt' USING ERRCODE = 'no_data_found';
    END IF;
    IF v_a.state <> 'submitted' THEN
        RAISE EXCEPTION 'the attempt is not submitted' USING ERRCODE = 'check_violation';
    END IF;
    IF v_a.defend_closed_at IS NULL THEN
        RAISE EXCEPTION 'defend is not closed' USING ERRCODE = 'check_violation';
    END IF;
    IF jsonb_typeof(v_a.def_snapshot -> 'items') IS DISTINCT FROM 'array'
       OR jsonb_typeof(v_a.def_snapshot -> 'pass_items') IS DISTINCT FROM 'number'
       OR (v_a.def_snapshot ->> 'pass_items') !~ '^[0-9]{1,4}$' THEN
        RAISE EXCEPTION 'the attempt has no usable snapshot' USING ERRCODE = 'check_violation';
    END IF;

    v_need := (v_a.def_snapshot ->> 'pass_items')::int;
    IF v_need < 1 OR v_need > jsonb_array_length(v_a.def_snapshot -> 'items') THEN
        RAISE EXCEPTION 'the snapshot pass_items is out of range' USING ERRCODE = 'check_violation';
    END IF;
    SELECT count(*), count(r.id), count(*) FILTER (WHERE coalesce(r.override_passed, r.passed))
    INTO v_items, v_rows, v_passed
    FROM jsonb_array_elements(v_a.def_snapshot -> 'items') i
    LEFT JOIN exam_item_results r ON r.attempt_id = v_a.id AND r.item_code = i ->> 'code';
    IF v_items = 0 OR v_rows <> v_items THEN
        RAISE EXCEPTION 'the attempt does not have a result for every item' USING ERRCODE = 'check_violation';
    END IF;
    v_pass := v_passed >= v_need;

    -- A missing flag or a value other than the boolean false reads as true.
    IF v_pass AND NOT coalesce((SELECT value = 'false'::jsonb FROM system_flags WHERE key = 'pass_review_required'), false) THEN
        RETURN 'review';
    END IF;

    UPDATE exam_attempts
    SET state = 'published', grade_status = 'published', result = CASE WHEN v_pass THEN 'passed' ELSE 'not_yet' END,
        items_passed = v_passed, published_at = v_now,
        retry_after = CASE WHEN v_pass THEN NULL ELSE v_now + interval '7 days' END, updated_at = v_now
    WHERE id = v_a.id;

    SELECT email, coalesce(time_zone, 'UTC') INTO v_email, v_tz FROM learners WHERE id = v_a.learner_id;
    v_a_retry := v_now + interval '7 days';
    -- A zone Postgres does not know (the API validates it, but a bad row must not make the sweeper retry forever)
    -- reads as UTC.
    IF NOT EXISTS (SELECT 1 FROM pg_timezone_names WHERE name = v_tz) THEN
        v_tz := 'UTC';
    END IF;
    SELECT slug, title INTO v_slug, v_title FROM roles WHERE id = v_a.role_id;

    IF v_pass THEN
        INSERT INTO role_passes (org_id, learner_id, role_id, attempt_id, exam_result)
        VALUES (v_a.org_id, v_a.learner_id, v_a.role_id, v_a.id, 'passed');
    END IF;

    -- E2 on a pass (unless the learner turned its email off), E3 on a Not yet; none for a learner with no address.
    IF v_email IS NOT NULL AND (NOT v_pass OR coalesce((SELECT email FROM notification_prefs
                                                         WHERE learner_id = v_a.learner_id AND kind = 'role_passed'), true)) THEN
        INSERT INTO email_outbox (learner_id, to_address, kind, ref)
        VALUES (v_a.learner_id, v_email, CASE WHEN v_pass THEN 'E2' ELSE 'E3' END, v_a.id::text)
        ON CONFLICT (kind, ref) DO NOTHING;
    END IF;

    v_push := coalesce((SELECT push FROM notification_prefs
                        WHERE learner_id = v_a.learner_id AND kind = CASE WHEN v_pass THEN 'role_passed' ELSE 'exam' END), true);
    INSERT INTO inbox_items (org_id, learner_id, kind, ref, title, body, url, push_state, push_next_at)
    VALUES (v_a.org_id, v_a.learner_id, 'exam', v_a.id::text,
            CASE WHEN v_pass THEN left('You passed ' || v_title, 200) ELSE left(v_title || ': not yet', 200) END,
            CASE WHEN v_pass THEN v_passed || ' of ' || v_items || ' items held, ' || v_need || ' were needed.'
                 ELSE v_passed || ' of ' || v_items || ' items held, ' || v_need || ' were needed. You can take it again from '
                      || to_char(v_a_retry AT TIME ZONE v_tz, 'FMDD FMMonth YYYY, HH24:MI') || '.' END,
            CASE WHEN v_pass THEN '/record' ELSE '/exam/' || v_slug END,
            CASE WHEN v_push THEN 'pending' ELSE 'none' END, CASE WHEN v_push THEN v_now END)
    ON CONFLICT (learner_id, kind, ref) DO NOTHING;
    RETURN 'published';
END
$$;
-- +goose StatementEnd

-- void_attempt(attempt, reason): an operator's correction (R65). False for an unknown, already voided or lost
-- attempt; any other state is voided, from preflight to appealed. Drops the result and retry date, deletes the
-- role pass (first: its foreign key pins the result), moves the live machine to stopping with the reason voided
-- and adds the learner's inbox item. The reason is validated here and goes to admin_audit, not the row. Lock order
-- as publish_attempt(), then the machine; the submit transaction of the API takes the same order.
-- +goose StatementBegin
CREATE FUNCTION void_attempt(p_attempt_id uuid, p_reason text) RETURNS boolean
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_learner uuid;
    v_a       exam_attempts%ROWTYPE;
    v_slug    text;
    v_push    boolean;
BEGIN
    IF p_reason IS NULL OR char_length(btrim(p_reason)) NOT BETWEEN 1 AND 500 THEN
        RAISE EXCEPTION 'a void needs a reason of 1 to 500 characters' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    SELECT learner_id INTO v_learner FROM exam_attempts WHERE id = p_attempt_id;
    IF NOT FOUND THEN
        RETURN false;
    END IF;
    PERFORM 1 FROM learners WHERE id = v_learner FOR KEY SHARE;
    SELECT * INTO v_a FROM exam_attempts WHERE id = p_attempt_id FOR UPDATE;
    IF NOT FOUND OR v_a.state IN ('voided', 'lost') THEN
        RETURN false;
    END IF;

    DELETE FROM role_passes WHERE attempt_id = v_a.id;
    UPDATE exam_attempts
    SET state = 'voided', voided_at = now(), access = 'closed', result = NULL, items_passed = NULL,
        retry_after = NULL, paused_at = NULL, updated_at = now()
    WHERE id = v_a.id;

    UPDATE machines SET state = 'stopping', end_reason = 'voided', lease_until = NULL, updated_at = now()
    WHERE attempt_id = v_a.id AND state IN ('preparing', 'ready', 'running', 'paused', 'checking');

    SELECT slug INTO v_slug FROM roles WHERE id = v_a.role_id;
    v_push := coalesce((SELECT push FROM notification_prefs WHERE learner_id = v_a.learner_id AND kind = 'exam'), true);
    INSERT INTO inbox_items (org_id, learner_id, kind, ref, title, body, url, push_state, push_next_at)
    VALUES (v_a.org_id, v_a.learner_id, 'exam', v_a.id::text || ':void', 'Your exam attempt was voided',
            'An operator voided this attempt. You can start again now.', '/exam/' || v_slug,
            CASE WHEN v_push THEN 'pending' ELSE 'none' END, CASE WHEN v_push THEN now() END)
    ON CONFLICT (learner_id, kind, ref) DO NOTHING;
    RETURN true;
END
$$;
-- +goose StatementEnd

-- exam_rubrics(attempt): the rubric copy of an attempt, for the scoring worker. The table has no grant for anyone.
-- +goose StatementBegin
CREATE FUNCTION exam_rubrics(p_attempt_id uuid) RETURNS jsonb
    LANGUAGE sql
    STABLE
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT rubrics FROM exam_attempt_rubrics WHERE attempt_id = p_attempt_id
$$;
-- +goose StatementEnd

-- Without the revoke every role, dojo_api included, could void (ADR 0002). Each caller gets its own grant.
REVOKE EXECUTE ON FUNCTION publish_attempt(uuid) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION void_attempt(uuid, text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION exam_rubrics(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION publish_attempt(uuid), exam_rubrics(uuid) TO dojo_api;
GRANT EXECUTE ON FUNCTION void_attempt(uuid, text) TO dojo_admin;

-- Grants (design 3.7, 3.13). The scoring worker inserts and updates the scoring columns, never the override ones
-- (A1, M6b); both roles read. Nobody but the definer functions writes role_passes.
GRANT SELECT ON exam_item_results, role_passes TO dojo_api, dojo_admin;
GRANT INSERT (org_id, attempt_id, item_code, passed, rubric_result, learner_summary, internal_output)
    ON exam_item_results TO dojo_api;
GRANT UPDATE (updated_at, passed, rubric_result, learner_summary, internal_output) ON exam_item_results TO dojo_api;

-- +goose Down
DROP FUNCTION exam_rubrics(uuid);
DROP FUNCTION void_attempt(uuid, text);
DROP FUNCTION publish_attempt(uuid);
DROP TABLE role_passes;
DROP TABLE exam_item_results;
DROP FUNCTION exam_item_results_guard();
DROP TRIGGER exam_attempts_guard ON exam_attempts;
DROP FUNCTION exam_attempts_guard();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION exam_artifacts_guard() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path = pg_catalog, public, pg_temp
AS $$
BEGIN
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

DELETE FROM system_flags WHERE key = 'pass_review_required';
DELETE FROM inbox_items WHERE kind = 'exam';
ALTER TABLE inbox_items DROP CONSTRAINT inbox_items_kind_check;
ALTER TABLE inbox_items ADD CONSTRAINT inbox_items_kind_check
    CHECK (kind IN ('mark', 'belt', 'review_ready', 'story', 'quiz', 'check'));
