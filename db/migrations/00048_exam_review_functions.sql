-- +goose Up
-- A1's three writes (design 3.14, R84, R85, R86, M6b): override_item, admin_publish_attempt and resolve_appeal, each
-- a definer that dojo_admin alone may run. Each takes the form the operator saw, {"state", "items": {"<code>":
-- {"passed", "override"}}}, and compares it with the locked attempt before anything else (40001 when it differs),
-- then checks eligibility (false or null), as void_attempt() does with its expected state. Lock order as 3.13:
-- learner, attempt, later attempts by id, appeal, machines.

-- exam_review_form(attempt) is the form of the attempt as it is now; its caller holds the attempt's lock. No grant.
-- +goose StatementBegin
CREATE FUNCTION exam_review_form(p_attempt_id uuid) RETURNS jsonb
    LANGUAGE sql
    STABLE
    SET search_path = pg_catalog, public, pg_temp
AS $$
    SELECT jsonb_build_object('state', a.state, 'items', coalesce(
        (SELECT jsonb_object_agg(r.item_code, jsonb_build_object('passed', coalesce(r.override_passed, r.passed),
                                                                  'override', r.override_passed))
         FROM exam_item_results r WHERE r.attempt_id = a.id), '{}'::jsonb))
    FROM exam_attempts a WHERE a.id = p_attempt_id
$$;
-- +goose StatementEnd

-- exam_review_form_valid(form) holds for an object with exactly a string state and an object of items.
-- +goose StatementBegin
CREATE FUNCTION exam_review_form_valid(p_form jsonb) RETURNS boolean
    LANGUAGE sql
    IMMUTABLE
    SET search_path = pg_catalog, public, pg_temp
AS $$
    -- CASE, not AND: jsonb_object_keys() raises on anything but an object, and AND does not fix the order.
    SELECT CASE WHEN jsonb_typeof(p_form) = 'object'
                THEN coalesce((SELECT array_agg(k ORDER BY k) FROM jsonb_object_keys(p_form) k) = ARRAY['items', 'state']
                              AND jsonb_typeof(p_form -> 'state') = 'string'
                              AND jsonb_typeof(p_form -> 'items') = 'object', false)
                ELSE false END
$$;
-- +goose StatementEnd

-- override_item(attempt, item, passed, note, operator, form): sets or clears an operator's decision on one item while
-- the attempt waits in grade_pending or appealed. passed true or false needs a note; null clears the three columns
-- and takes none. False for an unknown attempt or item, an item outside the snapshot, or another state.
-- +goose StatementBegin
CREATE FUNCTION override_item(p_attempt_id uuid, p_item_code text, p_passed boolean, p_note text, p_operator_id uuid,
                              p_expected jsonb) RETURNS boolean
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_learner uuid;
    v_a       exam_attempts%ROWTYPE;
BEGIN
    IF p_passed IS NOT NULL AND (p_note IS NULL OR char_length(btrim(p_note)) = 0 OR char_length(p_note) > 1000) THEN
        RAISE EXCEPTION 'an override needs a note of 1 to 1,000 characters' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF p_passed IS NULL AND p_note IS NOT NULL THEN
        RAISE EXCEPTION 'clearing an override takes no note' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF NOT exam_review_form_valid(p_expected) THEN
        RAISE EXCEPTION 'an override needs the form the operator saw' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    SELECT learner_id INTO v_learner FROM exam_attempts WHERE id = p_attempt_id;
    IF NOT FOUND THEN
        RETURN false;
    END IF;
    IF p_operator_id IS NULL THEN
        RAISE EXCEPTION 'unknown or revoked operator' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    PERFORM 1 FROM learners WHERE id = v_learner FOR KEY SHARE;
    SELECT * INTO v_a FROM exam_attempts WHERE id = p_attempt_id FOR UPDATE;
    IF NOT FOUND THEN
        RETURN false;
    END IF;
    -- The operator row is locked last, FOR SHARE, so a revoke (an UPDATE of that row alone, which takes no other lock
    -- here) either commits first and is seen, or waits for this call. The revoke path takes no learner or attempt
    -- lock, so no cycle is possible.
    PERFORM 1 FROM operators WHERE id = p_operator_id AND revoked_at IS NULL FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'unknown or revoked operator' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF exam_review_form(v_a.id) IS DISTINCT FROM p_expected THEN
        RAISE EXCEPTION 'the attempt changed since the operator saw it' USING ERRCODE = 'serialization_failure';
    END IF;
    IF v_a.state NOT IN ('grade_pending', 'appealed') OR jsonb_typeof(v_a.def_snapshot -> 'items') IS DISTINCT FROM 'array'
       OR NOT EXISTS (SELECT 1 FROM jsonb_array_elements(v_a.def_snapshot -> 'items') i WHERE i ->> 'code' = p_item_code) THEN
        RETURN false;
    END IF;
    UPDATE exam_item_results
    SET override_passed = p_passed, overridden_by = CASE WHEN p_passed IS NULL THEN NULL ELSE p_operator_id END,
        override_note = p_note, updated_at = now()
    WHERE attempt_id = v_a.id AND item_code = p_item_code;
    RETURN FOUND;
