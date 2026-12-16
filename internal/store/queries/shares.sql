-- name: InsertShare :one
INSERT INTO shares
    (project_id
    ,issue_id
    ,creator_id
    ,name
    ,expires_at
    ,created_at)
VALUES
    (@project_id
    ,@issue_id
    ,@creator_id
    ,@name
    ,sqlc.narg(expires_at)
    ,@created_at)
RETURNING
    *;

-- name: ListShares :many
-- An issue's shares that haven't been revoked, with who made each. The caller
-- has already found the issue among those it can see.
SELECT   sqlc.embed(s)
        ,u.display_name                     AS  creator_name
        ,COALESCE(u.owner_id, u.id)::BIGINT AS  creator_account
FROM        shares      s
INNER JOIN  memberships m   ON  m.id = s.creator_id
INNER JOIN  principals  u   ON  u.id = m.principal_id
WHERE   s.issue_id = @issue_id
        AND s.revoked_at IS NULL
ORDER BY s.created_at
        ,s.id;

-- name: GetShare :one
-- A share with its issue and the key its creator sees the project under, for
-- the guest page. The caller checks that the share is still valid.
SELECT   sqlc.embed(s)
        ,sqlc.embed(i)
        ,m.key  AS  project_key
FROM        shares      s
INNER JOIN  issues      i   ON  i.id = s.issue_id
INNER JOIN  memberships m   ON  m.id = s.creator_id
WHERE   s.id = @id;

-- name: NewShareGeneration :one
-- Replaces a share's link: the old link's token no longer matches.
UPDATE  shares
SET     generation = generation + 1
WHERE   id = @id
        AND revoked_at IS NULL
RETURNING
    generation;

-- name: RevokeShare :exec
UPDATE  shares
SET     revoked_at = @revoked_at::TIMESTAMPTZ
WHERE   id = @id
        AND revoked_at IS NULL;

-- name: TouchShare :exec
-- Records a guest's visit, at most once a minute, to keep writes down.
UPDATE  shares
SET     last_used_at = @now::TIMESTAMPTZ
WHERE   id = @id
        AND (
            last_used_at IS NULL
            OR  last_used_at + INTERVAL '1 minute' <= @now::TIMESTAMPTZ
        );

-- name: InsertGuestComment :one
INSERT INTO comments
    (project_id
    ,issue_id
    ,share_id
    ,body)
VALUES
    (@project_id
    ,@issue_id
    ,@share_id::BIGINT
    ,@body)
RETURNING
    *;

-- name: AttachmentIssue :one
-- The issue an attachment belongs to, for checking a guest's share.
SELECT  issue_id
FROM    attachments
WHERE   id = @id;
