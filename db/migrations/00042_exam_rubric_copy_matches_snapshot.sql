-- +goose Up
-- The rubric copy trigger (design 3.13, R67, issue 367) now locks the variant and refuses a snapshot that no longer
-- matches it. Start draws the variant without a lock (dojo_api cannot lock exam_variants), so a catalog load that
-- commits between the draw and the attempt update would pair the old snapshot and bundle with the new rubrics for
-- good. The trigger is SECURITY DEFINER, so it takes FOR SHARE itself: a load waits for the Start, and the check
-- below then sees the committed row (a snapshot with no variant, which Start never writes, is not compared; one with a
-- variant must name both). A mismatch is a serialization failure (40001) and Start runs again.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION exam_attempts_copy_rubrics() RETURNS trigger
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
    v_rubrics jsonb;
BEGIN
    SELECT rubrics INTO v_rubrics FROM exam_variants
    WHERE id = NEW.variant_id
      AND (NOT (NEW.def_snapshot ? 'variant')
           OR (catalog_version = NEW.def_snapshot #>> '{variant,catalog_version}'
               AND bundle_sha256 = NEW.def_snapshot #>> '{variant,bundle_sha256}'))
    FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'the variant changed since it was drawn' USING ERRCODE = 'serialization_failure';
    END IF;
    INSERT INTO exam_attempt_rubrics (attempt_id, rubrics) VALUES (NEW.id, v_rubrics);
    RETURN NULL;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION exam_attempts_copy_rubrics() RETURNS trigger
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
