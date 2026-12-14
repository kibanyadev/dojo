-- +goose Up
-- Exam appeals (design 3.14, R85, R86, M6b). exam_appeals holds one appeal per attempt, written by dojo_api with the
-- attempt and the reason only. Its BEFORE INSERT trigger is a definer function: it takes the learner FOR KEY SHARE and
-- the attempt FOR UPDATE (the 3.13 lock order), copies org_id, refuses unless the attempt is a published Not yet inside
-- its 7 day window, and moves it to appealed, so dojo_api needs no grant on exam_attempts.state. Nobody gets UPDATE or
-- DELETE; the decision is written by resolve_appeal() (00048) and void_attempt() below, both definers.
CREATE TABLE exam_appeals (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id          uuid NOT NULL REFERENCES orgs (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    attempt_id      uuid NOT NULL UNIQUE REFERENCES exam_attempts (id) ON DELETE CASCADE,
    reason          text NOT NULL CHECK (char_length(reason) BETWEEN 1 AND 1000 AND reason = btrim(reason)),
    state           text NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'upheld', 'overturned', 'void')),
    resolved_by     uuid REFERENCES operators (id),
    resolution_note text CHECK (char_length(resolution_note) BETWEEN 1 AND 1000),
    resolved_at     timestamptz,
    CONSTRAINT exam_appeals_resolved CHECK ((state = 'open') = (resolved_at IS NULL)),
    CONSTRAINT exam_appeals_decision CHECK (state NOT IN ('upheld', 'overturned')
                                            OR (resolved_by IS NOT NULL AND resolution_note IS NOT NULL))
);

-- +goose StatementBegin
CREATE FUNCTION exam_appeals_open() RETURNS trigger
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_learner uuid;
    v_a       exam_attempts%ROWTYPE;
BEGIN
    SELECT learner_id INTO v_learner FROM exam_attempts WHERE id = NEW.attempt_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no such attempt' USING ERRCODE = 'foreign_key_violation';
    END IF;
    PERFORM 1 FROM learners WHERE id = v_learner FOR KEY SHARE;
    SELECT * INTO v_a FROM exam_attempts WHERE id = NEW.attempt_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no such attempt' USING ERRCODE = 'foreign_key_violation';
    END IF;
    IF v_a.state <> 'published' OR v_a.result IS DISTINCT FROM 'not_yet' THEN
        RAISE EXCEPTION 'only a published Not yet can be appealed' USING ERRCODE = 'check_violation';
    END IF;
    IF v_a.published_at IS NULL THEN
        RAISE EXCEPTION 'the attempt has no publication time' USING ERRCODE = 'check_violation';
    END IF;
    IF NOT (clock_timestamp() < v_a.published_at + interval '7 days') THEN
        RAISE EXCEPTION 'the appeal window has closed' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.state <> 'open' OR NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'an appeal is opened, not decided' USING ERRCODE = 'check_violation';
    END IF;
    -- The unique key is checked after BEFORE triggers, so ON CONFLICT DO NOTHING would keep the state change below.
    IF EXISTS (SELECT 1 FROM exam_appeals WHERE attempt_id = v_a.id) THEN
        RAISE EXCEPTION 'duplicate key value violates unique constraint "exam_appeals_attempt_id_key"'
            USING ERRCODE = 'unique_violation',
            CONSTRAINT = 'exam_appeals_attempt_id_key';
    END IF;
    NEW.org_id := v_a.org_id;
    UPDATE exam_attempts SET state = 'appealed', updated_at = now() WHERE id = v_a.id;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION exam_appeals_open() FROM PUBLIC;

CREATE TRIGGER exam_appeals_open
    BEFORE INSERT ON exam_appeals
    FOR EACH ROW EXECUTE FUNCTION exam_appeals_open();

GRANT SELECT ON exam_appeals TO dojo_api, dojo_admin;
GRANT INSERT (attempt_id, reason) ON exam_appeals TO dojo_api;

