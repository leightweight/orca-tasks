-- +goose Up
-- A pending change is a comment or edit made on a replica while its home
-- couldn't be reached. The replica doesn't apply it to its copy: it shows it
-- as waiting, sends it when the home answers, and applies the home's answer.
-- A guest's comment has its share instead of a principal.
ALTER TABLE pending_changes
     DROP COLUMN    revert
    ,ALTER COLUMN   principal_id    DROP NOT NULL
    ,ADD COLUMN     share_id        BIGINT
                                    REFERENCES shares (id)
                                    ON DELETE CASCADE
    ,ADD COLUMN     kind            TEXT
                                    NOT NULL
                                    CHECK (kind IN ('comment', 'edit'))
    ,ADD            CHECK (num_nonnulls(principal_id, share_id) = 1);

CREATE INDEX pending_changes_share ON pending_changes(share_id) WHERE share_id IS NOT NULL;

-- A home finds a change it already applied by the activity that made it, so
-- a replica's retry doesn't apply it twice.
CREATE INDEX project_log_origin ON project_log(project_id, origin) WHERE origin IS NOT NULL;
