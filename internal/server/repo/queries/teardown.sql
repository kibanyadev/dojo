-- The teardown worker (design 3.14, R82). A row is due when its attempt is gone, voided or lost, or published with
-- the 7-day window and 1 hour of grace past and no open appeal. The attempt is read without a lock: the worker locks
-- only its own row.

-- name: LeaseTeardownJobs :many
UPDATE teardown_jobs SET next_at = now() + interval '20 minutes', updated_at = now()
WHERE id IN (
    SELECT tj.id FROM teardown_jobs tj LEFT JOIN exam_attempts ea ON ea.id = tj.attempt_id
    WHERE tj.done_at IS NULL AND (tj.next_at IS NULL OR tj.next_at <= now())
      AND (tj.attempt_id IS NULL OR ea.state IN ('voided', 'lost')
           OR (ea.state = 'published' AND ea.published_at + interval '7 days 1 hour' <= now()
               AND NOT EXISTS (SELECT 1 FROM exam_appeals ap WHERE ap.attempt_id = ea.id AND ap.state = 'open')))
    ORDER BY tj.next_at NULLS FIRST, tj.created_at, tj.id
    LIMIT sqlc.arg(batch)::int FOR UPDATE OF tj SKIP LOCKED)
RETURNING id, resource_id, tries;

-- name: FinishTeardownJob :execrows
UPDATE teardown_jobs SET done_at = now(), next_at = NULL, last_error = NULL, updated_at = now()
WHERE id = $1 AND done_at IS NULL;

-- name: FailTeardownJob :execrows
UPDATE teardown_jobs SET tries = tries + 1, next_at = now() + make_interval(secs => sqlc.arg(delay_seconds)::float8),
    last_error = left(sqlc.arg(last_error)::text, 500), updated_at = now()
WHERE id = sqlc.arg(id) AND done_at IS NULL;

-- A disk the runner lists that no open row owns: a new row with no attempt (due at once), or a done row reopened.
-- name: AdoptOrphanDisk :execrows
INSERT INTO teardown_jobs (kind, resource_id) VALUES ('disk', $1)
ON CONFLICT (kind, resource_id) DO UPDATE
SET done_at = NULL, next_at = NULL, tries = 0, last_error = NULL, updated_at = now()
WHERE teardown_jobs.done_at IS NOT NULL;

-- name: ExamMachineSeconds :one
-- This UTC month's exam machine seconds: closed sessions as recorded, open ones to now (R87).
SELECT coalesce(sum(coalesce(seconds, greatest(0, extract(epoch FROM now() - started_at))::bigint)), 0)::bigint AS seconds
FROM hosted_sessions
WHERE counted_as = 'exam' AND started_at >= date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC';
