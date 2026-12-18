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
-- A share with its issue, the key its creator sees the project under, and the
-- issue's people, for the guest page. The caller checks that the share is
-- still valid.
SELECT   sqlc.embed(s)
        ,sqlc.embed(i)
        ,m.key          AS  project_key
        ,r.display_name AS  reporter_name
        ,a.display_name AS  assignee_name
FROM        shares      s
INNER JOIN  issues      i   ON  i.id = s.issue_id
INNER JOIN  memberships m   ON  m.id = s.creator_id
INNER JOIN  memberships rm  ON  rm.id = i.reporter_id
INNER JOIN  principals  r   ON  r.id = rm.principal_id
LEFT JOIN   memberships am  ON  am.id = i.assignee_id
LEFT JOIN   principals  a   ON  a.id = am.principal_id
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
-- A guest's comment. One a guest made on a replica has the replica's URL
-- for it.
INSERT INTO comments
    (project_id
    ,issue_id
    ,share_id
    ,body
    ,object_url)
VALUES
    (@project_id
    ,@issue_id
    ,@share_id::BIGINT
    ,@body
    ,sqlc.narg(object_url))
RETURNING
    *;

-- name: GetAttachment :one
-- An attachment by ID, for checking whether a guest's share covers it.
SELECT  *
FROM    attachments
WHERE   id = @id;

-- name: GetShareByID :one
SELECT  *
FROM    shares
WHERE   id = @id;

-- name: ShareIDByPublicID :one
SELECT  id
FROM    shares
WHERE   public_id = @public_id;
