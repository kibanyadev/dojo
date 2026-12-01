-- +goose Up
-- The learner's SSH public key for hosted labs (design 3.11, R10). The CLI sends it on `dojo start`; the API
-- validates it with internal/sshkey and stores the normalized line on the calling token. Null means no key on
-- file. The CHECK only bounds the size (null or 1 to 16384 characters); internal/sshkey is the real rule.
ALTER TABLE cli_tokens ADD COLUMN ssh_public_key text CHECK (char_length(ssh_public_key) BETWEEN 1 AND 16384);

-- Grants (design 3.7, 3.11). dojo_api already has table-level SELECT (00005), so it reads the column; it may
-- now also update it, and still never inserts it (a token is created without a key). dojo_admin has no grant
-- on cli_tokens. No dependency on 00032: this migration merges after it only by number.
GRANT UPDATE (ssh_public_key) ON cli_tokens TO dojo_api;

-- +goose Down
ALTER TABLE cli_tokens DROP COLUMN ssh_public_key;
