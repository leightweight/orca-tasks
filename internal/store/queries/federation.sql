-- name: GetFederation :one
SELECT  *
FROM    federation
WHERE   id = 1;

-- name: InsertFederation :exec
-- Two replicas starting at once can both try, so the second one keeps the
-- first one's key.
INSERT INTO federation
    (id
    ,public_key
    ,private_key)
VALUES
    (1
    ,@public_key
    ,@private_key)
ON CONFLICT (id) DO NOTHING;

-- name: SetFederationEnabled :exec
UPDATE  federation
SET     enabled = @enabled
WHERE   id = 1;

-- name: ListPeers :many
SELECT   p.*
        ,(
            SELECT  COUNT(*)
            FROM    principals  pr
            WHERE   pr.peer_id = p.id
                    AND pr.kind = 'user'
         )::BIGINT  AS  users
FROM    peers   p
WHERE   p.removed_at IS NULL
ORDER BY p.host;

-- name: GetPeer :one
SELECT  *
FROM    peers
WHERE   id = @id;

-- name: GetPeerByHost :one
-- Only approved peers, so a removed one can't sign requests.
SELECT  *
FROM    peers
WHERE   host = LOWER(@host)
        AND removed_at IS NULL;

-- name: InsertPeer :one
INSERT INTO peers
    (kind
    ,host
    ,base_url
    ,public_key)
VALUES
    (@kind
    ,LOWER(@host)
    ,@base_url
    ,@public_key)
ON CONFLICT (host) DO
    UPDATE SET
         kind       = excluded.kind
        ,base_url   = excluded.base_url
        ,public_key = excluded.public_key
        ,removed_at = NULL
    WHERE   peers.removed_at IS NOT NULL
RETURNING
    *;

-- name: RemovePeer :exec
-- The row stays, so the principals and replicas that came from the peer keep
-- their author and home. Its replicas stop receiving changes.
UPDATE  peers
SET     removed_at = NOW()
WHERE   id = @id;

-- name: UnfollowPeer :exec
DELETE
FROM    project_followers
WHERE   peer_id = @peer_id;

-- name: TouchPeer :exec
UPDATE  peers
SET     last_contact_at = NOW()
WHERE   id = @id
        AND (
            last_contact_at IS NULL
            OR  last_contact_at < NOW() - INTERVAL '1 minute'
        );

-- name: GetPrincipalByActor :one
SELECT  *
FROM    principals
WHERE   actor_url = @actor_url;

-- name: UpsertRemoteUser :one
-- A remote user's display name can change on their server, so the latest one
-- wins.
INSERT INTO principals
    (kind
    ,username
    ,display_name
    ,peer_id
    ,actor_url)
VALUES
    ('user'
    ,@username
    ,@display_name
    ,@peer_id
    ,@actor_url)
ON CONFLICT (actor_url) DO
    UPDATE SET
        display_name = excluded.display_name
RETURNING
    *;

-- name: UpsertRemoteAgent :one
INSERT INTO principals
    (kind
    ,username
    ,display_name
    ,owner_id
    ,peer_id
    ,actor_url)
VALUES
    ('agent'
    ,@username
    ,@display_name
    ,@owner_id
    ,@peer_id
    ,@actor_url)
ON CONFLICT (actor_url) DO
    UPDATE SET
        display_name = excluded.display_name
RETURNING
    *;

-- name: AppendProjectLog :one
-- Logs a change to a project, if this server is its home and it is
-- federated: another server follows it, or ever did, or someone on another
-- server is a member, so a server that follows it again later gets what it
-- missed. The project's row lock orders the log the way the changes
-- happened. It also says whether the project is a replica now, which it can
-- become while the change waits for the lock, as it moves. Locking the row
-- to read that sees the latest version rather than the statement's snapshot.
WITH next AS (
        UPDATE  projects
        SET     log_seq = log_seq + 1
        WHERE   id = @project_id
                AND home_peer_id IS NULL
                AND (
                    log_seq > 0
                    OR  EXISTS (
                            SELECT  1
                            FROM    project_followers   f
                            WHERE   f.project_id = @project_id
                        )
                    OR  EXISTS (
                            SELECT  1
                            FROM        memberships m
                            INNER JOIN  principals  u   ON  u.id = m.principal_id
                            WHERE   m.project_id = @project_id
                                    AND m.removed_at IS NULL
                                    AND u.peer_id IS NOT NULL
                        )
                )
        RETURNING
            log_seq
    )
    ,logged AS (
        INSERT INTO project_log
            (project_id
            ,seq
            ,origin
            ,event)
        SELECT   @project_id
                ,next.log_seq
                ,sqlc.narg(origin)
                ,@event
        FROM    next
        RETURNING
            seq
    )
