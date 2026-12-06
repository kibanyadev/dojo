-- +goose Up
-- void_attempt() takes the state the operator saw (issue 373). The handler reads the attempt before the call and
-- void_attempt() locks it later, so a submit, a pause or the sweeper could move it in between and the void would
-- land on the newer state, with an audit row naming the older one. The function now compares after its FOR UPDATE
-- and refuses with serialization_failure (40001) when the state differs; an unknown, voided or lost attempt is
-- still false. The state is required: no default, so no caller can skip the check. Same lock order, same grants
-- (dojo_admin only); the two-argument form is dropped so it cannot be called around the check. It also deletes the
-- attempt's unsent E2 and E3 outbox rows (issue 373, item 5), as the definer: dojo_admin gets no DELETE on the table.
DROP FUNCTION void_attempt(uuid, text);

-- +goose StatementBegin
CREATE FUNCTION void_attempt(p_attempt_id uuid, p_reason text, p_expected_state text) RETURNS boolean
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

REVOKE EXECUTE ON FUNCTION void_attempt(uuid, text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION void_attempt(uuid, text, text) TO dojo_admin;

-- +goose Down
DROP FUNCTION void_attempt(uuid, text, text);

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

REVOKE EXECUTE ON FUNCTION void_attempt(uuid, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION void_attempt(uuid, text) TO dojo_admin;
