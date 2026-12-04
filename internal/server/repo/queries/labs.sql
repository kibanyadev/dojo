-- POST /v1/labs admission (design 3.11). Every query below runs inside the class 4 transaction.

-- name: GetLabItem :one
SELECT id, title, catalog_version
FROM catalog_items
WHERE id = @id AND org_id = @org_id AND kind IN ('ticket', 'practice') AND bundle_key IS NOT NULL;

-- name: LockMachineAdmission :exec
SELECT pg_advisory_xact_lock(4, 0);

-- R5: the learner's active lab (a stopping row is left out, so the next start does not wait for a teardown).
-- name: GetActiveLab :one
SELECT id, item_id FROM machines
WHERE learner_id = $1 AND kind = 'lab' AND state IN ('queued', 'preparing', 'ready', 'running', 'paused');

-- name: CountMachineLoad :one
SELECT
    count(*) FILTER (WHERE state IN ('creating', 'warm', 'preparing', 'ready', 'running', 'paused', 'stopping', 'checking'))::bigint AS held,
    count(*) FILTER (WHERE kind = 'lab' AND learner_id IS NOT NULL AND state IN ('preparing', 'ready', 'running', 'paused', 'stopping'))::bigint AS labs_held,
    count(*) FILTER (WHERE kind = 'lab' AND state = 'queued')::bigint AS queued,
    count(*) FILTER (WHERE kind = 'exam' AND learner_id IS NOT NULL AND state IN ('preparing', 'ready', 'running', 'paused', 'stopping', 'checking'))::bigint AS exams_in_use,
    count(*) FILTER (WHERE kind = 'exam' AND learner_id IS NULL AND state IN ('creating', 'warm', 'stopping'))::bigint AS exam_pool
FROM machines;

-- The oldest usable warm row (R7: its expires_at is still ahead); a row another transaction holds is skipped.
-- name: ClaimWarmMachine :one
SELECT id, runner_id, instance_id, private_ip FROM machines
WHERE kind = 'lab' AND state = 'warm' AND expires_at > clock_timestamp()
ORDER BY ready_at, id
LIMIT 1
FOR UPDATE SKIP LOCKED;

-- The clock is clock_timestamp(), not now(): the queue rank is (queued_at, id) and must follow lock order.
-- name: InsertLab :one
INSERT INTO machines (org_id, learner_id, kind, item_id, state, runner_id, step, from_pool, queued_at, assigned_at, expires_at)
VALUES (@org_id, @learner_id, 'lab', @item_id, @state::text, sqlc.narg('runner_id'),
        CASE WHEN @from_pool::boolean THEN 'boot' END, @from_pool::boolean, clock_timestamp(),
        CASE WHEN @state::text = 'preparing' THEN clock_timestamp() END,
        clock_timestamp() + CASE WHEN @state::text = 'preparing' THEN interval '10 minutes' ELSE interval '30 minutes' END)
RETURNING id;

-- R19: the pool row ends absorbed with its ids cleared first; the learner's row then takes them.
-- name: EndAbsorbedMachine :exec
UPDATE machines SET state = 'destroyed', end_reason = 'absorbed', ended_at = clock_timestamp(),
    runner_id = NULL, instance_id = NULL, private_ip = NULL, updated_at = now()
WHERE id = $1;

-- name: MoveInstanceToLab :exec
UPDATE machines SET runner_id = @runner_id, instance_id = @instance_id, private_ip = @private_ip, updated_at = now()
WHERE id = @id;

-- R10: the key goes on the calling token only.
-- name: StoreCLIKey :exec
UPDATE cli_tokens SET ssh_public_key = @key, updated_at = now()
WHERE id = @id AND learner_id = @learner_id AND revoked_at IS NULL;

-- The lab object's columns; the queue position is the rank by (queued_at, id) among queued lab rows.
-- name: GetLabView :one
SELECT m.id, m.item_id, coalesce(i.title, '')::text AS item_title, m.state, m.step, m.from_pool, m.key_authorized,
       m.created_at, m.ready_at, m.expires_at, m.ended_at, m.end_reason, m.runner_id, m.last_activity_at, m.quota_ends_at,
       coalesce(CASE WHEN m.state = 'queued' THEN
            (SELECT count(*) FROM machines q WHERE q.kind = 'lab' AND q.state = 'queued' AND (q.queued_at, q.id) <= (m.queued_at, m.id))
        END, 0)::bigint AS queue_position
FROM machines m
LEFT JOIN catalog_items i ON i.id = m.item_id
WHERE m.id = $1;

-- The learner's current lab (design 3.11): the active row, a stopping one while nothing is active, else
-- the newest ended or failed row of the last 10 minutes, so H1 can draw the outcome.
-- name: GetCurrentLabID :one
SELECT id FROM machines
WHERE learner_id = $1 AND kind = 'lab'
  AND (state IN ('queued', 'preparing', 'ready', 'running', 'paused', 'stopping', 'checking')
       OR ended_at > clock_timestamp() - interval '10 minutes')
ORDER BY (ended_at IS NULL) DESC, (state = 'stopping') ASC, created_at DESC, id DESC
LIMIT 1;

-- DELETE /v1/labs/current (design 3.11). One guarded update on the caller's own active row (the one-active index
-- allows one): a queued row holds no instance and ends at once, destroyed with its ended_at (R20); any other
-- active row goes to stopping and the worker destroys it. Takes no class 4 lock: it only moves one row out of
-- the counted states or from queued to ended, never into one. It frees the lease, so a worker that holds the
-- row for a step does not delay the destroy by the rest of its 3 minutes.
-- name: CancelActiveLab :one
UPDATE machines SET
    state = CASE WHEN state = 'queued' THEN 'destroyed' ELSE 'stopping' END,
    ended_at = CASE WHEN state = 'queued' THEN clock_timestamp() END,
    end_reason = 'canceled', lease_until = NULL, updated_at = now()
WHERE learner_id = $1 AND kind = 'lab' AND state IN ('queued', 'preparing', 'ready', 'running', 'paused')
RETURNING id, item_id, state, queued_at;

-- A repeat cancel finds the row already on its way out and changes nothing.
-- name: GetLeavingLabID :one
SELECT id FROM machines
WHERE learner_id = $1 AND kind = 'lab' AND state IN ('stopping', 'checking')
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- The learners queued behind a canceled row: their position moved.
-- name: ListQueuedBehind :many
SELECT id, learner_id FROM machines
WHERE kind = 'lab' AND state = 'queued' AND (queued_at, id) > (@queued_at::timestamptz, @id::uuid)
ORDER BY queued_at, id;