SELECT   (SELECT COUNT(*) FROM logged)::BIGINT  AS  logged
        ,COALESCE(
             (
                SELECT  p.home_peer_id IS NOT NULL
                FROM    projects    p
                WHERE   p.id = @project_id
                FOR SHARE
             )
            ,FALSE
         )::BOOLEAN                             AS  replica;

-- name: IssueState :one
SELECT   sqlc.embed(i)
        ,pi.number  AS  parent_number
FROM        issues  i
LEFT JOIN   issues  pi  ON  pi.id = i.parent_id
WHERE   i.id = @id;

-- name: GetIssue :one
SELECT  *
FROM    issues
WHERE   id = @id;

-- name: MembershipPeople :many
-- The people behind memberships, with an agent's owner, to name them in
-- activities.
SELECT   m.id                                   AS  membership_id
        ,m.role
        ,(m.removed_at IS NOT NULL)::BOOLEAN    AS  removed
        ,sqlc.embed(p)
        ,o.username                             AS  owner_username
        ,o.display_name                         AS  owner_display_name
        ,o.actor_url                            AS  owner_actor_url
FROM        memberships m
INNER JOIN  principals  p   ON  p.id = m.principal_id
LEFT JOIN   principals  o   ON  o.id = p.owner_id
WHERE   m.id = ANY(@ids::BIGINT[]);

-- name: ProjectMemberships :many
-- A project's user memberships, removed ones too, for a replica's snapshot.
-- Agents follow their owners, so they aren't listed.
SELECT  m.id
FROM        memberships m
INNER JOIN  principals  p   ON  p.id = m.principal_id
WHERE   m.project_id = @project_id
        AND p.kind = 'user';

-- name: AddFollower :exec
INSERT INTO project_followers
    (project_id
    ,peer_id)
VALUES
    (@project_id
    ,@peer_id)
ON CONFLICT (project_id, peer_id) DO NOTHING;

-- name: IsFollower :one
SELECT  EXISTS (
            SELECT  1
            FROM    project_followers
            WHERE   project_id = @project_id
                    AND peer_id = @peer_id
        );

-- name: ProjectLogAfter :many
SELECT  *
FROM    project_log
WHERE   project_id = @project_id
        AND seq > @after
ORDER BY seq
LIMIT   @max_entries;

-- name: FollowersBehind :many
-- The replicas that haven't received a project's latest changes, for every
-- project or for one, with where the project moved from, if it did. A
-- project split between two homes sends the other one nothing until the
-- split is settled.
SELECT   f.project_id
        ,f.peer_id
        ,f.delivered_seq
        ,pe.base_url
        ,pe.host
        ,p.moved_from
FROM        project_followers   f
INNER JOIN  projects            p   ON  p.id = f.project_id
INNER JOIN  peers               pe  ON  pe.id = f.peer_id
WHERE   f.delivered_seq < p.log_seq
        AND pe.removed_at IS NULL
        AND (
            p.split_peer_id IS NULL
            OR  p.split_peer_id != f.peer_id
        )
        AND (
            sqlc.narg(project_id)::BIGINT IS NULL
            OR  f.project_id = sqlc.narg(project_id)
        );

-- name: SetDelivered :exec
UPDATE  project_followers
SET     delivered_seq = GREATEST(delivered_seq, @seq)
WHERE   project_id = @project_id
        AND peer_id = @peer_id;

-- name: UnfollowIfNoMembers :exec
-- A replica stops receiving changes once it has no members left in the
-- project, unless it is a mirror.
DELETE
FROM    project_followers   f
WHERE   f.project_id = @project_id
        AND f.peer_id = @peer_id
        AND NOT f.mirror
        AND NOT EXISTS (
                SELECT  1
                FROM        memberships m
                INNER JOIN  principals  p   ON  p.id = m.principal_id
                WHERE   m.project_id = f.project_id
                        AND m.removed_at IS NULL
                        AND p.peer_id = f.peer_id
                        AND p.kind = 'user'
            );

-- name: ProjectFollowers :many
SELECT  pe.*
FROM        project_followers   f
INNER JOIN  peers               pe  ON  pe.id = f.peer_id
WHERE   f.project_id = @project_id
        AND pe.removed_at IS NULL;

-- name: SnapshotIssues :many
SELECT   sqlc.embed(i)
        ,pi.number  AS  parent_number
FROM        issues  i
LEFT JOIN   issues  pi  ON  pi.id = i.parent_id
WHERE   i.project_id = @project_id
ORDER BY i.number;

-- name: SnapshotComments :many
SELECT   sqlc.embed(c)
        ,i.number       AS  issue_number
        ,s.name         AS  share_name
        ,s.object_url   AS  share_object_url
FROM        comments    c
INNER JOIN  issues      i   ON  i.id = c.issue_id
LEFT JOIN   shares      s   ON  s.id = c.share_id
WHERE   c.project_id = @project_id
ORDER BY c.created_at
        ,c.id;

-- name: SnapshotHistory :many
SELECT   sqlc.embed(h)
        ,i.number   AS  issue_number
        ,s.name     AS  share_name
