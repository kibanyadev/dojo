-- Unsent rows whose template exists, minus the ids in skip (rows backing off after a failed send, so they never
-- fill the batch and starve the rows behind them). Rows with no address (GitHub gave none) are skipped, and so are rows
-- whose learner is gone (only E8 is sent with no learner; delete_learner drops the rest). The sender
-- claims one row at a time (EmailTryLock), so this read takes no lock.
-- name: ListUnsentEmails :many
SELECT id, learner_id, kind FROM email_outbox
WHERE sent_at IS NULL AND to_address IS NOT NULL AND (learner_id IS NOT NULL OR kind = 'E8') AND kind = ANY(sqlc.arg('kinds')::text[])
  AND id <> ALL(COALESCE(sqlc.arg('skip')::uuid[], '{}'))
ORDER BY created_at
LIMIT sqlc.arg('max')::int;

-- dojo_api has no UPDATE, so SELECT ... FOR UPDATE is not open to it. A transaction-scoped advisory lock
-- on the row id keeps two API tasks from sending the same mail; a task that loses the race skips the row.
-- name: EmailTryLock :one
SELECT pg_try_advisory_xact_lock(sqlc.arg('class')::int, hashtext(sqlc.arg('id')::uuid::text))::boolean AS locked;

-- Re-read under the lock: another task may have sent it between the list and the lock.
-- name: GetEmailForSend :one
SELECT id, learner_id, kind, ref, to_address FROM email_outbox
WHERE id = $1 AND sent_at IS NULL AND to_address IS NOT NULL;

-- name: MarkEmailSent :one
SELECT mark_email_sent(sqlc.arg('id')::uuid)::boolean AS marked;

-- What E2 and E3 say: the published attempt of this learner, its role, the snapshot's pass count and items.
-- name: GetExamMailAttempt :one
SELECT a.state, coalesce(a.result, '')::text AS result, coalesce(a.items_passed, 0)::int AS items_passed,
       a.retry_after, a.published_at, coalesce(l.time_zone, '')::text AS time_zone, r.title AS role_title, r.slug AS role_slug,
       coalesce((a.def_snapshot->>'pass_items')::int, 0)::int AS pass_items,
       coalesce(a.def_snapshot->'items', '[]'::jsonb)::text AS items
FROM exam_attempts a
JOIN learners l ON l.id = a.learner_id
JOIN roles r ON r.id = a.role_id
WHERE a.id = @attempt_id AND a.learner_id = @learner_id;

-- The attempt's appeal for the corrected E2: its state and the note the operator wrote.
-- name: GetExamAppealMail :one
SELECT state, coalesce(resolution_note, '')::text AS resolution_note FROM exam_appeals WHERE attempt_id = $1;

-- name: ListExamMailResults :many
SELECT item_code, coalesce(override_passed, passed)::boolean AS passed, learner_summary
FROM exam_item_results WHERE attempt_id = $1;
