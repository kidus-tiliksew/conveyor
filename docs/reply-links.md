# Reply links

A reply link lets a person outside the workspace send a message to one crate.
The link needs no account and gives no access to the workspace. Each crate has
at most one active link. `req-production-feedback` REQ-9 and
`component-reply-links` hold the rules.

This page lists the link format, the two routes that create and revoke a link,
who may call them, what closing a crate does, and the events. A person who can
create tasks in the workspace calls the two routes. The crate page's reply-link
panel is not part of this change.

## The link

The create route returns the value, which has the form
`cv_reply_<link id>_<secret>`:

- The link ID has the form `reply_<16 characters>`.
- The secret is 32 random bytes from the system's secure source, in base64url.
- Conveyor stores only the SHA-256 digest of the whole value. It cannot show
  the value again.

The value is returned once, in the answer that creates the link. No read,
event, notice, or log line holds it. Redaction removes every value of the
`cv_reply_` shape from stored text.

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
`crate_not_found`. When the store asks the caller to send the request again,
the answer is 503 `retryable` with `Retry-After`.

The crate read, `GET /v1/crates/{id}`, and MCP `get_crate` carry
`reply_link`: `null`, or the `id`, `created_by`, and `created_at` of the
crate's active link. The crates list does not carry it.

## Closing a crate

Closing a crate revokes its active link in the same write, with the person who
closed the crate as the actor. Reopening a crate creates no link. A person
creates a new one when the crate needs it.

## Events

| Event | Payload |
| --- | --- |
| `crate.reply_link_created` | `crate_id`, `link_id`, and `revoked_link_id` when the create revoked an earlier link |
| `crate.reply_link_revoked` | `crate_id` and `link_id`. A revoke and the close of a crate append it |

Both are workspace events that name no task. Each has the person as its actor
and raises one `workspace` change notice.