FROM        issue_history   h
INNER JOIN  issues          i   ON  i.id = h.issue_id
LEFT JOIN   shares          s   ON  s.id = h.share_id
WHERE   h.project_id = @project_id
ORDER BY h.created_at
        ,h.id;

-- name: SnapshotAttachments :many
SELECT   sqlc.embed(a)
        ,i.number   AS  issue_number
FROM        attachments a
INNER JOIN  issues      i   ON  i.id = a.issue_id
WHERE   a.project_id = @project_id
ORDER BY a.id;

-- name: GetProjectByHomeURL :one
SELECT  *
FROM    projects
WHERE   home_url = @home_url;

-- name: InsertReplica :one
INSERT INTO projects
    (key
    ,name
    ,home_peer_id
    ,home_url
    ,log_seq)
VALUES
    (@key
    ,@name
    ,@home_peer_id
    ,@home_url
    ,@log_seq)
RETURNING
    *;

-- name: LockReplica :one
-- Locks a replica while it applies changes, so two batches apply in order.
SELECT  *
FROM    projects
WHERE   id = @id
FOR UPDATE;

-- name: SetLogSeq :exec
UPDATE  projects
SET     log_seq = @log_seq
WHERE   id = @id;

-- name: DetachReplica :exec
UPDATE  projects
SET      detached_at        = COALESCE(detached_at, NOW())
        ,detached_reason    = COALESCE(detached_reason, @reason)
WHERE   id = @id;

-- name: EnsureMembership :one
-- The membership a principal has in a project, made removed if it has none,
-- for someone a replica learns about from their past work.
INSERT INTO memberships
    (project_id
    ,principal_id
    ,role
    ,key
    ,removed_at)
VALUES
    (@project_id
    ,@principal_id
    ,'member'
    ,@key
    ,NOW())
ON CONFLICT (project_id, principal_id) DO
    UPDATE SET
        project_id = excluded.project_id
RETURNING
    *;

-- name: ReplicaInsertIssue :one
INSERT INTO issues
    (project_id
    ,number
    ,summary
    ,description
    ,status_id
    ,type_id
    ,priority_id
    ,reporter_id
    ,assignee_id
    ,labels
    ,created_at
    ,updated_at)
VALUES
    (@project_id
    ,@number
    ,@summary
    ,@description
    ,@status_id
    ,@type_id
    ,@priority_id
    ,@reporter_id
    ,@assignee_id
    ,@labels
    ,@created_at
    ,@updated_at)
RETURNING
    *;

-- name: BumpNextNumber :exec
-- Keeps a replica's counter past every number its home gave out, so a fork
-- numbers new issues after them.
UPDATE  projects
SET     next_number = GREATEST(next_number, @next_number::INTEGER)
WHERE   id = @id;

-- name: ReplicaUpdateIssue :exec
UPDATE  issues
SET      summary        = @summary
        ,description    = @description
        ,status_id      = @status_id
        ,type_id        = @type_id
        ,priority_id    = @priority_id
        ,assignee_id    = @assignee_id
        ,parent_id      = @parent_id
        ,labels         = @labels
        ,updated_at     = @updated_at
WHERE   id = @id;

-- name: GetIssueByNumber :one
SELECT  *
FROM    issues
WHERE   project_id = @project_id
        AND number = @number;

-- name: ReplicaInsertComment :one
INSERT INTO comments
    (project_id
    ,issue_id
    ,author_id
    ,share_id
    ,guest_name
    ,body
    ,object_url
    ,created_at
    ,updated_at)
VALUES
    (@project_id
    ,@issue_id
    ,sqlc.narg(author_id)
    ,sqlc.narg(share_id)
    ,sqlc.narg(guest_name)
    ,@body
    ,@object_url
    ,@created_at
    ,@created_at)
ON CONFLICT (object_url) DO NOTHING
RETURNING
    *;

-- name: GetCommentByObjectURL :one
SELECT  *
FROM    comments
WHERE   object_url = @object_url;

-- name: ReplicaInsertHistory :exec
INSERT INTO issue_history
    (project_id
    ,issue_id
    ,actor_id
    ,guest_name
    ,field
    ,old_value
    ,new_value
    ,created_at)
VALUES
    (@project_id
    ,@issue_id
    ,sqlc.narg(actor_id)
    ,sqlc.narg(guest_name)
    ,@field
    ,sqlc.narg(old_value)
    ,sqlc.narg(new_value)
    ,@created_at);

-- name: ReplicaInsertAttachment :one
INSERT INTO attachments
    (project_id
    ,issue_id
    ,uploader_id
    ,filename
    ,mime_type
    ,size
    ,sha256
    ,object_url
    ,created_at)
VALUES
    (@project_id
    ,@issue_id
    ,@uploader_id
    ,@filename
    ,@mime_type
    ,@size
    ,@sha256
    ,@object_url
    ,@created_at)
