# Reply links

A reply link lets a person outside the workspace send a message to one crate.
The link needs no account and gives no access to the workspace. Each crate has
at most one active link. `req-production-feedback` REQ-9 and
`component-reply-links` hold the rules.

This page lists the link format, the two routes that create and revoke a link,
who may call them, the two public routes that a person outside the workspace
calls through a link, their checks and limits, what closing a crate does, and
the events. A person who can create tasks in the workspace calls the routes
that create and revoke a link.

The crate page has a reply-link panel. It shows whether the crate has a link
and, when it has, who created the link and when. For a person who can create
tasks, it offers to create a link on an open crate and to revoke the link.
After it creates a link, it shows the whole link, `<origin>/reply#<value>`,
once, with a control that copies it, and says that Conveyor will not show it
again. The link opens the reply page. The page shows the crate's name, a
choice between a problem and a request, one text field with its limit of
2,000 characters, and a control that sends. When a message is sent, the page
says so and offers to write another. `/reply` and `/reply/` serve the same
page, outside the dashboard shell: it shows no navigation and no link into the
dashboard.

## The link

The create route returns the value, which has the form
`cv_reply_<link id>_<secret>`:

- The link ID has the form `reply_<16 characters>`.
- The secret is 32 random bytes from the system's secure source, in base64url.
- Conveyor stores only the SHA-256 digest of the whole value. It cannot show
  the value again.

