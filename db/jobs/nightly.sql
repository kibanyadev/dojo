-- The nightly job (design 3.7): runs as the migration role, which owns the tables.
\set ON_ERROR_STOP on
SELECT prune_telemetry() AS telemetry_events_deleted \gset
\echo prune: telemetry_events deleted :telemetry_events_deleted
SELECT prune_admin_audit() AS admin_audit_deleted \gset
\echo prune: admin_audit deleted :admin_audit_deleted
SELECT prune_events() AS events_deleted \gset
\echo prune: events deleted :events_deleted
SELECT prune_pending_commits() AS pending_commits_deleted \gset
\echo prune: pending_commits deleted :pending_commits_deleted
SELECT prune_ai_reviews() AS ai_reviews_deleted \gset
\echo prune: ai_reviews deleted :ai_reviews_deleted
SELECT prune_machines() AS machines_deleted \gset
\echo prune: machines deleted :machines_deleted
SELECT prune_hosted_sessions() AS hosted_sessions_deleted \gset
\echo prune: hosted_sessions deleted :hosted_sessions_deleted
SELECT prune_exam_tombstones() AS exam_tombstones_deleted \gset
\echo prune: exam_tombstones deleted :exam_tombstones_deleted
SELECT prune_teardown_jobs() AS teardown_jobs_deleted \gset
\echo prune: teardown_jobs deleted :teardown_jobs_deleted
