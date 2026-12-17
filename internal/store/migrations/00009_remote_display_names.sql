-- +goose Up
-- A remote person's display name ends with their server, so people with the
-- same name on two servers can be told apart wherever names show.
UPDATE  principals
SET     display_name = display_name || ' (' || SUBSTRING(username FROM '@([^@]*)$') || ')'
WHERE   peer_id IS NOT NULL
        AND display_name NOT LIKE '% (' || SUBSTRING(username FROM '@([^@]*)$') || ')';
