-- Exam preflight (design 3.13, PR 10). exam_variants is read by its dojo_api columns only: never SELECT * on it.

-- name: GetExamRole :one
SELECT id, org_id, slug, title, has_exam, advanced FROM roles WHERE slug = @slug AND org_id = @org_id;

-- name: GetExamDef :one
SELECT catalog_version, duration_s, pause_s, pass_items, test_out, parts FROM exam_defs WHERE role_id = $1;

-- name: ListExamItems :many
SELECT code, kind, part, title FROM exam_items WHERE role_id = $1 ORDER BY position;

-- R49: a retired variant is never drawn, so the exam is ready only while one is live.
-- name: CountLiveExamVariants :one
SELECT count(*)::bigint FROM exam_variants WHERE role_id = $1 AND retired_at IS NULL;

-- R60: every ticket of the role, revisit counting as passed.
-- name: CountTicketsLeft :one
SELECT count(*)::bigint FROM catalog_items i
WHERE i.role_id = @role_id AND i.kind = 'ticket'
  AND NOT EXISTS (SELECT 1 FROM ticket_progress p
                  WHERE p.learner_id = @learner_id AND p.item_id = i.id AND p.state IN ('passed', 'revisit'));

-- name: HasRolePass :one
SELECT EXISTS (SELECT 1 FROM role_passes WHERE learner_id = $1 AND role_id = $2);

-- The learner's open attempt (the partial unique index allows one).
-- name: GetOpenExamAttempt :one
SELECT a.id, a.state, r.slug AS role_slug
FROM exam_attempts a JOIN roles r ON r.id = a.role_id
WHERE a.learner_id = $1 AND a.state IN ('preflight', 'preparing', 'running', 'paused', 'submitted', 'grade_pending');

-- R60: the retry date of the learner's latest published attempt of the role.
-- name: GetLatestExamRetryAfter :one
SELECT retry_after FROM exam_attempts
WHERE learner_id = $1 AND role_id = $2 AND published_at IS NOT NULL
ORDER BY published_at DESC, id DESC
LIMIT 1;

-- R66: the later retry date of the tombstones left by a deleted learner of this GitHub id; none once elapsed.
-- name: GetExamTombstoneRetryAfter :one
SELECT max(retry_after)::timestamptz AS retry_after FROM exam_tombstones
WHERE github_id = $1 AND role_id = $2 AND retry_after > now();

-- The learner row is the first lock of every exam transaction (lock order learner, attempt, machine).
-- name: LockLearnerForExam :one
SELECT extra_time FROM learners WHERE id = $1 FOR UPDATE;

-- name: InsertExamAttempt :one
INSERT INTO exam_attempts (org_id, learner_id, role_id, test_out)
VALUES (@org_id, @learner_id, @role_id, @test_out)
RETURNING id;

-- The learner's current attempt (design 3.13): the open one, else the newest published, voided or lost one of
-- the last 7 days. Every column is the object's; the rubrics and the snapshot never leave the database here.
-- name: GetCurrentExamAttempt :one
SELECT a.id, a.state, a.test_out, a.preflight, a.time_factor::float8 AS time_factor, a.started_at, a.deadline,
       a.paused_at, a.pause_used, a.submitted_at, a.submit_reason, a.lost_at, a.created_at,
       r.slug AS role_slug, r.title AS role_title,
       coalesce((a.def_snapshot->>'pause_s')::int, d.pause_s, 0)::int AS pause_s
FROM exam_attempts a
JOIN roles r ON r.id = a.role_id
LEFT JOIN exam_defs d ON d.role_id = a.role_id
WHERE a.learner_id = $1
  AND (a.state IN ('preflight', 'preparing', 'running', 'paused', 'submitted', 'grade_pending')
       OR a.state = 'appealed'
       OR (a.state IN ('published', 'voided', 'lost')
           AND coalesce(a.published_at, a.voided_at, a.lost_at) > clock_timestamp() - interval '7 days'))
ORDER BY (a.state IN ('preflight', 'preparing', 'running', 'paused', 'submitted', 'grade_pending')) DESC, a.created_at DESC, a.id DESC
LIMIT 1;

-- Locks the open attempt (after the learner row, before any machine row).
-- name: LockOpenExamAttempt :one
SELECT id, state FROM exam_attempts
WHERE learner_id = $1 AND state IN ('preflight', 'preparing', 'running', 'paused', 'submitted', 'grade_pending')
FOR UPDATE;

-- name: SetExamPreflight :exec
UPDATE exam_attempts SET preflight = @preflight, updated_at = now() WHERE id = @id;

-- R50: a canceled preparing attempt goes back to preflight first, then is deleted (the guard allows both).
-- name: SetExamAttemptPreflightState :exec
UPDATE exam_attempts SET state = 'preflight', updated_at = now() WHERE id = $1;

