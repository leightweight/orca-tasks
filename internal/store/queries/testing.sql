-- Queries only tests use, kept apart from the ones the server runs.
-- name: LockWaiters :one
-- How many of this database's sessions wait for a lock, so a test can tell
-- when a change waits for a project that is moving. Postgres has no
-- notification for a lock wait, so the test polls this.
SELECT  COUNT(*)
FROM    pg_catalog.pg_stat_activity
WHERE   datname = current_database()
        AND wait_event_type = 'Lock';