The value is returned once, in the answer that creates the link. No read,
event, or notice holds it. In the intended flow, the dashboard puts the value
in the fragment of the link, and the reply page sends it only in the JSON body
of the two public routes. In that flow, no log line holds the value. A value
that a caller puts into the path, the query, the `Host` header, or the
`X-Request-Id` header of a request by its own choice is outside this rule, as
[Public routes](#public-routes) describes. Redaction removes every value of
the `cv_reply_` shape from stored text.

A link value is not a credential. Every route that reads a credential, and
`/mcp`, refuses a link value as an unknown credential
(`req-security-boundaries` AC-1.6).

## Acts

Both routes are in the workspace group, so they take a personal access token
or a dashboard session and the workspace context that
[Authentication](auth.md#workspace-context) describes. Each needs
`create_tasks`. No MCP tool creates or revokes a link.

| Route | Answer |
| --- | --- |
| `POST /v1/crates/{id}/reply-link` | 201 with `id`, `value`, `created_by`, and `created_at`, with `Cache-Control: no-store`. The crate's earlier link stops working in the same write. 409 `crate_closed` for a closed crate |
| `DELETE /v1/crates/{id}/reply-link` | 204. The crate's link stops working. A crate with no active link also answers 204, and nothing is recorded |

A crate that does not exist, or that is in another workspace, answers 404
`crate_not_found`. A store that fails answers 500 with no detail. Read the crate
to learn whether its link changed before you send the request again.

The crate read, `GET /v1/crates/{id}`, and MCP `get_crate` carry
`reply_link`: `null`, or the `id`, `created_by`, and `created_at` of the
crate's active link. The crates list does not carry it.

## Public routes

A person outside the workspace uses these two routes through a link. They are
outside the workspace group, and the routes read no credential: no
`Authorization` header, no cookie, and no workspace header. The link value in
the JSON body gives the workspace and the crate. A request that also carries a
member's session or personal access token gains nothing from it. A stored
message has the system as its actor, not the member. The router's steps for
every request still come before the routes, so an environment key or an
`/mcp` OAuth token answers 401 before either route runs, as
[Order of checks](#order-of-checks) describes.

| Route | Body | Answer |
| --- | --- | --- |
| `POST /v1/reply/form` | `link` | 200 with `crate_name`, the crate's current name, and nothing else, with `Cache-Control: no-store`. Other members of the body are not read |
| `POST /v1/reply/messages` | `link`, `type`, and `text` | 202 with an empty object `{}`. The message is stored as a report with no environment, linked to the crate, and put in the Inbox |

`type` is `problem` or `request`. `text` is 1 to 2,000 characters after the
white space at its ends is removed, in valid UTF-8 with no NUL character.
Conveyor stores the text without that white space.

Send the link value only in the body. Conveyor does not take it in a path, a
query, or a header. When the dashboard and the reply page are used as
intended, no log line holds a link value or a message text. That guarantee
covers only what Conveyor and its pages send and store. Log lines also hold
request data that the caller chooses. The access log prints the path, the
query, the `Host` header, and the `X-Request-Id` header of every request. A
line about a store failure on a public route holds the request's ID, which
can come from `X-Request-Id`, and its method and path. So a value or a text
that a caller puts into the path, the query, or one of those headers by its
own choice can appear in a log line. A store failure line also holds a fixed
class of the failure, and never the text of the backend's error.

### Order of checks

Before either route runs, the router applies the steps that it applies to
every request. These steps are not checks of the routes. Among them, an
environment key or an `/mcp` OAuth token answers 401, and that request counts
against no rate rule. Then the message route makes these checks in this order.
The first check that fails gives the answer:

1. The rule by source address. It is judged before the body is read, and it
   counts each request to either route that it admits. A request that it
   refuses counts nothing.
2. The size of the body: at most 16 KiB.
3. The link.
4. The other fields.
5. The two rules by link.
6. The write. It checks the link again and applies the Inbox limit of 50.

The form route makes the first three checks and then answers. So a request
whose link is not active learns nothing about its other fields.

### Refusals

| Answer | When |
| --- | --- |
| 429 `too_many_requests` with `Retry-After` | A rate rule's budget is spent, or the crate already has 50 messages in the Inbox. The answer is the same for each of them and does not say which one refused |
| 503 `busy` with `Retry-After` | A rate rule's table is full and cannot hold a new key |
| 413 | The body is larger than 16 KiB, with or without a `Content-Length` |
| 404 | The link is not active. This is the same answer as a POST to a `/v1` path that does not exist: the same status, body, and headers. Only the date and the `Server-Timing` value can differ |
| 400 `invalid_message` with `field` and `message` | A field other than `link` is not valid. The message never repeats a submitted value |
| 500 | The store failed. The answer holds no detail and does not say whether the message was recorded |

A link is not active when the body is not one whole JSON object, when its
`link` member is absent, null, repeated, not a string, or not in the shape of a
link value, when no link has that value, and when the link is revoked. A link
revoked while its message is being stored gets the same 404. Each refusal
stores nothing and appends no event.

The message route refuses with 400 a member other than `link`, `type`, and
`text` (`field` is `body`), and a `type` or `text` that is absent, repeated,
null, empty, or not valid.

### Rate rules and limits

| Rule | Budget |
| --- | --- |
| One source address, over both routes together | 20 requests a minute |
| One source address through one link | 5 messages an hour |
| One link | 20 messages an hour |
| One crate's links | 50 messages in the Inbox at once |

- A message counts against the two rules by link once its fields are valid.
  A read of the form counts against neither.
- The rule for a source address through a link is judged first, and then the
  rule for the link. A message that either rule refuses counts against
  neither.
- Each window starts with the first request it counts and lasts its full
  minute or hour.
- Each rule keeps its windows in a table in the server process, so each
  server process counts for itself. The windows are lost when the server
  restarts. Each table holds at most 65,536 keys. A window that has ended
  holds no place. A full table refuses a new key with 503 until a window ends.
- The Inbox limit of 50 is counted in the store, so it stays across restarts.
  When a person acts on a message, the message leaves the Inbox and makes
  room for another.

The source address is the one that
[client registration](auth.md#enabling-it) uses: the connection's peer address,
or, when the peer is a proxy that `CONVEYOR_TRUSTED_PROXIES` names, the nearest
`X-Forwarded-For` address that is not a named proxy. An IPv6 address counts by
its first 64 bits, and an IPv4-mapped address counts as its IPv4 address.

Behind a proxy that `CONVEYOR_TRUSTED_PROXIES` does not name, every request has
the proxy's address. Then every sender shares one source address, and the
rule of 20 requests a minute limits all senders together. Name the proxy in
`CONVEYOR_TRUSTED_PROXIES` to count each sender by its own address.

Naming the proxy is not enough by itself. The named proxy must also add the
address of the sender it got the request from to the end of `X-Forwarded-For`.
Conveyor reads that header from the right and uses the first address that is
not a named proxy. When a named proxy sends no `X-Forwarded-For`, or a
malformed one, Conveyor uses the proxy's address, and senders again share the
20-request budget.

## Closing a crate

Closing a crate that has an active link revokes that link in the same write,
with the person who closed the crate as the actor. Closing a crate with no
active link revokes nothing. Reopening a crate creates no link. A person
creates a new one when the crate needs it.

## Events

| Event | Payload |
| --- | --- |
| `crate.reply_link_created` | `crate_id`, `link_id`, and `revoked_link_id` when the create revoked an earlier link |
| `crate.reply_link_revoked` | `crate_id` and `link_id`. A revoke of an active link appends it, and so does the close of a crate that has an active link |

Both are workspace events that name no task. Each has the person as its actor
and raises a `workspace` change notice. Closing a crate always appends
`crate.closed`. Only when the close revokes an active link does it also append
`crate.reply_link_revoked`, after `crate.closed` and in the same write. When a
close appends both events, PostgreSQL and SingleStore send one shared
`workspace` notice for them.
