-- +goose Up
-- GET /v1/checks (design 3.10, W5) reads the newest check.run events of one learner on every Today
-- load; this partial index serves that read without scanning the learner's other events.
--
-- Grants for both roles, as the design requires of every migration: no change. dojo_api already
-- has SELECT on events (00013) and dojo_admin has no grant on it.
CREATE INDEX events_check_runs_idx ON events (learner_id, at DESC) WHERE type = 'check.run';

-- +goose Down
DROP INDEX events_check_runs_idx;
