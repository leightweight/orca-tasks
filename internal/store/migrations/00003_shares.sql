-- +goose Up
CREATE TABLE shares (
     id             BIGINT                  GENERATED ALWAYS AS IDENTITY
                                            PRIMARY KEY
    ,project_id     BIGINT      NOT NULL
    ,issue_id       BIGINT      NOT NULL
    ,creator_id     BIGINT      NOT NULL
    ,name           TEXT        NOT NULL    CHECK (name != '')
    ,generation     INTEGER     NOT NULL    DEFAULT 1
    ,created_at     TIMESTAMPTZ NOT NULL    DEFAULT NOW()
    ,expires_at     TIMESTAMPTZ
    ,revoked_at     TIMESTAMPTZ
    ,last_used_at   TIMESTAMPTZ

    ,UNIQUE (issue_id, id)
    ,FOREIGN KEY (project_id, issue_id)
     REFERENCES issues (project_id, id)
     ON DELETE CASCADE
    ,FOREIGN KEY (project_id, creator_id)
     REFERENCES memberships (project_id, id)
     ON DELETE CASCADE
);

CREATE INDEX shares_creator ON shares(creator_id);

-- A guest's comment or history entry references the share instead of a
-- membership, and the share must belong to the same issue.
ALTER TABLE comments
     ALTER COLUMN   author_id   DROP NOT NULL
    ,ADD COLUMN     share_id    BIGINT
    ,ADD            FOREIGN KEY (issue_id, share_id)
                    REFERENCES shares (issue_id, id)
                    ON DELETE CASCADE
    ,ADD            CHECK (num_nonnulls(author_id, share_id) = 1);

CREATE INDEX comments_share ON comments(share_id) WHERE share_id IS NOT NULL;

ALTER TABLE issue_history
     ALTER COLUMN   actor_id    DROP NOT NULL
    ,ADD COLUMN     share_id    BIGINT
    ,ADD            FOREIGN KEY (issue_id, share_id)
                    REFERENCES shares (issue_id, id)
                    ON DELETE CASCADE
    ,ADD            CHECK (num_nonnulls(actor_id, share_id) = 1);

CREATE INDEX issue_history_share ON issue_history(share_id) WHERE share_id IS NOT NULL;
