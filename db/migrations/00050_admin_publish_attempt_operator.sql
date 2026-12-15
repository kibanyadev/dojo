-- +goose Up
-- admin_publish_attempt takes the operator and refuses a revoked or unknown one (design 3.14, R84, issue #476), as
-- override_item and resolve_appeal do. The signature changes, so the old function is dropped and recreated; the body
-- is 00048's with the operator check added after the attempt lock.
DROP FUNCTION admin_publish_attempt(uuid, jsonb);

-- +goose StatementBegin
CREATE FUNCTION admin_publish_attempt(p_attempt_id uuid, p_operator_id uuid, p_expected jsonb) RETURNS text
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
    IF NOT exam_review_form_valid(p_expected) THEN
        RAISE EXCEPTION 'a publication needs the form the operator saw' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF p_operator_id IS NULL THEN
        RAISE EXCEPTION 'unknown or revoked operator' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    SELECT learner_id INTO v_learner FROM exam_attempts WHERE id = p_attempt_id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    PERFORM 1 FROM learners WHERE id = v_learner FOR KEY SHARE;
    SELECT * INTO v_a FROM exam_attempts WHERE id = p_attempt_id FOR UPDATE;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    -- Locked last, FOR SHARE, as override_item does: a revoke either commits first and is seen, or waits for this call.
    PERFORM 1 FROM operators WHERE id = p_operator_id AND revoked_at IS NULL FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'unknown or revoked operator' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF exam_review_form(v_a.id) IS DISTINCT FROM p_expected THEN
        RAISE EXCEPTION 'the attempt changed since the operator saw it' USING ERRCODE = 'serialization_failure';
    END IF;
    IF v_a.state <> 'grade_pending' THEN
        RETURN NULL;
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

    UPDATE exam_attempts
    SET state = 'published', grade_status = 'published', result = CASE WHEN v_pass THEN 'passed' ELSE 'not_yet' END,
        items_passed = v_passed, published_at = v_now,
        retry_after = CASE WHEN v_pass THEN NULL ELSE v_now + interval '7 days' END, updated_at = v_now
    WHERE id = v_a.id;

    SELECT email, coalesce(time_zone, 'UTC') INTO v_email, v_tz FROM learners WHERE id = v_a.learner_id;
    v_a_retry := v_now + interval '7 days';
    IF NOT EXISTS (SELECT 1 FROM pg_timezone_names WHERE name = v_tz) THEN
        v_tz := 'UTC';
    END IF;
    SELECT slug, title INTO v_slug, v_title FROM roles WHERE id = v_a.role_id;

    IF v_pass THEN
        INSERT INTO role_passes (org_id, learner_id, role_id, attempt_id, exam_result)
        VALUES (v_a.org_id, v_a.learner_id, v_a.role_id, v_a.id, 'passed');
    END IF;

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
    RETURN CASE WHEN v_pass THEN 'passed' ELSE 'not_yet' END;
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION admin_publish_attempt(uuid, uuid, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION admin_publish_attempt(uuid, uuid, jsonb) TO dojo_admin;

-- +goose Down
-- Restores 00048's function, which takes no operator.
DROP FUNCTION admin_publish_attempt(uuid, uuid, jsonb);

-- +goose StatementBegin
CREATE FUNCTION admin_publish_attempt(p_attempt_id uuid, p_expected jsonb) RETURNS text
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
    IF NOT exam_review_form_valid(p_expected) THEN
        RAISE EXCEPTION 'a publication needs the form the operator saw' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    SELECT learner_id INTO v_learner FROM exam_attempts WHERE id = p_attempt_id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    PERFORM 1 FROM learners WHERE id = v_learner FOR KEY SHARE;
    SELECT * INTO v_a FROM exam_attempts WHERE id = p_attempt_id FOR UPDATE;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    IF exam_review_form(v_a.id) IS DISTINCT FROM p_expected THEN
        RAISE EXCEPTION 'the attempt changed since the operator saw it' USING ERRCODE = 'serialization_failure';
    END IF;
    IF v_a.state <> 'grade_pending' THEN
        RETURN NULL;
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

    UPDATE exam_attempts
    SET state = 'published', grade_status = 'published', result = CASE WHEN v_pass THEN 'passed' ELSE 'not_yet' END,
        items_passed = v_passed, published_at = v_now,
        retry_after = CASE WHEN v_pass THEN NULL ELSE v_now + interval '7 days' END, updated_at = v_now
    WHERE id = v_a.id;

    SELECT email, coalesce(time_zone, 'UTC') INTO v_email, v_tz FROM learners WHERE id = v_a.learner_id;
    v_a_retry := v_now + interval '7 days';
    IF NOT EXISTS (SELECT 1 FROM pg_timezone_names WHERE name = v_tz) THEN
        v_tz := 'UTC';
    END IF;
    SELECT slug, title INTO v_slug, v_title FROM roles WHERE id = v_a.role_id;

    IF v_pass THEN
        INSERT INTO role_passes (org_id, learner_id, role_id, attempt_id, exam_result)
        VALUES (v_a.org_id, v_a.learner_id, v_a.role_id, v_a.id, 'passed');
    END IF;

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
    RETURN CASE WHEN v_pass THEN 'passed' ELSE 'not_yet' END;
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION admin_publish_attempt(uuid, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION admin_publish_attempt(uuid, jsonb) TO dojo_admin;
