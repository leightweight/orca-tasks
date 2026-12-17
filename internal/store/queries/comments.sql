-- name: InsertComment :one
INSERT INTO comments
    (project_id
    ,issue_id
    ,author_id
    ,body
    ,object_url)
VALUES
    (@project_id
    ,@issue_id
    ,@author_id::BIGINT
    ,@body
    ,sqlc.narg(object_url))
RETURNING
    *;

-- name: ListComments :many
-- An issue's comments with their authors. A guest's comment has its share's
-- name, marked as a guest, and a username no account can have. A replica
-- names the guest of a comment whose share it doesn't have.
SELECT   sqlc.embed(c)
        ,COALESCE(u.username, 'share:' || s.id, 'guest:' || c.guest_name)::TEXT                                                                                                                                                     AS  author_username
        ,COALESCE(u.display_name, s.name || ' (Guest)', c.guest_name || ' (Guest)')::TEXT                                                                                                                                           AS  author_name
        ,COALESCE(u.email, '')::TEXT                                                                                                                                                                                                AS  author_email
        ,(CASE WHEN c.author_id IS NOT NULL THEN m.removed_at IS NULL AND u.disabled_at IS NULL WHEN c.share_id IS NOT NULL THEN s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > NOW()) ELSE FALSE END)::BOOLEAN   AS  author_active
        ,(c.author_id IS NULL)::BOOLEAN                                                                                                                                                                                             AS  author_guest
FROM        comments    c
LEFT JOIN   memberships m   ON  m.id = c.author_id
LEFT JOIN   principals  u   ON  u.id = m.principal_id
LEFT JOIN   shares      s   ON  s.id = c.share_id
WHERE   c.issue_id = @issue_id
ORDER BY c.created_at
        ,c.id;
