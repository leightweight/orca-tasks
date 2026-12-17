-- +goose Up
-- A replica whose project moved to a server it doesn't trust stops following,
-- and keeps its copy read-only.
ALTER TABLE projects
     DROP CONSTRAINT    projects_detached_reason_check
    ,ADD CONSTRAINT     projects_detached_reason_check  CHECK (detached_reason IN ('removed', 'deleted', 'moved'));
