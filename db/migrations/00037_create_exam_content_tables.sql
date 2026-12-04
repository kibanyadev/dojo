-- +goose Up
-- Exam content (design 3.13, R48, R49, R67, M6a): loaded at deploy by the catalog load job, which runs as the
-- migration role, so the API and the operator service only read. An exam is one def and its items per role;
-- the work days are variants, which carry the messages, the rubrics and the defend questions. The CHECKs mirror
-- the caps of exam.yaml and variant.yaml (3.13), so a bad load fails in the database as well as in the loader.
-- Attempts read a snapshot taken at Start (R67), so nothing here is referenced by an attempt's own columns
-- except exam_attempts.variant_id (migration 00038).
CREATE TABLE exam_defs (
    id              uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id          uuid NOT NULL REFERENCES orgs (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    role_id         uuid NOT NULL UNIQUE REFERENCES roles (id) ON DELETE CASCADE,
    catalog_version text NOT NULL CHECK (catalog_version ~ '^[0-9a-f]{12}$'),
    duration_s      integer NOT NULL CHECK (duration_s BETWEEN 1800 AND 14400 AND duration_s % 60 = 0),
    pause_s         integer NOT NULL CHECK (pause_s BETWEEN 0 AND 1800 AND pause_s % 60 = 0),
    pass_items      smallint NOT NULL CHECK (pass_items BETWEEN 1 AND 8),
    test_out        boolean NOT NULL DEFAULT false,
    parts           jsonb NOT NULL CHECK (jsonb_typeof(parts) = 'array' AND jsonb_array_length(parts) BETWEEN 1 AND 6)
);

CREATE TABLE exam_items (
    id         uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id     uuid NOT NULL REFERENCES orgs (id),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    role_id    uuid NOT NULL REFERENCES exam_defs (role_id) ON DELETE CASCADE,
    code       text NOT NULL CHECK (code ~ '^[a-z][a-z0-9-]{0,23}$'),
    kind       text NOT NULL CHECK (kind IN ('machine', 'rubric')),
    part       text NOT NULL CHECK (part ~ '^[a-z][a-z0-9-]{0,23}$'),
    title      text NOT NULL CHECK (char_length(title) BETWEEN 1 AND 80),
    position   smallint NOT NULL CHECK (position BETWEEN 1 AND 8),
    CONSTRAINT exam_items_role_code_key UNIQUE (role_id, code),
    CONSTRAINT exam_items_role_position_key UNIQUE (role_id, position) DEFERRABLE INITIALLY DEFERRED
);

-- The id is the variant id, <role>/<variant>, as a ticket's. role_id has no cascade: a variant outlives its
-- exam def (retired, R49) and attempts keep pointing at it. The bundle key is fixed by the id and the hash, and
-- is always under exams/, never under bundles/ (R67).
CREATE TABLE exam_variants (
    id              text PRIMARY KEY CHECK (char_length(id) BETWEEN 3 AND 64
                                            AND id ~ '^[a-z0-9]+(-[a-z0-9]+)*/[a-z0-9]+(-[a-z0-9]+)*$'),
    org_id          uuid NOT NULL REFERENCES orgs (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    role_id         uuid NOT NULL REFERENCES roles (id),
    catalog_version text NOT NULL CHECK (catalog_version ~ '^[0-9a-f]{12}$'),
    parts           jsonb NOT NULL CHECK (jsonb_typeof(parts) = 'object'),
    rubrics         jsonb NOT NULL CHECK (jsonb_typeof(rubrics) = 'object'),
    defend          jsonb NOT NULL CHECK (jsonb_typeof(defend) = 'array' AND jsonb_array_length(defend) = 3),
    bundle_key      text NOT NULL,
    bundle_sha256   text NOT NULL CHECK (bundle_sha256 ~ '^[0-9a-f]{64}$'),
    bundle_bytes    integer NOT NULL CHECK (bundle_bytes BETWEEN 1 AND 1048576),
    retired_at      timestamptz,
    CONSTRAINT exam_variants_bundle_key_shape CHECK (bundle_key = 'exams/' || id || '/' || bundle_sha256 || '.tar.gz')
);

CREATE INDEX exam_variants_role_live_idx ON exam_variants (role_id) WHERE retired_at IS NULL;

-- Grants (design 3.13): the API and the operator service read. dojo_api reads every column of exam_variants but
-- rubrics, so no learner-facing query can select it by mistake; an attempt's rubrics are copied at Start (R67).
GRANT SELECT ON exam_defs, exam_items TO dojo_api, dojo_admin;
GRANT SELECT ON exam_variants TO dojo_admin;
GRANT SELECT (id, org_id, created_at, updated_at, role_id, catalog_version, parts, defend,
              bundle_key, bundle_sha256, bundle_bytes, retired_at) ON exam_variants TO dojo_api;

-- +goose Down
DROP TABLE exam_variants;
DROP TABLE exam_items;
DROP TABLE exam_defs;
