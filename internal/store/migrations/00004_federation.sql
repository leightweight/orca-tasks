-- +goose Up
-- The server's federation settings and signing key. There is one row, made
-- the first time the server starts after this migration. A local server
-- that connected to a public one has that server's URL and the name it gave
-- this one; its users are name@local_name there.
CREATE TABLE federation (
     id             INTEGER                 PRIMARY KEY
                                            CHECK (id = 1)
    ,enabled        BOOLEAN     NOT NULL    DEFAULT FALSE
    ,public_key     BYTEA       NOT NULL
    ,private_key    BYTEA       NOT NULL
    ,local_name     TEXT
    ,host_url       TEXT
    ,created_at     TIMESTAMPTZ NOT NULL    DEFAULT NOW()

    ,CHECK ((local_name IS NULL) = (host_url IS NULL))
);

-- Other servers this one approved with a federation token. A server peer is
-- known by its host. A local peer is a serve --local server known by its
-- name, whose base URL is under the public server it connected to, at
-- /federation/local/{name}. Removing a peer keeps its row, so the principals
-- and replicas that came from it keep their author and home, and approving
-- it again restores it.
CREATE TABLE peers (
     id                 BIGINT                  GENERATED ALWAYS AS IDENTITY
                                                PRIMARY KEY
    ,kind               TEXT        NOT NULL    CHECK (kind IN ('server', 'local'))
    ,host               TEXT        NOT NULL    UNIQUE
    ,base_url           TEXT        NOT NULL    UNIQUE
    ,public_key         BYTEA       NOT NULL
    ,created_at         TIMESTAMPTZ NOT NULL    DEFAULT NOW()
    ,last_contact_at    TIMESTAMPTZ
    ,removed_at         TIMESTAMPTZ
);

-- One-time codes a site administrator makes so another server can connect.
-- Only the code's hash is kept. name is for a local server that uses it, and
-- is empty when the local server should pick its own.
CREATE TABLE federation_tokens (
     id         BIGINT                  GENERATED ALWAYS AS IDENTITY
                                        PRIMARY KEY
    ,name       TEXT
    ,code_hash  BYTEA       NOT NULL    UNIQUE
    ,created_by BIGINT      NOT NULL    REFERENCES principals (id)
    ,created_at TIMESTAMPTZ NOT NULL    DEFAULT NOW()
    ,expires_at TIMESTAMPTZ NOT NULL
    ,used_at    TIMESTAMPTZ
    ,peer_id    BIGINT                  REFERENCES peers (id)
                                        ON DELETE CASCADE

    ,CHECK ((used_at IS NULL) = (peer_id IS NULL))
);

CREATE INDEX federation_tokens_peer ON federation_tokens(peer_id) WHERE peer_id IS NOT NULL;

CREATE INDEX federation_tokens_creator ON federation_tokens(created_by);

-- A remote principal lives on a peer. It has no password, so it can't sign
-- in, and its username is name@host.
ALTER TABLE principals
     ADD COLUMN peer_id     BIGINT
                            REFERENCES peers (id)
    ,ADD COLUMN actor_url   TEXT
                            UNIQUE
    ,ADD        CHECK (peer_id IS NULL OR (password_hash IS NULL AND actor_url IS NOT NULL));

CREATE INDEX principals_peer ON principals(peer_id) WHERE peer_id IS NOT NULL;

