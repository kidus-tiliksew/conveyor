# Companion connections

A Companion connection lets an external agent runtime (a companion) work in
one workspace with a scoped bearer token. A workspace operator creates the
connection, grants it a subset of four capabilities, and can rotate or
revoke it at any time. The companion registers its agents, reads an events
feed, and can receive signed webhooks. This page is the HTTP and webhook
contract. The confirmed design is `component-companions` version 2, and the
requirements are `req-companion-connections` and
`req-security-boundaries` AC-1.7 and AC-2.9.

## Credentials

- A bearer token has the form `cv_cmp_<id>_<secret>`. The server stores only
  a salted hash. Creation and token rotation return the token once.
- A webhook signing secret is stored encrypted under the process key that
  `CONVEYOR_GITHUB_APP_KEY_ENCRYPTION_KEY` supplies. The ciphertext is bound
  to the workspace, the connection ID, and the signing purpose. Creation with
  a webhook URL, the first URL on an update, and secret rotation return the
  secret once. While the key is not configured, Conveyor refuses a request
  that would store a secret with 422 `validation_failed` and stores nothing.
  The field entry carries the code `signing_key_unavailable` on `webhook_url`
  for creation or the first URL on update, or on `webhook_secret` for
  rotation.
- No other read returns a token, a salt, a hash, ciphertext, or a secret.
  Responses that carry a one-time secret send `Cache-Control: no-store`.

