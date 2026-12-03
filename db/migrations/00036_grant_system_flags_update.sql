-- +goose Up
-- A3 changes flag values from the operator service (design 3.12, R39). dojo_admin may update only value
-- and updated_at: keys arrive with their migrations, so it never inserts or deletes. dojo_api stays
-- SELECT only.
GRANT UPDATE (value, updated_at) ON system_flags TO dojo_admin;

-- +goose Down
REVOKE UPDATE (value, updated_at) ON system_flags FROM dojo_admin;
