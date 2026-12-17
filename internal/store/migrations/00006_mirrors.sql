-- +goose Up
-- On a public server, a mirror is a copy of a local server's project that
-- the local server asked it to keep, whether or not anyone here is a member.
-- It keeps following its home when the last member here leaves.
ALTER TABLE projects
    ADD COLUMN  mirror  BOOLEAN
                        NOT NULL
                        DEFAULT FALSE;

-- On a local server, the follower that keeps a mirror of the project. It
-- keeps following without any members.
ALTER TABLE project_followers
    ADD COLUMN  mirror  BOOLEAN
                        NOT NULL
                        DEFAULT FALSE;