ON CONFLICT (object_url) DO NOTHING
RETURNING
    *;

-- name: DeleteAttachmentByObjectURL :exec
DELETE
FROM    attachments
WHERE   object_url = @object_url
        AND project_id = @project_id;

-- name: InsertInvite :one
INSERT INTO federation_invites
    (direction
    ,activity_id
    ,peer_id
    ,principal_id
    ,project_id
    ,project_url
    ,project_key
    ,project_name
    ,inviter
    ,role)
VALUES
    (@direction
    ,@activity_id
    ,@peer_id
    ,@principal_id
    ,sqlc.narg(project_id)
    ,@project_url
    ,@project_key
    ,@project_name
    ,@inviter
    ,@role)
ON CONFLICT (activity_id) DO
    UPDATE SET
        activity_id = excluded.activity_id
RETURNING
    *;

-- name: GetInvite :one
SELECT  *
FROM    federation_invites
WHERE   id = @id;

-- name: GetInviteByActivity :one
SELECT  *
FROM    federation_invites
WHERE   activity_id = @activity_id;

-- name: ReceivedInvites :many
-- The invitations a user hasn't answered, from servers that are still
-- approved.
SELECT  i.*
FROM        federation_invites  i
INNER JOIN  peers               pe  ON  pe.id = i.peer_id
WHERE   i.principal_id = @principal_id
        AND i.direction = 'received'
        AND i.answered_at IS NULL
        AND pe.removed_at IS NULL
ORDER BY i.created_at;

-- name: AnswerInvite :execrows
UPDATE  federation_invites
SET     answered_at = NOW()
WHERE   id = @id
        AND answered_at IS NULL;

-- name: ReopenInvite :exec
UPDATE  federation_invites
SET     answered_at = NULL
WHERE   id = @id;

-- name: RevokeSentInvite :one
-- A project's administrator withdrawing an invitation nobody has answered.
DELETE
FROM    federation_invites
WHERE   id = @id
        AND project_id = @project_id
        AND direction = 'sent'
        AND answered_at IS NULL
RETURNING
    *;

-- name: DropReceivedInvite :exec
-- An invitation the inviting server withdrew, unless it was answered.
DELETE
FROM    federation_invites
WHERE   activity_id = @activity_id
        AND peer_id = @peer_id
        AND direction = 'received'
        AND answered_at IS NULL;

-- name: DeclineSentInvite :exec
-- The invitee declining an invitation a project sent.
DELETE
FROM    federation_invites
WHERE   id = @id
        AND direction = 'sent'
        AND answered_at IS NULL;

-- name: DeleteInvite :exec
DELETE
FROM    federation_invites
WHERE   id = @id;

-- name: SentInvites :many
-- The invitations a project sent that nobody has answered.
SELECT   i.*
        ,p.username
FROM        federation_invites  i
INNER JOIN  principals          p   ON  p.id = i.principal_id
WHERE   i.project_id = @project_id
        AND i.direction = 'sent'
        AND i.answered_at IS NULL
ORDER BY i.created_at;

-- name: HasLocalMembers :one
-- Whether any of this server's own users is still an active member of a
-- project.
SELECT  EXISTS (
            SELECT  1
            FROM        memberships m
            INNER JOIN  principals  p   ON  p.id = m.principal_id
            WHERE   m.project_id = @project_id
                    AND m.removed_at IS NULL
                    AND p.peer_id IS NULL
                    AND p.kind = 'user'
        );

-- name: SetIssueParent :exec
UPDATE  issues
SET     parent_id = sqlc.narg(parent_id)
WHERE   id = @id;

-- name: GetAttachmentByID :one
SELECT  *
FROM    attachments
WHERE   id = @id;

-- name: GetAttachmentByObjectURL :one
SELECT  *
FROM    attachments
WHERE   object_url = @object_url;

-- name: SetAttachmentFetched :exec
UPDATE  attachments
SET     fetched_at = NOW()
WHERE   id = @id;

-- name: UnfetchedAttachments :many
-- Attachments a replica has the rows of but not the files, oldest first. One
-- whose download failed waits until retry_before passes the failure, so it
-- doesn't hold up the rest.
SELECT   a.*
        ,p.home_peer_id
        ,p.home_url
FROM        attachments a
INNER JOIN  projects    p   ON  p.id = a.project_id
WHERE   a.object_url IS NOT NULL
        AND a.fetched_at IS NULL
        AND (
            a.fetch_failed_at IS NULL
            OR  a.fetch_failed_at < @retry_before::TIMESTAMPTZ
        )
        AND p.home_peer_id IS NOT NULL
        AND p.detached_at IS NULL
ORDER BY a.id
LIMIT   @max_attachments;

-- name: SetAttachmentFetchFailed :exec
UPDATE  attachments
SET     fetch_failed_at = @now::TIMESTAMPTZ
WHERE   id = @id;

