-- +goose Up
-- Exam tombstones and the account delete during an exam (design 3.13, R66, M6a).
--
-- A tombstone keeps a retry wait alive after the learner row is gone, so deleting the account does not skip it. It
-- is keyed by the GitHub id (the learner row, and every attempt that cascades from it, no longer exists) and holds
-- no name, email or result. delete_learner() writes it; the nightly prune_exam_tombstones() removes it once
-- retry_after has passed; the API and A2 only read it (the eligibility check, L6).
CREATE TABLE exam_tombstones (
    id          uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id      uuid NOT NULL REFERENCES orgs (id),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    github_id   bigint NOT NULL,
    role_id     uuid NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    retry_after timestamptz NOT NULL,
    CONSTRAINT exam_tombstones_github_role_key UNIQUE (github_id, role_id)
);

CREATE INDEX exam_tombstones_retry_after_idx ON exam_tombstones (retry_after);

GRANT SELECT ON exam_tombstones TO dojo_api, dojo_admin;

-- prune_exam_tombstones(): SECURITY INVOKER, run by the nightly job as the owner; EXECUTE is revoked from PUBLIC
-- and granted to no service role (as prune_machines).
-- +goose StatementBegin
CREATE FUNCTION prune_exam_tombstones() RETURNS bigint
    LANGUAGE sql
    SET search_path = pg_catalog, public
AS $$
    WITH deleted AS (
        DELETE FROM exam_tombstones WHERE retry_after < now() RETURNING 1
    )
    SELECT count(*) FROM deleted
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION prune_exam_tombstones() FROM PUBLIC;

-- delete_learner(), replaced: 00011's body plus the tombstone (R66) and the machine rows.
--
-- Lock order, one rule for every exam transaction (3.13): the learner row, then the attempt rows, then the machine
-- rows. The function takes them in that order, so it cannot deadlock with publish_attempt, void_attempt, the submit
-- transaction or the sweeper, which all follow it.
--
-- Tombstone, per role: now plus 7 days when an attempt of the role has started (preparing, running, paused,
-- submitted or grade_pending; a preflight attempt has not started an exam, and a lost, voided, published or
-- appealed one is not open), and the running wait of a published Not yet; the later of the two when both apply.
-- An existing tombstone of the same github id and role keeps the later date. A learner with no open attempt and no
-- running wait writes none (deleting after a loss writes no tombstone, R68).
--
-- Machine rows go before the learner row. machines.attempt_id is ON DELETE SET NULL and the exam rows have a
-- CHECK that a preparing, ready or running row keeps its attempt (machines_exam_shape), so without this the
-- cascade from the learner to its attempts could try to null a live row, depending on the order Postgres fires the
-- cascades in. With the rows gone first there is nothing to update. The reconciler destroys the orphan instance.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION delete_learner(p_learner_id uuid) RETURNS boolean
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_email  text;
    v_github bigint;
    v_org    uuid;
BEGIN
    SELECT email, github_id, org_id INTO v_email, v_github, v_org FROM learners WHERE id = p_learner_id FOR UPDATE;
    IF NOT FOUND THEN
        RETURN false;
    END IF;

    -- The attempt rows next, in id order, so a concurrent Start, submit or void waits here and then finds the
    -- attempt gone (or is refused by its guard) instead of racing the delete.
    PERFORM 1 FROM exam_attempts WHERE learner_id = p_learner_id ORDER BY id FOR UPDATE;

    INSERT INTO exam_tombstones (org_id, github_id, role_id, retry_after)
    SELECT v_org, v_github, w.role_id, max(w.wait)
    FROM (
        SELECT role_id, now() + interval '7 days' AS wait
        FROM exam_attempts
        WHERE learner_id = p_learner_id AND state IN ('preparing', 'running', 'paused', 'submitted', 'grade_pending')
        UNION ALL
        SELECT role_id, retry_after
        FROM exam_attempts
        WHERE learner_id = p_learner_id AND result = 'not_yet' AND retry_after > now()
    ) w
    GROUP BY w.role_id
    ON CONFLICT (github_id, role_id) DO UPDATE
        SET retry_after = greatest(exam_tombstones.retry_after, EXCLUDED.retry_after), updated_at = now();

    -- Also a row of one of the learner's attempts that carries another learner_id: the cascade from the attempts
    -- would otherwise null its attempt_id.
    DELETE FROM machines
    WHERE learner_id = p_learner_id
       OR attempt_id IN (SELECT id FROM exam_attempts WHERE learner_id = p_learner_id);

    IF v_email IS NOT NULL THEN
        INSERT INTO email_outbox (learner_id, to_address, kind, ref)
        VALUES (NULL, v_email, 'E8', p_learner_id::text)
        ON CONFLICT (kind, ref) DO NOTHING;
    END IF;

    DELETE FROM email_outbox WHERE learner_id = p_learner_id AND sent_at IS NULL AND kind <> 'E8';
    DELETE FROM learners WHERE id = p_learner_id;
    RETURN true;
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION delete_learner(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delete_learner(uuid) TO dojo_api, dojo_admin;

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION delete_learner(p_learner_id uuid) RETURNS boolean
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_email text;
BEGIN
    SELECT email INTO v_email FROM learners WHERE id = p_learner_id FOR UPDATE;
    IF NOT FOUND THEN
        RETURN false;
    END IF;

    IF v_email IS NOT NULL THEN
        INSERT INTO email_outbox (learner_id, to_address, kind, ref)
        VALUES (NULL, v_email, 'E8', p_learner_id::text)
        ON CONFLICT (kind, ref) DO NOTHING;
    END IF;

    DELETE FROM email_outbox WHERE learner_id = p_learner_id AND sent_at IS NULL AND kind <> 'E8';
    DELETE FROM learners WHERE id = p_learner_id;
    RETURN true;
END
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION delete_learner(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delete_learner(uuid) TO dojo_api, dojo_admin;

DROP FUNCTION prune_exam_tombstones();
DROP TABLE exam_tombstones;
