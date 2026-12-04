-- +goose Up
-- The track record (design 3.13, R63, R64, R69, M6a). The record itself is derived on read and never stored; this
-- migration holds only what the learner chose: whether the record is shared, the hash of its share token, the
-- optional display name, and which items to show.
-- record_token_hash is the SHA-256 of a 32-byte token (R64); the token is never stored. record_shared and the hash
-- are set and cleared together. record_name is null unless the learner typed one (R69): 1 to 40 characters, equal to
-- its btrim, no ASCII control character. The CHECK is a backstop; the API enforces every Unicode Cc, the bidi
-- controls and line separators.
ALTER TABLE learners
    ADD COLUMN record_shared boolean NOT NULL DEFAULT false,
    ADD COLUMN record_token_hash bytea CHECK (octet_length(record_token_hash) = 32),
    ADD COLUMN record_name text,
    ADD CONSTRAINT learners_record_shared_token CHECK (record_shared = (record_token_hash IS NOT NULL)),
    ADD CONSTRAINT learners_record_name_valid CHECK (
        record_name IS NULL OR (char_length(record_name) BETWEEN 1 AND 40
                                AND record_name = btrim(record_name)
                                AND record_name !~ '[[:cntrl:]]'));

-- The public route looks the record up by token hash; unique, so two learners can never share a link.
CREATE UNIQUE INDEX learners_record_token_hash_idx ON learners (record_token_hash)
    WHERE record_token_hash IS NOT NULL;

-- The items the learner chose to show on the shared record (R63). ref is a catalog item id (the API accepts a
-- ticket or practice item the learner has passed). No cascade from the catalog, as item_completions: a load cannot
-- drop an item a learner shows. The rows go with the learner.
CREATE TABLE record_items (
    org_id     uuid NOT NULL REFERENCES orgs (id),
    learner_id uuid NOT NULL REFERENCES learners (id) ON DELETE CASCADE,
    ref        text NOT NULL REFERENCES catalog_items (id),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    shown      boolean NOT NULL DEFAULT true,
    PRIMARY KEY (learner_id, ref)
);
-- Catalog loads and item deletes look rows up by item (the FK check).
CREATE INDEX record_items_ref_idx ON record_items (ref);

-- Grants (design 3.13). dojo_api turns sharing on and off, replaces the hash and sets the name, and reads the hash
-- for the public lookup (learners SELECT of 00003). dojo_admin reads it through its own table SELECT of 00003;
-- harmless, since it is the SHA-256 of a 256-bit token. No new grant for dojo_admin, and none on record_items.
GRANT UPDATE (record_shared, record_token_hash, record_name) ON learners TO dojo_api;
GRANT SELECT, DELETE ON record_items TO dojo_api;
GRANT INSERT (org_id, learner_id, ref, shown) ON record_items TO dojo_api;
GRANT UPDATE (shown, updated_at) ON record_items TO dojo_api;

-- +goose Down
DROP TABLE record_items;
DROP INDEX learners_record_token_hash_idx;
ALTER TABLE learners
    DROP CONSTRAINT learners_record_name_valid,
    DROP CONSTRAINT learners_record_shared_token,
    DROP COLUMN record_name,
    DROP COLUMN record_token_hash,
    DROP COLUMN record_shared;
