-- Notification preferences (design 3.10). Every query is scoped by learner_id.

-- name: GetLearnerTimeZone :one
SELECT time_zone FROM learners WHERE id = @learner_id;

-- name: ListNotificationPrefs :many
SELECT kind, push, email FROM notification_prefs WHERE learner_id = @learner_id;

-- A null channel keeps what the row already holds, so a partial update never resets the other channel.
-- No row back means the learner no longer exists.
-- name: UpsertNotificationPref :execrows
INSERT INTO notification_prefs (org_id, learner_id, kind, push, email)
SELECT l.org_id, l.id, @kind::text, sqlc.narg('push')::boolean, sqlc.narg('email')::boolean FROM learners l WHERE l.id = @learner_id
ON CONFLICT (learner_id, kind) DO UPDATE
SET push = COALESCE(EXCLUDED.push, notification_prefs.push),
    email = COALESCE(EXCLUDED.email, notification_prefs.email),
    updated_at = now();

-- No row back means the learner no longer exists.
-- name: SetTimeZone :one
UPDATE learners SET time_zone = @time_zone, updated_at = now() WHERE id = @learner_id RETURNING *;
