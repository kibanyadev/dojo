-- +goose Up
-- The rubric copy trigger (design 3.13, R67, issue 396) also compares the snapshot's def version with the variant row.
-- A load writes the def, the items and the variants under one catalog_version, so a snapshot whose def version is
-- not the variant's came from two loads (or from a variant a load has since retired) and Start must draw again
-- (serialization_failure, 40001). Snapshots with no variant key, which Start never writes, are still not compared.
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
               AND catalog_version = NEW.def_snapshot ->> 'catalog_version'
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
