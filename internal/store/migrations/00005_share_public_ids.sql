-- +goose Up
-- A share link names its share by a random ID rather than the share's row
-- ID, which counts every share the server ever made. The ID isn't secret: the
-- link's token is what lets a guest in. Links that used the row ID stop
-- working.
ALTER TABLE shares
    ADD COLUMN  public_id   TEXT
                            NOT NULL
                            UNIQUE
                            DEFAULT SUBSTR(REPLACE(gen_random_uuid()::TEXT, '-', ''), 1, 16);
