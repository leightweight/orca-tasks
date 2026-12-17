# Federation proposal

Status: partly built.
[Federation in design.md](design.md#federation) describes the parts that are, and stays the source of truth for them.
Built so far are peers, invitations, replicas, changes from replicas, conflicts, attachments, local servers connecting to a public server, hosting their projects there, share links on every copy, changes that wait for an unreachable home, leaving from a copy, and forking.
The rest, such as [pending issues on a mirror](#pending-issues-on-a-mirror) and [moving](#moving-a-project), is still a proposal.

## Goals

- A project on one server can have members from other orca-tasks servers.
- Every server with a member in a project keeps a full copy of it, so no one server is the only place the data lives.
- A person who runs `serve --local` can mirror their projects to a public server, to get share links and collaborators, while their own server stays the project's home.
  The public server's users don't become members.
- A project can move to another server, and if its server disappears or deletes it, any copy can become the project.

Not goals, at least at first:

- Federating with other software, such as Forgejo or Mastodon.
  The protocol borrows ForgeFed's vocabulary where it fits, but v1 peers only with orca-tasks servers.
- Editing an issue on two servers while they can't reach each other and merging the results later.
  See [Why one home per project](#why-one-home-per-project).

## Terms

- The home of a project is the server that owns it.
  It decides the order of every change, assigns issue numbers, and checks permissions.
- A replica is a copy of a project on another server where one of its members has an account.
  A replica serves reads from its copy and sends writes to the home.
- A mirror is a copy of a local server's project on a public server.
  It is a replica that exists for the home, not for a member, and it passes writes from guests and other servers on to the home.
  A project with a mirror is a hosted project.
- A peer is another orca-tasks server that a site administrator has approved.
- A remote member is a member of a project whose account lives on another server.
  Their username is `name@host`, as in `dan@tasks.example.org`.
  Local usernames can't contain `@`, so a remote username never collides with a local one, the same way agents' `/` doesn't.

## Why one home per project

Each project has one home, and every other server holds a replica.
The data is on every member's server, but only the home decides what order changes happen in.

Letting every server accept writes on its own, then merging, would avoid that dependency on the home, but three parts of the data model don't merge.

- Issue numbers.
  Two servers that each create the next issue while apart both make `OPS-13`.
  Renumbering one breaks Orca's worktree links and every comment that mentions it.
- Parents.
  The server prevents cycles by checking under a lock on the project.
  Two servers can each make a valid parent change that together form a cycle, and something would have to pick which one to undo.
- Memberships and roles.
  Two administrators on different servers who remove each other at the same time leave no clear answer about who still has access.

A home avoids all three, and the cost is that a replica can't number new issues while its home is unreachable.
It can still read everything, and it queues comments and edits until the home is back.
A replica can also become the home, by a planned [move](#moving-a-project) or by a [fork](#forking-a-project).

## Topology

```mermaid
flowchart LR
    subgraph a["tasks.example.com"]
        H[(OPS, home)]
        M[(DOCS, mirror)]
    end
    subgraph b["tasks.example.org"]
        R1[(OPS, replica)]
    end
    subgraph laptop["Dan's laptop, serve --local"]
        H2[(DOCS, home)]
    end

    R1 -- "writes to the inbox" --> H
    H -- "sends accepted changes" --> R1
    H2 <-->|WebSocket that the laptop opens| M
    G[Guest with a share link] -- "reads and comments" --> M

    O1[Orca and agents] --> H
    O2[Orca and agents] --> R1
    O3[Orca and agents] --> H2
```

People and agents always talk to their own server.
Orca, the CLI, and the web interface don't know whether a project is local, a replica, or a mirror.
Only servers talk to each other.

### Connections

Two public servers send activities to each other's inboxes with signed HTTP POST requests, as ActivityPub does.

A local server listens only on 127.0.0.1, so nothing can connect to it.
It connects to one public server with a federation token, and opens a WebSocket to it when it starts, signed like any other request, and keeps it open, reconnecting with backoff when it drops.
The local server sends its own requests to the public server over HTTPS as usual.
The public server's requests to it travel over the connection as signed HTTP requests, which it answers through its usual federation routes, so a change on either side shows up on the other within a second while the laptop is awake.
The traffic is a handful of small messages per change, which is nothing for a project with a few members.

## Identity and trust

Federation is off until a site administrator turns it on.
Two servers approve each other with a federation token that one makes and the other redeems, and a server refuses activities from any other server.

Each server has a signing key pair, kept in the database and encrypted with a key derived from `ORCA_TASKS_SECRET_KEY`, like TOTP secrets.
Every server-to-server request, including the WebSocket's opening request, carries an HTTP message signature ([RFC 9421](https://www.rfc-editor.org/rfc/rfc9421)) made with it.
The receiving server checks that the signing key belongs to the host in the activity's actor URL, so a peer can act only for its own users.
A compromised peer could act as any of its own users in the projects they belong to, and as nobody else.

Each project, user, and agent that takes part in federation has an ActivityPub actor document with an inbox and the server's public key.
WebFinger resolves `dan@tasks.example.org` to Dan's actor.

A remote member gets a principal row on the home, with their actor URL, and memberships like any other user.
Reporter, assignee, comment author, and history all keep pointing at memberships, so nothing about attribution changes.
A remote member can't sign in to the home's web interface, and an API key on the home can't act as one.

### Project keys stay local

Project keys don't federate.
Each server shows a project under its own users' keys, as it does today, and only the issue number crosses servers.
Activities refer to an issue by its actor URL, never by `OPS-12`.
A key written in a comment keeps meaning what it meant to its author, as it does today between two members with different keys.

## Joining a project

A project administrator invites a remote user by `name@host` from the project's page.
The home sends an `Invite`, the invitee accepts it on their own server, and the home records the membership and sends a `Grant` for the role.
The invitee's server then follows the project and downloads it.

```mermaid
sequenceDiagram
    actor Admin as Alice (admin, home)
    participant H as tasks.example.com (home)
    participant P as tasks.example.org (peer)
    actor Dan

    Admin->>H: Invite dan@tasks.example.org as member
    H->>P: WebFinger dan@tasks.example.org
    P-->>H: Dan's actor URL and inbox
    H->>P: Invite { object: Dan, target: OPS, instrument: member }
    P->>Dan: Shows the invitation
    Dan->>P: Accepts
    P->>H: Accept { object: the Invite }
    H->>H: Adds Dan's principal and membership
    H->>P: Grant { context: OPS, target: Dan, object: member }
    P->>H: Follow OPS
    H-->>P: Accept, then the snapshot and the outbox from sequence 1
    P->>P: Builds the replica and gives Dan a key for OPS
```

An agent acts for its owner.
Its activities name the agent as the actor and the owner's grant as its capability, so the home records the agent's work as the agent's, as it does locally.
The home makes the agent's membership when it first sees an activity from it.

Removing a remote member is a `Remove` from the home followed by a `Revoke` of the grant.
The removed member's server keeps its copy as it stood, read-only, because the goal is that nobody depends on one server for the data they worked on.
It stops receiving changes.

## How a change flows

Every write goes to the home.
The home checks it, applies it under the same locks as a local write, gives it the project's next sequence number, and sends it to every replica.

```mermaid
sequenceDiagram
    actor Dan
    participant P as tasks.example.org (replica)
    participant H as tasks.example.com (home)
    participant Q as other replicas

    Dan->>P: Comments on OPS-12
    P->>P: Stores the comment as pending and shows it
    P->>H: Create { Note, context: issue 12 } (signed)
    H->>H: Checks signature, membership, and role
    H->>H: Applies it, as sequence 418
    H-->>P: Accept { object: the Create, seq: 418 }
    P->>P: Marks the comment confirmed
    H->>Q: Announce { the Create, seq: 418 }
    Q->>Q: Applies 418
```

The home answers a write with its `Accept` or `Reject` in the HTTP response, or in a reply on the WebSocket, so the sender hears the answer right away.

The home keeps every activity it accepted in an ordered log, which is the project's outbox.
A replica remembers the last sequence number it applied.
When an activity arrives with a gap before it, or the replica has been offline, it fetches the outbox from where it left off.
Delivery between servers can fail and be retried, so every activity has a unique ID and applying it twice does nothing.

### Creating an issue

A replica can't pick an issue number, so creating an issue goes to the home first.
This uses ForgeFed's `Offer` of a `Ticket`, and the home's `Accept` carries the new issue's URL as its `result`.

```mermaid
sequenceDiagram
    participant O as Orca on Dan's machine
    participant P as tasks.example.org (replica)
    participant H as tasks.example.com (home)

    O->>P: POST /rest/api/2/issue
    P->>H: Offer { Ticket without an id }
    H->>H: Takes the next number, 57
    H-->>P: Accept { result: .../issues/57, seq: 419 }
    P->>P: Applies 419
    P-->>O: 201, key OPS2-57 under Dan's key
```

The replica holds the API request open while it waits, up to a few seconds.
If the home doesn't answer in time, the request fails with HTTP 503, and nothing is created.
The replica doesn't retry it later, because the person already saw it fail.

A public home is rarely unreachable, so this matters mostly for hosted projects, whose home is a laptop.
There, the laptop is the home, so its owner always creates issues with real numbers, online or not.
Someone creating an issue on the mirror while the laptop is asleep gets a pending issue instead, as [Pending issues on a mirror](#pending-issues-on-a-mirror) describes.

### Activities

The protocol uses ForgeFed's activities where they fit, and its own properties for fields ForgeFed doesn't have, such as priority and labels.

| Change | Activity |
| --- | --- |
| Create an issue | `Offer` of a `Ticket`, answered with `Accept` and its URL as `result` |
| Edit fields | `Edit`, with the old and new value of each field it changes |
| Change status | `Edit` of `status` |
| Assign | `Assign`, and `Undo` of it to unassign |
| Comment | `Create` of a `Note` with the issue as `context` |
| Attach a file | `Create` of a `Document` with its SHA-256 digest |
| Delete an issue or attachment | `Delete` |
| Delete a project | `Delete` of the project |
| Membership | `Invite`, `Accept`, `Grant`, `Remove`, `Leave`, and `Revoke` |
| Move a project | `Move` |
| Send an accepted change to replicas | `Announce`, with the sequence number |

ForgeFed is still a draft, and its own spec calls it under construction.
Using its names makes later interoperation possible, but nothing in v1 depends on matching it exactly.

## Conflicts

Because the home applies every change in one order, a conflict is a change that was based on something the home has since changed.
The home decides what happens by the field, from the old value the `Edit` carries.

| What changed | When the old value doesn't match |
| --- | --- |
| Summary or description | The home rejects the edit. |
| Status, type, priority, or assignee | The home applies it, and the last one it receives wins. |
| Labels | The `Edit` lists labels added and removed rather than the new set, so both changes apply. |
| Parent | The home checks for a cycle under the project's lock, as today, and rejects an edit that would make one. |
| Comments and attachments | They are only ever added, so they can't conflict. |
| Anything on a deleted issue | The home rejects it, and deletion wins. |
| Anything from a removed member | The home rejects it, because it checks membership when it applies the change. |

Text is the one place where the last writer winning loses real work, so summary and description edits must start from the current value.
Status, assignee, and the other short fields work the way two browser tabs on one server work today.

A rejected change comes back as a `Reject`.
The replica undoes its pending copy and keeps the rejected text, so the author can see it and apply it again.

```mermaid
sequenceDiagram
    actor Alice
    participant H as tasks.example.com (home)
    participant P as tasks.example.org (replica)
    actor Dan

    Note over H,P: Both have description version A
    Alice->>H: Edits the description, A to B
    Dan->>P: Edits the description, A to C
    P->>P: Shows C as pending
    H->>H: Applies A to B, as sequence 420
    H->>P: Announce { A to B, seq: 420 }
    P->>H: Edit { description, old: A, new: C }
    H->>H: The current value is B, not A
    H-->>P: Reject { the Edit }
    P->>P: Applies 420, shows B, and keeps C as a rejected edit
    P->>Dan: Your edit didn't apply, and here is your text
```

The order of arrival decides it, so which edit loses depends on timing, not on who pressed save first.
That is acceptable for a task tracker, where two people rewriting the same description at the same moment is rare and the rejected text isn't lost.

### What a replica shows

A replica shows its own pending changes right away, marked as pending in the web interface, so a slow home doesn't make the server feel slow.
The API returns the pending values too, because Orca reads an issue straight after changing it.

```mermaid
stateDiagram-v2
    [*] --> Pending: a member changes something
    Pending --> Confirmed: home sends Accept
    Pending --> Rejected: home sends Reject
    Pending --> Pending: home unreachable, retry with backoff
    Pending --> Rejected: a week without an answer
    Confirmed --> [*]
    Rejected --> Dismissed: author reads it
    Dismissed --> [*]
```

Comments and edits wait in the queue while the home is unreachable, for up to a week, and then fail as rejected.
Creating an issue doesn't wait, except on a mirror.

## Attachments

The home stores each attachment's file, and replicas download it with a signed request when they apply its `Create`.
A replica checks the file against the SHA-256 digest the activity carries, which the server already records for every attachment.
A replica uploads a new attachment to the home first, and creates its row after the home accepts it.
A mirror holds a new attachment until the laptop collects it over the WebSocket.

## Share links

A share belongs to the project, like a comment, so every copy has it.
Creating a share, renaming it, replacing its link, and revoking it are changes like any other.
They go to the home, which logs them and sends them to every replica.

Each server that has a copy of the project and that guests can reach serves the share at a link of its own.
A link is `{base}/s/{id}/{token}`, with the share's ID on that server and a token that server makes from its own secret key, so no server can make another's links.
A local server has no link, since nobody else can reach it.
Sharing never sends the project to a server that doesn't already have a copy.

```mermaid
sequenceDiagram
    participant Dan as Dan, on his laptop
    participant L as Laptop, home
    participant S as tasks.example.com, mirror
    participant R as tasks.example.org, replica
    participant G as Tyler, a guest

    Dan->>L: Shares DOCS-4 with Tyler
    L-->>S: The new share, over the WebSocket
    S-->>R: The new share, in the log
    Dan->>L: Opens the share's links
    L->>S: Asks for its link
    L->>R: Asks for its link, through the mirror
    L-->>Dan: Both links, labeled by host
    Dan->>G: Sends the tasks.example.com link
    G->>S: Reads DOCS-4 and comments
    S-->>L: The guest comment, when the laptop connects
```

An issue's Share page lists each share's links, one per server, labeled by host, with when each was last used.
The page asks every server for its link when it opens, with a signed request on behalf of the member.
A server answers only a server that has a copy of the project, for a member of the project.
A row for a server that doesn't answer says so instead of showing a link.
The member copies whichever link suits the guest, and can send another server's link later without making a new share.
Links nobody copied give nobody access, since each one is a separate secret.

Revoking a share or replacing its link changes it on every server at once, through the log.
A server that is behind keeps accepting the old link until the change reaches it, which is usually under a second.
For a hosted project, the change starts on the laptop, so it hasn't happened anywhere until the laptop connects.

A guest's comment is an ordinary write, so it reaches the home and every replica, attributed to `Tyler (Guest)`.
On a replica, the guest sees their comment as soon as they post it, marked as pending, until the home accepts it.
Like any queued change, it fails after a week without an answer.
The guest page then shows it as not delivered, with its text, for as long as the share link works.

## Hosting projects for a local server

A local server can't receive requests from other servers, can't serve share links, and is off when its laptop is.
A hosted project fixes that by mirroring the project to a public server.
The laptop stays the home, so its owner keeps working offline with real issue numbers, and the public server is a copy that guests and other servers can reach.

```mermaid
sequenceDiagram
    actor Alice as Alice (site admin)
    participant S as tasks.example.com
    participant L as Dan's laptop, serve --local
    actor Dan

    Alice->>S: Makes a federation token named dans-laptop
    S-->>Alice: orca-tasks-federation:… with the URL, name, code, and key fingerprint
    Alice->>Dan: Sends the token
    Dan->>L: Pastes the token on the Federation page
    L->>S: Checks the key against the fingerprint, then redeems the code
    S->>S: Records the laptop as a peer, and Dan as dan@dans-laptop
    L->>S: Opens the WebSocket
    Dan->>L: Mirrors DOCS to tasks.example.com
    L->>S: Sends a snapshot of DOCS
    S->>S: Creates the mirror of DOCS
    loop While the laptop is awake
        L->>S: Accepted changes, in sequence
        S->>L: Queued guest comments and remote writes
        L->>S: Accept or Reject for each
    end
```

The token names the local server, here `dans-laptop`, because a laptop has no domain name.
The laptop's actors live under the host's URL, at `/federation/local/dans-laptop`, so the host can invite `dan@dans-laptop` like anyone else.
Connecting, joining projects on the host through the connection, and mirroring the laptop's own projects to the host are built.
Dan chooses which projects to mirror, one at a time, and can mirror as many as the host's limits allow.

Alice is not a member of DOCS, and as site administrator she sees its counts, not its contents, as with any project.
For mirrored projects the host's site administrators also lose the ability to add members, which exists today to recover a project whose administrators have all left.
The laptop is the home, so it is the way to recover the project.
If the laptop is lost, Dan redeems a new invitation from a new local server and [forks](#forking-a-project) the project from the mirror.

That is a rule the software follows, not encryption.
Whoever runs the host can read the database, the same as with any server.
Encrypting the data so the host couldn't read it would stop the host from rendering descriptions and serving the guest page, which is most of what hosting is for.

A site administrator can limit how many projects each local server mirrors and how much attachment space they use, and can end hosting.
Ending it takes effect at once.
The mirrors stop serving share links and accepting writes, and the laptop keeps its projects, since it is their home.
The only thing the laptop doesn't already have is what the mirror is still holding for it, such as guest comments and pending issues.
The server keeps that queue, and nothing else, until the laptop collects it or a week passes, then deletes the mirrors.

### Pending issues on a mirror

Only the home numbers issues, and a mirror's home is often asleep.
Someone who creates an issue on the mirror in the web interface while the laptop is away gets a pending issue.
It has no key, and the web interface shows it as pending with its summary, so nobody can link to a key that changes later.
When the laptop next connects, it numbers the issue, and the issue gets its key.

The API doesn't create pending issues.
Orca links worktrees to issue keys, so creating an issue through the API on a mirror while the laptop is away fails with HTTP 503, as on any replica.
The laptop's owner is the one who creates most issues in a hosted project, and they always can.

## Deleting a project

Deleting a project on its home deletes it there and sends a `Delete` to every replica.
A replica keeps its copy, read-only, and marks it as deleted on its home, because each member's server holds the copy so that the work outlives any one server.
Any member with that copy can [fork](#forking-a-project) it to keep working, or delete their copy.

A mirror is the exception.
It exists only for the home, so it deletes its copy along with the home.

## Moving a project

A project administrator can move a project's home to any server where a member has a replica, such as when the home's owner wants to stop hosting.
The old home sends a final `Move` naming the new home, stops accepting writes, and redirects its actor URLs.
Replicas then send writes to the new home and keep their sequence numbers, because the new home continues the same log.

## Forking a project

When a home deletes a project or is gone for good, a member on a replica can make their copy a new project with the same issues, numbers, comments, and history.
They become its administrator.
It is a new project, not the old one, with a new actor URL.
Other replicas can join it by invitation.
Anything the old home accepted that this replica never received is lost, which is why replicas pull the outbox whenever they can.

## Telling local and remote apart

Wherever the web interface shows a project or person, it shows where they live when that isn't this server.

- A project whose home is another server shows its home's host after its name, as in `Operations · tasks.example.com`.
  A mirror shows the local server's name, as in `Docs · dans-laptop`.
- A remote person shows their host after their display name, as in `Dan Smith (tasks.example.org)`, the way guests show `(Guest)`.
  Their username already has it, as in `dan@tasks.example.org`.
- A replica that is read-only, because its member was removed or its home deleted the project, says so on the project page and on each issue.
- Pending changes and pending issues show as pending.

The API's display names for remote people include the host the same way, because Orca shows display names and has no other place to show it.
Project names in the API stay as they are, because Orca already tells projects apart by key.

## Storage

New tables:

- `peers`: approved servers, with host or local server name, public key, kind, approval, and last contact.
- `federation_keys`: this server's key pair, with the private key encrypted.
- `project_log`: on a home, each accepted activity with its sequence number.
  It is the outbox.
- `delivery_queue`: activities waiting to go to another server, with attempts, the next try, and the time they give up.
- `pending_changes`: on a replica, local changes waiting for the home's answer, with their state.

New columns:

- `principals`: the actor URL and peer of a remote principal.
- `projects`: the home peer, empty for a project whose home is this server, whether this copy is a mirror, the project's actor URL, the last sequence number applied, and when the home deleted it.
- `issues`: the actor URL, and an empty number for a pending issue on a mirror.
- `comments`, `attachments`, and `shares`: the object URL, so activities can refer to them.

Every column a query filters or joins on gets an index, as for the rest of the schema.

## Libraries

- No ActivityPub library.
  The documents are Go structs shaped like ActivityStreams, with fields of their own for what ActivityStreams lacks, such as priority and labels.
  [`go-ap/activitypub`](https://github.com/go-ap/activitypub) was the candidate, but it has one maintainer and no tagged releases, and most of what it offers is generic JSON-LD handling that servers talking only to each other don't need.
  If federating with other software becomes a goal, it is the place to start.
- [`yaronf/httpsign`](https://github.com/yaronf/httpsign) for RFC 9421 HTTP message signatures.
  It is Apache-2.0, active through December 2026, and tagged, at v0.7.0.
  Mastodon and most of the fediverse still sign with the older Cavage draft, but v1 peers only with orca-tasks servers, so RFC 9421 alone is enough.
- [`coder/websocket`](https://github.com/coder/websocket) for the local server's connection.
  It is ISC-licensed and released v1.8.16 in December 2026.
  `gorilla/websocket` is the older choice, but has had no commits since March 2025.
- `go-fed/activity`, the best-known Go ActivityPub library, has had no commits since December 2022, so it doesn't meet the maintained-dependency principle.

## Other servers in a hosted project

A hosted project's administrator can invite people on other public servers, the same as any project's administrator.
Their servers can't reach the laptop, so they follow the mirror instead of the home.
The mirror passes their writes to the laptop over the WebSocket, and sends them the changes the laptop accepted, in the home's sequence.
Only the project's administrators can invite anyone, so the mirror's server and its users can't add people to a project they aren't members of.

## Open questions

None yet.