-- A replica has its home's peer and the project's actor URL there. log_seq
-- is the last sequence number the home gave out, or the last one a replica
-- applied. A replica stops following its home when its member is removed,
-- the home deletes the project, or the project moves to a server it doesn't
-- trust, and keeps its copy read-only. A mirror is a replica a local server
-- asked its public server to keep, whether or not anyone there is a member.
-- A project that moved here keeps its URL at the old home and the change it
-- took over at, so the old home can ask again if it never heard the answer.
-- A move whose answer was lost, after which the old home took changes, leaves
-- the project with two homes; each then knows the other's project as
-- split_with, until the old home's administrators settle it. moving_to is the
-- server the old home last tried to move the project to, the only one it
-- believes a split from.
ALTER TABLE projects
     ADD COLUMN home_peer_id    BIGINT
                                REFERENCES peers (id)
    ,ADD COLUMN home_url        TEXT
                                UNIQUE
    ,ADD COLUMN log_seq         BIGINT
                                NOT NULL
                                DEFAULT 0
    ,ADD COLUMN detached_at     TIMESTAMPTZ
    ,ADD COLUMN detached_reason TEXT
                                CHECK (detached_reason IN ('removed', 'deleted', 'moved'))
    ,ADD COLUMN mirror          BOOLEAN
                                NOT NULL
                                DEFAULT FALSE
    ,ADD COLUMN moved_from      TEXT
                                UNIQUE
    ,ADD COLUMN moved_at_seq    BIGINT
    ,ADD COLUMN split_with      TEXT
    ,ADD COLUMN split_peer_id   BIGINT
                                REFERENCES peers (id)
    ,ADD COLUMN moving_to       BIGINT
                                REFERENCES peers (id)
    ,ADD        CHECK ((home_peer_id IS NULL) = (home_url IS NULL))
    ,ADD        CHECK ((moved_from IS NULL) = (moved_at_seq IS NULL))
    ,ADD        CHECK ((split_with IS NULL) = (split_peer_id IS NULL))
    ,ADD        CHECK ((detached_at IS NULL) = (detached_reason IS NULL));

CREATE INDEX projects_home_peer ON projects(home_peer_id) WHERE home_peer_id IS NOT NULL;

-- On a home, every change to a federated project, in the order it happened.
-- It is the project's outbox. origin is the ID of the activity a replica
-- sent, so the replica can match the change to its pending copy.
CREATE TABLE project_log (
     project_id BIGINT      NOT NULL    REFERENCES projects (id)
                                        ON DELETE CASCADE
    ,seq        BIGINT      NOT NULL
    ,origin     TEXT
    ,event      JSONB       NOT NULL
    ,created_at TIMESTAMPTZ NOT NULL    DEFAULT NOW()

    ,PRIMARY KEY (project_id, seq)
);

-- A home finds a change it already applied by the activity that made it, so
-- a replica's retry doesn't apply it twice.
CREATE INDEX project_log_origin ON project_log(project_id, origin) WHERE origin IS NOT NULL;

-- On a home, the servers that keep a replica of a project, and the last
-- sequence number each one has received. A mirror keeps following without
-- any members.
CREATE TABLE project_followers (
     project_id     BIGINT      NOT NULL    REFERENCES projects (id)
                                            ON DELETE CASCADE
    ,peer_id        BIGINT      NOT NULL    REFERENCES peers (id)
                                            ON DELETE CASCADE
    ,delivered_seq  BIGINT      NOT NULL    DEFAULT 0
    ,mirror         BOOLEAN     NOT NULL    DEFAULT FALSE
    ,created_at     TIMESTAMPTZ NOT NULL    DEFAULT NOW()

    ,PRIMARY KEY (project_id, peer_id)
);

CREATE INDEX project_followers_peer ON project_followers(peer_id);

-- Invitations to projects on other servers. A home keeps the ones it sent,
-- to check the answer. A replica keeps the ones its users received, until
-- they answer.
CREATE TABLE federation_invites (
     id             BIGINT                  GENERATED ALWAYS AS IDENTITY
                                            PRIMARY KEY
    ,direction      TEXT        NOT NULL    CHECK (direction IN ('sent', 'received'))
    ,activity_id    TEXT        NOT NULL    UNIQUE
    ,peer_id        BIGINT      NOT NULL    REFERENCES peers (id)
                                            ON DELETE CASCADE
    ,principal_id   BIGINT      NOT NULL    REFERENCES principals (id)
    ,project_id     BIGINT                  REFERENCES projects (id)
                                            ON DELETE CASCADE
    ,project_url    TEXT        NOT NULL
    ,project_key    TEXT        NOT NULL
    ,project_name   TEXT        NOT NULL
    ,inviter        TEXT        NOT NULL
    ,role           TEXT        NOT NULL    CHECK (role IN ('admin', 'member'))
    ,created_at     TIMESTAMPTZ NOT NULL    DEFAULT NOW()
    ,answered_at    TIMESTAMPTZ

    ,CHECK ((direction = 'sent') = (project_id IS NOT NULL))
);