Every request with a Companion token checks, on that request, that the
connection is not revoked and that its owning operator is an active account
that holds `operator` in the workspace. A failed check answers 401 and runs
nothing. A connection may hold only `forum_participate`, `claim_work`,
`request_changes`, and `run_interviews`. An operator adds each one, and a
connection made before `run_interviews` existed does not hold it. A Companion
token is refused on every route except the three Companion routes below, the
five Forum routes of [Forum](forum.md), the six
[interview routes](#requirement-interviews), and `/mcp`. A request that also
carries a dashboard session or a person's token gets no authority from it. It is refused on every operator, gate, task-creation, membership, and
document-proposal route. On `/mcp`, a Companion reaches only the tools that
[the MCP reference](mcp.md#companion-connections) lists. An act a Companion token
authenticates records a `companion` actor with `companion_id`,
`owner_user_id`, and, when the connection registers it, `agent_handle`.

## Claim rules

A Companion claims work over `/mcp` with `claim_work_order`
([MCP reference](mcp.md#companion-connections)). The claim rules hold at the
service and in every store backend, under the same lock that accepts a claim
or renews its lease:

- The connection must hold `claim_work`.
- The order's stage must be in `allowed_stages`. The name `plan` admits
  orders whose stage is `spec`. An empty list admits no order.
- The task must have no assignee or be assigned to this connection. A task
  assigned to any user, the owning operator included, or to another
  connection is refused.
- An `agent_handle` must be one the connection currently registers.
- A renewal checks all of these again. A reclaim after release, expiry, or
  retry, and every successor order, takes full fresh admission.

A claim by a person stores no Companion attribution, and the person's work
order serializes as before.

While a claim is live, the connection can read with it. It searches and reads
active requirements, designs, and decisions with the claim's `work_order_id`
and `session_id`. On a verify claim, it runs the verification tools with the
claim's client token too. On a review claim, it reads its task's sealed
verification evidence. Each call checks the connection, its owner, the stage,
and the claim again. The [MCP reference](mcp.md#companion-connections) states
the limits. The connection still confirms no document, sets no decision mode,
decides no gate, and never uses another caller's claim.

## Request rules

- Paths use `{id}` for the workspace and `{companionID}` for the connection.
- Every JSON refusal these routes write is
  `{"error":"<code>","message":"<sentence naming the problem>"}`. A client
  branches on `error` and can also branch on a field entry's optional `code`,
  never on message text. `message` is a fixed sentence and never carries a
  token, a secret, store error text, or SQL. A `validation_failed` body also
  keeps
  `"fields":[{"field":"<request field>","message":"<plain explanation>"}]`.
  Only the missing signing key adds `"code":"signing_key_unavailable"` to the
  entry today. Other entries omit `code`.
  Refusals written by the existing workspace guards keep their own bodies;
  the concealed-workspace answer is the shared refusal
  `{"error":"workspace_not_found","message":"Conveyor cannot open this workspace.","unchanged":"This request changed nothing.","next_step":{"actor":"operator","text":"Choose a workspace from your workspace list."}}`,
  the same for every cause.
- A store failure while a Companion bearer token is verified answers 500
  with the plain text `credential verification failed`, as the existing
  credential guards answer, and the redacted cause is logged with the
  request ID. Every other backend failure is 500
  `{"error":"internal_error","message":"An internal error occurred."}`.
- An unknown request field is 422 `validation_failed` on the field
  `request`; the answer never repeats the unknown name. Invalid JSON is 400
  `invalid_request`.
- Answers that carry a bearer token or a signing secret are never
  compressed. A change reads the owner names and the roster its answer needs
  before it writes. If that read fails, the request answers 500
  `internal_error` and changes nothing, so no token or secret is minted and
  lost; a success answer always holds the complete record.
- Timestamps are RFC3339 UTC strings. An absent optional value is `null`.
  Arrays are always arrays.
- Limits: a name holds 1 to 120 characters after surrounding whitespace is
  trimmed and is unique by exact comparison among all connections of the
  workspace, revoked ones included. A webhook URL is HTTPS with no user
  information and holds at most 2,048 characters. A roster holds at most 200
  agents; a `display_name` holds 1 to 120 characters and a `role_summary` at
  most 1,000. A character is one Unicode code point. Over a limit is 422
  `validation_failed`, and nothing is stored.
- A body that is not valid UTF-8, or a string with an unpaired surrogate
  escape such as `\ud800`, is 422 `validation_failed` and stores nothing;
  such text is never counted as replacement characters.
- Body bound: every route that reads a body (create, update, both
  rotations, revoke, and the roster) accepts at most 4 MiB (4,194,304
  bytes). A larger body is 413
  `{"error":"body_too_large","message":"The request body exceeds the size limit."}`
  and stores
  nothing. A declared `Content-Length` over the bound is refused before the
  body is read. The field limits above are separate and still answer 422.

## Records

A connection record `C` holds exactly: `id`, `workspace_id`, `name`, `status`
(`active` or `revoked`), `owner_user_id`, `owner_display_name`,
`capabilities`, `allowed_stages`, `subscribed_event_types`, `webhook_url`
(string or null), `webhook_configured`, `last_delivery_http_status`,
`last_delivery_error_class`, `last_delivery_at`, `last_delivery_id`,
`revoked_at`, `created_at`, `updated_at`, and `agents` (the connection's
active agents).

An agent record `A` holds exactly: `companion_id`, `companion_name`,
`handle`, `display_name`, `role_summary`, and `is_admin`.

An event record `E` holds exactly: `event_id`, `seq`, `event_type`,
`workspace_id`, `occurred_at`, and `payload`. The payload holds only entity
identifiers and routing metadata: `subforum_id`, `thread_id`, `comment_id`,
`task_id`, `work_order_id`, `stage`, `mentioned_handles`, and `actor_type`.
It never holds a thread body, a comment body, a document body, or a secret.
The event types are `forum.thread_created`, `forum.comment_created`,
`work_order.claimable`, and `gate.resolved`.

## Routes

Operator routes need a person's credential with `manage_workspace`. A person
without it gets the concealed 404, and a Companion token gets 401.

| Route | Request | Success |
| --- | --- | --- |
| `GET /v1/workspaces/{id}/companions` | optional shared `limit` and `offset` | 200 `{"companions":[C,...]}` |
| `POST /v1/workspaces/{id}/companions` | `name` (required), `capabilities`, `allowed_stages`, `subscribed_event_types` (each default `[]`), `webhook_url` (default null) | 201 `{"companion":C,"bearer_token":"..."}`, plus `"webhook_secret"` when a URL is set |
| `PATCH /v1/workspaces/{id}/companions/{companionID}` | any of `name`, `owner_user_id`, `capabilities`, `allowed_stages`, `subscribed_event_types`, `webhook_url`; `webhook_url: null` removes the URL and deletes the secret | 200 `{"companion":C}`, plus `"webhook_secret"` when the update adds the first URL |
| `POST /v1/workspaces/{id}/companions/{companionID}/rotate-token` | empty or `{}` | 200 `{"companion":C,"bearer_token":"..."}` |
| `POST /v1/workspaces/{id}/companions/{companionID}/rotate-webhook-secret` | empty or `{}` | 200 `{"companion":C,"webhook_secret":"..."}` |
| `POST /v1/workspaces/{id}/companions/{companionID}/revoke` | empty or `{}` | 200 `{"companion":C}`; a repeat returns the same revoked state |

Both list routes (`GET .../companions` and `GET .../companions/agents`) take
the shared page parameters with no default page. Without `limit` the answer
is the whole list and carries no paging header. With `limit` (1 to 200) and
an optional `offset`, the answer is that slice, with `X-Conveyor-Total`,
`X-Conveyor-Limit`, and `X-Conveyor-Offset`. A page parameter violation
(`limit` out of range or repeated, or `offset` without `limit`) is 400 in the
shared reader's plain-text form.

The owner picker reads `GET /v1/workspaces/{workspace_id}/members` and keeps
the members that hold `operator`. An update checks that the new owner is
still an active operator of the workspace.

Route-specific refusals: 409 `name_conflict`; 409 `companion_revoked` for an
update or rotation of a revoked connection; 404 `companion_not_found`; 422
`validation_failed` for a field outside the limits or the admitted sets, an
empty update, an ineligible owner, a secret rotation without a URL, or a
missing process key.

Companion and member routes:

| Route | Admits | Success |
| --- | --- | --- |
| `GET /v1/workspaces/{id}/companions/agents` | a person with `view_workspace`, or an active Companion token of the workspace; optional shared `limit` and `offset` | 200 `{"agents":[A,...]}`, revoked connections excluded |
| `PUT /v1/workspaces/{id}/companions/self/roster` | the connection's own token only | 200 `{"agents":[A,...]}` |
| `GET /v1/workspaces/{id}/companions/events?after=<cursor>&limit=<n>` | the connection's own token only | 200 `{"events":[E,...],"next_cursor":"<seq>"}` |

A roster body is
`{"agents":[{"handle":"...","display_name":"...","role_summary":"...","is_admin":false}]}`
with all four entry fields required. A handle matches
`^[a-z0-9][a-z0-9-]{0,39}$`. The whole roster is replaced atomically. A handle
that another active connection holds, or a handle the request repeats, is 409
`handle_conflict`, and the previous roster stays.

The feed returns the connection's subscribed events strictly after `after`,
in ascending `seq` order. An absent `after` starts at the beginning.
`next_cursor` is the `seq` of the last event returned, or the request cursor
for an empty page. `limit` defaults to 50 and is capped at 200. A malformed
cursor, or one beyond the workspace's last event, is 400 `invalid_cursor`. A
`limit` that is not a positive whole number is 422 `validation_failed`; a
larger number is capped at 200. A query that does not decode is refused the
same way, never read as a missing parameter. The feed is the cursor feed
that the Companions design owns, not a shared-page list: it takes no
`offset` and sets no paging header.

Common refusals on these routes: 401 `unauthorized` for no credential, a
refused token, or a credential the route does not admit; 400
`workspace_conflict` when the `X-Workspace-ID` header, the `workspace_id`
query, and the path name different workspaces, with the body
`{"error":"workspace_conflict","message":"Workspace context conflicts."}`
(for a person's credential, the existing workspace guard writes this
refusal with its own message); 404 `workspace_not_found` when the token's workspace
is not the path workspace; 413 `body_too_large` above the body bound; 500
`credential verification failed` (plain text) when the token read fails, and
500 `internal_error` for any other backend failure, with no partial data.

## Requirement interviews

A requirement interview is one saved draft that the dashboard, a local agent,
and a Companion share. Each of them reads and saves the same record. The
routes and the [MCP tools](mcp.md#requirement-interviews) run the same checks.

A person needs `propose_documents`, for a read too. A Companion needs
`run_interviews` and no work-order claim. A person without the permission gets
the concealed 404, and a Companion without the grant gets 403 `forbidden`.

| Route | Request | Success |
| --- | --- | --- |
| `POST /v1/workspaces/{id}/interviews` | `{"state":S}` | 201 `I` at revision 1 |
| `GET /v1/workspaces/{id}/interviews` | optional `limit` (1 to 100, default 25) and `offset` | 200 `{"items":[...],"total":n,"limit":n,"offset":n}`, last saved first, without the states |
| `GET /v1/workspaces/{id}/interviews/{interviewID}` | none | 200 `I` |
| `PUT /v1/workspaces/{id}/interviews/{interviewID}` | `{"expected_revision":n,"state":S}` | 200 `I` at revision n+1 |
| `GET /v1/workspaces/{id}/interviews/{interviewID}/documents` | none, `kind`, `kind` with `document_id`, or `query` with an optional `kind` | 200 with the active requirements and designs |
| `GET /v1/workspaces/{id}/interviews/{interviewID}/decisions` | none, `decision_id`, or `query` | 200 with the active decisions |

An interview `I` holds `id`, `workspace_id`, `revision`, `created_at`,
`updated_at`, `state`, `undecided_topics`, and `interview_prompt`. The server
reads `undecided_topics` from the skipped questions and writes `interview_prompt`
for the agent that runs the interview. Both are read-only. A client never sends
them, and the list of interviews leaves both out.

A state `S` holds every field below. A save replaces the whole state, so a
field that is absent, null where null is not allowed, or unknown is refused.
An empty list removes what the list held.

| Field | Value |
| --- | --- |
| `project_kind` | `new` or `existing` |
| `repository` | the repository name, or an empty string |
| `existing_behavior` | a summary of what the project does now |
| `preservation_notes` | a list of the behaviors that must stay |
| `questions` | a list of `id`, `topic`, `text`, `choices` (each `id` and `text`), `status`, and `answer` |
| `current_question_id` | the ID of a `pending` question, or null |
| `requirements` | a list of `id`, `parent_id` (null for a root), `text`, and `acceptance_criteria` (each `id` and `text`) |
| `decisions` | a list of `id`, `statement`, `rationale`, `requirement_ids`, `storage_notes`, and `dependency_notes`, with the optional fields below |
| `proposed_mode` | null, or `mode` (`ask`, `auto`, `product_only`) and `scope` (`workspace`, `crate`) |

A decision can also hold `kind` (`standard` or `architecture`), `summary`,
`alternatives_rejected`, and `effects`. An `architecture` decision needs
`target_state`, `transition_rules`, and `rollback_plan` before a Build. Leave a
field out when nothing states it. `effects` holds one line for each of
`requirements`, `cost`, `data_access`, and `irreversible_acts`. Only the lines
below rule an effect out. Each line names every ID of `requirement_ids`:

- `None. No confirmed requirement changes for r-1, r-2.`
- `None. No money is spent for r-1, r-2.`
- `None. Nobody gains or loses access to data for r-1, r-2.`
- `None. A later commit restores the present state without loss for r-1, r-2.`

A question's `status` is `pending`, `answered`, or `skipped`. An `answered`
question has an `answer` with either `choice_id` or `text`, and the other is
null. Any other question has a null `answer`. IDs are the client's own, and
are unique in their list. The tree has at most 12 levels, a text at most
16 KiB, and a state at most 512 KiB. Text and order return exactly as sent,
except that Conveyor replaces credentials and secret-like values. An ID that
looks like a credential is refused.

Refusals: 400 `invalid_request` or `invalid_interview`; 404
`interview_not_found`, also for an interview of another workspace; 404
`not_found` for a document or decision that is absent, pending, archived, or
historical; 409 `interview_conflict` when another client saved first; 409
`interview_built` after a Build. After an `interview_conflict`, read the interview again and apply the change to that state. A refused
save changes nothing and records no event.

An interview only proposes. A saved mode or decision takes no effect until a
person confirms it. Conveyor refuses a Companion token on every route that
confirms a document or decision, sets a decision mode, or creates a task.

### Run an interview as an agent

Every answer that holds an interview `I` carries an `interview_prompt`. It tells
the agent how to run the next turn: the project kind, the decision mode, the
question that waits, and the safety stops. Conveyor writes it from fixed text and
selects the parts by the state. It repeats no text of the draft. The prompt is
guidance. Conveyor checks permissions on each request, whatever an agent does.

Follow the newest prompt before each turn. Send back only `state`.

To start:

1. Agree with the person on the workspace and on `project_kind`.
2. For an `existing` project, read the attached repository first and change
   nothing. Put what it does now in `existing_behavior`. Without access to the
   repository, stop and report that.
3. Create the interview with `create_interview` or `POST`. Ask no technical
   question before that. Send `proposed_mode` as null unless the person already
   chose a mode. A first state for a new project is:

```json
{"project_kind": "new", "repository": "", "existing_behavior": "",
 "preservation_notes": [], "questions": [], "current_question_id": null,
 "requirements": [], "decisions": [], "proposed_mode": null}
```

4. Follow `interview_prompt` of the response. Save the first question as `pending`
   and name it in `current_question_id`. Then show it to the person.

To resume:

1. Find the interview with `list_interviews`, and let the person choose it.
2. Read it with `get_interview`. The answer holds the whole draft, also when
   another client saved it last.
3. Follow its `interview_prompt`. When a question waits, check that the decision
   mode permits it before you show it again.
4. Save with the `revision` that you read, and take the new prompt from the
   response.

### Build

Build turns a reviewed interview into confirmed documents and queued tasks. It
runs once for each interview. Only a signed-in person with `confirm_documents`
and `create_tasks` can read the review or build. A person without both gets the
concealed 404. A Companion token gets 401, and no MCP tool builds.

| Route | Request | Success |
| --- | --- | --- |
| `GET /v1/workspaces/{id}/interviews/{interviewID}/build` | none | 200 `{"status":"review","review":R,"result":null}`, or `{"status":"built","review":null,"result":B}` after a Build |
| `POST /v1/workspaces/{id}/interviews/{interviewID}/build` | the six fields below | 201 with the result `B`, or 200 with the same result for the same request again |

The review `R` shows everything that the Build does:

- `requirements` holds each new document with its ID, parent, text, and
  numbered statements. Parents come first.
- `decisions` holds each decision with its `author_kind`, its requirements, and
  what the draft leaves out in `not_stated`.
- `inherited` applies when the Build sets no mode. `proposed` applies when it
  sets the proposed mode. For a decision, each one states if the factory can
  decide, and otherwise the reason and the question for a person.
- `tasks` holds one task for each top requirement, with its approvals under
  each mode.
- `problems` names what stops the Build. An empty list means that the draft is
  ready.

| Field | Value |
| --- | --- |
| `expected_revision` | `revision` of the review |
| `review_digest` | `review_digest` of the review |
| `requirement_refs` | the `ref` of every requirement in the review |
| `decision_refs` | the `ref` of every decision in the review |
| `human_reviewed_decision_ids` | the `local_id` of each decision that the person takes as their own |
| `mode` | the proposed `mode` and `scope`, or null to keep the workspace's mode |

The person owns each decision in `human_reviewed_decision_ids`. That list must
hold every decision with the `author_kind` `human`. The factory owns every other
decision, and the Build accepts one only when the mode and the safety rules
allow it. A `crate` mode creates one crate for the new tasks. The
risk policy and the approvals that an operator turned on still apply.

The Build does everything or nothing. Refusals: 400 `invalid_request`,
`invalid_references`, or `invalid_mode`; 409 `interview_not_ready` or
`decision_needs_person`, each with `problems`; 409 `interview_build_stale` when
the interview, the workspace settings, or the workspace mode changed after the
review; 409 `interview_built` for another request after a Build. After
`interview_build_stale`, read the review again and show it to the person.

## Dashboard

The General tab of the Workspace page holds the Companions card. Only a
person whose workspace capability list holds `manage_workspace` sees it, and
the dashboard reads no Companion route for anyone else. The server checks
every request again.

- The card lists each connection with its status, owner, capabilities,
  allowed stages, events, webhook address, last delivery, and active agent
  handles. A revoked connection stays in the list without controls.
- Add connection, Edit, Rotate token, Rotate webhook secret, and Revoke use
  the routes above. Edit sends only the fields that changed. An empty
  webhook address sends `webhook_url: null` and removes the address and its
  secret.
- A bearer token or a webhook signing secret shows one time only, in a
  dialog with a Copy button for each value. Only Done erases the values.
  While the values show, Escape and a click outside the dialog do nothing,
  and keyboard focus stays in the dialog. The dashboard keeps the values in
  no query cache, browser storage, address, or log, and cannot show them
  again.
- If the dialog shows a value and the person loses `manage_workspace`, the
  card and its controls go away. The dialog stays until the person selects
  Done.
- A route change asks first, because it erases the values. Stay keeps the
  values on the page. Leave erases them and continues the route change. On
  this question, Escape and a click outside the dialog mean Stay.
- When a request gets no answer, the outcome is not known. The dashboard
  does not send the request again, keeps the form, and reads the list and
  the roster again.
- When Conveyor answers with success but the dashboard cannot read the
  answer, Conveyor made the change. The dashboard does not send the request
  again and keeps no form. It shows a "Change complete" dialog that says
  that Conveyor made the change and that the dashboard cannot read the
  answer. It reads the list and the roster again, so the list shows the
  change.
- Create, Rotate token, Rotate webhook secret, and an edit that adds the
  first webhook address make a new value. When the dashboard cannot read
  the answer of such an act, the dialog also says which value it did not
  show. A token or secret that did not arrive cannot be recovered: rotate it
  to get a new one.

## Webhooks

When an event matches a connection's subscribed types and the connection has
a webhook URL, Conveyor enqueues one durable `companion_webhook_delivery`
job for that connection. The job is advisory: it never rolls back or blocks
the write that caused the event. If the enqueue fails, the feed still holds
the event.

Each attempt sends:

```
POST <webhook_url>
Content-Type: application/json
X-Conveyor-Delivery: <delivery_id>
X-Conveyor-Event: <event_type>
X-Conveyor-Timestamp: <RFC3339 timestamp>
X-Conveyor-Signature-256: sha256=<hex>
```

The body is the event record `E`. `<hex>` is the lowercase hexadecimal
HMAC-SHA256, keyed with the signing secret, of the `X-Conveyor-Timestamp`
value, one `.` byte, and the body bytes. Conveyor computes it once, when it
enqueues the job. Every attempt sends the same body, timestamp, and
signature, also after the secret rotates. `X-Conveyor-Delivery` is stable
for one event and one connection, so a receiver can drop repeats.

Delivery rules:

- Only HTTPS. Conveyor checks every address it connects to and refuses
  loopback, private, link-local, multicast, unspecified, and reserved IPv4
  and IPv6 addresses. It dials only the checked address, uses no proxy, and
  follows no redirect.
- Before each attempt Conveyor reads the connection again. A revoked
  connection, an owner who is no longer an active operator, or a connection
  that no longer subscribes to the event drops the job without a send.
- A non-2xx answer (a redirect included), a timeout, or a network error is
  retried with backoff of 10 seconds doubling to 5 minutes, for at most 5
  attempts in total. A refused address or URL is not retried.
- Each attempt records the HTTP status (or none), an error class, the time,
  and the delivery ID on the connection. The error classes are
  `http_status`, `redirect`, `timeout`, `network`, `blocked_address`,
  `blocked_url`, and `revoked`. No response body and no raw network error is
  kept.

## Wakeup events

`work_order.claimable` is recorded once for each new stage order or review
seat that is claimable when it is created, for each release that requeues an
order as claimable, and for each order that a committed clock write makes
claimable. It is also recorded once for each queued order that a
connection can claim after a task is assigned to it, after the assignment
commits. `gate.resolved` is recorded when a committed command moves a task
out of its open gate, by approval, rejection, redirect, cancellation, or a
merge at the merge gate. The decision comes from the state change the
command committed, which names the state it read under its own lock. The
event ID names the source occurrence, so a repeated callback records nothing
twice. A failed write records nothing. No timer runs while no job is pending.