-- name: RelinkDescriptions :exec
-- Points a replica's descriptions at its own copy of an attachment, for text
-- that arrived before the attachment did.
UPDATE  issues
SET     description = regexp_replace(description, @pattern::TEXT, @replacement::TEXT, 'g')
WHERE   project_id = @project_id
        AND description ~ @pattern::TEXT;

-- name: RelinkComments :exec
UPDATE  comments
SET     body = regexp_replace(body, @pattern::TEXT, @replacement::TEXT, 'g')
WHERE   project_id = @project_id
        AND body ~ @pattern::TEXT;

-- name: NotifyFederation :exec
-- Wakes the federation loop once the transaction commits, for a change to
-- send or an attachment to fetch.
NOTIFY federation;

-- name: ListenFederation :exec
LISTEN federation;

-- name: GetPeerByBaseURL :one
-- Only approved peers, so a removed one can't sign requests.
SELECT  *
FROM    peers
WHERE   base_url = @base_url
        AND removed_at IS NULL;

-- name: CreateFederationToken :one
INSERT INTO federation_tokens
    (name
    ,code_hash
    ,created_by
    ,expires_at)
VALUES
    (LOWER(sqlc.narg(name))
    ,@code_hash
    ,@created_by
    ,@expires_at)
RETURNING
    *;

-- name: ListFederationTokens :many
-- The tokens nobody has used yet, newest first.
SELECT  *
FROM    federation_tokens
WHERE   used_at IS NULL
        AND expires_at > NOW()
ORDER BY created_at DESC;

-- name: DeleteFederationToken :exec
DELETE
FROM    federation_tokens
WHERE   id = @id
        AND used_at IS NULL;

-- name: LockFederationToken :one
-- A token that is unused and unexpired, locked so two redemptions can't both
-- use it.
SELECT  *
FROM    federation_tokens
WHERE   code_hash = @code_hash
        AND used_at IS NULL
        AND expires_at > NOW()
FOR UPDATE;

-- name: UseFederationToken :exec
UPDATE  federation_tokens
SET      used_at    = NOW()
        ,peer_id    = @peer_id
WHERE   id = @id;

-- name: SetLocalIdentity :exec
-- A local server that connected to a public server takes the name the
-- public server gave it, and turns federation on.
UPDATE  federation
SET      local_name = @local_name
        ,host_url   = @host_url
        ,enabled    = TRUE
WHERE   id = 1;

-- name: ClearLocalIdentity :exec
-- A local server that disconnects from its public server goes back to how it
-- was before it connected, with federation off.
UPDATE  federation
SET      local_name = NULL
        ,host_url   = NULL
        ,enabled    = FALSE
WHERE   id = 1;

-- name: SetFollowerMirror :exec
-- Makes a peer a project's mirror, following it if it didn't already, or
-- stops it being one.
INSERT INTO project_followers
    (project_id
    ,peer_id
    ,mirror)
VALUES
    (@project_id
    ,@peer_id
    ,@mirror)
ON CONFLICT (project_id, peer_id) DO
    UPDATE SET
        mirror = excluded.mirror;

-- name: IsMirrored :one
SELECT  EXISTS (
            SELECT  1
            FROM    project_followers
            WHERE   project_id = @project_id
                    AND mirror
        );

-- name: SetProjectMirror :exec
UPDATE  projects
SET     mirror = @mirror
WHERE   id = @id;

-- name: SnapshotShares :many
-- A project's shares that haven't been revoked, with their issues' numbers.
SELECT   sqlc.embed(s)
        ,i.number   AS  issue_number
FROM        shares  s
INNER JOIN  issues  i   ON  i.id = s.issue_id
WHERE   s.project_id = @project_id
        AND s.revoked_at IS NULL
ORDER BY s.id;

-- name: ReplicaUpsertShare :exec
-- A share as the home sent it, or its new state. A home can only change its
-- own project's shares.
INSERT INTO shares
    (project_id
    ,issue_id
    ,creator_id
    ,name
    ,generation
    ,created_at
    ,expires_at
    ,revoked_at
    ,object_url)
VALUES
    (@project_id
    ,@issue_id
    ,@creator_id
    ,@name
    ,@generation
    ,@created_at
    ,sqlc.narg(expires_at)
    ,sqlc.narg(revoked_at)
    ,@object_url)
ON CONFLICT (object_url) DO
    UPDATE SET
         name       = excluded.name
        ,generation = excluded.generation
        ,expires_at = excluded.expires_at
        ,revoked_at = excluded.revoked_at
    WHERE   shares.project_id = excluded.project_id;

-- name: GetShareByObjectURL :one
SELECT  *
FROM    shares
WHERE   object_url = @object_url;

-- name: LoggedOrigin :one
-- Whether a home already applied the change an activity made.
SELECT  EXISTS (
            SELECT  1
            FROM    project_log
            WHERE   project_id = @project_id
                    AND origin = @origin
        );