CREATE INDEX federation_invites_peer ON federation_invites(peer_id);

CREATE INDEX federation_invites_principal ON federation_invites(principal_id) WHERE answered_at IS NULL;

CREATE INDEX federation_invites_project ON federation_invites(project_id) WHERE project_id IS NOT NULL;

-- On a replica, a new issue, comment, or edit made while its home couldn't
-- be reached. The replica doesn't apply it to its copy: it shows it as
-- waiting, sends it when the home answers, and applies the home's answer. A
-- guest's comment has its share instead of a principal.
CREATE TABLE pending_changes (
     id                 BIGINT                  GENERATED ALWAYS AS IDENTITY
                                                PRIMARY KEY
    ,activity_id        TEXT        NOT NULL    UNIQUE
    ,project_id         BIGINT      NOT NULL    REFERENCES projects (id)
                                                ON DELETE CASCADE
    ,issue_id           BIGINT
    ,principal_id       BIGINT                  REFERENCES principals (id)
    ,share_id           BIGINT                  REFERENCES shares (id)
                                                ON DELETE CASCADE
    ,kind               TEXT        NOT NULL    CHECK (kind IN ('comment', 'edit', 'issue'))
    ,activity           JSONB       NOT NULL
    ,state              TEXT        NOT NULL    DEFAULT 'pending'
                                                CHECK (state IN ('pending', 'rejected'))
    ,reason             TEXT
    ,attempts           INTEGER     NOT NULL    DEFAULT 0
    ,next_attempt_at    TIMESTAMPTZ NOT NULL    DEFAULT NOW()
    ,expires_at         TIMESTAMPTZ NOT NULL
    ,created_at         TIMESTAMPTZ NOT NULL    DEFAULT NOW()

    ,CHECK (num_nonnulls(principal_id, share_id) = 1)
    ,FOREIGN KEY (project_id, issue_id)
     REFERENCES issues (project_id, id)
     ON DELETE CASCADE
);

CREATE INDEX pending_changes_due ON pending_changes(next_attempt_at) WHERE state = 'pending';

CREATE INDEX pending_changes_project ON pending_changes(project_id);

CREATE INDEX pending_changes_issue ON pending_changes(issue_id) WHERE issue_id IS NOT NULL;

CREATE INDEX pending_changes_principal ON pending_changes(principal_id);

CREATE INDEX pending_changes_share ON pending_changes(share_id) WHERE share_id IS NOT NULL;

-- A comment's object URL names it across servers. A guest's comment that
-- arrived from another server names the guest, since the share is there.
ALTER TABLE comments
     ADD COLUMN         object_url      TEXT
                                        UNIQUE
    ,ADD COLUMN         guest_name      TEXT
    ,DROP CONSTRAINT    comments_check
    ,ADD                CHECK (num_nonnulls(author_id, share_id, guest_name) = 1);

ALTER TABLE issue_history
     ADD COLUMN         guest_name          TEXT
    ,DROP CONSTRAINT    issue_history_check
    ,ADD                CHECK (num_nonnulls(actor_id, share_id, guest_name) = 1);

-- An attachment that arrived from another server keeps its URL there, to
-- download the file and to rewrite links to it. A download that failed waits
-- before the next try, so it doesn't hold up newer ones.
ALTER TABLE attachments
     ADD COLUMN object_url      TEXT
                                UNIQUE
    ,ADD COLUMN fetched_at      TIMESTAMPTZ
    ,ADD COLUMN fetch_failed_at TIMESTAMPTZ;

CREATE INDEX attachments_unfetched ON attachments(id) WHERE object_url IS NOT NULL AND fetched_at IS NULL;

-- A share on a replica names the share on the home it copies. A share on
-- its home has none, since its URL comes from its ID.
ALTER TABLE shares
    ADD COLUMN  object_url  TEXT
                            UNIQUE;
