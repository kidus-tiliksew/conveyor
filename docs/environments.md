# Environments

An environment is a workspace record for one place the software runs, such as
staging or production. People read it. No queue, claim, gate, review, merge,
or work order reads it (`component-environments` invariant 1). A workspace
with no environment behaves as before.

This page lists the routes, the fields, the key format, and the events.
`req-environments` and `component-environments` hold the rules.

## Routes

All routes are in the workspace group, so they take a personal access token or
a dashboard session and the workspace context that
[Authentication](auth.md#workspace-context) describes. A read needs
`view_workspace`. A mutation needs `manage_workspace`.

| Route | Request | Answer |
| --- | --- | --- |
| `GET /v1/environments` | `archived`: `false` (default) or `true` | 200 with an array of environment rows, ordered by name without regard to case. Each row also holds [`listening`, `last_signal_at`, and `newest_unresolved`](production-feedback.md#listening) |
| `POST /v1/environments` | `name`, and optionally each other field of the next route | 201 with the environment row |
| `PATCH /v1/environments/{id}` | Any of `name`, `tracked_branches`, `github_environments`, `version_rule`, `timing_window_minutes`, `archived`, and `preview_url` | 200 with the environment row |
| `PATCH /v1/environments/{id}/auto-fix` | `auto_fix_enabled`: `true` or `false`, and no other field | 200 with the environment row |
| `POST /v1/environments/{id}/keys` | `label` | 201 with the key row and `value`, with `Cache-Control: no-store` |
| `DELETE /v1/environments/{id}/keys/{key_id}` | None. A body is refused with 400 | 204 |
| `GET /v1/environments/suggestions` | None | 200 with an array of `{github_environment, repository, last_reported_at}`, ordered by name |
| `POST /v1/environments/suggestions/ignore` | `github_environment` | 204 |

[Proposals](#proposals) lists the routes for proposed changes.

Each mutation in this table is an act of a workspace manager in person. Send one
credential with it: a personal access token, or a dashboard session with its
proof. The server answers 403 `person_required` in these cases, before it reads or
writes a record:

- The request carries `X-Conveyor-Client-Token`, the secret of a work-order claim.
- The query holds a field other than `workspace_id`, or cannot be read.
- The request carries two credentials.

A Companion connection token gets 401.

The two `GET` routes also take `limit` and `offset`, as every list route does.
`GET /v1/environments/suggestions` returns at most 100 rows when the request
sends no `limit`. A paged answer carries `X-Conveyor-Total`,
`X-Conveyor-Limit`, and `X-Conveyor-Offset`.
A body is one JSON object of at most 256 KiB. A body that is not one JSON object
answers 400 in plain text, and a larger body answers 413. A field that the route
does not take, or a field that appears twice, is refused.

`PATCH` leaves an omitted field unchanged. Only `version_rule` accepts `null`,
which clears it. A request that changes no field records no event.

A second `DELETE` of one key answers 204 and records nothing.

### Refusals

| Status and code | Cause |
| --- | --- |
| 400 `invalid_environment` | `field` names the field, and `message` states the rule |
| 404 `environment_not_found` | The environment, or its key, is missing or belongs to another workspace. `environment_id` names the environment of the request |
| 409 `environment_archived` | The environment is archived and the request edits a field other than `archived`, or issues a key. `environment_id` names the environment |
| 409 `environment_key_limit` | The environment holds five keys that are not revoked. `environment_id` names the environment |

A store that fails answers 500 with the plain text `internal server error`, for
example on SingleStore when the previous environment change is not visible yet.
The answer does not say whether the change was recorded. Read the environment
before you send the request again.

Each refusal in this table is JSON with `error` and `message`. A 400 refusal
also holds `field`. A 404 or 409 refusal also holds `environment_id`. A body that is not one JSON object
gets the plain-text 400 that [Routes](#routes) describes, and a larger body gets
413. A refused request records nothing. `PATCH` checks the JSON fields and their
types first, then that the environment exists, then that it is not archived, and
then the field values. A refused value on an archived environment therefore
answers 409.

## Fields

| Field | Rule |
| --- | --- |
| `id` | `env-<yymmdd>-<6 hex>`, set by the server |
| `name` | 1 to 40 characters after trimming. Differs, without regard to case, from the name of every unarchived environment of the workspace |
| `tracked_branches` | An object from repository name to one branch name. Each repository is in the workspace configuration. Each branch is a legal Git branch name of at most 255 characters |
| `github_environments` | At most ten names of 1 to 255 characters. No other unarchived environment lists one of them, without regard to case. A repeated name is stored once |
| `version_rule` | `null`, or `kind` and `text` |
| `timing_window_minutes` | A whole number from 1 to 1,440. The default is 60 |
| `archived` | `true` or `false` |
| `preview_url` | A link that people open, or `""` for none. An empty text clears it. See [Preview links](#preview-links) |
| `auto_fix_enabled` | `true` or `false`. A new environment has `false`. Only `PATCH /v1/environments/{id}/auto-fix` changes it. An archived environment refuses the change, and an archive or a restore keeps the value. While it is `true`, Conveyor files [automatic fixes](feedback-reports.md#automatic-fixes) |
| `created_by`, `created_at` | Set by the server |
| `keys` | The keys that are not revoked, oldest first |

Text fields refuse the NUL character. They also refuse text that the credential
redactor changes or that holds a credential shape, such as a token or an
environment key value, as given or after one percent-decoding. This rule covers
`name`, the repositories and branches of `tracked_branches`,
`github_environments`, the `version_rule` text, a key `label`, the name in an
ignore request, and the name and repository of a deployment report. The refusal names the field and never
repeats the text, so no record, read, or event holds it
(`req-security-boundaries` REQ-2 and REQ-3).

A version rule text is at most 200 characters:

- `commit_pattern`: the text holds exactly one `{commit}`, and `*` matches any
  run of characters. An example is `v*-{commit}`.
- `tag_template`: the text holds exactly one `{version}` and at most one
  `{service}`. An example is `{service}/v{version}`. The text names a valid Git
  tag when its placeholders are replaced, so a template with a space, or one such
  as `v..{version}`, is refused.

### Preview links

A preview link is an absolute `http` or `https` address of at most 2,048 bytes,
with a host, an optional port, and an optional path. An example is
`https://staging.example.test/app`. The server refuses a link with one of these
parts, and the refusal never repeats the link:

- A user name or a password.
- A query, a fragment, or the characters `;`, `=`, and `&`.
- A backslash, a space, a control character, or a character outside ASCII.
- An escape other than `%20` and the escapes of text outside ASCII.
- A host with more than one reading, such as `0x7f.1`.
- Text that looks like a credential, such as `/token/abc123`. A segment after a
  word such as `token` or `password` is refused, unless it is an ordinary page
  such as `reset` or `refresh`. A segment after such a page follows the same rule.
- A `.` or `..` segment, because a browser removes it and opens another path.

Conveyor never opens the link. Reads show it to people as untrusted text. A
stored link that no longer passes these rules is left out of every read.

`environment_previews` lists `id`, `name`, and `preview_url` of each unarchived
environment that has a link and is relevant to the task. An environment is
relevant when it tracks a branch of the task's repository, or holds a deploy
of that repository. The task can be in any state, so a preview shows before the
merge. The field does not state that the task is live there. It is absent when
there is no link to show. These reads carry it:

- `GET /v1/tasks/{id}` and the `get_task` tool.
- `GET /v1/crates/{id}` and the `get_crate` tool, for all member tasks together.
- `GET /v1/tasks/{id}/verification` and the `get_verification_context` read. The
  stored verification context does not hold the links.

The `environment` object in a task's or crate's live status also holds
`preview_url` when the environment has one.

### Archive and restore

`archived: true` archives an environment and keeps its records readable. A
request that archives an environment can also edit its other fields. While
it is archived, each of its keys is refused, and a request that names any field
other than `archived` answers 409. A key can still be revoked.
`archived: false` restores it. A request that restores an environment and also
names another field answers 409 `environment_archived` and records nothing.
Restore the environment first, and then edit it. A restore is refused when
another unarchived environment took its name or one of its GitHub environment
names.

## Keys

An environment key belongs to the environment and not to a person. It carries
no user, role, capability, or session (DEC-148).

| Field | Rule |
| --- | --- |
| `id` | `envkey_<12 random bytes in URL-safe base64>` |
| `label` | 1 to 60 characters after trimming |
| `created_by`, `created_at` | Set by the server |
| `last_used_at` | `null` before the first use. Written at most once a minute. A refused signal or report request does not write it |
| `value` | `cv_env_<key id>_<32 random bytes in URL-safe base64>` |

`value` is only in the answer to `POST /v1/environments/{id}/keys`. The server
stores the SHA-256 of the value and cannot return the value again. Logs and
events hold neither, and the credential redactor covers the shape.

A revoked key is refused at its next use. Revocation is final. A revoked key is
in no read.

The server accepts a key on two routes only:

1. `POST /v1/feedback/signals`, which
   [Production feedback](production-feedback.md) describes.
2. `POST /v1/feedback/reports`, which
   [Feedback reports](feedback-reports.md) describes.

The server refuses a bearer with the `cv_env_` prefix with 401 on every other
method and path, before routing and even beside a session cookie
(`req-security-boundaries` AC-1.5).

Both routes check a presented value with
`EnvironmentStore.CheckEnvironmentKey` before it reads the body. The check
finds the workspace ID, the environment ID, the key ID, and the label from the
value alone. Every value that is not valid gets the one refusal
`ErrInvalidEnvironmentKey`. Any other error is a store failure. The check writes
nothing. When the store records an accepted signal or report request, it also
writes the key's `last_used_at`, at most once a minute. A refused request does
not change `last_used_at`.

## Proposals

An agent or a person can propose a change to an environment. A proposal changes
nothing. It stays `pending` until a workspace manager approves or rejects it.
A manager's own proposal waits too.

| Route | Needs | Answer |
| --- | --- | --- |
| `POST /v1/environment-proposals` | `propose_documents` | 201 with the proposal, or 200 for a repeat |
| `GET /v1/environment-proposals` | `view_workspace` | 200 with `items`, `total`, `limit`, and `offset`, newest first. The query takes `state`, `limit` (25, at most 100), and `offset` |
| `GET /v1/environment-proposals/{proposal_id}` | `view_workspace` | 200 with the proposal |
| `POST /v1/environment-proposals/{proposal_id}/decision` | `manage_workspace`, in person | 200 with the decided proposal, with `Cache-Control: no-store` |

A request holds `request_id`, `kind`, `payload`, and, for every kind but
`create_environment`, `environment_id`:

```json
{
  "request_id": "staging-link-1",
  "kind": "update_environment",
  "environment_id": "env-261230-a1b2c3",
  "payload": { "preview_url": "https://staging.example.test" }
}
```

| `kind` | `payload` | Effect of an approval |
| --- | --- | --- |
| `create_environment` | `name`, and any other field that `POST /v1/environments` takes | Creates the environment |
| `update_environment` | Any field that `PATCH /v1/environments/{id}` takes | Makes that edit |
| `issue_key` | `label` | Issues a key |
| `revoke_key` | `key_id` | Revokes the key |
| `deploy_pipeline` | `repository`, `pipeline`, and optionally `config_references` | Records consent only |
| `watcher_binding` | `repository`, `service`, and optionally `config_references` | Records consent only |

Conveyor starts no deploy, installs no watcher, spends nothing, and changes no
credential outside itself after an approval. `config_references` lists at most 20
names of files or settings, never their values. No proposal can hold
`auto_fix_enabled`, a key value, or a key hash. The server refuses text of a
proposal or a decision reason that looks like a credential, before it stores
anything.

The same person's repeat of a `request_id` with the same content returns the stored
proposal, also after a decision. The same `request_id` with other content answers
409 `environment_proposal_conflict`.

A decision holds `decision` (`approve` or `reject`), the `digest` of the proposal
that the person read, and an optional `reason`. A proposal takes one decision.
The server checks every rule again when it approves. The decision, its effect,
and their events commit together or not at all.

An approved `issue_key` answers with `key`, which holds the key row and its
`value`. This is the only answer that holds the value. A repeat of the decision
returns the proposal without `key`. When the answer is lost, revoke the key and
ask for another one.

| Status and code | Cause |
| --- | --- |
| 403 `person_required` | The request carries the context of a work order or a second credential, or its actor is not a person |
| 404 `environment_proposal_not_found` | The proposal is missing or belongs to another workspace |
| 409 `environment_proposal_conflict` | The `request_id` already names other content |
| 409 `environment_proposal_decided` | The proposal has another decision |
| 409 `environment_proposal_changed` | The `digest` is not the proposal's |
| 409 `environment_proposal_stale` | The environment is not as it was when the proposal arrived. Reject the proposal, and ask for a new one |

The codes of [Refusals](#refusals) apply too.

## Suggestions

A suggestion is a GitHub environment name that GitHub reported in a repository
of the workspace, that no unarchived environment lists, and that no workspace
manager ignored. It holds the repository and the time of the newest report. It
creates no environment, and only its route serves it.

An environment that lists the name removes the suggestion and any ignore of the
name. An ignored name stays ignored until then. An archive brings back no
earlier report. A manager can ignore a name that GitHub has not reported yet,
but not a name that an unarchived environment lists.

A `deployment_status` delivery from GitHub records a suggestion.
`DeploymentReports.Apply` finds the configured repository of the report. When
no unarchived environment lists the report's GitHub environment name,
`DeploymentReports.suggest` gives the report to
`EnvironmentStore.RecordEnvironmentReport`, whatever the report's state. The
store records the suggestion when no workspace manager ignored the name. It
keeps the newest report and does not replace it with an older one. A report
from a repository outside the workspace configuration records nothing.
[Production feedback](production-feedback.md#suggestions) describes the report.

## Events

Each change appends one workspace event with the actor.

| Event | Payload |
| --- | --- |
| `environment.created` | `workspace_id`, `environment_id`, and `changes` with every field from `null` |
| `environment.updated` | The same, with the old and new value of each changed field |
| `environment.archived` | The same. A request that archives and also edits fields records one event, with every change in it |
| `environment.restored` | The same, with only the change of `archived`. A request that restores and also edits a field is refused with 409 `environment_archived` and records nothing |
| `environment.key_issued`, `environment.key_revoked` | `workspace_id`, `environment_id`, `key_id`, and `label` |
| `environment.suggestion_ignored` | `workspace_id`, `github_environment`, and `changes` with `ignored` |
| `environment.proposed`, `environment.proposal_approved`, `environment.proposal_rejected` | `workspace_id`, `proposal_id`, `kind`, and `digest`, with `environment_id`, `result_environment_id`, and `result_key_id` when they apply |

A change of `auto_fix_enabled` records `environment.updated`. An approval records
the event of its effect with the approver as the actor, and then its own event.

A report that records a suggestion, and a key's last use, append no event.

## MCP

[`list_environments`](mcp.md#operator-investigation-read-only) returns each
environment row without `keys`, archived environments included.
[`propose_environment_change`](mcp.md#environment-proposals) stores a pending
proposal, and `list_environment_proposals` lists them. No MCP tool creates or
edits an environment, a key, or the automatic fix policy, and none decides a
proposal.
