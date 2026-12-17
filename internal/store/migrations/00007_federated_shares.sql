-- +goose Up
-- A share on a replica names the share on the home it copies. A share on
-- its home has none, since its URL comes from its ID.
ALTER TABLE shares
    ADD COLUMN  object_url  TEXT
                            UNIQUE;
