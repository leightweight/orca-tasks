-- +goose Up
-- A new issue made on a replica while its home couldn't be reached waits too.
-- It has no number until the home gives it one, so it has no issue here yet.
ALTER TABLE pending_changes
     DROP CONSTRAINT    pending_changes_kind_check
    ,ADD CONSTRAINT     pending_changes_kind_check  CHECK (kind IN ('comment', 'edit', 'issue'));