-- name: InsertPendingChange :one
INSERT INTO pending_changes
    (activity_id
    ,project_id
    ,issue_id
    ,principal_id
    ,share_id
    ,kind
    ,activity
    ,expires_at)
VALUES
    (@activity_id
    ,@project_id
    ,@issue_id
    ,sqlc.narg(principal_id)
    ,sqlc.narg(share_id)
    ,@kind
    ,@activity
    ,@expires_at)
RETURNING
    *;

-- name: QueuedChanges :many
-- The waiting changes of every project that has one due, in the order they
-- were made, so a project's changes reach its home in order.
SELECT  *
FROM    pending_changes
WHERE   state = 'pending'
        AND project_id IN (
                SELECT  project_id
                FROM    pending_changes
                WHERE   state = 'pending'
                        AND next_attempt_at <= @now::TIMESTAMPTZ
            )
ORDER BY project_id
        ,id
LIMIT   @max_changes;

-- name: DeferQueuedChanges :exec
-- The home still can't be reached, so a project's waiting changes try again
-- later.
UPDATE  pending_changes
SET      attempts           = attempts + 1
        ,next_attempt_at    = @next_attempt_at
WHERE   project_id = @project_id
        AND state = 'pending';

-- name: RejectQueuedChange :exec
UPDATE  pending_changes
SET      state  = 'rejected'
        ,reason = @reason
WHERE   id = @id;

-- name: DeleteQueuedChange :exec
DELETE
FROM    pending_changes
WHERE   id = @id;

-- name: IssueQueuedChanges :many
-- An issue's waiting and undelivered changes, with who made each, for a
-- member of its project.
SELECT   sqlc.embed(pc)
        ,COALESCE(u.display_name, s.name || ' (Guest)')::TEXT   AS  author_name
FROM        pending_changes pc
INNER JOIN  memberships     m   ON  m.project_id = pc.project_id
                                AND m.principal_id = @principal_id
                                AND m.removed_at IS NULL
LEFT JOIN   principals      u   ON  u.id = pc.principal_id
LEFT JOIN   shares          s   ON  s.id = pc.share_id
WHERE   pc.issue_id = @issue_id
ORDER BY pc.id;

-- name: ShareQueuedChanges :many
-- A guest's waiting and undelivered comments.
SELECT  *
FROM    pending_changes
WHERE   share_id = @share_id
ORDER BY id;

-- name: DismissQueuedChange :execrows
-- Someone withdrawing their waiting change, or clearing one that wasn't
-- delivered. Only its author can.
DELETE
FROM    pending_changes
WHERE   id = @id
        AND (
            principal_id = sqlc.narg(principal_id)
            OR  share_id = sqlc.narg(share_id)
        );

-- name: ReadyQueuedChanges :exec
-- A home that answers again gets its projects' waiting changes straight
-- away, rather than at their next try.
UPDATE  pending_changes
SET     next_attempt_at = NOW()
WHERE   state = 'pending'
        AND next_attempt_at > NOW()
        AND project_id IN (
                SELECT  id
                FROM    projects
                WHERE   home_peer_id = @home_peer_id
            );

-- name: ReadyAllQueuedChanges :exec
-- A local server reaches every home through its public server, so when that
-- connection opens again, all its waiting changes go straight away.
UPDATE  pending_changes
SET     next_attempt_at = NOW()
WHERE   state = 'pending'
        AND next_attempt_at > NOW();

-- name: ForkReplica :exec
-- Makes a replica a project of this server's own, numbering new issues after
-- the ones it has.
UPDATE  projects
SET      home_peer_id       = NULL
        ,home_url           = NULL
        ,detached_at        = NULL
        ,detached_reason    = NULL
        ,mirror             = FALSE
        ,log_seq            = 0
        ,next_number        = COALESCE(
             (
                SELECT  MAX(i.number)
                FROM    issues  i
                WHERE   i.project_id = @id
             )
            ,0
         ) + 1
WHERE   id = @id;

-- name: RemoveRemoteMembers :exec
-- A forked project isn't shared with other servers, so their people leave
-- it. Their work stays theirs.
UPDATE  memberships
SET     removed_at = NOW()
WHERE   project_id = @project_id
        AND removed_at IS NULL
        AND principal_id IN (
                SELECT  id
                FROM    principals
                WHERE   peer_id IS NOT NULL
            );

-- name: LocalizeShares :exec
-- A forked project's shares are this server's own.
UPDATE  shares
SET     object_url = NULL
WHERE   project_id = @project_id;

-- name: DropQueuedChanges :exec
DELETE
FROM    pending_changes
WHERE   project_id = @project_id;

-- name: RefollowPeer :exec
-- A server approved again follows the projects here it still has members
-- in. It gets their log from the start, and skips what it already has.
INSERT INTO project_followers
    (project_id
    ,peer_id)