-- name: DeleteExamAttempt :exec
DELETE FROM exam_attempts WHERE id = $1;

-- R50: the attempt's live machine goes to stopping with canceled, and the worker destroys it.
-- name: StopExamMachineCanceled :exec
UPDATE machines SET state = 'stopping', end_reason = 'canceled', lease_until = NULL, updated_at = now()
WHERE attempt_id = $1 AND state IN ('preparing', 'ready', 'running');

-- The preflight line exam_slot (R51): the same counts as admission, read without the class 4 lock.
-- name: CountUsableWarmExam :one
SELECT count(*)::bigint FROM machines WHERE kind = 'exam' AND state = 'warm' AND expires_at > clock_timestamp();

-- Start (design 3.13, PR 11). The open attempt, locked: the first of the attempt-then-machine lock order.
-- name: LockOpenExamAttemptDetail :one
SELECT a.id, a.state, a.role_id, a.test_out, a.variant_id, r.slug AS role_slug
FROM exam_attempts a JOIN roles r ON r.id = a.role_id
WHERE a.learner_id = $1 AND a.state IN ('preflight', 'preparing', 'running', 'paused', 'submitted', 'grade_pending')
FOR UPDATE OF a;

-- R49: the variant not taken by this learner, else the one taken longest ago, ties at random. An attempt with a
-- variant_id counts as taken whatever its state (a lost one included). Columns by name: never the rubrics.
-- name: DrawExamVariant :one
SELECT v.id, v.catalog_version, v.parts, v.defend, v.bundle_key, v.bundle_sha256, v.bundle_bytes
FROM exam_variants v
WHERE v.role_id = @role_id AND v.retired_at IS NULL
ORDER BY (SELECT max(a.created_at) FROM exam_attempts a WHERE a.learner_id = @learner_id AND a.variant_id = v.id) ASC NULLS FIRST,
         random()
LIMIT 1;

-- R67: the first Start writes the variant and its snapshot with the move to preparing; the guard allows it once.
-- time_factor is copied from the learner's extra_time at this Start (R54).
-- name: StartExamAttemptFirst :exec
UPDATE exam_attempts SET state = 'preparing', variant_id = @variant_id, def_snapshot = @def_snapshot, def_version = @def_version,
    time_factor = CASE WHEN @extra_time::boolean THEN 1.5 ELSE 1.0 END, updated_at = now()
WHERE id = @id AND state = 'preflight';

-- An attempt sent back to preflight (R50) keeps its variant and snapshot: the next Start only moves it on.
-- name: StartExamAttemptAgain :exec
UPDATE exam_attempts SET state = 'preparing', time_factor = CASE WHEN @extra_time::boolean THEN 1.5 ELSE 1.0 END, updated_at = now()
WHERE id = @id AND state = 'preflight';

-- The attempt's previous machine still holds its slot until its destroy (unique index machines_one_per_attempt_idx).
-- name: ExamAttemptHoldsMachine :one
SELECT EXISTS (SELECT 1 FROM machines WHERE attempt_id = $1 AND state IN ('preparing', 'ready', 'running', 'paused', 'stopping'));

-- R51: an exam is never queued, so its row is preparing at once with a fresh runner id and ten minutes to get ready.
-- name: InsertExamMachine :one
INSERT INTO machines (org_id, learner_id, kind, attempt_id, state, runner_id, assigned_at, expires_at)
VALUES (@org_id, @learner_id, 'exam', @attempt_id, 'preparing', @runner_id, clock_timestamp(), clock_timestamp() + interval '10 minutes')
RETURNING id;

-- R52: the oldest usable warm exam row (its expires_at still ahead); a row another transaction holds is skipped.
-- name: ClaimWarmExam :one
SELECT id, runner_id, instance_id, private_ip FROM machines
WHERE kind = 'exam' AND learner_id IS NULL AND state = 'warm' AND expires_at > clock_timestamp()
ORDER BY ready_at, id
LIMIT 1
FOR UPDATE SKIP LOCKED;

-- R52: an absorbed pool row is already booted, so the row starts at the setup of the snapshot's bundle (step boot);
-- its ids move in afterwards with MoveInstanceToLab.
-- name: InsertExamMachineFromPool :one
INSERT INTO machines (org_id, learner_id, kind, attempt_id, state, step, from_pool, assigned_at, expires_at)
VALUES (@org_id, @learner_id, 'exam', @attempt_id, 'preparing', 'boot', true, clock_timestamp(), clock_timestamp() + interval '10 minutes')
RETURNING id;

-- R61: a lab start is refused while an attempt holds the learner's one machine.
-- name: HasOpenExamMachineAttempt :one
SELECT EXISTS (SELECT 1 FROM exam_attempts WHERE learner_id = $1 AND state IN ('preparing', 'running', 'paused'));