END
$$;
-- +goose StatementEnd

-- admin_publish_attempt(attempt, form): the operator's publication of a grade_pending attempt (R83), with
-- publish_attempt()'s recompute and writes whatever pass_review_required says: the role pass on a pass, retry_after
-- on a Not yet, E2 or E3, the inbox item. Returns the result; null for an unknown attempt or another state. The
-- operator is recorded by the exam.publish audit row the handler writes.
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

-- resolve_appeal(appeal, decision, note, operator, form): decides an open appeal of an appealed attempt (R85, R86).
-- The decision must match the effective items (check_violation otherwise). Upheld: published again with the same
-- result, retry date and publication time, items_passed from the effective items, an inbox item and no mail.
-- Overturned: every later attempt of the learner and role that is not voided or lost is voided through
-- void_attempt(), then the attempt is published as a pass (published_at kept), its role pass written, its unsent E3
-- deleted and the corrected E2 queued (ref <attempt id>:appeal) with an inbox item. Returns {"result", "voided"};
-- null for an unknown appeal, or one that is not open on an appealed attempt. The learner is taken FOR UPDATE, as a
-- Start takes it, so no attempt can start between the read of the later attempts and the commit.
-- +goose StatementBegin
CREATE FUNCTION resolve_appeal(p_appeal_id uuid, p_decision text, p_note text, p_operator_id uuid, p_expected jsonb)
    RETURNS jsonb
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_attempt uuid;
    v_learner uuid;
    v_a       exam_attempts%ROWTYPE;
    v_appeal  exam_appeals%ROWTYPE;
    v_later   record;
    v_voided  jsonb := '[]'::jsonb;
    v_items   int;
    v_rows    int;
    v_passed  int;
    v_need    int;
    v_pass    boolean;
    v_email   text;
    v_slug    text;
    v_title   text;
    v_push    boolean;