SELECT DISTINCT
         m.project_id
        ,@peer_id::BIGINT
FROM        memberships m
INNER JOIN  principals  u   ON  u.id = m.principal_id
INNER JOIN  projects    p   ON  p.id = m.project_id
WHERE   u.peer_id = @peer_id::BIGINT
        AND m.removed_at IS NULL
        AND p.home_peer_id IS NULL
ON CONFLICT (project_id, peer_id) DO NOTHING;

-- name: ProjectQueuedIssues :many
-- A project's new issues that wait for its home, or that it never took, with
-- who made each, for a member of the project.
SELECT   sqlc.embed(pc)
        ,u.display_name AS  author_name
FROM        pending_changes pc
INNER JOIN  memberships     m   ON  m.project_id = pc.project_id
                                AND m.principal_id = @principal_id
                                AND m.removed_at IS NULL
INNER JOIN  principals      u   ON  u.id = pc.principal_id
WHERE   pc.project_id = @project_id
        AND pc.kind = 'issue'
ORDER BY pc.id;

-- name: GetAnyPeerByHost :one
-- A peer by its host, even one a site administrator removed.
SELECT  *
FROM    peers
WHERE   host = LOWER(@host);

-- name: UsableFederationToken :one
-- Whether a token's code still works, before checking anything that costs a
-- request to another server.
SELECT  EXISTS (
            SELECT  1
            FROM    federation_tokens
            WHERE   code_hash = @code_hash
                    AND used_at IS NULL
                    AND expires_at > NOW()
        );

-- name: MoveTargets :many
-- The servers a project's home can move it to: approved public servers that
-- follow it, with an administrator of it among their people, since only the
-- home's own people manage a project.
SELECT  pe.*
FROM        project_followers   f
INNER JOIN  peers               pe  ON  pe.id = f.peer_id
WHERE   f.project_id = @project_id
        AND pe.kind = 'server'
        AND pe.removed_at IS NULL
        AND EXISTS (
                SELECT  1
                FROM        memberships m
                INNER JOIN  principals  u   ON  u.id = m.principal_id
                WHERE   m.project_id = f.project_id
                        AND m.removed_at IS NULL
                        AND m.role = 'admin'
                        AND u.peer_id = pe.id
                        AND u.kind = 'user'
            )
ORDER BY pe.host;

-- name: LaggingFollowers :many
-- The servers that haven't received all of a project's changes.
SELECT  pe.host
FROM        project_followers   f
INNER JOIN  projects            p   ON  p.id = f.project_id
INNER JOIN  peers               pe  ON  pe.id = f.peer_id
WHERE   f.project_id = @project_id
        AND f.delivered_seq < p.log_seq
        AND pe.removed_at IS NULL
ORDER BY pe.host;

-- name: BecomeHome :exec
-- A replica whose home moved the project here becomes its home. It keeps
-- numbering the log where the old home stopped, and remembers where the
-- project came from.
UPDATE  projects
SET      home_peer_id   = NULL
        ,home_url       = NULL
        ,mirror         = FALSE
        ,moved_from     = home_url
        ,moved_at_seq   = @seq
        ,next_number    = COALESCE(
             (
                SELECT  MAX(i.number)
                FROM    issues  i
                WHERE   i.project_id = @id
             )
            ,0
         ) + 1
WHERE   id = @id;

-- name: FollowProjectMembers :exec
-- A project's new home follows it for every server with members in it, which
-- already have every change up to seq.
INSERT INTO project_followers
    (project_id
    ,peer_id
    ,delivered_seq)
SELECT DISTINCT
         m.project_id
        ,u.peer_id
        ,@seq::BIGINT
FROM        memberships m
INNER JOIN  principals  u   ON  u.id = m.principal_id
WHERE   m.project_id = @project_id
        AND m.removed_at IS NULL
        AND u.peer_id IS NOT NULL
ON CONFLICT (project_id, peer_id) DO NOTHING;

-- name: RejectProjectQueue :exec
UPDATE  pending_changes
SET      state  = 'rejected'
        ,reason = @reason
WHERE   project_id = @project_id
        AND state = 'pending';

-- name: BecomeReplica :exec
-- A project's old home, or another replica, follows the project at its new
-- home.
UPDATE  projects
SET      home_peer_id   = @home_peer_id
        ,home_url       = @home_url
        ,mirror         = FALSE
        ,moving_to      = NULL
WHERE   id = @id;

-- name: DropProjectFollowing :exec
-- A project that moved away stops sending its changes from here.
DELETE
FROM    project_followers
WHERE   project_id = @project_id;

-- name: DropProjectLog :exec
DELETE
FROM    project_log
WHERE   project_id = @project_id;

-- name: NameOwnComments :exec
-- A project that moved away names the comments it made by the URLs it gave
-- them, as the new home does.
UPDATE  comments
SET     object_url = @base::TEXT || '/federation/comments/' || id
WHERE   project_id = @project_id
        AND object_url IS NULL;

