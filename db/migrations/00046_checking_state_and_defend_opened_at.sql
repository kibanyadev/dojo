-- +goose Up
-- Checking (design 3.14, R71, R78, R81, M6b). An exam machine in checking keeps its attempt, counts toward the one
-- machine per attempt and closes its hosted session like stopping. exam_attempts gets defend_opened_at (R81). The
-- attempt guard of 00039 adds submitted to lost (R78): allowed only when the newest machine row ended lost or
-- expired and no teardown_jobs row of the attempt has detached_at set, and exam_attempts_submitted_at now lets a
-- lost attempt keep the submitted_at it got as submitted. Owners, SECURITY INVOKER and EXECUTE grants are unchanged.
ALTER TABLE machines DROP CONSTRAINT machines_exam_shape;
ALTER TABLE machines ADD CONSTRAINT machines_exam_shape CHECK (
    kind <> 'exam'
    OR (item_id IS NULL
        AND (attempt_id IS NULL OR learner_id IS NOT NULL)
        AND (state NOT IN ('preparing', 'ready', 'running', 'checking') OR attempt_id IS NOT NULL)));

DROP INDEX machines_one_per_attempt_idx;
CREATE UNIQUE INDEX machines_one_per_attempt_idx ON machines (attempt_id)
    WHERE state IN ('preparing', 'ready', 'running', 'paused', 'checking', 'stopping');

DROP TRIGGER machines_close_hosted_session ON machines;
CREATE TRIGGER machines_close_hosted_session
    AFTER UPDATE OF state ON machines
    FOR EACH ROW
    WHEN (OLD.state IN ('ready', 'running') AND NEW.state IN ('checking', 'stopping', 'destroyed', 'failed'))
    EXECUTE FUNCTION close_hosted_session();

ALTER TABLE exam_attempts ADD COLUMN defend_opened_at timestamptz;
ALTER TABLE exam_attempts ADD CONSTRAINT exam_attempts_defend_opened_at
    CHECK (defend_opened_at IS NULL OR state NOT IN ('preflight', 'preparing', 'running', 'paused'));

ALTER TABLE exam_attempts DROP CONSTRAINT exam_attempts_submitted_at;
ALTER TABLE exam_attempts ADD CONSTRAINT exam_attempts_submitted_at CHECK (
    CASE WHEN state IN ('submitted', 'grade_pending', 'published', 'appealed') THEN submitted_at IS NOT NULL
         WHEN state IN ('voided', 'lost') THEN true
         ELSE submitted_at IS NULL END);

GRANT UPDATE (defend_opened_at) ON exam_attempts TO dojo_api;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION exam_attempts_guard() RETURNS trigger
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
                                           ('running', 'lost'), ('paused', 'lost'), ('submitted', 'lost'))) THEN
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
            -- R78: a detached disk is evidence kept, so the attempt is not lost whatever happened to the instance.
            -- Unlocked read: safe because the evidence step locks the attempt row before it sets detached_at.
            IF OLD.state = 'submitted' AND EXISTS (SELECT 1 FROM teardown_jobs
                                                   WHERE attempt_id = OLD.id AND detached_at IS NOT NULL) THEN
                RAISE EXCEPTION 'the disk of the attempt is detached' USING ERRCODE = 'check_violation';
            END IF;
        END IF;
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- A lost attempt that came from submitted cannot satisfy the old CHECK, and the old guard has no way into it.
UPDATE exam_attempts SET submitted_at = NULL WHERE state = 'lost';
-- Checking rows end as the stopping rows the old shape knows; their sessions are already closed.
UPDATE machines SET state = 'stopping', end_reason = 'submitted' WHERE state = 'checking';

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION exam_attempts_guard() RETURNS trigger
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

REVOKE UPDATE (defend_opened_at) ON exam_attempts FROM dojo_api;

ALTER TABLE exam_attempts DROP CONSTRAINT exam_attempts_submitted_at;
ALTER TABLE exam_attempts ADD CONSTRAINT exam_attempts_submitted_at CHECK (
    CASE WHEN state IN ('submitted', 'grade_pending', 'published', 'appealed') THEN submitted_at IS NOT NULL
         WHEN state = 'voided' THEN true
         ELSE submitted_at IS NULL END);
ALTER TABLE exam_attempts DROP CONSTRAINT exam_attempts_defend_opened_at;
ALTER TABLE exam_attempts DROP COLUMN defend_opened_at;

DROP TRIGGER machines_close_hosted_session ON machines;
CREATE TRIGGER machines_close_hosted_session
    AFTER UPDATE OF state ON machines
    FOR EACH ROW
    WHEN (OLD.state IN ('ready', 'running') AND NEW.state IN ('stopping', 'destroyed', 'failed'))
    EXECUTE FUNCTION close_hosted_session();

DROP INDEX machines_one_per_attempt_idx;
CREATE UNIQUE INDEX machines_one_per_attempt_idx ON machines (attempt_id)
    WHERE state IN ('preparing', 'ready', 'running', 'paused', 'stopping');
ALTER TABLE machines DROP CONSTRAINT machines_exam_shape;
ALTER TABLE machines ADD CONSTRAINT machines_exam_shape CHECK (
    kind <> 'exam'
    OR (item_id IS NULL
        AND (attempt_id IS NULL OR learner_id IS NOT NULL)
        AND (state NOT IN ('preparing', 'ready', 'running') OR attempt_id IS NOT NULL)));
