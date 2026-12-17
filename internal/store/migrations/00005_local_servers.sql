-- +goose Up
-- Every peer has a base URL. A local peer's is under this server's, at
-- /federation/local/{name}, because this server passes requests to it over
-- the WebSocket the local server keeps open.
ALTER TABLE peers
     DROP CONSTRAINT    peers_check
    ,ALTER COLUMN       base_url    SET NOT NULL
    ,ADD                UNIQUE (base_url);

-- One-time codes a site administrator makes so a serve --local server can
-- connect. The code names the local server, and only its hash is kept.
CREATE TABLE host_invites (
     id         BIGINT                  GENERATED ALWAYS AS IDENTITY
                                        PRIMARY KEY
    ,name       TEXT        NOT NULL
    ,code_hash  BYTEA       NOT NULL    UNIQUE
    ,created_by BIGINT      NOT NULL    REFERENCES principals (id)
    ,created_at TIMESTAMPTZ NOT NULL    DEFAULT NOW()
    ,expires_at TIMESTAMPTZ NOT NULL
    ,used_at    TIMESTAMPTZ
    ,peer_id    BIGINT                  REFERENCES peers (id)
                                        ON DELETE CASCADE

    ,CHECK ((used_at IS NULL) = (peer_id IS NULL))
);

CREATE INDEX host_invites_peer ON host_invites(peer_id) WHERE peer_id IS NOT NULL;

CREATE INDEX host_invites_creator ON host_invites(created_by);

-- On a local server, the public server it connected to and the name that
-- server gave it. Its users are name@local_name there.
ALTER TABLE federation
     ADD COLUMN local_name  TEXT
    ,ADD COLUMN host_url    TEXT
    ,ADD        CHECK ((local_name IS NULL) = (host_url IS NULL));