-- name: NameOwnAttachments :exec
UPDATE  attachments
SET      object_url = @base::TEXT || '/federation/attachments/' || id
        ,fetched_at = COALESCE(fetched_at, NOW())
WHERE   project_id = @project_id
        AND object_url IS NULL;

-- name: NameOwnShares :exec
UPDATE  shares
SET     object_url = @base::TEXT || '/federation/shares/' || id
WHERE   project_id = @project_id
        AND object_url IS NULL;

-- name: LockHomeProject :one
-- A project this server is the home of, locked so no change logs while it
-- moves.
SELECT  *
FROM    projects
WHERE   id = @id
        AND home_peer_id IS NULL
        AND detached_at IS NULL
FOR UPDATE;

-- name: SetReplicaHomeURL :exec
-- Moves a read-only copy aside while a fresh copy of its project downloads,
-- or back if the download fails.
UPDATE  projects
SET     home_url = @home_url
WHERE   id = @id
        AND home_peer_id IS NOT NULL;

-- name: GetProjectMovedFrom :one
-- A project that moved here from another server, by its URL there.
SELECT  *
FROM    projects
WHERE   moved_from = @moved_from
        AND home_peer_id IS NULL;

-- name: DeleteReplacedCopies :exec
-- Deletes the read-only copies of a project set aside for a fresh one, once
-- the fresh one is in place, including any a crash left behind.
DELETE
FROM    projects
WHERE   home_peer_id IS NOT NULL
        AND starts_with(home_url, @home_url::TEXT || '#replaced-');

-- name: SetProjectSplit :exec
-- Records that another server acts as this project's home too.
UPDATE  projects
SET      split_with     = @split_with
        ,split_peer_id  = @split_peer_id
WHERE   id = @id
        AND home_peer_id IS NULL;

-- name: ClearProjectSplit :exec
UPDATE  projects
SET      split_with     = NULL
        ,split_peer_id  = NULL
WHERE   id = @id;

-- name: StepDown :exec
-- Makes the old home's version of a split project a project of its own,
-- renamed, so its changes stay apart from the version that is the project
-- now.
UPDATE  projects
SET      name           = name || @suffix::TEXT
        ,log_seq        = 0
        ,split_with     = NULL
        ,split_peer_id  = NULL
        ,moved_from     = NULL
        ,moved_at_seq   = NULL
        ,moving_to      = NULL
WHERE   id = @id
        AND home_peer_id IS NULL;

-- name: SetMovingTo :execrows
-- Records the server a home is about to move a project to, before it asks,
-- so it can believe that server if the project ends up with two homes. It
-- changes nothing while the project has two homes, or while an earlier move
-- to another server may have finished, since that server's claim would no
-- longer be believed.
UPDATE  projects
SET     moving_to = @moving_to
WHERE   id = @id
        AND split_peer_id IS NULL
        AND (
            moving_to IS NULL
            OR  moving_to = @moving_to
        );

-- name: ClearMovingTo :exec
-- Forgets a move that didn't happen, unless another move has taken its place.
UPDATE  projects
SET     moving_to = NULL
WHERE   id = @id
        AND moving_to = @moving_to;

-- name: CarryQueuedChanges :exec
-- Moves a replaced copy's waiting changes to the fresh copy as not delivered,
-- so their authors still see what they wrote. A change follows its issue by
-- number, and a guest's its share by URL; a guest's whose share the fresh
-- copy lacks goes with the old copy.
UPDATE  pending_changes pc
SET      project_id = @to_project
        ,issue_id   = (
            SELECT  ni.id
            FROM        issues  oi
            INNER JOIN  issues  ni  ON  ni.number = oi.number
                                    AND ni.project_id = @to_project
            WHERE   oi.id = pc.issue_id
         )
        ,share_id   = (
            SELECT  ns.id
            FROM        shares  os
            INNER JOIN  shares  ns  ON  ns.object_url = os.object_url
                                    AND ns.project_id = @to_project
            WHERE   os.id = pc.share_id
         )
        ,state      = 'rejected'
        ,reason     = @reason
WHERE   pc.project_id = @from_project
        AND (
            pc.principal_id IS NOT NULL
            OR  EXISTS (
                    SELECT  1
                    FROM        shares  os
                    INNER JOIN  shares  ns  ON  ns.object_url = os.object_url
                                            AND ns.project_id = @to_project
                    WHERE   os.id = pc.share_id
                )
        );

-- name: Directory :many
-- This server's own people, for an approved server suggesting whom to
-- invite. Agents and disabled users aren't listed.
SELECT   username
        ,display_name
FROM    principals
WHERE   kind = 'user'
        AND peer_id IS NULL
        AND disabled_at IS NULL
ORDER BY username
LIMIT   1000;