-- void_attempt() also closes an open appeal of the attempt as void and deletes an unsent corrected E2 (R86). Same
-- signature, SECURITY DEFINER, search_path and grants (CREATE OR REPLACE keeps them).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION void_attempt(p_attempt_id uuid, p_reason text, p_expected_state text) RETURNS boolean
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
    IF p_expected_state IS NULL OR p_expected_state = '' THEN
        RAISE EXCEPTION 'a void needs the state the operator saw' USING ERRCODE = 'invalid_parameter_value';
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
    IF v_a.state <> p_expected_state THEN
        RAISE EXCEPTION 'the attempt changed: it is % now', v_a.state USING ERRCODE = 'serialization_failure';
    END IF;

    DELETE FROM role_passes WHERE attempt_id = v_a.id;
    UPDATE exam_attempts
    SET state = 'voided', voided_at = now(), access = 'closed', result = NULL, items_passed = NULL,
        retry_after = NULL, paused_at = NULL, updated_at = now()
    WHERE id = v_a.id;

    -- An open appeal of the attempt is closed as void (R86); lock order: learner, attempt, appeal, machines.
    UPDATE exam_appeals SET state = 'void', resolved_at = now(), updated_at = now()
    WHERE attempt_id = v_a.id AND state = 'open';

    UPDATE machines SET state = 'stopping', end_reason = 'voided', lease_until = NULL, updated_at = now()
    WHERE attempt_id = v_a.id AND state IN ('preparing', 'ready', 'running', 'paused', 'checking');

    -- An unsent E2 or E3 of the attempt, and an unsent corrected E2 (ref <attempt id>:appeal), would retry hourly
    -- forever: the sender refuses a voided attempt. Sent rows stay.
    DELETE FROM email_outbox
    WHERE learner_id IS NOT DISTINCT FROM v_a.learner_id AND sent_at IS NULL
      AND ((kind IN ('E2', 'E3') AND ref = v_a.id::text) OR (kind = 'E2' AND ref = v_a.id::text || ':appeal'));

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

-- +goose Down
-- Restores the 00043 body of void_attempt() exactly.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION void_attempt(p_attempt_id uuid, p_reason text, p_expected_state text) RETURNS boolean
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
    IF p_expected_state IS NULL OR p_expected_state = '' THEN
        RAISE EXCEPTION 'a void needs the state the operator saw' USING ERRCODE = 'invalid_parameter_value';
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
    IF v_a.state <> p_expected_state THEN
        RAISE EXCEPTION 'the attempt changed: it is % now', v_a.state USING ERRCODE = 'serialization_failure';
    END IF;

    DELETE FROM role_passes WHERE attempt_id = v_a.id;
    UPDATE exam_attempts
    SET state = 'voided', voided_at = now(), access = 'closed', result = NULL, items_passed = NULL,
        retry_after = NULL, paused_at = NULL, updated_at = now()
    WHERE id = v_a.id;

    UPDATE machines SET state = 'stopping', end_reason = 'voided', lease_until = NULL, updated_at = now()
    WHERE attempt_id = v_a.id AND state IN ('preparing', 'ready', 'running', 'paused', 'checking');

    -- An unsent E2 or E3 of the attempt would retry hourly forever: the sender refuses a voided attempt. Sent rows stay.
    DELETE FROM email_outbox
    WHERE kind IN ('E2', 'E3') AND ref = v_a.id::text AND learner_id IS NOT DISTINCT FROM v_a.learner_id
      AND sent_at IS NULL;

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

-- An appealed attempt would be stranded without its appeal; it goes back to published (the migration role owns the
-- table, so the guard lets it through).
UPDATE exam_attempts SET state = 'published', updated_at = now() WHERE state = 'appealed';

DROP TRIGGER exam_appeals_open ON exam_appeals;
DROP FUNCTION exam_appeals_open();
DROP TABLE exam_appeals;