BEGIN
    IF p_decision IS NULL OR p_decision NOT IN ('upheld', 'overturned') THEN
        RAISE EXCEPTION 'a decision is upheld or overturned' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF p_note IS NULL OR char_length(btrim(p_note)) = 0 OR char_length(p_note) > 1000 THEN
        RAISE EXCEPTION 'a decision needs a note of 1 to 1,000 characters' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF NOT exam_review_form_valid(p_expected) THEN
        RAISE EXCEPTION 'a decision needs the form the operator saw' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    SELECT p.attempt_id, a.learner_id INTO v_attempt, v_learner
    FROM exam_appeals p JOIN exam_attempts a ON a.id = p.attempt_id WHERE p.id = p_appeal_id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    IF p_operator_id IS NULL THEN
        RAISE EXCEPTION 'unknown or revoked operator' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    PERFORM 1 FROM learners WHERE id = v_learner FOR UPDATE;
    SELECT * INTO v_a FROM exam_attempts WHERE id = v_attempt FOR UPDATE;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;
    -- The operator row is locked last, FOR SHARE, so a revoke (an UPDATE of that row alone, which takes no other lock
    -- here) either commits first and is seen, or waits for this call. The revoke path takes no learner or attempt
    -- lock, so no cycle is possible.
    PERFORM 1 FROM operators WHERE id = p_operator_id AND revoked_at IS NULL FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'unknown or revoked operator' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF exam_review_form(v_a.id) IS DISTINCT FROM p_expected THEN
        RAISE EXCEPTION 'the attempt changed since the operator saw it' USING ERRCODE = 'serialization_failure';
    END IF;
    IF p_decision = 'overturned' THEN
        PERFORM 1 FROM exam_attempts
        WHERE learner_id = v_a.learner_id AND role_id = v_a.role_id AND (created_at, id) > (v_a.created_at, v_a.id)
          AND state NOT IN ('voided', 'lost')
        ORDER BY id FOR UPDATE;
    END IF;
    SELECT * INTO v_appeal FROM exam_appeals WHERE id = p_appeal_id FOR UPDATE;
    IF NOT FOUND OR v_appeal.state <> 'open' OR v_a.state <> 'appealed' THEN
        RETURN NULL;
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
    IF v_pass <> (p_decision = 'overturned') THEN
        RAISE EXCEPTION 'the overrides do not support this decision' USING ERRCODE = 'check_violation';
    END IF;

    SELECT email INTO v_email FROM learners WHERE id = v_a.learner_id;
    SELECT slug, title INTO v_slug, v_title FROM roles WHERE id = v_a.role_id;

    IF NOT v_pass THEN
        UPDATE exam_attempts SET state = 'published', items_passed = v_passed, updated_at = now() WHERE id = v_a.id;
        v_push := coalesce((SELECT push FROM notification_prefs WHERE learner_id = v_a.learner_id AND kind = 'exam'), true);
        INSERT INTO inbox_items (org_id, learner_id, kind, ref, title, body, url, push_state, push_next_at)
        VALUES (v_a.org_id, v_a.learner_id, 'exam', v_a.id::text || ':appeal', left(v_title || ': appeal reviewed', 200),
                'We reviewed your appeal. The result stands.', '/exam/' || v_slug,
                CASE WHEN v_push THEN 'pending' ELSE 'none' END, CASE WHEN v_push THEN now() END)
        ON CONFLICT (learner_id, kind, ref) DO NOTHING;
    ELSE
        -- Voiding first deletes a later attempt's role pass, so the learner and role never hold two.
        FOR v_later IN
            SELECT id, state FROM exam_attempts
            WHERE learner_id = v_a.learner_id AND role_id = v_a.role_id AND (created_at, id) > (v_a.created_at, v_a.id)
              AND state NOT IN ('voided', 'lost')
            ORDER BY id
        LOOP
            IF void_attempt(v_later.id, 'Overturn of an earlier attempt', v_later.state) THEN
                v_voided := v_voided || to_jsonb(v_later.id::text);
            END IF;
        END LOOP;

        UPDATE exam_attempts
        SET state = 'published', result = 'passed', items_passed = v_passed, retry_after = NULL, updated_at = now()
        WHERE id = v_a.id;
        INSERT INTO role_passes (org_id, learner_id, role_id, attempt_id, exam_result)
        VALUES (v_a.org_id, v_a.learner_id, v_a.role_id, v_a.id, 'passed');

        -- The sender refuses an E3 of an attempt that is not a Not yet, so an unsent one would retry hourly forever.
        DELETE FROM email_outbox
        WHERE kind = 'E3' AND ref = v_a.id::text AND learner_id IS NOT DISTINCT FROM v_a.learner_id AND sent_at IS NULL;
        IF v_email IS NOT NULL AND coalesce((SELECT email FROM notification_prefs
                                             WHERE learner_id = v_a.learner_id AND kind = 'role_passed'), true) THEN
            INSERT INTO email_outbox (learner_id, to_address, kind, ref)
            VALUES (v_a.learner_id, v_email, 'E2', v_a.id::text || ':appeal')
            ON CONFLICT (kind, ref) DO NOTHING;
        END IF;

        v_push := coalesce((SELECT push FROM notification_prefs WHERE learner_id = v_a.learner_id AND kind = 'role_passed'), true);
        INSERT INTO inbox_items (org_id, learner_id, kind, ref, title, body, url, push_state, push_next_at)
        VALUES (v_a.org_id, v_a.learner_id, 'exam', v_a.id::text || ':appeal', left('You passed ' || v_title, 200),
                'Changed after your appeal. ' || v_passed || ' of ' || v_items || ' items held, ' || v_need || ' were needed.',
                '/record', CASE WHEN v_push THEN 'pending' ELSE 'none' END, CASE WHEN v_push THEN now() END)
        ON CONFLICT (learner_id, kind, ref) DO NOTHING;
    END IF;

    UPDATE exam_appeals
    SET state = p_decision, resolved_by = p_operator_id, resolution_note = p_note, resolved_at = now(), updated_at = now()
    WHERE id = v_appeal.id;
    RETURN jsonb_build_object('result', CASE WHEN v_pass THEN 'passed' ELSE 'not_yet' END, 'voided', v_voided);
END
$$;
-- +goose StatementEnd

-- Without the revoke every role could run them (ADR 0002). The two helpers get no grant at all.
REVOKE EXECUTE ON FUNCTION exam_review_form(uuid) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION exam_review_form_valid(jsonb) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION override_item(uuid, text, boolean, text, uuid, jsonb) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION admin_publish_attempt(uuid, jsonb) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION resolve_appeal(uuid, text, text, uuid, jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION override_item(uuid, text, boolean, text, uuid, jsonb), admin_publish_attempt(uuid, jsonb),
    resolve_appeal(uuid, text, text, uuid, jsonb) TO dojo_admin;

-- +goose Down
-- The functions write only rows that 00047's schema already allows (overrides, published attempts, decided appeals,
-- passes, mail and inbox rows), so nothing is left that the earlier schema cannot hold.
DROP FUNCTION resolve_appeal(uuid, text, text, uuid, jsonb);
DROP FUNCTION admin_publish_attempt(uuid, jsonb);
DROP FUNCTION override_item(uuid, text, boolean, text, uuid, jsonb);
DROP FUNCTION exam_review_form_valid(jsonb);
DROP FUNCTION exam_review_form(uuid);
