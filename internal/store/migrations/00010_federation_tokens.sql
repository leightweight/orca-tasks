-- +goose Up
-- Every server now connects to another with a federation token, not only a
-- local server to its public one. A token's name applies only if a local
-- server uses it, and is empty when the local server should pick its own.
ALTER TABLE host_invites
    RENAME TO   federation_tokens;

ALTER TABLE federation_tokens
    ALTER COLUMN    name    DROP NOT NULL;

ALTER INDEX host_invites_peer RENAME TO federation_tokens_peer;

ALTER INDEX host_invites_creator RENAME TO federation_tokens_creator;
