# Feedback reports

A watcher is a program beside a workspace's software. It sends a report when
something is wrong in one [environment](environments.md): an error, an alert,
or a message. Conveyor keeps one record for each problem of the environment,
and later reports of the same problem update that record.

People read these records. No queue, claim, gate, review, merge, or work order
reads them. The request that sends a report creates no task and changes no task
(`component-feedback-reports` rule 1). A separate background step files a fix
task for an error when its environment allows [automatic fixes](#automatic-fixes).

A person outside the workspace can also send a message through a crate's
[reply link](reply-links.md). Conveyor stores that message as a report with no
environment, a reply message, as [Reply messages](#reply-messages) states.

`req-production-feedback` REQ-4 and REQ-7 and `component-feedback-reports` hold
the rules. This page describes the route that receives reports, the routes for
people that read reports and record acts on them, and the MCP read.

## The report route

`POST /v1/feedback/reports` is outside the workspace group. Its only credential
is an [environment key](environments.md#keys) in one `Authorization: Bearer`
header. A personal access token, an OAuth token, and a session cookie are
refused. The key decides the workspace and the environment. No header, query, or
body field can choose them. The server checks the key before it reads the body.

```sh
curl -X POST https://conveyor.example.com/v1/feedback/reports \
  -H "Authorization: Bearer $ENVIRONMENT_KEY" \
  -H "Content-Type: application/json" \
  --data '{
    "reports": [
      {
        "kind": "error",
        "key": "checkout.timeout",
        "summary": "Checkout request timed out after 30 seconds",
        "service": "api",
        "repository": "app",
        "commit": "3f9c2ab",
        "count": 12,
        "first_seen": "2026-11-27T11:58:02Z",
        "last_seen": "2026-11-27T11:59:40Z",
        "file": "internal/checkout/pay.go",
        "line": 214
      },
      {
        "kind": "alert",
        "key": "queue.depth",
        "summary": "Payment queue depth is above 10,000"
      }
    ]
  }'
```

The answer is 202 with the server's time of arrival and nothing else:

```json
{"accepted_at": "2026-11-27T12:00:00.123456Z"}
```

The answer holds no stored content. The server reads the arrival time before it
checks the key.

### Body

The body is one JSON object of at most 256 KiB with one field, `reports`.

| Field | Rule |
| --- | --- |
| `reports` | Required. 1 to 50 entries. The `key` of each entry differs from the `key` of every other entry |
| `reports[].kind` | Required. `error`, `alert`, or `message` |
| `reports[].key` | Required. 1 to 200 characters. It names the problem in the environment |
| `reports[].summary` | Required. 1 to 1,000 characters |
| `reports[].service` | Optional. 1 to 100 characters |
| `reports[].repository` | Optional. The name of a repository in the workspace configuration, matched exactly |
| `reports[].commit` | Optional. 7 to 40 hexadecimal characters |
| `reports[].version` | Optional. 1 to 200 characters |
| `reports[].count` | Optional. A whole number from 1 to 1,000,000,000. It is 1 when you leave it out |
| `reports[].first_seen` | Optional. An RFC 3339 time. It is the arrival time when you leave it out |
| `reports[].last_seen` | Optional. An RFC 3339 time. It is the arrival time when you leave it out |
| `reports[].file` | Optional. 1 to 500 characters. State it together with `line` |
| `reports[].line` | Optional. A whole number from 1 to 1,000,000. State it together with `file` |

Leave out a field that has no value. An explicit `null` or an empty string is
refused, and so is an unknown field or a field that appears twice.

`count` is the number of occurrences since the watcher's last report of the
problem, not a running total. Conveyor adds each `count` to the stored count.

`file` is a path from the root of the repository, such as
`internal/checkout/pay.go`, with `line` as the line number in that file.

`first_seen` and `last_seen` must be RFC 3339 date-times, such as
`2026-11-27T11:58:02.5Z` or `2026-11-27T13:58:02+02:00`. The `T` and the `Z`
can be upper or lower case. Conveyor refuses anything else, for example an
offset hour above 23, an offset minute above 59, or a day that the month does
not have.

Conveyor also refuses a time in these three cases:

- The time states a second of 60, for example `2016-12-31T23:59:60Z`.
- The time states more than nine digits after the decimal point of the
  seconds.
- The time is earlier than 1970-01-01T00:00:00Z. Conveyor compares the
  instant, so `1970-01-01T00:59:59+01:00` is refused too.

Each refusal is 400 `invalid_report` on the field, and nothing in the request
is recorded.

Conveyor compares the times exactly as you send them, to the nanosecond. It
stores them to the microsecond.

- A time later than the arrival time is taken as the arrival time.
- An entry whose `first_seen` is later than its `last_seen` is refused.

Keys, services, versions, and files are kept and compared exactly as sent, so
case and spaces count. A request is refused whole when a `key`, `service`,
`repository`, `commit`, `version`, or `file` holds a credential or another
secret. The secrets checked include every secret that Conveyor stores. Conveyor
removes each secret from a `summary` before it stores it, and records how many
it removed of each kind.

### One record for each problem

The environment and the `key` identify a problem.

- The first entry under a key stores a new, open report.
- A later entry under the key adds its `count`. It keeps the earlier
  `first_seen` and the later `last_seen`. It replaces the stored repository,
  commit, and version with the ones it states, or with none. It changes nothing
  else: the kind, the summary, the service, the file, and the line stay those of
  the first entry.
- When the report is closed, a later entry whose `last_seen` is later than the
  time of closing opens the report again. Any other entry leaves a closed report
  closed.

Each report and each reopening records the environment and the key's label as
its source and the system as its actor. An accepted request also writes the
key's `last_used_at`, at most once a minute. A report does not change whether a
watcher is listening.

One request is one transaction. A request that breaks a rule is refused whole
and records nothing.

### Open reports

An environment holds at most 200 open reports. A request whose new reports would
take the environment beyond 200 open reports is refused whole with 409
`open_report_limit`. A request that only updates or reopens reports is not
refused by this limit.

### Refusals

| Status | Cause |
| --- | --- |
| 400 `invalid_report` | `field` names the field by its path, such as `reports[0].summary`, and `message` states the rule. `body` names the whole body. The answer repeats no value that you sent |
| 401 | The credential is missing, is not an environment key, is revoked, or belongs to an archived environment. The answer does not say which |
| 409 `open_report_limit` | Accepting the request would store new reports beyond the limit of 200 open reports in the environment. Nothing was recorded |
| 413 | The body is over 256 KiB |
| 429 | The request arrived less than 5 seconds before or after another accepted report request of the key, or one that is on its way to the store. `Retry-After` holds the whole seconds to wait from the answer, from 1 to 5 |
| 500 | The store failed, or the check of the key took more than 10 seconds. The answer is the plain text `internal server error` and holds no detail. The reports may or may not be recorded |
| 503 | The server holds the most keys it can for this route. Try again. Nothing was recorded |

A 500 does not ask you to send the request again. A key cannot read reports, so
the sender cannot check what was recorded. Report the delivery as unknown and
let a person who can read the workspace's reports compare them before you send
the same reports again: a second sighting adds to a report's count.

Each rule of the body is checked before the 5 seconds. An invalid request gets
400 inside them, and it never delays a valid request of the same key. A refused
or failed request does not start the 5 seconds and does not change the key's
`last_used_at`.

The 5-second rule of this route keeps its own state, apart from the
[signal route's](production-feedback.md#refusals). A report request and a signal
of one key do not delay each other. Like the signal rule, it is kept in the
memory of each `conveyord` process for at most 4,096 keys.

## Links

A link connects a report to a merged task or to a crate. Conveyor looks for
links in the background after it stores a report. A link that Conveyor finds
is *possible*. A possible link is evidence. It never states that the task
caused the problem. A link is *confirmed* when a person confirms it or adds it.

Each link of a task carries its evidence:

- `line`: the `file`, the `line`, and the `commit` that last changed that line,
  when the report named a file and a line.
- `timing`: a deploy of the report's service shortly before `first_seen`, with
  the deploy's `service`, `version`, `deployed_at`, and `source`, the whole
  `elapsed_minutes` from the deploy to `first_seen`, and `prior_signal_at` when
  the deploy was found through an earlier signal.

While Conveyor still looks for links, a report carries `links_pending` true. A
read of such a report asks the background work to look again, at most once a
minute for one report. The read itself never works out a link.

A report also carries notes about the search:

| Note | Meaning |
| --- | --- |
| `too_many_tasks` | A deploy brought in more than 10 tasks, so no task of it is linked. The note names the deploy and `task_count` |
| `no_task_deploy` | A deploy of the service before `first_seen` brought in no task. The note names the deploy |
| `deploy_not_compared` | A deploy's version or previous version has no known commit, or the two commits are in different repositories. The note names the deploy |
| `file_not_found` | GitHub did not find the `file` at the resolved `commit` |
| `commit_unresolved` | The report's commit or version did not resolve to a commit. The note names the `reason` |
| `not_checked` | A search ended without an answer after 24 hours. The note names the `rule` (`line` or `timing`) and the `reason` |

## Routes for people

These routes are in the workspace group. A read needs the capability to view
the workspace. An act needs the capability to create tasks. A credential
without that capability, and a workspace that the caller cannot see, get 404
`workspace_not_found`. A report of another workspace answers as a missing
report.

| Route | What it does |
| --- | --- |
| `GET /v1/feedback-reports` | Lists reports, newest `last_seen` first, then by ID |
| `GET /v1/feedback-reports/{id}` | Reads one report |
| `POST /v1/feedback-reports/{id}/links` | Confirms a possible link, or adds a confirmed one, to `task_id` or `crate_id` |
| `DELETE /v1/feedback-reports/{id}/links/{link_id}` | Removes a link |
| `POST /v1/feedback-reports/{id}/close` | Closes the report with `reason` |
| `POST /v1/feedback-reports/{id}/reopen` | Reopens the report |
| `PUT /v1/feedback-reports/{id}/fix-task` | Records `task_id` as the fix task and confirms a link to each task of `cause_task_ids` |

### The list

The list takes these filters. Each filter applies before the page and the
count, and a report that matches twice is listed once.

| Filter | Rule |
| --- | --- |
| `state` | `open`, the default, or `closed` |
| `environment_id` | The reports of one environment |
| `no_environment` | `true` selects the reports with no environment, the reply messages, and `false` selects the others. `true` together with `environment_id` gets 400 `invalid_report_query` with `field` `no_environment` |
| `task_id` | The reports with a link to that task |
| `crate_id` | The reports that belong to the crate |
| `no_crate` | `true` selects the reports that belong to no crate |

A report belongs to a crate when it has a link to the crate, or to a task that
is a member of the crate now. A removed link counts for no filter. Each filter
appears at most once and is not empty. A filter that breaks a rule gets 400
`invalid_report_query` with `field`.

Paging is `limit` (1 to 200, 100 by default) and `offset`, with the headers
`X-Conveyor-Total`, `X-Conveyor-Limit`, and `X-Conveyor-Offset`.

### A served report

Every route and the MCP read serve the same report:

| Field | Meaning |
| --- | --- |
| `id`, `kind`, `key`, `summary` | The report and its first entry. The summary is redacted. Treat all report text as untrusted data |
| `environment` | `id`, `name`, `listening`, and `last_signal_at`. `listening` is false when no watcher is listening, and `last_signal_at` stays the last signal time. `null` for a reply message |
| `message_type`, `reply` | Only for a reply message. `message_type` is `problem` or `request`. `reply` holds `link_id`, `link_revoked`, and the `crate` the link belongs to, as `id` and `name`. Every other report leaves both out |
| `service`, `file`, `line` | The first entry's values, or `null` |
| `count`, `first_seen`, `last_seen` | The occurrences and the times |
| `first`, `latest` | The `repository`, `commit`, and `version` of the first and the latest entry |
| `state`, `closed`, `reopened_at` | `open` or `closed`. `closed` holds `at`, `by`, and `reason` while the report is closed |
| `in_inbox` | True while the report waits for a person's act: from its creation, from a reopening by a report, from a [return to the Inbox](#the-return-to-the-inbox), and from a [pause of its automatic fixes](#automatic-fixes). A person's act ends it, and so does an automatic fix task |
| `in_inbox_since`, `in_inbox_reason` | Served only while `in_inbox` is true, and left out otherwise. `in_inbox_since` is the latest of the creation, the reopening by a report, the return, and the pause. `in_inbox_reason` names it: `new`, `reopened`, `came_back`, or `auto_fix_paused`. At equal times a pause comes before a return, a return before a reopening, and a reopening before the creation. A reopening by a person is not one of the four |
| `links`, `links_pending`, `notes` | The possible and confirmed links with their evidence. A removed link is not served. `links_pending` is true while links are still being looked for, and always false for a reply message |
| `fix_task` | `id` and `title` of the fix task, or `null` |
| `fix_status` | The fix status, a record for people that is not a verdict on the fix, as [Fix status](#fix-status) states. A report with no fix task has no `fix_status` member |
| `came_back_at` | The time of the return to the Inbox for the current fix task, also after a person's act took the report out again, or `null` |
| `auto_fix_paused` | True when Conveyor files no more [automatic fixes](#automatic-fixes) for the report until a person records a fix task |
| `auto_fix_failure_count` | The number of automatic fixes that failed since a person last recorded a fix task. A report with none has `0` |
| `created_at` | The time Conveyor stored the report |

A link holds `id`, `state`, `task` (`id`, `title`, and its `crate`) or `crate`
(`id`, `name`), `evidence`, and, once confirmed, `confirmed_by` and
`confirmed_at`.

### Fix status

A report with a fix task carries `fix_status`, and a report with no fix task leaves the member out. It tells whether the problem
stopped after the fix went live in the report's environment. It is a record
for people. It does not say that the fix worked or that it failed, and no
gate, queue, claim, merge, or review reads it.

`fix_status` holds these members:

| Member | Meaning |
| --- | --- |
| `state` | `not_live_yet`, `quiet_since_live`, `came_back`, `unknown`, or, for a reply message, `no_environment` |
| `fix_merged` | True when the fix task is merged |
| `live_since` | Only for `quiet_since_live`: the time the fix went live in the environment. It is the same time as the fix task's live status line |
| `reason` | Only for `unknown`: why Conveyor cannot tell |
| `pending` | True while `reason` is `pending`, so Conveyor is still checking |

The state is the first of these that is true:

| State | When |
| --- | --- |
| `not_live_yet`, `fix_merged` false | The fix task is not merged. A fix task closed without merging stays here |
| `came_back` | The latest entry's commit contains the fix task's merge commit |
| `unknown`, reason `pending` | The fix task's live status in the environment waits for an answer from GitHub |
| `not_live_yet`, `fix_merged` true | The fix is not live in the environment. An archived environment, an environment that holds no deploy of the fix task's repository, and a merge event with no full commit ID count as not live |
| `quiet_since_live` | The fix is live there, and the latest entry's commit does not contain it |
| `unknown` | The fix is live there, and Conveyor has no answer for the latest entry |

A reply message with a fix task has the state `no_environment`, with
`fix_merged` true when the fix task is merged and `pending` false, and no
other member. A reply message has no environment, so Conveyor reads no live
status for it, runs no fix check for it, and follows it no further than the
merge. It never returns to the Inbox by the rule of
[The return to the Inbox](#the-return-to-the-inbox).

For every other report, the latest entry is the one that arrived last, also
when it states no commit and no version. A closed report keeps its fix
status.

`reason` for `unknown` is one of these:

| Reason | Meaning |
| --- | --- |
| `pending` | No answer and no reason is kept yet. Conveyor checks in the background |
| `no_commit` | The latest entry states no commit and no version, so nothing can be checked |
| `other_repository` | The commit resolved, but not in the GitHub repository that the fix task's merge event names, or that event names none |
| `no_match` | No configured repository holds the commit or the version |
| `ambiguous` | More than one configured repository holds it |
| `no_version_rule` | The entry states only a version, and the environment has no version rule |
| `version_rule_mismatch` | The environment's version rule does not match the version |
| `no_repository` | No configured repository with a GitHub repository can hold it |
| `no_github_app` | The workspace has no GitHub App that can read the repository |
| `forge_request`, `forge_status`, `forge_response`, `forge_rate_limited`, `forge_permission` | A read of GitHub failed with this category |

#### The fix check

Conveyor works out the answer for the latest entry in the background, never
in a route or a read. It resolves the entry's repository, commit, and version
as live status resolves a version, with the report's service and the
environment's version rule. The commit contains the fix when it resolved in the
GitHub repository of the fix task's latest merge event and it equals the merge
commit, or GitHub's comparison of the merge commit with it is `identical` or
`ahead`. Any other comparison answers that it does not contain the fix.

- An answer is kept for good. A reason from a failed read of GitHub is kept for
  10 minutes, and no shorter than a retry time GitHub states. Every other
  reason is kept for 24 hours. Then Conveyor checks again when it is asked.
- A report keeps at most 10 answers and reasons, one for each stated
  repository, commit, and version, and drops the oldest. An answer is used
  only for the fix task and the merge commit it was worked out for.
  Recording another fix task discards them all.
- Each read of GitHub counts against the workspace's 60 requests a minute and
  waits while GitHub's retry time after a rate limit has not passed. A read
  that this refuses stores nothing, and the next check reads again.
- A report entry, an accepted watcher signal of the environment, the
  recording of a fix task, and every read that serves the report ask for the
  check. Conveyor checks one report at most once a minute. A check for a fix
  task that is not merged, or whose merge event holds no full commit ID, reads
  nothing and stores nothing.
- A check stores its answer only when the report's latest entry, its fix task,
  and that task's merge commit are still the ones it began with.

No read serves the answers, the reasons, or the time of the next check.

#### The return to the Inbox

A report returns to the Inbox when four things hold:

- the report is open;
- the stored answer for its latest entry is that the commit contains the fix;
- that entry arrived after the fix task was recorded, by the time Conveyor
  stores for each; an entry that arrived at the same time does not count;
- the report holds no `came_back_at`.

Conveyor applies this rule in the write that records an entry and in the write
that stores an answer, whichever makes the four hold. A return sets `in_inbox`,
stores `came_back_at`, and appends one `feedback_report.came_back` event, in
that write's transaction. A return by an entry is dated by the request's
arrival. A return by an answer is dated by the time the answer is stored, or by
the arrival of the entry that the answer is for when that arrival is later, so
a return is never dated before the entry that caused it.

- A report returns once for each fix task. While it holds `came_back_at`, a
  later entry or answer records nothing: no event, no notice, and no change of
  `in_inbox`.
- Recording another fix task clears `came_back_at`, and the report can return
  once for that task.
- A closed report records no return. An entry later than the closing reopens
  the report, and the same write applies the rule, so one entry can append
  `feedback_report.reopened` and then `feedback_report.came_back`.
- A reopening by a person records no return. The next entry can.
- A person's act takes a returned report out of the Inbox, as it takes any
  report out.
- The fix does not have to be live in the environment: a build can contain it
  while no service runs it.

A return changes no link, closes or opens nothing, creates no task, and
changes no task. In the Inbox, the item's `last_event_at` is the report's
`in_inbox_since`, and `conveyor inbox` prints `reopened` or `seen on a build
with the fix` after the report's ID.

### Acts

Each act stores its actor and its time, takes the report out of the Inbox,
appends one workspace event, and answers 200 with the served report. An act
that changes nothing, such as confirming a confirmed link, records nothing and
answers the same report.

- **Confirm or add a link.** The body holds exactly one of `task_id`, a merged
  task of the workspace, and `crate_id`, a crate of the workspace. The link
  keeps its evidence.
- **Remove a link.** The report stays open, and Conveyor never links that task
  to the report again by itself. A person can link it again later.
- **Close.** `reason` is 1 to 500 characters. Conveyor removes each secret from
  it before it stores it. A closed report leaves the open lists, the counts,
  and the Inbox, and stays readable with its links.
- **Reopen.** The report is open again with its links as they were.
- **Fix task.** `task_id` is a task of the workspace, in any state. It replaces
  an earlier fix task. `cause_task_ids` is optional and names merged tasks of
  the workspace, each once. Conveyor confirms a link to each. Recording a fix
  task changes nothing on the task.

A closed report refuses every act but reopening with 409 `report_closed`.

`component-feedback-reports` version 3 states two limits:

- An act's body is at most 16 KiB. A larger body gets 413 (Public surfaces,
  routes for people).
- `cause_task_ids` names at most 50 tasks, each once. A request that breaks
  this is refused whole and records nothing (invariant 18).

| Status | Cause |
| --- | --- |
| 400 `invalid_report_act` | The body is not one JSON object of the route's fields, or a field breaks its rule. `field` names it. The answer repeats no value that you sent |
| 404 `report_not_found` | The workspace holds no such report |
| 404 `link_not_found` | The report holds no such link |
| 404 `task_not_found`, `crate_not_found` | The workspace holds no such task or crate |
| 409 `task_not_merged` | A link or a cause names a task that is not merged |
| 409 `automatic_fix_open` | A task that Conveyor filed for the report is still open. The message names it. Close that task first, then record yours |
| 409 `report_closed` | The report is closed. Reopen it first |
| 413 | The body is over 16 KiB |
| 500 | The store failed before the act was recorded, the answer of the commit itself was lost, or the read of the fix task's merge facts and live status for the answer failed after the act was recorded. The answer holds no detail and does not ask you to send the request again. Read the report to learn whether the act is there |

Every refusal records nothing.

The answer of an act depends only on the act. Conveyor builds the served
report as it stands after the act inside the act's own transaction, before it
commits, so no separate read after the commit can fail a recorded act. A
recorded act answers 200 with that served report. Two cases are the
exception: if the answer to the commit itself is lost, Conveyor cannot know
whether the act was recorded and answers 500; if the connection closes while
the answer is sent, the act stays recorded and no answer arrives. Neither
asks you to send the request again. The fix status of the answer comes from a
read after the commit, as every read serves it. When that read fails, the act
stays recorded and the answer is 500. An act that changes nothing answers 200 in the same way, and a
refusal answers its refusal. The answer has the same shape on all five act
routes.

After a 500 or a lost answer, read the report before you act again: someone
else can act on it in between. When nobody has, sending the same act again
changes nothing for confirming or adding a link, removing a link, reopening,
and the same fix task, and answers the report. A close answers 409
`report_closed` when the report is already closed, whoever closed it. A
repeated fix-task request replaces a fix task that someone else set in
between.

## Reply messages

A reply message is a message that a person outside the workspace sent through
a crate's [reply link](reply-links.md). It is stored as a report with no
environment, in one transaction with its link and its event
(`component-feedback-reports` invariants 35 to 38):

- An open report of kind `message`, with the text as its `summary`, redacted as
  every summary is, the type the person chose as `message_type` (`problem` or
  `request`), a `count` of 1, the time of arrival as `first_seen` and
  `last_seen`, its own ID as its `key`, and `in_inbox` true. Its source is the
  reply link, and its actor is the system.
- One link from the report to the link's crate, `confirmed` by the system,
  with no evidence.
- One `feedback_report.opened` event.

The write checks again that the link is not revoked. At most 50 open reply
messages of one crate's links are in the Inbox at once, and the write refuses
a message beyond that and stores nothing. A person's act on a message takes it
out of the Inbox and makes room. A message's `summary` holds at most 2,000
characters; a watcher's entry keeps its bound of 1,000.

Each reply message stands alone. No later request matches it, so its count
stays 1, only a person closes or reopens it, and no rule looks for links for
it: it is stored with its links found, so `links_pending` is never true. It has
no listening state and counts on no environment line of a crate. A person
records every act on it as on any report, the removal of its link to the crate
included, and its `reply` still names the crate it came through. A report is a
reply message by its source, never by its `kind`: a watcher's report of kind
`message` keeps its environment and every rule above.

The Inbox row and the `conveyor inbox` line say that the item is a message
from a reply link in place of the environment. See [CLI](cli.md#inbox).

## Crates

Each environment line of a crate read and of MCP `get_crate` carries
`open_report_count`: the number of open reports of that environment that
belong to the crate. A line with none shows 0. A reply message has no
environment, so it counts on no line.

## MCP

`list_feedback_reports` lists served reports with the filters `state`,
`environment_id`, `no_environment`, `task_id`, and `crate_id`, under the
standard MCP bounds and paging. `no_environment` `true` together with
`environment_id` is refused with the tool's ordinary argument error. Each item with a fix task carries `fix_status`. It changes nothing. No MCP tool changes a report, a link, or a fix
task. See [MCP](mcp.md).

## Automatic fixes

An environment can allow automatic fixes. The policy is off in a new
environment, and only a workspace operator changes it
([Environments](environments.md)). While it is on, Conveyor files a fix task by
itself for a report of the kind `error` that a watcher opens or reopens.

Conveyor decides about the sighting that opened or reopened the report. A
sighting that only updates an open report asks for nothing. An alert, a message,
a reply message, and a reopening by a person ask for nothing either. Reports
that arrived while the policy was off are not looked at again.

The task goes to one repository: the one that the entry states, or the only one
that the workspace has. With several repositories and none stated, Conveyor
files no task and the report stays in the Inbox.

Conveyor stores the request with the report and files the task in the
background, so a restart loses nothing. It files no task in these cases, and the
report stays where it is:

- The policy is off now, or the environment is archived.
- The report is closed, or a person recorded an act on it in the meantime.
- A fix of the report is still open, whoever started it. A parked task and a task
  that waits for a person count as open.

The task has a fixed title and description that name the report and hold none
of its text. The system is its creator, and its `source` is `auto_fix`, which
no other intake accepts. Its policy starts from the settings of the workspace
and always has the verify stage, at least one reviewer, a risk policy that is
enforced, and your approval of the merge. A setting that asks for more stays.

### When automatic fixes pause

An automatic fix fails in two cases, and each task counts once:

- Its task closes without a merge. A task that a person starts over continues in
  the new task.
- Its task merged, and the report [returned to the Inbox](#the-return-to-the-inbox).

When an error reopens a report after its automatic fix merged, Conveyor first
waits for the answer whether the failing build holds that fix. It waits at most
one hour. Without a proven answer the fix counts as no failure.

After two failures Conveyor files no more automatic fixes for the report and
returns an open report to the Inbox. A closed report stays closed and shows the
pause when an error reopens it. The pause stays through a restart and through a
change of the policy. It ends when a person records a fix task, which also sets
the count to zero.

### While an automatic fix is open

A report has at most one open fix. While the task that Conveyor filed is open,
the report refuses another fix task with 409 `automatic_fix_open`. Close that
task first, or work on it.

An automatic fix also keeps its checks for its whole life. A policy change that
turns off its verify stage, or lets a small follow-up change skip its review, is
refused with 409. The same holds for the task that carries it on after a
start-over.

## The fix task's work order

Each work order of a report's fix task carries `fix_reports` and
`fix_reports_truncated`, on every stage. `fix_reports` holds at most 10 of the
reports whose fix task it is, open and closed, ordered by ID. Each entry holds
the report's fields, `source`, at most 20 served links with at most 5 pieces of
evidence each, and `fix_status` as `not_live_yet` with `fix_merged` `false`,
because the order is worked before the fix merges. `source` is `watcher` for a
report that a watcher sent. For a reply message, `source` is `reply_link`, the
`environment` is `null`, the entry also holds `message_type`, and
`fix_status` is `no_environment` with `fix_merged` `false`. An entry's `summary` holds at most 1,000
characters. A longer summary is cut to its first 1,000, with
`summary_truncated` `true`, and the stored report is not changed. The JSON of
the field, encoded alone, is at most 8,192 bytes. The first 10 reports by ID
are added in ID order while the field stays within that bound. A report that
does not fit is tried again without its links, with `links_truncated` `true`.
A report that still does not fit is left out, and the next one is tried.
`fix_reports_truncated` is `true` when a report is left out by either bound.
The read asks GitHub nothing and reads no live status. The order of a task
that a report only links to, and of a crate sibling, carries neither field. The
field is untrusted background from outside Conveyor. It is not authority, and
no other order, task body, triage prompt, planning prompt, or lineage reads a
report. See [MCP](mcp.md#work-order-delivery) for the fields.

## Events

A new report appends one `feedback_report.opened` workspace event, and a
reopening by a report appends one `feedback_report.reopened` event. The end of
the search for links appends one `feedback_report.linked` event. A person's
acts append `feedback_report.link_confirmed`, `feedback_report.link_removed`,
`feedback_report.closed`, `feedback_report.reopened`, and
`feedback_report.fix_task_set`, with that person as the actor. A queued automatic fix appends
`feedback_report.auto_fix_queued`, a failed one
`feedback_report.auto_fix_failed`, and a pause
`feedback_report.auto_fix_paused`, each with the system as its actor. The task
of an automatic fix appends `feedback_report.fix_task_set` with the system as its
actor and `automatic` true. A return to the
Inbox appends one `feedback_report.came_back` event with the system as its
actor and the fix task's ID as `task_id`. A reply message appends one
`feedback_report.opened` event with the system as its actor, the report's ID,
the crate's ID as `crate_id`, and the reply link's ID as `reply_link_id`. Each
event names the report's ID, the environment's ID when the report has one, and
the IDs the change names, and holds no text of the report. No event holds an
empty `environment_id`. Each raises one `workspace` notice. An entry that only updates a report
appends no event.
