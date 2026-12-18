# orca-tasks design

## Summary

orca-tasks is a self-hosted task tracker.
It stores tasks in Postgres and serves them through a subset of the Jira Server REST API, so Orca's Tasks page can use it as a Jira site.
A CLI calls the same API, so Claude Code agents can read and change the same tasks through a skill.

Several people share one server.
Each has their own login, agents, and API keys, and sees only the projects they belong to.

The web interface manages accounts, projects, and access, and is a task manager of its own.
People work with tasks in Orca or the browser, and agents work with them through the CLI.

## Project

- Repository: `github.com/leightweight/orca-tasks`.
- Go module: `github.com/leightweight/orca-tasks`.
- One binary, `orca-tasks`, holds the server and the CLI.
- License: MIT.
- Container image: `ghcr.io/leightweight/orca-tasks`.
- Helm chart: `oci://ghcr.io/leightweight/charts/orca-tasks`.

## Principles

- Use maintained open source dependencies instead of writing our own, so the project has less code to maintain.
- Every read and write is scoped to the caller's project memberships.
  A [share link](#sharing) is the one exception, and reaches only the issue it was made for.
- Never store a password, an API key, or a recovery code in plain text, and never log one.
- Implement only the parts of the Jira API that Orca and the CLI call.
- Keep all state in Postgres and the attachment directory, so a restart loses nothing.

## Concepts

### Principals

A principal is anything that can authenticate and act on tasks: report an issue, comment, or upload an attachment.
There are two kinds.

- A user is a person.
  Users sign in to the web interface with a username, a password, and a TOTP code.
- An agent belongs to one user, such as `claude` acting for that user.
  Agents can't sign in to the web interface.
  They authenticate only with API keys.

A username starts with a lowercase letter and holds only lowercase letters, digits, `.`, `_`, and `-`.
An agent's name follows the same rule, but only has to be unique among its owner's agents.
Its username is the owner's and its name joined by `/`, as in `alice/claude`.
Jira identifies people by name alone, so the API and JQL use that full username, and because usernames can't contain `/`, it never collides with a user's.
Each principal also has a display name, and users have an optional email address.

A user can be a site administrator.
The first user is one, and site administrators can make others one.

### Projects

A project has a numeric ID, a name, and a key, such as `OPS`.
The ID identifies the project everywhere in the database and the API.
A key starts with an uppercase letter and holds only uppercase letters, digits, and underscores.

Keys aren't unique across the server, so two teams can each have an `OPS` project.
They are unique for each user, through the key each member sees.
See [Project keys](#project-keys).

Issue numbers count up per project and are never reused.

Users are members of projects, with one of two roles.

- A member can read and change every issue in the project.
- A project administrator can also rename the project, add or remove members, and delete the project.

Any user can create a project and becomes its first administrator.
A project always keeps an administrator: the last active one can't leave or become a member until someone else is an administrator.
A lock on the project makes two administrators leaving at once count each other correctly.

### Choosing people and recording actions

People are chosen, and actions are recorded.

- Wherever someone picks a person, the choice is a user: an issue's assignee, Orca's assignee picker, user search, and project members.
  Agents never appear there, and the API refuses to assign one.
- Wherever something records who acted, it may be a user or an agent: an issue's reporter, a comment's author, an attachment's uploader, and history entries.
  A comment's author and a history entry's actor may also be a guest using a share link.
- An agent acts for its owner.
  Assigning to `-1`, Jira's automatic assignee, assigns the caller's user, so an agent assigns its owner.
  Wherever a permission depends on who did something, such as deleting an issue or an attachment, the owner and their agents count as one, and an agent has its owner's role.

### Memberships

A membership is a row joining a principal to a project, and it is how tasks refer to people.
An issue's reporter and assignee, a comment's author, an attachment's uploader, and a history entry's actor all reference a membership, not a principal.
A comment or history entry from a guest references the share instead of a membership.
A composite foreign key on the project ID makes it impossible for an issue to reference a membership in another project.

Removing a member soft-deletes the membership.
The principal loses access to the project, and everything that references the membership still shows who it was.
Adding the principal back restores the same membership, so their earlier work is theirs again.
An issue keeps its assignee when the assignee is removed, and the API reports that user as inactive until someone reassigns it.

Agents get memberships too, so their work is attributed to them.
An agent has a membership in every project its owner is a member of.
The server creates and removes them with the owner's memberships and when the agent is created, so an agent can reach exactly the projects its owner can, under the owner's keys.

### Project keys

Each user's membership has the key that user sees the project under.
It starts as the project's key, and it is unique among the user's active memberships.
An agent's membership uses its owner's key.

When a user is added to a project whose key they already use, the membership gets the key with the lowest free number appended, such as `OPS2`.
The user can change the key for any of their memberships on the project's page, to replace that suffix with something clearer.

An issue's key is the viewer's key for its project followed by the issue number, such as `OPS-12` for one member and `OPS2-12` for another.
The API, JQL, the CLI, and `/browse` links all use the caller's keys.
The site administration pages show the project's own key and its ID.

Two members with different keys for a project see different keys for the same issue, so a key written in a comment means what it meant to its author.
Changing a membership key also changes that user's issue keys, so Orca worktrees linked to the old keys lose their link.

### Issues and comments

An issue has a summary, a Markdown description, a status, a type, an optional priority, an optional assignee, an optional parent, a reporter, labels, and created and updated times.
A comment has a Markdown body, an author, and created and updated times.
Descriptions and comments are GitHub-flavored Markdown, so tables, task lists, strikethrough, and bare links render.

Statuses, issue types, and priorities are shared by every project and seeded on first start.

| Statuses | Category |
| --- | --- |
| To Do | new |
| In Progress, In Review, Blocked | indeterminate |
| Done, Cancelled | done |

Issue types are Task, Bug, Story, Epic, and Chore.
Priorities are Highest, High, Medium, Low, and Lowest.

### Deleting an issue

The reporter and the project's administrators can delete an issue, from its edit page in the web interface, through the API, or with `task delete`.
An issue made by mistake is what deletion is for.
Moving an issue to Cancelled keeps its record, so that is the way to drop work that was real.

An issue with child issues can't be deleted until each child is moved to another parent or deleted.
The check runs under the project's lock, the same one that changing a parent and creating an issue take, so a child can't appear between the check and the delete.

Deletion removes the issue, its comments, its history, and its attachment rows in one transaction.
The attachment files go in the next cleanup pass, and the server logs who deleted which issue, since the issue's own history goes with it.
Its number isn't reused, because numbers come from a counter on the project.
There is no undo.

### Parents

An issue's parent is another issue in the same project, such as the epic a task belongs to.
Any type can be a parent, and parents nest to any depth.
An issue can't be its own parent or the parent of an issue above it.
The server checks for cycles under a lock on the project, so two edits at once can't make one between them.
Its history entries record the parent's issue number, which is the same for every member, unlike its key.

### History

The server records every change to an issue in the same transaction as the change.
An entry has the issue, the actor's membership, the time, the field, and the old and new values.
Creating an issue, adding a comment, and adding or deleting an attachment also get entries.

Nothing reads the history yet.
It is there for a task view in the web interface or the API to show later.

### Deleting a project

A project administrator or a site administrator can delete a project from its page in the web interface, after typing its key to confirm.
Deletion removes the project's memberships, issues, comments, history, and attachment rows in one transaction.
The attachment files go in the next cleanup pass.
There is no undo.

### Attachments

An issue can have attachments.
Each has a numeric ID, a filename, a MIME type, a size, a SHA-256 digest, an uploader, and a created time.
The ID is numeric because Orca finds attachment IDs in descriptions with a pattern that only matches digits.

The server stores metadata in Postgres and contents as files under the data directory, named by ID.
An upload goes to a temporary file first and is renamed into place after the row commits.
At startup, and then daily, the server deletes files with no row and temporary files older than a day.

The uploader and the project's administrators can delete an attachment.
The maximum upload size is configurable and defaults to 25 MiB.

Orca shows images from attachments inline in an issue's description.
It reads the issue's `attachment` field and the rendered description, and downloads each image the description links to.
A description embeds an attachment with Markdown such as `![diagram](https://tasks.example.com/secure/attachment/42/diagram.png)`.

## Access

- A principal sees a project, its issues, comments, and attachments only through an active membership.
- A principal sees another principal, in user searches and on issues, only when they share a project.
  The exception is the Add a member page: a project's administrators see the users of the servers this one is connected to, since connected servers share their user lists.
  An issue can still show a reporter or comment author whose membership has since been removed.
- A new assignee must be a user with an active membership in the issue's project.
- A guest with a share link sees one issue, as [Sharing](#sharing) describes, and nothing else.
- An API key can be limited further, as described in [API keys](#api-keys).
- Site administrators manage users and see per-user counts.
  They read task contents only through their own memberships, like anyone else.
  A site administrator can add members to any project, so a project whose administrators have all left can be recovered.
- A disabled user can't sign in, and neither the user's API keys nor their agents' keys work.
  Their tasks, comments, and attachments stay, attributed to them.
  Principals are disabled, never deleted, so attribution survives.

## Sharing

A member can share an issue with someone outside the project through a share link.
Whoever has the link can read the issue and comment on it, under the name given when the link was made, from any number of devices.
The link stays valid until it expires or someone revokes it.

A share belongs to one issue and has a name, such as `Tyler`, the membership of the user who created it, an optional expiry, and when it was last used.
The name is only a label.
Two shares with the same name, on the same issue or on different ones, are unrelated, and nothing groups them as one person.
The web interface shows a guest as their name followed by `(Guest)`, as in `Tyler (Guest)`.

### Making and managing shares

A Share button on the task's page opens `/browse/{key}/shares`, which lists the issue's shares that haven't been revoked, with each one's name, creator, creation time, last use, and expiry.
Any member can see the list.
The share's creator and the project's administrators see each share's link with a Copy button, and can replace or revoke it, after a page that asks first.
In a federated project, they see a link for each server that serves the share, as [Shares across servers](#shares-across-servers) describes.
An expired share stays in the list, without its link, until someone revokes it.
A new share, from `/browse/{key}/shares/new`, needs a name of up to 100 characters and an expiry: 7, 30, or 90 days, a year, or never.
The expiry is fixed once the share exists.
Only users create shares, from the web interface, so agents and the API can't.

Revoking a share marks it revoked instead of deleting it, so its comments keep the guest's name.
A share stays valid when its creator leaves the project or is disabled, so a project administrator revokes it if it shouldn't.
Deleting the issue or its project deletes its shares.

### Links

A link is `{base}/s/{id}/{token}`, where the ID is the share's random public ID, 16 hexadecimal characters, and the token is an HMAC-SHA256 of the share's row ID and generation.
The public ID only names the share and isn't secret; it keeps the server's count of shares out of its links.
The HMAC key comes from `ORCA_TASKS_SECRET_KEY` through HKDF, so share links and TOTP encryption use separate keys.
The database stores no token, which lets the dialog show a share's link again at any time without storing a secret.
Replacing a link increments the generation, so the old link stops working and the share keeps its name and comments.
Tokens are 256 bits, so guessing one isn't worth limiting, as with reset links.

Opening a link answers with a short page that sets an `HttpOnly`, `SameSite=Lax` cookie holding the token for that share, and moves the browser to `/shared/{id}` with a `<meta http-equiv="refresh">` tag.
The token then leaves the address bar and the browser's history, and the Referer header sent to sites the issue links to can't carry it.
Each device that opens the link gets its own cookie, named for the share, so a guest with links to several tasks keeps them all.
The cookie lasts until the share expires, or 400 days, the most browsers keep one, for a share that never expires.
The page works with scripts blocked, since the refresh tag needs none.
Guest pages also send `Referrer-Policy: no-referrer`.
The request log records `/s/{id}` without the token.

### Link previews

Share links usually travel through chat apps such as Slack and Signal, which fetch a link to show a preview.
The page at `/s/{id}/{token}` carries Open Graph tags, so a person who has sent several links can tell them apart.
It answers with those tags itself, rather than redirecting, because preview fetchers don't keep the cookie and would only reach a page they can't open.

- `og:title` is the issue's key and summary, as in `SQLMESH-41: Backfill the orders model`.
- `og:description` names the guest, as in `Shared with Tyler`.
- `og:site_name` is `orca-tasks`, and `og:url` is the link itself.

The preview leaves out the description and comments.
A chat app keeps its copy of a preview after the link is revoked, so it should hold only what identifies the link.
An expired or revoked link's page has only `orca-tasks` as its title, and says the link no longer works.

Preview fetchers open links too, so only `/shared/{id}` records a share's last use, at most once a minute.
A preview then doesn't look like the guest opening the task.
Slack fetches previews from its own servers, so a server it can't reach shows no preview.
Signal makes the preview on the sender's device, and only for HTTPS links.

### What a guest sees and does

The guest page shows the issue's key, summary, type, status, priority, assignee, reporter, labels, description, comments, and attachments.
The key is the one the share's creator sees.
Comments from members show their display names.
The page has no sidebar and links to nothing else on the server.
It doesn't use the session, so a member who opens a share link sees what the guest sees.
Issue keys in the description and comments show as plain text, and the parent and child issues aren't shown.

A guest can add comments and download the issue's attachments, and nothing else.
They can't edit the issue, change its status, attach files, or search.
A guest never appears in the assignee picker, user search, or member lists.

A guest's comment records the share as its author, and its history entry records the share as the actor.
The API reports that author with the name `share:{id}`, which no username can match, and the display name `Tyler (Guest)`.
Nothing can assign an issue to that name, and searching for it finds nobody.

[Local mode](#local-mode) has no sharing, since it listens only on 127.0.0.1 and nobody else could open a link.
It hides the Share button, and its `/s/` and `/shared/` routes answer 404.

## Federation

Servers can share projects, so a project can have members whose accounts are on other orca-tasks servers.
Each project has one home, the server it was created on, which orders its changes and numbers its issues.
Every other server with a member in the project keeps a full copy of it, called a replica.
[The federation proposal](federation.md) has the parts not built yet, with diagrams.

### Peers

Federation is off until a site administrator turns it on, on the `/admin/federation` page, or makes or uses a federation token there, which turns it on.
Two servers connect with a federation token: a site administrator of one makes it, sends it to an administrator of the other by any means, and they paste it on their Federation page.
The token is `orca-tasks-federation:` followed by base64url JSON with the first server's base URL, a one-time code, the fingerprint of its key, and optionally a name for a local server.
It isn't a link, so nobody opens it by mistake.
The first server keeps only the code's hash, and the code works once, within a week, until a site administrator deletes it.

The second server fetches the first one's Ed25519 public key from `/federation/actor`, which is the one federation route that answers without a signature, and refuses to go on unless it matches the fingerprint.
It then redeems the code at `POST /federation/redeem` with its own public key and its base URL.
The first server checks the code before anything else, so a stranger can't make it fetch an address of their choosing.
The first server fetches the key at that base URL and refuses unless it is the same key, which shows the second server controls the address, then approves it.
The second server approves the first in turn, so the two can't end up approved on only one side.
A server already approved with the same key stays approved, and one approved with another key has to be removed first.
A server can't use its own token.
Removing a server keeps its row, so its users' past work keeps their names, and stops every request from it.
Removing a local server also closes its connection, so no request reaches it through this server, and its Federation page shows the public server as not connected.
Connecting again takes a new token, and the server then follows again the projects it still has active members in, getting their log from the start and skipping what it already has.

Each server makes its key pair the first time it starts, and keeps the private key encrypted with the secret key, like TOTP secrets.
Every request between servers carries an RFC 9421 signature, made with `yaronf/httpsign`, over the method, the body's digest, and an `Orca-Tasks-Target` header with the full URL the sender meant.
The receiver checks that header against its own base URL, since a proxy can change the host and scheme it sees, so a request signed for one server can't be replayed at another.
Signatures expire after five minutes.
Requests to other servers don't follow redirects, since a server answers at its own address.
Every route but the server's actor needs a signed request from an approved server, so a stranger can't look up users or read projects, and they all answer 404 while federation is off.
A server speaks only for its own users: an activity's actor and ID must be under the base URL of the server that signed it.
A replica applies the home's changes only to the project they're for: a share's URL must be under the home's, and changes to shares, attachments, and guests' comments find them within the project.
A server's key ID is its actor URL, and the receiver finds the peer by the base URL in front of `/federation/actor`.

### Local servers

A server in [local mode](#local-mode) listens only on 127.0.0.1, so it federates by connecting to one public server, with a token from that server.
A local server can't make tokens until it connects, since no server could reach it to redeem one.
It redeems a token like any server, but with no base URL, and the public server knows it by a name: the one in the token, if its site administrator chose one, such as `dans-laptop`, or else the one the local server suggests, which is its machine's host name.
The public server answers with the name, which the local server keeps for good.
A local server has no address to prove who it is, so taking the name of one a site administrator removed, which brings back its people and their projects, takes a token that names it.
Its users are then `name@dans-laptop` on the public server, and its actors and objects live under `{public server}/federation/local/dans-laptop`.
Checks that an actor belongs to a server compare URL prefixes, so the public server never takes a local server's actors for its own, and a local server can't speak for the public server's users.

The local server opens a WebSocket, through `coder/websocket`, to `/federation/local/{name}/connect` with a signed request, and keeps it open while it runs.
It pings every 30 seconds, and reconnects after a drop, waiting from one second up to a minute between attempts.
Requests the local server makes go to the public server as usual.
Requests the public server makes to it, such as invitations and new log entries, travel over the connection as signed HTTP requests in JSON frames, and the local server answers them through the same federation routes other servers call.
A request to a local server that isn't connected fails, and the delivery loop sends its changes when it connects.
Messages on the connection carry bodies up to the larger of 4 MiB and the upload limit, so attachments travel over it too.

Other servers reach a local server through its public server too.
The public server relays any request under `/federation/local/{name}/` over the connection and sends back the answer, and the local server checks the request's signature itself.
Once connected, a local server makes and redeems federation tokens like a public server, at the address it has through its public server.
Another server knows it by its name, as in `dan@dans-laptop`, and sends it requests through the public server, while the local server sends its own requests straight to the other server.
The Federation page shows whether each local server, or on a local server the public server, is connected.

A local server's Disconnect button, or removing its public server from its approved servers, ends the link.
It stops trusting the public server, closes the connection, turns federation off, and drops its name, so the Federation page offers to paste a token again.
Copies of the public server's projects stay, and stop receiving changes.
Turning federation off on a local server closes the connection too, and turning it back on opens it again.

### Hosted projects

A local server's project administrator can have its public server keep a copy of a project, called a mirror, from the Hosting section of the project's settings.
The local server stays the home.
It makes the public server a follower marked as the mirror, and sends a `Host` activity, and the public server downloads the project before answering.
Nobody on the public server sees the mirror unless they're a member, its site administrators see its counts like any project's, and it shows as hosted next to its home's name.
A mirror keeps following when its last member on the public server leaves, and the home keeps sending it changes without any members there.
Stop hosting sends `Unhost`, and the public server deletes the mirror, or keeps it as an ordinary copy if someone there is a member.
Deleting a hosted project deletes its mirror the same way.
Changes made on a mirror go to the home like any copy's, so they need the local server running.

### Remote people

A user on another server is a remote principal here, with the username `name@host`, as in `dan@tasks.example.org`.
Local usernames can't contain `@`, so a remote one never collides with them.
A remote principal has no password, can't sign in, and isn't one of the server's own users on the administration pages.
A remote person's display name ends with their server, as in `Dan Smith (tasks.example.org)`, everywhere names show, the API included, so people with the same name on two servers can be told apart.
Servers send each other the name without it, and each adds the server it knows the person by.
An agent of a remote user is a remote agent whose owner is that user.

Servers find users by WebFinger, at `/.well-known/webfinger`, and read their actors at `/federation/users/{username}`.
An approved server also lists its users, by username and display name, at a signed `GET /federation/directory`, leaving out agents and disabled users.
The Add a member page asks every approved server for its list at once, waiting two seconds for each, and suggests their people, as `name@host`, along with the people the administrator already shares a project with.
Connecting two servers therefore shares their user lists with each other's project administrators.
A document that mentions someone, such as an issue's reporter, carries their actor URL, username, server, and display name, so a replica can record people from servers it never talked to.
A replica checks that each person's actor URL is under their server's base URL when it knows that server, and otherwise that it is at their server's host, or under `/federation/local/{name}` for a local server.

### Joining a project

A project administrator adds someone on another server from the Add member page by entering `name@host`.
The home sends their server an Invite, which shows on their Projects page until they join or decline.
Declining sends the home a `Reject`, and the home drops the invitation.
Until then, the project's members page lists it as waiting to accept, and its administrators can withdraw it, which sends their server an `Undo` that removes it from the Projects page.
If their server misses the `Undo`, joining gets a 410 from the home, and their server drops the invitation and says it was withdrawn.
Joining sends an Accept to the home, which adds the membership and makes the joiner's server a follower of the project.
The joiner's server then downloads a snapshot of the project, with its members, issues, comments, history, and attachment metadata, and the log after it.
A replica's members see it on their Projects page with its home's host, and work on it there like any other project.
Its administration, such as adding members or renaming it, happens on the home.

### Changes

The home logs every change to a federated project, one that another server follows or ever did, or that has a member on another server, in the same transaction as the change, with a sequence number, so a server that follows it again gets what it missed.
A replica applies the log in order and remembers the last number it applied.
The transaction that logs a change also sends a Postgres `NOTIFY`, which wakes the home's delivery loop to send new entries to each follower.
The loop also runs every 30 seconds, to retry deliveries that failed.
A replica that misses some entries fetches them from `/federation/projects/{id}/log`.

A change made on a replica, through the web interface, the API, or the CLI, goes to the home first.
The home checks the actor's membership and role, applies the change under the same locks as a local one, and answers with every entry the replica hasn't applied, the change included.
The replica applies them before the request returns, so the person sees their change at once, and a new issue gets its number from the home.
A home that doesn't answer within five seconds fails the change through the API with HTTP 503, and nothing is queued, so a caller like Orca never holds a key for an issue that doesn't exist yet.

In the web interface, a new issue, a comment, a guest's comment, or an edit to an issue made while the home can't be reached waits on the replica instead.
The replica doesn't apply it to its copy.
The issue's page lists it under "Changes for" the home, as waiting, and the guest page lists a guest's own.
A new issue has no number, and so no key, until the home gives it one, so it waits in a list at the top of the project's task list instead.
The delivery loop sends a project's waiting changes in the order they were made, stopping at the first one the home still can't take, and tries again after 30 seconds, doubling up to 15 minutes.
They go at once when the home is evidently back: a local server that is the home reconnects, the home sends the replica changes, or a local server that is the replica reconnects to its public server, through which it reaches every home.
The home applies each like any change and answers with the entries the replica is missing, and the replica applies them.
A home that already applied a change, because the replica never heard its answer, finds it in its log by the activity ID and doesn't apply it twice.
A change the home refuses, such as an edit to text someone changed meanwhile, or one that waited a week, stays listed as not delivered with why, until its author clears it.
Its author can also withdraw one that is still waiting.
Deleting an issue, attachments, and shares still need the home.

An edit to a summary or description carries the text it replaced.
If the home's text has changed since, the home refuses the edit, the replica shows "Someone changed this text since you started editing it", and the replica has the newer text once it applies the answer.
Other fields take the last change the home receives.
Label edits travel as labels added and removed, so two people's label changes both land.

### Attachments across servers

Attachment IDs belong to the server that numbered them, so a replica stores text with links to its own copies.
It rewrites links to the home's `/secure/attachment/{id}` when it applies text from the home, and back when it sends text home.
A replica downloads each file from its home's project with a signed request, at `/federation/projects/{id}/attachment`, naming the attachment by its URL, in the background, and checks it against its SHA-256 digest.
It never fetches a URL the home sent, which could point anywhere.
A download that fails waits ten minutes before the next try, so it doesn't hold up newer ones.
An upload on a replica goes to the home first as a signed POST of the file's bytes, and the replica keeps its own copy of the file without downloading it back.
Its `Add` activity, naming the uploader, the issue, and the file's name and type, goes in the query string, which the signature covers, and an agent's first upload introduces it like any other first change.

### Shares across servers

A share belongs to the project, like a comment, so every copy has it.
Making, replacing, and revoking a share log the share's whole state, and replicas apply it, matching the share by the home's URL for it, `/federation/shares/{id}`.
A member of a replica makes, replaces, and revokes shares through the home, which applies the same rules as for its own members: any member makes one, and its creator and the project's administrators change it.
Each server that has a copy and guests can reach serves the share at a link of its own, with its own ID for the share and a token from its own key.
Revoking or replacing a share on the home reaches every copy through the log.

The Share page lists a share's links, one for each server that serves it, labeled by host, with when a guest last opened each.
The home asks every server that follows the project for its link, and a replica asks the home, with a signed `GET /federation/shares/link` naming the share and the member.
A server answers only the project's home, or on the home only a follower, and only for a member who may see the link: the share's creator or a project administrator.
Each request has three seconds, and a server that doesn't answer gets a row saying so instead of a link.
Making or replacing a share on its home sends it to the servers that keep the project, for up to three seconds, before the Share page loads, so their links show straight away; a server that still doesn't have it says so, rather than seeming not to serve links.
A local server serves no links, so nobody asks it, and its Share page exists only once it connects to a public server.
Until something serves the project's links, the page says so and suggests hosting the project.

A guest has no actor, so the server whose link they used sends their comment to the home as its own server actor, naming the share.
The home accepts it only from a server that follows the project, for a share that still works, on the share's issue.
On a replica, a guest's comment belongs to the replica's copy of the share, or carries the guest's name when the replica doesn't have the share, such as one revoked before it joined.
If the home can't be reached, the guest's comment isn't saved, and the guest page says so and keeps their text.

### Leaving and deleting

A member of a replica leaves from the replica's members page, which sends a `Leave` to the home.
The home removes them under the same rules as its own members, so the project's last administrator can't leave, and the replica applies the change from its answer.
Leaving needs the home to be reachable.
Once nobody on the replica's server is a member, the replica deletes its copy, since nobody there could see it, unless it is a mirror.
A replica's administrators manage other members on the home, so its members page offers only leaving.

When the home removes the last of a server's members, the home stops sending it changes, and its copy stays read-only.
If one of them is invited again and joins, a fresh copy replaces the read-only one, since it missed what changed meanwhile.
The old copy steps aside while the new one downloads, and comes back if the download fails; a copy that can't come back, such as after a crash, goes when a later join succeeds.
Deleting a project on its home tells its replicas, which keep their copies read-only too.

A member of a replica whose home deleted the project, or whose home server is no longer approved, can make the copy a project of the server's own from the project's settings.
It keeps its tasks, numbers, comments, history, attachments, and shares, and numbers new tasks after the highest it has.
People on other servers leave it, since it isn't shared with them, and the member who forks it becomes an administrator.
Changes waiting for the old home are dropped, and the project never follows that home again.
A live copy can't be forked.

### Moving a project

A project's administrator on its home can move the home to an approved public server that keeps a copy, from the project's settings.
That server needs one of its people to be an administrator of the project, since only a home's own people manage it.
A local server can move its project to its public server this way.

Every server with a copy must have every change first, since the new home's log starts where the old one stopped, so the old home delivers the project's changes and refuses to move while any copy is behind.
It sends the new home a `Move` with the last change's number, and the new home refuses unless it has that change.
The old home keeps the project locked from that check until it is a copy, so no change logs in between: one that waits for the lock finds the project moved and fails, and one from another server's copy goes to its queue.
It delivers before taking the lock, and again for at most five seconds if something changed meanwhile, so writes don't wait long.
The move carries on if the person who asked for it leaves, for up to a minute, so the two servers can't both end up the project's home.
The new home remembers the project's URL at the old home and the change it took over at, and answers the old home asking again the same way, so an old home that never heard the answer finishes the move by trying again.
If the old home took changes since, the project has two homes.
Each refuses the changes the other sends, rather than answering that it has no such project, so neither counts them as delivered and loses them, and the refusal names the refusing server's project, so each records the split and stops sending to the other.
The new home finds the old home's changes by the URL it moved from, and the old home finds the new home's by the URL the new home's announcements say the project moved from.
Only a server that can have taken the project is believed: the old home records the server it's moving a project to before it asks, and clears it when the move finishes or that server refuses outright, and it believes a split only from that server, for a project URL on it; the new home believes one only from the server the project moved from.
So an approved server can't claim a project it was never asked to take, and the old home never downloads from a URL another server chose.
While a move's answer may have been lost, the project can move only to that server again, which finishes the move, and while it has two homes it can't move at all, so a later move can't replace the one server whose claim counts.
The record stays until a move to that server finishes, even if that server never got the move, since the old home can't tell the difference.
The old home's settings show the split with "Keep {new home}'s version", and the new home's say its administrators settle it there.
Both project's task lists tell every member the project has two homes and that changes don't reach the other until it's settled.
Keeping the new home's version downloads it, so a failure changes nothing, then makes the old home's version a separate project, named with " (this server's copy)", with its own people and its changes since the move.
The new home's version takes the keys this server's people knew the project by, and the separate project takes new ones.
The servers that followed the old home download the new home's version fresh, since they have the old home's changes, which the new home's log doesn't, and keep their keys too.
Their changes that waited for the old home move to the fresh copy as not delivered, so their authors still see them.
Share links stay with the version they were made on: guests' links on the old home show its separate project, and the fresh copy's shares have links of their own.
The new home stops noting the split when the old home downloads its version.

A fresh copy that replaces an old one, when someone rejoins a project, keeps the old copy's keys the same way.
The new home's copy becomes the project: it numbers new tasks after the highest it has, follows every server with members, the old home included, and marks any changes it was holding for the old home as not delivered.
The old home then becomes a copy of the new one, and tells the other copies, which follow the new home if they trust it and otherwise keep their copies read-only.
Comments, attachments, and shares keep the URLs they had, which name them on every server, and the new home finds them by those URLs.

A replica that misses the move keeps sending to the old home, which refuses, and a copy that was behind when the project moved can't catch up, since the new home doesn't have the old log.

## Accounts

### First run

While the database has no users, the server logs a one-time setup code at startup and every page redirects to `/setup`.
The setup form asks for the code, a username, a display name, and a password.
It then enrolls TOTP, as below, and creates a site administrator once the user confirms a code.
The setup code stops someone who reaches a fresh install first from claiming it.

The server creates the first user in a transaction under a Postgres advisory lock that checks again for existing users, so two setup requests at once produce one administrator.

### Sessions and passwords

The web interface uses cookie sessions stored in Postgres through `alexedwards/scs` and its `pgxstore`.
A session lasts 30 days, or 7 without use.
The cookie is `HttpOnly` and `SameSite=Lax`, and `Secure` when the base URL is HTTPS.
`net/http.CrossOriginProtection` rejects cross-origin form posts.

Passwords are hashed with Argon2id through `alexedwards/argon2id`.
A user changes their own password by entering the current one and a TOTP code.
Changing a password ends the user's other sessions.

There is no email.
A site administrator resets an account by generating a one-time link, valid for 24 hours, and handing it to the user.
The link sets a new password and enrolls a new TOTP secret, so it also recovers a lost authenticator.
Creating a user works the same way.
The administrator enters the username and display name and gets a link where the new user sets a password and enrolls TOTP.

If the only administrator is locked out, `orca-tasks admin reset-link <username>` run inside the server's container prints a link.
It connects to the database directly, so it needs no API key.

### Sign-in limits

The server limits failed sign-ins with `sethvargo/go-limiter`, keyed by client IP and separately by username.
It allows 10 failures in 15 minutes for each, counting wrong passwords, TOTP codes, and recovery codes.
Further attempts get HTTP 429 until the window passes.
The limits apply to the setup code and API key authentication too.
Reset links are 256-bit random tokens, so guessing one isn't worth limiting.
The counters are in memory, which is enough for the chart's one replica.

The client IP comes from the [trusted proxies](#client-addresses), so the limit applies per client and not to the ingress as a whole.

### Two-factor authentication

On a shared server, every user must use TOTP, including the first administrator.
A user has no way to turn it off.
[Local mode](#local-mode) is the one exception: it signs in with a password alone.

- Enrollment shows a QR code and the secret, and finishes when the user enters a valid code.
  An account that hasn't finished enrollment can't sign in or use API keys.
- Enrollment also shows 10 single-use recovery codes, stored as hashes.
  A recovery code replaces a TOTP code at sign-in.
  A user can generate a new set, which replaces the old one.
- Sign-in asks for the password, then the TOTP code.
- The server accepts a code from one 30-second step either side of now, and records the last step used so a code can't be used twice.
- Creating an API key, changing a password, and generating recovery codes ask for a current TOTP code.

`pquerna/otp` generates secrets, QR codes, and validates codes.
TOTP secrets have to be readable to check codes, so they can't be hashed.
The server encrypts them with `golang.org/x/crypto/nacl/secretbox`, using a key from its configuration.

API keys don't take a TOTP code, because they're for programs.
Only a user who signed in with TOTP can create one.

### Agents

A user creates agents from their account page.
An agent has a name, such as `claude`, which makes its username `alice/claude`, and a display name, such as `Claude`.
The owner can rename, disable, and enable their agents.

### API keys

A user creates API keys for themselves and for each of their agents.
A key has a name, such as `laptop` or `orca`, and an optional expiry.
The server shows the key once, when it is created.

A key can be narrower than its principal, so a key that leaks from a laptop does less damage.

- Its access is read and write, or read-only.
  A read-only key gets HTTP 403 on any route that changes something.
- It reaches all of the principal's projects, including ones joined later, or only the projects chosen when it is created.
  A key limited to projects sees nothing else, not even the other projects' names.

Both are fixed when the key is created.
To change them, create a new key and revoke the old one.
The key list shows each key's access and projects, its last use, and its expiry.

Keys are `otk_` followed by 32 random bytes in base32.
The database stores the SHA-256 hash of each key, which is enough for random keys of this length.
The server records when each key was last used, at most once a minute, to keep writes down.
A user can revoke any of their keys or their agents' keys.

## Web interface

The web interface is server-rendered `html/template` pages embedded in the binary.
[Oat](https://oat.ink) styles the pages, and its small script positions menus and opens the sidebar on phones; `internal/web/static/style.css` adds the layout and what Oat doesn't cover.
The binary embeds a pinned copy of Oat in `internal/web/static/oat/`, so pages load nothing from another site and work in local mode without a network.
`mise run oat:update [version]` replaces it.
`internal/web/static/app.js` adds a Preview button to Markdown fields, which shows the text as the server renders it through `POST /preview`.
Every page works with scripts blocked, since menus are native popovers, forms post and redirect, and the Preview buttons stay hidden.
Forms that create something have a page of their own, at the list's path followed by `/new`, linked from a button in the list's header.
A form that fails shows again with the problem and what was typed.

Pages are organized around projects.
A Projects link in the top bar opens the project list.
A sidebar has a project selector, which lists projects by name and ends with New project, then Tasks, Members, and Settings for the selected project, and, for site administrators, the administration pages at its foot.
The foot of the sidebar also shows the release the server runs, such as `orca-tasks 0.5.0`, to everyone signed in, so people can say which release they're on when they report a problem; pages for people who aren't signed in don't show it.
The selected project is the one the page belongs to, or the one the user opened last, and `/` opens that project's tasks.
A profile menu at the top right has Profile, API keys, Agents, and Sign out, and those three account pages share tabs.

Times read as relative, such as "4 days ago", and show the exact time in UTC on hover, since the server doesn't know the viewer's time zone.
Revoking a key, removing or leaving a member, deleting a task, disabling an agent or user, and changing site administration link to a page that says what will happen, and its button posts the change.

| Page | Who | Purpose |
| --- | --- | --- |
| `/setup` | Anyone, before the first user exists | Create the first administrator. |
| `/login`, `/logout` | Users | Sign in and out. |
| `/` | Users | Open the last project's tasks, or the project list. |
| `/account` | Users | Change display name, email, and password, and generate recovery codes. |
| `/account/keys` | Users | List and revoke the user's API keys. `/account/keys/new` creates one. |
| `/account/agents` | Users | List, rename, disable, and enable agents. `/account/agents/new` creates one. |
| `/projects` | Users | List the user's projects. `/projects/new` creates one. |
| `/projects/{key}/tasks` | Project members | List the project's tasks, filtered and sorted, or with `view=board` show them in a column per status. `/projects/{key}` leads here, and `/projects/{key}/tasks/new` creates a task. |
| `/projects/{key}/members` | Project members | List members, and let administrators remove them and change roles. `/projects/{key}/members/new` adds one, suggesting people the administrator shares another project with, including people on other servers, but not people on a server this one no longer trusts. |
| `/projects/{key}/settings` | Project members | Change the key the user sees the project under, and let administrators rename and delete it. |
| `/admin/users` | Site administrators | List users with their counts. `/admin/users/new` creates one. |
| `/admin/users/{id}` | Site administrators | Show one user's projects and counts, disable or enable them, grant administration, and generate a reset link. |
| `/admin/projects` | Site administrators | List every project with counts and members. |
| `/admin/projects/{id}` | Site administrators | Show one project's members and delete the project. `/admin/projects/{id}/members/new` adds a member, suggesting every user. |
| `/admin/proxy` | Site administrators | Show the connecting address, the forwarding headers, which hops are trusted, and the client address the server resolved. |
| `/browse/{key}` | Project members | Show one task with its parent, description, child tasks, comments, and attachments, under its project in the sidebar, and move it, assign it, comment, and attach files. `/browse/{key}/edit` edits it, and its Delete button leads to `/browse/{key}/delete`, which asks before deleting. Its Share button leads to `/browse/{key}/shares`, which lists the task's [share links](#sharing), and `/browse/{key}/shares/new` makes one. |
| `/s/{id}/{token}` | Anyone with a share link | Show the link's preview tags, set the share's cookie, and move to `/shared/{id}`. |
| `/shared/{id}` | Guests with the share's cookie | Show the shared task, add a comment, and download its attachments. |

Orca links each issue to `{site}/browse/{KEY}`, so a task's page lives at that path.
The task list's filters are URL parameters, so a view can be bookmarked: `show` (open, done, or all), `assignee` (me, none, or a username), `type`, `priority`, `labels`, `q` for text, and `sort` (created, priority, or key, else most recently updated).
The board shows done tasks too unless `show` says otherwise; with scripts running, dropping a card on another column moves the task, and without them a card links to its task.
The page turns them into JQL and filters with the same code as search, so a filter matches the same tasks in Orca, and a Filters/JQL switch swaps the filter bar for a JQL box that starts with the query the filters make.
With scripts running, changing a filter menu or clearing the search box applies the filters at once, and the Filter button hides.
With scripts blocked, the Filter button applies them.
A task's child tasks have Open, Done, and All tabs, through the `children` parameter.
Attaching a file on a task's page shows the Markdown that embeds it, to paste into the description or a comment, as `task attach` prints it.
The edit form sends each field as it was when the form opened, and saving changes only the fields that differ, so a change someone made in Orca meanwhile stays.

For each user, the user's page shows their projects, agents, active API keys, issues reported, issues assigned, comments, and attachments.
It also shows the bytes of description, comment, and attachment data from the user and their agents, the last sign-in, and the last API key use.
The user list shows the main counts and when each user was last seen, by sign-in or key use.

## Jira-compatible API

The server implements the routes Orca calls in the Jira Server and Data Center REST API v2, plus the agile board routes Orca uses to order its columns.
Version 2 sends descriptions and comments as plain text, so Markdown reaches Orca unchanged.

| Route | Purpose |
| --- | --- |
| `GET /rest/api/2/myself` | The calling principal. |
| `POST /rest/api/2/search`, `GET /rest/api/2/search` | JQL search. |
| `GET /rest/api/2/project` | Projects the caller can see, under the caller's keys. |
| `GET /rest/api/2/status`, `GET /rest/api/2/issuetype`, `GET /rest/api/2/priority` | The catalog, for the CLI. |
| `GET /rest/api/2/user/search`, `GET /rest/api/2/user/assignable/search` | Principals the caller shares a project with. |
| `GET /rest/api/2/filter/favourite` | Saved filters, empty for now. |
| `GET /rest/api/2/field` | Field metadata. |
| `POST /rest/api/2/issue` | Create an issue. |
| `GET`, `PUT`, `DELETE /rest/api/2/issue/{key}` | Read, edit, or delete an issue. |
| `PUT /rest/api/2/issue/{key}/assignee` | Assign an issue. |
| `GET`, `POST /rest/api/2/issue/{key}/transitions` | List statuses or move to one. |
| `GET`, `POST /rest/api/2/issue/{key}/comment` | List or add comments. |
| `POST /rest/api/2/issue/{key}/attachments` | Upload attachments. |
| `GET`, `DELETE /rest/api/2/attachment/{id}` | Read an attachment's metadata or delete it. |
| `GET /secure/attachment/{id}/{filename}`, `GET /rest/api/2/attachment/content/{id}` | Download an attachment's contents. |
| `GET /rest/api/2/issue/createmeta/{project}/issuetypes[/{type}]` | Create metadata. |
| `GET /rest/agile/1.0/board`, `GET /rest/agile/1.0/board/{id}/configuration` | One board per project, with a column per status. |

`DELETE /rest/api/2/issue/{key}` answers 204 No Content.
It answers 403 to a caller who isn't the reporter or a project administrator, and 400 for an issue with child issues.
Jira deletes the children too when the request has `deleteSubtasks=true`, but this server refuses either way, so nothing deletes a tree of issues at once.

An issue's `renderedFields.description` is its GitHub-flavored Markdown rendered to HTML by goldmark, with raw HTML dropped.
Orca finds the attachments to download in it.

An issue's `parent` field has the parent's ID, key, summary, status, and type, as Jira Cloud sends it.
Orca shows the key, summary, and type.
Creating or editing an issue sets the parent from `{"key": ...}` or `{"id": ...}`, and editing it to `null` removes it.
A parent the caller can't see, or one in another project, gets HTTP 400.

### Authentication

API routes accept an API key as `Authorization: Bearer <key>`, which is what Orca sends for a Server or Data Center site with a token and no username.
They also accept HTTP Basic with the principal's username and an API key as the password, for tools that only speak Basic.
They don't accept session cookies, so a page on another site can't make requests to the API with a signed-in user's cookie.
The one exception is attachment downloads, which also accept a session so the `/browse` page can show images.
They accept a share's cookie too, for the shared issue's attachments only, so the guest page can show them.

Uploads require the `X-Atlassian-Token: no-check` header, as Jira does, which a cross-site form can't send.

A key limited to some projects sees only those projects in every response, and a read-only key gets HTTP 403 from every route that isn't a `GET`, apart from search.

To connect Orca, a user opens Settings, then Integrations, then Jira, and enters the site URL, the Server / Data Center deployment, no username, and an API key as the token.

### Attachment downloads

Downloads send `X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox`.
PNG, JPEG, GIF, and WebP images are served inline.
Everything else, SVG included, is served with `Content-Disposition: attachment`, so an uploaded HTML or SVG file can't run script on the server's origin.

### JQL

JQL supports these operators and functions.

- `AND`, `OR`, and `NOT`.
- `=`, `!=`, `~`, `IN (...)`, and `IS EMPTY`.
- `EMPTY` and `NULL`, unquoted, mean no value with `=`, `!=`, `IN`, and `NOT IN`; `IS` and `IS NOT` take only those.
- `currentUser()` and relative dates such as `-7d`.
- `ORDER BY`.

`currentUser()` is the calling principal, and for an agent, its owner too, so an agent's `assignee = currentUser()` finds its owner's issues.
A field outside the ones issues have is an error, so a typo doesn't match every issue.
`sprint` is known but has no values, so Orca's `sprint in openSprints()` matches nothing.
`issue` is another name for `key`, and `id` is the issue's numeric ID.
`project = OPS` means the project the caller sees as `OPS`.
`parent = OPS-3` finds the issues under OPS-3, and `parent IS EMPTY` the ones without a parent.

The server loads the issues the caller can see and evaluates the query in Go.
`alecthomas/participle` parses the query.

### Created-issue workaround

After creating an issue, Orca opens its Tasks pane on it, and the pane's close button then does nothing.
The create path only opens the pane when its follow-up detail read, the one with `expand=renderedFields`, returns the issue.
The server fails that read for a few seconds after each create, which keeps the pane closed.
Remove this once Orca fixes the bug or lets plugins add task sources (stablyai/orca#26282).

The window is in memory, so with more than one replica a detail read can reach a replica that didn't see the create.
The chart runs one replica.

## CLI

The task commands are clients of the server's Jira-compatible API, so the server holds all the access rules and there is one API to maintain.

```sh
export ORCA_TASKS_URL=https://tasks.example.com
export ORCA_TASKS_TOKEN=otk_...

orca-tasks catalog
orca-tasks project list
orca-tasks task list 'project = OPS AND statusCategory != Done ORDER BY updated DESC'
orca-tasks task show OPS-12
orca-tasks task create OPS "Rotate the API keys" --type Task --priority High --label security --parent OPS-3
orca-tasks task edit OPS-12 --summary "..." --add-label blocked --remove-label security
orca-tasks task move OPS-12 "In Progress" --comment "Starting on the key rotation."
orca-tasks task comment OPS-12 -
orca-tasks task attach OPS-12 diagram.png
orca-tasks task delete OPS-12
```

`catalog` lists the projects, statuses, issue types, priorities, and users the other commands accept.
`task list` takes JQL.
`task show` prints the fields, the Markdown description, the child tasks, the comments, and the attachments.
`task create`, `task edit`, and `task move` print the task: a table row, or with `-f json` one object with the same fields as a `task list` row.
Each task in JSON output, including child tasks, has a `url`, its page on the server.
The CLI builds it from the issue's `self` link, which the server makes from its own base URL, so it's right whether the CLI reached the server by URL or by the local socket.
`task edit --priority ""` clears the priority, `--assignee ""` unassigns, and `--parent ""` removes the parent.
`--parent` on `create` and `edit` takes the key of an issue in the same project.
`--assignee` takes a user.
`--assign-to-me` on `create`, `edit`, and `move` assigns the caller's user, which with an agent's key is the agent's owner.
`task attach` uploads a file and prints the Markdown that embeds it, to paste into a description or comment.
`task delete` deletes a task, under the rules in [Deleting an issue](#deleting-an-issue), and prints its key.
Names of projects, statuses, types, and priorities are case-insensitive.
An unknown one exits with status 2 and lists the valid choices.

Output is a table by default and JSON with `-f json`.
`-` in place of a description or comment reads it from stdin.

Projects are created and managed in the web interface, not the CLI.
An agent's actions are attributed to it because the CLI uses one of its API keys.

The server-side commands are `orca-tasks serve`, which also applies migrations, and `orca-tasks admin reset-link`.

## Importing

`orca-tasks admin import` brings projects, issues, and comments in from another task list.
Like `admin reset-link`, it connects to the database directly, so it runs inside the server's container.

```sh
kubectl exec -i deploy/orca-tasks -- /orca-tasks admin import --owner alice - < export.json
```

The file is JSON, with `format` set to `orca-tasks-export` and `version` set to 1.

```json
{
  "format": "orca-tasks-export",
  "version": 1,
  "projects": [
    {
      "key": "OPS",
      "name": "Operations",
      "next_number": 13,
      "issues": [
        {
          "number": 12,
          "summary": "Rotate the API keys",
          "description": "Markdown.",
          "status": "In Progress",
          "type": "Task",
          "priority": "High",
          "assignee": "",
          "reporter": "claude",
          "labels": ["security"],
          "created": "2026-10-22T13:43:53Z",
          "updated": "2026-10-23T09:12:00Z",
          "comments": [
            {"author": "claude", "body": "Started.", "created": "2026-10-22T14:00:00Z", "updated": "2026-10-22T14:00:00Z"}
          ]
        }
      ]
    }
  ]
}
```

- `--owner` names the user who administers every imported project.
  An issue or comment with an empty reporter or author is theirs.
- People in the file are usernames.
  `--user OLD=NEW` maps one to a user or agent here.
  A name it doesn't map is looked up as a user, then as one of the owner's agents, so an export's `claude` finds `alice/claude` with no mapping.
- Every user the file names joins the project as a member, and every agent joins with its owner.
- An issue assigned to an agent goes to the agent's owner.
- Issues keep their numbers and times, and comments keep their authors and times, so `OPS-12` is still `OPS-12` for the owner.
  `next_number` keeps the counter past numbers the old list used up.
- Statuses, types, and priorities match the catalog by name, ignoring case.
- The import runs in one transaction.
  Before it writes anything, it checks the whole file and reports all the problems together: unknown names, statuses, types, and priorities, duplicate project keys, issue numbers that aren't positive or repeat within a project, empty summaries, and missing times or updates dated before their creation.
  It refuses a project whose key the owner already uses, so running it twice imports nothing the second time.
- `--dry-run` runs the whole import and rolls it back.
- Each imported issue gets an `imported` history entry.
- Attachments and saved filters aren't part of the format.

Each project costs a fixed number of queries whatever its size: one COPY for its issues, one query for their IDs, and one COPY for its comments.

## Claude Code skill

The repository ships the skill as a Claude Code plugin, so `/plugin marketplace add leightweight/orca-tasks` installs it.
The skill tells the agent to use the commands above, look before it writes, move tasks through their statuses with a comment, leave assigning to the user except to assign the user a task it starts, and leave other people's tasks alone unless asked.
It also tells the agent to use these commands instead of Orca's own Jira commands and skills, which act with the user's key, so its work stays under the agent's name.

## Storage

Postgres 16 or later.
goose applies migrations at startup, under its own advisory lock, so several replicas starting at once apply each migration once.
Migrations only go forward; there are no down migrations.
sqlc generates the query code from `.sql` files, and pgx runs it.

Tables:

- `principals`: users and agents, with `owner_id` set for agents, the password hash, encrypted TOTP secret, and last TOTP step for users, `site_admin`, `disabled_at`, and sign-in times.
  A remote principal also has its peer and actor URL.
- `recovery_codes`: the code hash, user, and when it was used.
- `projects`, with `id`, `key`, and `next_number`.
  A replica also has its home's peer and project URL, and every project has `log_seq`, the last change it logged or applied.
- `memberships`: the project, the principal, the role, the user's key for the project, and `removed_at`.
  It is unique on project and principal, and on principal and key among active rows.
- `statuses`, `issue_types`, and `priorities`, seeded by a migration.
- `issues`, unique on project ID and number, with labels as `text[]`, the reporter and assignee as memberships, and `parent_id`.
  A composite foreign key on the project ID keeps a parent in its child's project.
- `comments` and `attachments`, with the author or uploader as a membership.
  A comment's author is a membership or a share, and a check constraint requires exactly one.
  The `attachments` table holds metadata only.
- `issue_history`: one row per changed field, with the actor as a membership or a share, like comments.
- `api_keys`: the key hash, name, principal, access, expiry, revocation, and last use.
- `api_key_projects`: the projects a limited key can reach.
- `reset_links`: the token hash, user, and expiry.
- `shares`: the issue, the guest's name, the creator's membership, the link generation, the expiry, the revocation, and the last use, and on a replica the home's URL for the share.
- `sessions`: owned by `scs/pgxstore`.
- `federation`: one row, with whether federation is on and the server's key pair, and on a local server the public server it connected to and its name there.
- `peers`: approved servers, with their kind, host, base URL, public key, and last contact.
  A local server's host is its name, and its base URL is under this server's.
- `federation_tokens`: federation tokens, with the optional local server name, the code's hash, the expiry, and the peer that used it.
- `project_log`: on a home, each change to a followed project, by sequence number.
- `project_followers`: the servers that follow each project, the last change each received, and whether it keeps a mirror.
- A replica's row in `projects` has its home's peer and URL, the last log entry it applied, when and why it stopped following, and whether it is a mirror.
- `federation_invites`: invitations a home sent or a user received.
- `pending_changes`: comments and edits a replica holds for its home, with the activity, the author or the guest's share, the attempts, the next try, the expiry, and why the home refused one.
- `comments` and `attachments` have an `object_url` naming the copy on the server that made them, and a guest's comment from another server keeps the guest's name.

Creating an issue increments the project's `next_number` with `UPDATE ... RETURNING` in the same transaction as the insert.

Attachment contents live in the data directory, so backups must cover both the database and that directory.

## Local mode

`orca-tasks serve --local` runs the server on one person's machine, for someone who uses Orca alone and has no server to host it on.
It needs no Docker and no configuration.

```sh
mise use -g packslip:github.com/leightweight/orca-tasks
orca-tasks serve --local
```

- Files go where the XDG Base Directory specification says, each in an `orca-tasks` directory with mode 0700:
  - Data worth keeping, which is the database, its password, attachments, and the secret key, goes in `$XDG_DATA_HOME`, which defaults to `~/.local/share`.
  - The downloaded Postgres goes in `$XDG_CACHE_HOME`, which defaults to `~/.cache`.
    Deleting it costs a download.
  - The agent socket and Postgres's runtime files go in `$XDG_RUNTIME_DIR`.
    macOS doesn't set it, so the fallback is `orca-tasks-<uid>` in the temporary directory, which is private to the user on macOS.
    A runtime directory that already exists must belong to the user and be private, since another account could have made one in a shared temporary directory to read the socket.
  - Relative values are ignored, as the specification says.
  - `$ORCA_TASKS_LOCAL_DIR` puts everything under one directory instead, with the cache in `cache` and runtime files in `run`.
    It must be absolute: a relative one would depend on where each command started.
- Postgres runs embedded, through `fergusstrange/embedded-postgres`, which downloads a Postgres 18 build the first time and runs it as a child process.
  It listens on 127.0.0.1, on a free port each run, with a password generated once and kept in the data directory.
- The secret key is generated the first time and kept in the data directory, so there's nothing to configure.
- The server listens on `127.0.0.1:8080`, and its base URL is `http://127.0.0.1:8080`, unless `--addr` or `--base-url` say otherwise.
  `--addr` must be a loopback address: local mode refuses to listen where another machine could reach it.
  Logs are text rather than JSON.
- Setup and sign-in take a password alone, with no TOTP or recovery codes, and creating an API key asks for no code.
  The password is what protects a local server.
  Websites the person visits can send requests to 127.0.0.1, but can't sign in without the password or use the person's session, whose cookie belongs to 127.0.0.1.
  Other accounts on the machine can reach the port, but not without the password.
  Software running as the person could read the database files anyway.
  TOTP would only matter if the password leaked to someone on another machine, and local mode never listens where another machine can reach it.
  Skipping sign-in entirely would let any website make requests from inside the browser, so the password stays.
- Setup also creates an agent named `agent`.

### The agent socket

A local server also serves the API on a Unix socket, `agent.sock` in the runtime directory, with mode 0600.
macOS limits socket paths to 104 bytes, so the server refuses a runtime directory whose socket path would be longer, and says to set `XDG_RUNTIME_DIR` or `ORCA_TASKS_LOCAL_DIR`.
Requests through it act as the first user's `agent` agent, with no API key.
The file mode limits it to the machine's owner, the same people who could read a key from their own environment.

The CLI uses `ORCA_TASKS_URL` and `ORCA_TASKS_TOKEN` when they're set.
Without them, it uses the local socket, so a Claude Code session on the same machine works with no credentials at all.
The server also records the socket's path in `socket-path` in the data directory.
The CLI tries the socket its own environment points to, then the recorded one, so a command whose `TMPDIR` or `XDG_RUNTIME_DIR` differs from the server's, as from cron or a sandboxed shell, still finds it.
If none answers, the error lists every path it tried.
`ORCA_TASKS_SOCKET` or `--socket` names another socket.

### Keeping the data safe

- embedded-postgres never erases or upgrades a data directory, and refuses to start against one made by another Postgres major version, so a version bump can never wipe someone's tasks.
  Moving to a new Postgres version would need its own migration of the data directory.
- A server holds an exclusive lock on `lock` in the data directory for as long as it runs, and a second `serve --local` with the same data directory refuses to start.
  The lock belongs to the data directory, not the socket, so it holds even when the two were started with different runtime directories.
- embedded-postgres runs Postgres under a supervisor process that stops it when the server exits, even from `kill -9`, so a killed server doesn't leave its database running.
- Ctrl-C stops Postgres and removes the socket.

### Admin commands

`orca-tasks admin reset-link --local USER` and `orca-tasks admin import --local` work on the local database, for someone who forgets their password or moves tasks in.
They start the embedded Postgres themselves, so the server must be stopped; while it holds the data directory's lock, they say so.
`reset-link --local` prints a link to `http://127.0.0.1:8080` unless `--base-url` says otherwise.

Backing up is copying the data directory while the server is stopped.

## Configuration

The server reads its configuration from flags or environment variables.

| Variable | Default | Purpose |
| --- | --- | --- |
| `ORCA_TASKS_DATABASE_URL` | Required, except with `--local` | Postgres connection URL. |
| `ORCA_TASKS_BASE_URL` | Required, except with `--local` | The URL users and Orca reach the server at, for links, TOTP labels, and secure cookies. |
| `ORCA_TASKS_SECRET_KEY` | Required, except with `--local` | 32 random bytes in base64 that encrypt TOTP secrets. |
| `ORCA_TASKS_DATA_DIR` | `/data`, or `attachments` in the XDG data directory with `--local` | Directory holding attachment contents. |
| `ORCA_TASKS_MAX_UPLOAD` | `25MiB` | Largest attachment accepted. |
| `ORCA_TASKS_TRUSTED_PROXIES` | None | Proxies whose forwarding headers to trust, as comma-separated IPs and CIDRs, or `private` for the private, link-local, and unique local ranges. |
| `ORCA_TASKS_ADDR` | `:8080`, or `127.0.0.1:8080` with `--local` | Address to listen on. |
| `ORCA_TASKS_LOG_LEVEL` | `info` | Log level. |
| `ORCA_TASKS_LOG_FORMAT` | `json`, or `text` with `--local` | Log format, `json` or `text`. |
| `ORCA_TASKS_LOCAL_DIR` | The XDG directories | One directory for everything `--local` keeps, instead of the XDG data, cache, and runtime directories. |

Losing or changing the secret key makes every TOTP secret unreadable, so each user then needs a reset link.
It also breaks every share link, and each one needs a new link.

### Client addresses

The server uses the client's address for sign-in limits and logs.
It always trusts loopback, plus the ranges in `ORCA_TASKS_TRUSTED_PROXIES`.
When the connecting address is trusted, the client is the rightmost `X-Forwarded-For` hop that isn't trusted.
Otherwise the client is the connecting address, and the server ignores the forwarding headers.
`realclientip-go`'s rightmost trusted range strategy implements this.

The server builds links and decides whether cookies are `Secure` from `ORCA_TASKS_BASE_URL`, so it doesn't read `X-Forwarded-Proto` or `X-Forwarded-Host`.

`/healthz` reports that the process is up.
`/readyz` also checks the database and that the data directory is writable.

## Implementation

| Job | Library |
| --- | --- |
| Flags, environment, help | `github.com/alecthomas/kong` |
| Logging | `log/slog` |
| HTTP routing | `net/http` |
| Postgres | `github.com/jackc/pgx/v5` |
| Query code | `sqlc` |
| Migrations | `github.com/pressly/goose/v3` |
| Sessions | `github.com/alexedwards/scs/v2` with `pgxstore` |
| Password hashing | `github.com/alexedwards/argon2id` |
| TOTP | `github.com/pquerna/otp` |
| Encrypting TOTP secrets | `golang.org/x/crypto/nacl/secretbox` |
| Sign-in limits | `github.com/sethvargo/go-limiter` |
| Client addresses behind proxies | `github.com/realclientip/realclientip-go` |
| JQL parsing | `github.com/alecthomas/participle/v2` |
| Markdown to HTML | `github.com/yuin/goldmark` |
| Web interface styles | Oat (`@knadh/oat`) |
| CLI tables | `github.com/jedib0t/go-pretty/v6` |
| Human-readable sizes and times | `github.com/dustin/go-humanize` |
| SQL formatting | steveql-fmt |
| Tests against Postgres | `github.com/testcontainers/testcontainers-go` |
| Postgres in local mode | `github.com/fergusstrange/embedded-postgres` |

## Distribution

### Releases

goreleaser builds releases from `v*` tags.
A release publishes the following.

- A multi-platform image for linux/amd64 and linux/arm64 on a distroless nonroot base, signed with cosign.
- CLI archives for macOS and Linux on amd64 and arm64.
- A [packslip](https://packslip.dev) for the archives, signed with the workflow's identity, so `mise use packslip:github.com/leightweight/orca-tasks` installs the CLI and verifies it.
  A job that can't change the release signs it, and a separate job uploads it.
- The Helm chart, signed with cosign.

### Helm chart

The chart runs one replica as a Deployment with a Service, a PersistentVolumeClaim for the data directory, and an optional Ingress.
The Deployment uses the Recreate strategy, since the volume is ReadWriteOnce.
It doesn't run Postgres.
It reads the database URL and the secret key from existing Secrets, so a CloudNativePG cluster's generated app Secret works through its `uri` key.

## CI

GitHub Actions runs `mise run lint` and `mise run test` on pull requests and on `main`.
Renovate opens dependency updates weekly.

## Deferred

- Showing an issue's history in the web interface.
- Exporting a server's data and attachments, for backups and moving servers.
- Custom statuses, types, and priorities per project.
- Email, including emailed password resets.
- Single sign-on through OIDC.
- WebAuthn and passkeys as a second factor.
- Watchers, issue links other than parents, and editing or deleting comments.
- Saved filters.
- Translating JQL to SQL.

## Open risks

- With `ORCA_TASKS_TRUSTED_PROXIES` unset behind an ingress, every client shares the ingress's address, so one client's failed sign-ins lock out everyone.
  The `/admin/proxy` page shows whether the setting is right.
- Orca is the compatibility target, and it can start calling a route or reading a field we don't implement.
  The server logs requests to unknown routes so those show up.
