# Tasks

A task is the unit of intended change: one branch, one eventual pull
request, one thread of judgment from intent to merge. This page follows a
task through its whole life: creation, context, governance, execution,
review, and the links it leaves behind in the knowledge graph.

Four words are used precisely throughout:

- A **task** is the durable unit of intended change.
- A **job** is one execution of one pipeline stage for that task.
- A **work order** is the protocol boundary handed to an agent for one stage.
- An **attempt** is one successful claim of a work order.

## Creating tasks

Every creation route funnels into one intake path, so a task made from the
dashboard, the CLI, an agent's `create_task` call, the monitor, or a
staleness follow-up all behaves identically:
context is validated, the workspace pipeline policy is frozen onto the task,
the plan state and merge gate are resolved, the title is set, and triage is
enqueued. A `title` in the request becomes the title. Without one, the server
generates a title from the body.

The routes:

- The dashboard's New task sheet: description, repository, base branch,
  attached requirements and designs, dependencies, a Plan state picker, an
  optional execution plan with its base commit and an Approve this plan
  checkbox for members with `operate_gates`, and the merge approval gate.
- `conveyor task new` from the CLI.
- The `create_task` MCP tool, which requires `body`, `repo`, and a
  caller-stable `idempotency_key`. Reusing the key with an identical request
  returns the original task; reusing it with a different request is a
  conflict. An agent session files as the person whose credential it holds,
  and only when that person's role grants `create_tasks`; the task records
  MCP as its source and the person as its creator (DEC-116(5)). The session
  may state either a `plan_state` or a plan, never both, and may state
  `merge_approval`, including `false`. It never approves a plan: a filed plan
  waits at the plan approval gate for a person (DEC-125(6)).
- The monitor and staleness follow-ups, which file ordinary gated tasks; see
  [Misalignment](misalignment.md).

`POST /v1/tasks` accepts an optional `crate_id` in the JSON body and in the
`task` field of the multipart form. The task then joins that crate when it is
created. See [Crates](#crates).

A new task gets an ID like `260822-2bc3b1` (date plus random hex) and a
branch assignment `conveyor/task-<id>`. The branch is an assignment, not a
ref; nothing is created in Git until an agent checks out.

### Write the description

Write a task description for people, not for agents. Open with what changes.
Then say why it matters and what stays the same. An example of a complete
description:

> Show why a task stopped so you know what to do next. Keep the same choices for
> how to continue.

Use at most 200 words, and at most 25 words in a sentence. These limits are
ceilings, not targets. A word is a run without white space that contains a
letter. Every word counts, code blocks included. Exactly 200 or 25 passes.

Put requirement, decision, and design IDs on one optional `Links:` line. Leave
the line out only when there is nothing to cite. For a GitHub issue, summarize
the outcome and name the source.

The execution plan holds the technical detail, such as file paths, evidence, and
done criteria. An agent finds that detail when it writes the plan. When a task
needs no plan, describe the result that a person can observe and what must stay
the same.

The filing tools and the dashboard warn when a description passes a limit or
holds implementation detail. The checks look for file paths, file-and-line
anchors, route lists, schemas, code values, edit steps, and checklists. They
find common forms only, and a `Links:` line is not implementation detail. A
warning refuses no task.

### Edit a task before work starts

A person with `operate_gates` can change an open task's title, description,
repository, base branch, and requirement and design links. The edit keeps the
task ID, its branch, and its dependencies. Use `conveyor task edit`,
`PATCH /v1/tasks/{id}`, or the `edit_task` agent tool.

- Each edit records who made it, the reason, and each field before and after
  as one `task.edited` event on the task timeline. The event names a
  description only by its SHA-256 digest and size.
- The title and the reason pass the same redaction as a new task's title. The
  description is stored exactly as written.
- A link list replaces every link of its kind. Additions and removals change
  one link at a time. A request cannot do both for one kind.
- A repository change without a base branch takes the repository's configured
  base. A task in a crate keeps its repository.
- A retry with the same `request_id` and the same input returns the first
  result. Other input under that ID is refused.

Conveyor refuses the edit and changes nothing when the task is merged or
closed, when an implement, verify, or review work order of the task has been
claimed, or when the task has a pull request. A claim that was released still
counts. The agent tool also refuses a call that names a work order or a
session (`req-intake-and-triage` REQ-1, AC-1.4, AC-1.5; DEC-345).

## Plan state

Every task carries exactly one plan state. It decides whether the task needs
an execution plan before implementation, and implementation starts only from
no plan required or planning completed (`req-task-plan-state` REQ-1;
DEC-125(5)).

| Plan state | Wire value | Meaning |
|---|---|---|
| No plan required | `not_required` | The task body is the statement of done, and triage sends the task to implementation. |
| Planning needed | `needed` | A plan work order is open or will open; an agent writes the execution plan. |
| Plan awaiting approval | `awaiting_approval` | A plan version waits at the plan approval gate for a person. |
| Planning completed | `completed` | A person approved the current plan version; implementation works from it. |

**At intake.** A request states a plan state of `needed` or `not_required`
only; a task reaches plan awaiting approval or planning completed at intake
only by filing a plan. When the request states no plan state and files no
plan, the task takes the workspace's `execution.default_plan_state` (AC-2.1),
or the [Product-only default](#approvals-of-new-tasks) in that mode.
The legacy `spec_approval` request field and workspace key are aliases: `true`
reads as `needed` and `false` as `not_required`. The workspace key supplies
the default only when `default_plan_state` is absent, and the default is
`needed` when neither key is set. A request that sends both `plan_state` and
a `spec_approval` with a different meaning is refused; send only
`plan_state`. Either one wins over a legacy `level`, where L0 and L1 read as
`not_required` and L2 and L3 as `needed`. The workspace default applies only
when the request states none of these. See [Configuration](configuration.md)
for the workspace default.

A task can also be filed with an execution plan. The plan must pass the same
content rules as a plan a plan work order submits, and an invalid plan is
refused with nothing recorded. A valid plan becomes plan version 1 and the
task starts at plan awaiting approval (AC-2.2). A request that files a plan
states no plan state, because the plan sets it, and a `spec_approval` of
`false` with a plan is refused (AC-2.6). The request may name
the commit the plan was read against, which must be a full commit ID (AC-2.5).
Only a REST request can approve the plan it files: when it states the plan
approved, Conveyor records a plan approval under the filer's credential, which
needs `operate_gates`, and the task starts at planning completed (AC-2.3). MCP
`create_task` never approves a plan, so a plan an agent session files waits
for a person (AC-2.4; DEC-125(6)).

**After intake.** Only these acts move a task's plan state (REQ-3):

- A plan work order submits a plan. It becomes the next plan version, and the
  task moves to plan awaiting approval (AC-1.2).
- A person approves the plan at the plan approval gate, which moves the task
  to planning completed. A redirect at the gate moves the task back to
  planning needed and delivers the direction to the next plan work order
  (AC-1.3).
- An approved plan revision request returns the task to planning needed
  (AC-3.4). A request that planning start on a task with no plan required
  does the same when an operator approves it (AC-3.3); see
  [Checkpoints, plan revision, recovery](#checkpoints-plan-revision-recovery).
- An operator sets the task to planning needed or no plan required, with a
  required reason. Conveyor records the old and new state, opens or cancels
  the task's plan work order to match, and keeps every earlier plan version
  readable (AC-3.1).
- An operator attaches an execution plan to a task at no plan required or
  planning needed, with a required reason. It becomes the next plan version,
  the task moves to plan awaiting approval, and any open plan work order is
  cancelled (AC-3.2).

Both operator acts need `operate_gates` and are refused while an
implementation work order of the task is claimed. A request with a blank or
missing reason is refused. An act that is refused or fails changes nothing. A
change to the workspace default never moves an existing task's plan state
(AC-3.5; DEC-125(7)).

**Plan versions.** Each plan version records its origin: `plan_order` for a
plan a plan work order submitted, `intake` for a plan filed with the task, and
`operator` for a plan an operator attached. A version also records the commit
the plan was read against when its author supplied one. The implementation
work order of a task at planning completed carries the approved plan version,
its recorded commit or a statement that none was recorded, and the time of
the approval (REQ-4, AC-4.1).

The CLI commands are `conveyor task new` with `--plan-state`, `--plan-file`,
`--plan-base`, and `--approve-plan`; `conveyor task plan-state`; and
`conveyor task attach-plan`. Their flags are in the [CLI reference](cli.md#task).
On the dashboard, the plan section of task detail offers the same two
operator acts, Change plan state and Attach plan, to members with
`operate_gates`.

## Crates

A crate groups tasks of one workspace for tracking and reporting. It has a
name, an optional target date, an optional `branch`, a list of declared
requirements, and a state of `open` or `closed`. A crate is not authority, and
it changes no gate, plan state, review, next action, or queue order
(`req-crates` REQ-4; DEC-141; `component-crates`). When `branch` is set, it
participates in three branch-delivery steps (`req-crates` AC-7, AC-8;
DEC-155(7)–(8)):

- **Default base branch at intake.** Creating a task in an open crate with a
  `branch` defaults an omitted `base_branch` to the crate's `branch`. An
  explicit `base_branch` is kept, and editing or clearing `branch` never
  changes existing tasks.
- **Branch creation at implement claim.** Before committing an `implement`
  claim for a task whose `base_branch` equals its crate's `branch`, Conveyor
  ensures that branch exists on GitHub (creating it from the repository's base
  branch with the workspace GitHub App). A forge failure refuses the claim
  without side effects and leaves the order queued.
- **Merged branch-deletion exemption.** When `delete_merged_task_branch` is on,
  Conveyor never deletes any open or closed crate's branch (see
  [Merged branch deletion](github-lifecycle.md#merged-branch-deletion)).

A task belongs to one crate or to none. Its membership changes only at
creation or by a membership act of a person with `create_tasks`:

- **At creation.** `crate_id` on `POST /v1/tasks` names an open crate of the
  workspace. The server checks it in the transaction that creates the task. A
  missing crate, or a crate of another workspace, answers 404 `crate_not_found`.
  A closed crate answers 409 `crate_closed`. Both name the crate and record no
  task. A crate with a `branch` holds tasks from one repository only. A task
  from another repository answers 409 `crate_repository_conflict` and records
  no task. When the crate has a `branch` and `base_branch` is omitted, the task's
  `base_branch` defaults to the crate's `branch`. A crate attaches no
  requirement by itself: the task gets only the `requirement_ids` that its
  request names. An idempotent retry, a request that repeats the multipart
  form's `idempotency_key`, compares `crate_id` with the request that created
  the task. A different value is a conflict, also after the task moves to
  another crate.
- **Join.** `PUT /v1/tasks/{id}/crate` with `crate_id` moves the task into an
  open crate. The task leaves the crate it was in. A closed crate answers 409
  `crate_closed`. A crate with a `branch` whose tasks come from another
  repository answers 409 `crate_repository_conflict`, and the task stays where
  it was.
- **Leave.** `DELETE /v1/tasks/{id}/crate` removes the task from its crate. A
  task can leave a closed crate.

Each membership change records one task event, `task.crate_set` or
`task.crate_cleared`. The event names the actor, the crate the task joined,
and the crate it left. Creation records the crate in the `task.created` event.

Every response that holds a task or a task row carries `crate` as
`{id, name}`, with the crate's current name, when the task is in a crate, and
no `crate` when it is in none. This covers the task list, task detail, the
activity, attention, reviews, board, task map, task operations, and inbox
reads, the task acts such as close, merge, assignee, dependencies, and branch,
and the MCP tools that return a task. Two places carry no `crate`: the task
in a work order's context, because a crate reaches an order only through the
order's own crate context, and a task reference inside another record, such as
a dependency, a child, a requirement's serving task, or a row on the crate
page. The `crate` filter on `GET /v1/tasks` and `GET /v1/activity` selects the
members of one crate by its ID, and it works with the other filters before
paging and totals. On `GET /v1/tasks`, `no_crate=true` selects tasks that
belong to no crate (`no_crate=false` leaves the filter off); repeating
`no_crate`, passing another value, or combining `no_crate=true` with `crate`
answers 400 (with JSON `invalid_input` when combined with `crate`). The
dashboard Crates page shows those uncrated tasks under its Independent tab.

The crate routes are in the workspace group. A read needs `view_workspace`,
and a change needs `create_tasks`:

| Route | Request and response |
| --- | --- |
| `GET /v1/crates` | `state` is `open` (the default), `closed`, or `all`. A list of crate rows, ordered by target date with the soonest first, then crates with no date, then name, then ID |
| `POST /v1/crates` | `name`, and optional `target_date`, `branch`, and `requirement_ids`. 201 with the crate row |
| `GET /v1/crates/{id}` | The crate row with `requirements`, `undeclared_requirements`, and `tasks` |
| `PATCH /v1/crates/{id}` | Any of `name`, `target_date`, `branch`, `requirement_ids`, and `state`. A `target_date` or `branch` of `null` removes that field. The crate row |
| `GET /v1/crates/{id}/activity` | `limit` (1 to 200, default 50) and `cursor`. `events`, newest first, and `next_cursor` when more remain |
| `GET /v1/crates/{id}/insight` | The insight view: where each member is, the counts, labels, and order of the line of stations, its branch history, the branch lanes, the delivery numbers, and `span`, with `start` at the first member's creation and `end` at the read |
| `GET /v1/crates/{id}/briefing` | The briefing view: `briefing` (null, or the stored `headline`, `account`, `look_first`, `model`, `generated_at`, `generated_by`, and `current`), the live `fingerprint`, and `can_generate`. This read never calls the model |
| `POST /v1/crates/{id}/briefing` | Needs `create_tasks`. Generates a briefing and answers the briefing view. 409 `crate_empty` for a crate with no task, 409 `crate_briefing_current` when the stored briefing is current, 503 `crate_briefing_unconfigured` with no model, and 502 `crate_briefing_failed` with a redacted `detail` |
| `PUT /v1/tasks/{id}/crate` | `crate_id`. The task with its crate |
| `DELETE /v1/tasks/{id}/crate` | The task with no crate |

A crate row has `id`, `name`, `target_date`, `branch`, `state`, `shipped`,
`created_by`, `created_at`, `closed_at`, `open_task_count`,
`merged_task_count`, and `total_task_count`. The server makes the ID, in the
form `crate-<yymmdd>-<6 hex>`. The counts follow these rules:

- `total_task_count` counts the member tasks.
- `merged_task_count` counts the members in state `merged`.
- `open_task_count` counts the members in neither `merged` nor `closed`.
- `shipped` is true for an open crate with at least one member and no open
  member.

On the crate read, `requirements` holds `{id, title, task_count}` for each
declared requirement. `task_count` counts the members whose active context
attachments hold the requirement, so a count of 0 marks a declared requirement
that no member carries. `undeclared_requirements` has the same form for each
requirement that a member carries and the crate does not declare. Each row of
`tasks` has `id`, `title`, `state`, `branch`, `pull_request`, and
`next_action`, and `next_action` is the statement that `GET /v1/tasks` gives.
The crate read and the insight read list the members in one order. Members
that wait on a person's decision come first. Next come members that an agent
works, then the other members whose next action names an agent. Then come the
other open members, then the members that a dependency blocks. Merged members
and then closed members come last. Creation time and then ID order each group.
The activity read lists these events of the current members: `task.created`,
`task.crate_set`, `pull_request.opened`, `review.round_completed`,
`merge.confirmed`, `merge.reconciled`, and `task.cancelled`. Each event names
its task ID and title. A pull request event carries the pull request link, and
a review round event carries its verdict.

The server computes every value of the insight view, and the page only
formats them. `tasks` holds each member's `phase`, `station`, `base_branch`,
`created_at`, `pull_request_opened_at`, `changes_requested_at`,
`review_rounds`, `merged_at`, and `closed_at`. `line` holds what the line of
stations shows. `line.stations` lists the six stations from Queued to Merged.
Each one has `id`, `label`, a `short_label` for narrow screens, `count`,
`files`, and `tone`. `count` is the number of members at the station, and a
closed member counts at none. `files` holds lists of task IDs. Each list is one
file on the belt, and the member nearest the next station comes first. `files`
is empty when no member at the station waits on another member there. Then the
order of `tasks` places the members. `tone` is the phase whose colour the
station takes. `line.legend` lists the eight phases with `phase`, `label`, and
`visible`, which is true when a member has that phase. `branches` lists each
base branch once. `whereabouts` groups the members as not started, on task
branches, and merged into each branch. `progress` has the form of the
requirement insight progress view, with a 14-day throughput window.
`first_review` counts the reviewed members and the members whose first review
approved. `forecast_days_before_target` is the number of days from the
forecast day to the target date. It is negative when the forecast falls after
the target date, and `null` without both dates. `replay` holds each change of
a member's phase or station from the first member's creation to the read time.

A name is 1 to 120 characters after the server removes the spaces at each end.
A target date is a calendar date written `YYYY-MM-DD`, or `null`. A `branch` is
a legal Git branch name after trimming spaces, or `null`, and must not equal
any configured repository base branch of the workspace; editing or clearing
`branch` changes no existing task's `base_branch`. Each declared requirement
must be a confirmed requirement of the workspace that is not archived. A change
to the declared list replaces the whole list and changes no task's context
attachments. Closing and reopening a crate change only its state, so a reopened
crate has the same members. A crate cannot be deleted.

Each crate change records one workspace event, `crate.created`,
`crate.updated`, `crate.closed`, or `crate.reopened`. The event names the
actor and the old and new value of each changed field. A refused request
records nothing. The refusals are:

- 400 `invalid_crate` with the `field` that holds a value the rules refuse.
- 400 `invalid_context_reference` with the `requirement` that is missing,
  unconfirmed, archived, or in another workspace.
- 404 `crate_not_found` with the `crate_id`. A crate of another workspace
  answers the same.
- 409 `crate_closed` with the `crate_id`.
- 409 `crate_repository_conflict` with the `crate_id`, when a crate with a
  `branch` would hold tasks from two repositories. A `branch` edit on a crate
  whose tasks come from two repositories, and a join or intake from a second
  repository, answer it. The message names the repositories and a next step.
  Removing a crate's `branch` and leaving a crate are never refused for this
  reason.
- 500 with no detail when the store fails, also when the workspace configuration
  cannot be read while checking a `branch` against configured repository base
  branches. Read the crate before you send the request again.

## Decision modes

A decision mode is a saved choice about which decisions Conveyor can make
without a person. It also sets which approvals a new task starts with, as
[Approvals of new tasks](#approvals-of-new-tasks) describes. A person who can
confirm decisions sets it on a workspace, and can set another one on a crate or
a task.

| Mode | Value | What it means for decisions |
| --- | --- | --- |
| Ask | `ask` | A person confirms every decision |
| Auto | `auto` | Conveyor can make routine engineering decisions, and a person confirms each architecture decision |
| Product-only | `product_only` | Conveyor can make every engineering decision outside the safety stops |

The task's own choice applies first, then the choice of the crate it is in now,
then the workspace's. When nobody set one, Ask applies. An explicit Ask on a
task or a crate holds against a parent that allows more. Nothing copies a
parent's choice, so a changed parent or a move to another crate shows at once.

Setting a mode changes no plan state, gate, risk check, assignee, or queue
position of a task that exists.

### Approvals of new tasks

A new task takes a default for each approval that its request leaves out. The
mode of the crate that the request names decides, or else the mode of the
workspace.

| Mode | Plan state | Merge approval |
| --- | --- | --- |
| Ask | `execution.default_plan_state`, `needed` when unset | `execution.merge_approval` |
| Auto | `not_required`, or `needed` with `execution.auto_plan_approval` | off, or on with `execution.auto_merge_approval` |
| Product-only | `not_required`, or `needed` with `execution.product_only_plan_approval` | off, or on with `execution.product_only_merge_approval` |

- Each mode reads only its own keys, so a change to one mode's keys changes no
  other mode. An absent Auto or Product-only key is off.
- Before this release, Auto took Ask's values. To keep both approvals in Auto
  after the upgrade, turn on `execution.auto_plan_approval` and
  `execution.auto_merge_approval`.

- A value that the request states always applies. This includes a legacy
  `level`, and a filed plan still waits for a person.
- The task stores the result. A later mode change, a move to another crate, and
  a keyed retry change nothing.
- The risk policy is separate. Under `enforce`, a merge still waits for every
  person that the policy requires.
- When Conveyor cannot read the mode, it refuses the request and creates no
  task.
- A task that Conveyor takes in from a GitHub issue asks for both approvals in
  every mode.

### Choices that a task records

A plan or implementation session records a choice with its submission, in the
[`factory_decisions`](mcp.md#factory-decisions) field. The choice stays pending
through review. It takes effect when the task merges, and it lapses when the
task closes without a merge.

A mode can become narrower while a choice waits: a person sets one, removes one,
or moves the task to another crate. Conveyor then marks each waiting choice that
the new mode of its task does not permit. The task cannot merge until a person
adopts or dismisses each marked choice. A later wider mode does not remove the
mark. A mode change and a crate move wait while a merge with waiting choices
runs.

### Routes

| Route | Request and response |
| --- | --- |
| `GET /v1/workspaces/{workspace_id}/decision-mode` | The mode of the workspace |
| `GET /v1/crates/{id}/decision-mode` | The mode of the crate |
| `GET /v1/tasks/{id}/decision-mode` | The mode of the task |
| `PUT` on each of the same paths | `mode`, and no other field. A `mode` of `null` removes the choice of a crate or a task. A workspace always needs a mode |

Each route answers `{mode, effective_mode, source}`. `mode` is the level's own
choice or `null`. `source` is `task`, `crate`, `workspace`, or `default`. The
workspace and crate routes add `task_defaults`, which holds the `plan_state` and
`merge_approval` that a new task there takes. A
read needs `view_workspace`. A change needs `confirm_documents`, and a crate's
change also needs `create_tasks`. Only a dashboard session or a personal access
token can make one. A Companion token, an OAuth token, and a request that names
a work order or a session are refused, and no MCP tool reads or sets a mode.
Each real change stores one `decision_mode.changed` event with the level, the
old value, the new value, and the person.

## Ordering, blocking, and eligibility

Three independent levers, none of which is priority:

`depends_on` names open tasks that must merge first. A task is blocked while any dependency is not `merged`. A
dependency that closes without merging is flagged unsatisfiable, a dead end
an operator resolves by unlinking it (with a reason) or closing the
dependent. Time spent blocked does not burn the work order's queue clock.

An operator can add the same ordering constraint after both tasks exist with
`POST /v1/tasks/{id}/dependencies`, `conveyor task link`, or the MCP
`add_task_dependency` tool. The operation requires the dependency task ID, an
audit reason, and a caller-stable request ID. Both tasks must be open in the
same workspace; self-links and cycles are rejected. A retry with the same
request is idempotent, and an already-present dependency returns success
without another audit event. A late dependency pauses queued implementation
orders in place and affects future claims, but never interrupts claimed work.

A task carries no hold or other reservation (DEC-125(3)): dependencies and
assignment are the only narrowing of who may claim its work. Intake refuses a
new `hold: true` with `task_hold_retired`, and `PUT /v1/tasks/{id}/hold`
answers 410. Hold values and `task.hold.*` events recorded before the
retirement stay readable as history and affect nothing. A request-changes
bounce re-queues the implementation order like any other: the agent session
that implemented it claims the successor order, or any eligible member's
session can claim it.

An assignee narrows claim eligibility to one member or one Companion
connection. Unassigned tasks are first-come.

- A member assignee must be a workspace member whose role can claim work.
  Only that member can claim the task's orders.
- A connection assignee must be an active connection of the workspace that
  holds `claim_work`. The connection can claim the task's orders at the
  stages in its `allowed_stages`. No member can claim those orders, the
  connection's owner included. At any other stage, any eligible member can
  claim the order as on an unassigned task.
- `PUT /v1/tasks/{id}/assignee` takes `assignee_user_id` or
  `assignee_companion_id`. Both set answers 400, and both empty clears.
  `GET /v1/workspaces/{id}/companions/assignable` lists the `id` and `name`
  of each connection that can be assigned. Both need `set_assignee`.
- The `assignee` filter of the task lists takes a user ID, a connection ID,
  or `unassigned`.

Revoking a connection, or an update that removes its `claim_work`, clears
every assignment to that connection in the same transaction. Each task it
clears records a `task.assignee.cleared` event that names the connection and
the operator. No manual clear is necessary.
Assignment never affects queue order. Otherwise, queued work is served
oldest-first, with review seats taking precedence.

The dashboard's **Start over** action is available on non-terminal tasks to
members with `operate_gates`. Its dialog requires a reason (up to 200
characters), accepts an optional note for the next session (up to 2000), and
previews work-order cancellation and the known pull request to close. Starting
over decides no document proposal: a pending version stays pending and stays
decidable by an operator with `confirm_documents`. A retry reuses the request ID and input so it returns the same successor. The
new task starts on a new branch with the same body and pins, carries the
operator's reason and note, and links back to the retired task; both have a
`restarted` marker. The successor has no plan version. Its plan state is no
plan required when the retired task's was, and planning needed otherwise; a
plan the retired task had approved comes along as reference context only,
never as an approval. The retired task links forward and shows the recorded PR
close outcome. Forge closure can retry or fail without undoing the restart.

## Triage

Every task passes first through triage, an in-process stage with a small
tool budget and read-only access to the corpus. It classifies the task (bug,
feature, chore), routes it `proceed` or `parked`, and writes an advisory
brief: open questions, affected areas, risks. It may suggest requirement and
design attachments, but only as proposals an operator confirms or dismisses;
triage never attaches context itself, and it never picks the next stage. The
task's [plan state](#plan-state) decides that when triage proceeds
(`req-task-plan-state` AC-1.1). A task at no plan required or planning
completed goes to implementation. A task at planning needed gets a plan work
order. A task at plan awaiting approval waits at the plan approval gate. If
triage exhausts its budget, the task proceeds
with a neutral verdict rather than parking, so a flaky model cannot wedge
intake.

## Work orders

A work order is what an agent actually claims: one stage of one task, with
explicit state (`queued`, `claimed`, `submitted`, `completed`, `cancelled`,
`stale`, `timed_out`) and three independent clocks:

- The **queue clock**: an unclaimed order goes stale after
  `work_order_queue_timeout` (default 24h) and needs an explicit redispatch.
- The **execution clock**: a fixed deadline starting at the first successful
  claim, from the stage's configured timeout. Nothing extends it.
- The **lease**: a claim holds a renewable lease (default 5 minutes, up to an
  hour). Renewal keeps the claim alive but never moves the execution
  deadline, so a wedged agent cannot hold a task forever.

Spec, implement, and verify stages get one order per dispatch. Review gets one order
per review seat in the frozen policy, so a two-seat policy means two independent
reviews per round.

Nothing is pushed to agents, and Conveyor launches none (DEC-97). You start
an agent session in your own harness, such as Claude Code, Codex, Cursor, or
OpenCode, with the Conveyor MCP connection and skills installed, and ask it to
work a task. Following the `conveyor-work` skill, the session claims the
task's current order over MCP, resolves the task worktree with
`conveyor checkout`, does the stage's work, and submits. After an
implementation submission it starts an isolated verifier or reviewer agent for
each verification or review order, awaits the verdict, claims any
changes-requested successor, and offers each human gate to you in the
conversation. You choose the harness and model when you start the session;
Conveyor stores no execution setup (DEC-104). To keep several tasks moving, ask
a session to coordinate them with the `conveyor-coordinate` skill.

## What a work order carries

`get_work_order` returns the assembled context for the stage, built in
layers:

- The stage's role prompt from the pack, plus any operator direction
  supplied at recovery.
- Served requirements: the REQ and AC statements of every confirmed
  requirement attached to the task, with the citation contract that tells
  implementation to name the served statements in the pull request
  description and to keep IDs out of code comments, and tells review to
  classify its citations.
- The governance lists: every governing System Design by ID, title, and
  version (pinned versions where an attachment holds one and, for a review or
  verify order, the versions pinned at its claim), attached documents first,
  and every confirmed decision by ID with a one-line
  summary. Bodies stay on the server; sessions read them through
  `search_documents` and `get_document` (see
  [Work order delivery](mcp.md#work-order-delivery)).
- The approved execution plan, whose `## Done criteria` become the
  implementation checklist and the review coverage contract.
- The triage brief, bounce history, and prior feedback.
- Bounded lineage context: neighboring nodes in the knowledge graph, each
  item tagged with the edge path and event that justified serving it, and
  artifact references readable through the scoped `read_artifact` tool.
- For review orders: the diff, the PR description, and task-owned
  verification evidence.

Two properties are worth knowing. For review orders, requirements and
governance are snapshotted at claim time and the verdict is validated against
exactly that snapshot, so authority cannot shift mid-review. And every layer
of lineage-derived content is labeled untrusted data with an explicit
instruction not to follow commands found inside it.

Repositories can ship advisory hints in `.conveyor/hints.yaml` (verification
commands, area ownership). Hints are always labeled advisory and never
override frozen workspace or plan authority.

## The execution loop

The full agent-facing discipline is the
[work playbook](playbooks/conveyor-work.md); this is the shape of it.

An implement agent claims the order with a fresh session, reads the context,
and resolves its dedicated worktree:

```sh
conveyor checkout <task-id>
```

That yields a sibling worktree on the assigned branch (default under
`~/.conveyor/worktrees`), created and reused with hard safety checks and
never by rewriting history. Every edit, test, commit, and push happens there;
the primary checkout is never touched. Spec-stage orders are the exception:
they run read-only and never check out.

If the task's plan state is planning needed, the plan stage comes first: the
agent submits a Markdown plan with required headings (What changes, Approach,
Files touched, Ordering, Risks, Done criteria). What changes is the first
section. It tells the person who approves the plan what will be different when
the task is done, and what stays the same. The same headings apply to a plan
filed with a new task, a plan attached to a task, and a plan file that
`conveyor plan check` reads. A plan approved before What changes was required
has no such section. It stays approved and readable, and the Inbox shows it
as before. A new version of that plan must open with What changes. No
submission approves a plan. The task moves
to plan awaiting approval, and a person approves the plan or redirects it at
the plan approval gate. When the workspace's `issue_publication.enabled`
setting is on, approval also publishes a GitHub issue carrying the approved
plan.

A task implements confirmed documents and proposes none of its own. Requirement
and design proposals a task authored before that rule wait for an operator on
the dashboard's pending proposals page, and the working session offers them to
you in the conversation. Review waits until those proposals are confirmed or
dismissed; a reviewer whose claim a proposal blocks is refused and claims
again later. A credential without confirmation capability sees who can act.

Implementation works the plan, validates through the repository's Make
targets, walks the done criteria and acceptance criteria, commits, pushes the
exact assigned branch, and calls `submit_for_review`. Conveyor then opens or
reuses the pull request (as the executing user's GitHub identity) and
dispatches the review round. Agents never open PRs themselves. A successful
submit ends the implementation claim, and the session continues the delivery
loop in the `conveyor-work` playbook.

When the task's frozen `verify_stage` policy is on, a verify order sits
between submission and review. A verifier claims it in a fresh session,
prepares a verification context bound to the exact submitted head, runs the
repository's selected [verification kits](playbooks/conveyor-kit.md) and any
ordinary checks, and submits typed evidence that is sealed for review. The
live verify claim is the server authority to start runs. No operator grant or
grant wait exists. An exercise that declares an external target or credential
takes it from the verifier host's local `kit_permissions`. A subject whose
local binding is missing starts no attempt and leads to an operator
checkpoint. Review is not dispatched until a
completed verify order exists for the submitted head. A passing kit is
evidence only, never approval. With the policy off, submission goes straight
to review. The [verification playbook](playbooks/conveyor-kit-verify.md) has
the full protocol.

Each review seat claims with a session and client token that must be
independent of the implementer and of every other seat; self-review is
refused at claim. A verdict is not a vibe: it must carry a reason code, a
summary, requirement citations classified against the pinned snapshot, done
criteria coverage quoting the plan's criteria verbatim, and a governance
assessment naming which designs and decisions were applicable, cited,
unknown, or superseded. Malformed assessments are rejected and the order
stays claimed for correction.

An approved round moves the task to the merge gate (or straight to merge if
the gate is off). At the gate, the operator's merge is a single act: Conveyor
checks the pull request's readiness and merges it, whether the act comes
from the dashboard inbox or `conveyor task merge`. `changes_requested` bounces: the feedback is recorded, and
a new implementation order is created in a fresh session with that feedback
delivered as context. The bounced order is never revived. Bounces are counted
since the last human intervention, and hitting `max_bounces` (default 10)
parks the task at a human gate rather than failing it.

Merged and closed are terminal. After either, `conveyor done <task-id>`
removes the local worktree, keeping the branch.

## Checkpoints, plan revision, recovery

An operator can start an open task over with `POST /v1/tasks/{id}/restart`,
providing `request_id`, a required `reason` of at most 200 characters, and an
optional `note` of at most 2000 characters. The request cancels the task and its
non-terminal work orders and creates one linked successor carrying its
body, repository, base branch, open dependencies, attached context, frozen
policy, and previous approved plan as reference context. The successor has
no plan version and starts at no plan required when the retired task did,
otherwise at planning needed. The successor starts
at triage on a new assigned branch and receives the reason and note as operator
direction on its first work order. The API requires `operate_gates`. Pending
document proposals stay pending for an operator with `confirm_documents` to
decide. An identical request ID replays the original result; terminal tasks otherwise require
`POST /v1/tasks`. This API never resets or changes the retired branch or
worktree and does not close its pull request.

Two escape hatches let an agent stop without failing:

An **operator checkpoint** is for authority conflicts: the work would require
changing a confirmed document, or an approved criterion explicitly requires an
operator decision. The agent authors no document version. It releases the order
with a structured decision request that describes the conflict and citations of
the confirmed clauses in conflict. The release is a successful handoff, and the
enriched citations show the operator exactly which document versions are
involved and whether a revision is already pending. Once a confirmed revision
answers every citation, the factory resumes the order.

A **plan revision request** is for repository reality: the approved plan
cannot be executed as written while confirmed documents stand. The agent releases with a rationale and the
task waits at an operator gate for a revised plan.

Around those, the lifecycle is built to survive failure. Attempts that die
leave their work: a successor adopting a dirty predecessor worktree commits
it as a `wip(<attempt-id>)` checkpoint and pushes before continuing, so no
work is silently lost, and checkpoint commits are marked as preservation,
never as validation evidence. Failed attempts retry on a bounded schedule,
with connectivity failures backed off separately and identical consecutive
failures suppressed. Stale queued orders need an explicit redispatch;
interrupted review rounds can be recovered seat by seat, keeping completed
verdicts; merge conflicts get a dedicated fix dispatch with merge-not-rebase
instructions and a refresh review afterward.

## The knowledge graph

Every step above leaves edges. Lineage is projected from the append-only
event log, never asserted directly: the writer of each event, such as
`task.created`, `pull_request.opened`, or `review.completed`, projects that
event's edges in the same transaction. `conveyor lineage rebuild` replays the
log to regenerate every edge kind the projector owns. Rebuild keeps rows it
cannot regenerate and reports them as `preserved_unregenerable`, and it leaves
rows of other kinds, such as retained historical feature assignments, in
place.

The node types span the factory: planning sessions and bundles, requirements
and their versions, System Designs and their versions, reference documents
and their versions, decisions, repository paths, blueprints and their plan
versions, tasks, work orders, pull requests, commit ranges, evidence, and
verdicts. The edges say what happened:

```
requirement           --serves-->           task, blueprint
requirement_version   --serves-->           task
requirement           --versions-->         requirement_version
system_design         --versions-->         system_design_version
reference_document    --versions-->         reference_document_version
requirement_version / system_design_version / reference_document_version / decision
                      --supersedes-->       its predecessor
requirement_version   --derived_from-->     reference_document_version
system_design_version --governs-->          task, repository_path
system_design_version / decision --proposed_by--> task, planning_session
planning_session      --produced_requirement / produced_design / produced_bundle / produced_blueprint--> what it produced
planning_bundle       --proposes-->         requirement_version, system_design_version, decision
planning_bundle       --creates-->          task
blueprint             --plans-->            task
blueprint             --versions-->         blueprint_version
blueprint_version     --materializes-->     task
task                  --depends_on-->       task
task                  --succeeded_by-->     task
task                  --dispatches-->       work_order
work_order / task / planning_session --consulted--> system_design_version
task                  --merge_judged-->     system_design_version
planning_session      --consulted-->        reference_document_version
work_order            --produced_verdict--> verdict  <--supports-- evidence
verdict / requirement_version / system_design_version --cites--> decision
verdict               --flags_superseded--> decision
task                  --submitted_as-->     pull_request
task                  --submitted_range / merged_range--> commit_range
```

A requirement attachment records the confirmed version current when it is
attached, so `requirement_version --serves--> task` names the version a
delivery served. Attachments recorded before that field existed carry only
`requirement --serves--> task`. `blueprint --plans--> task` joins a task's
plan side (its planning session and plan versions) to its delivery side (its
work orders, pull requests, and ranges). `task --succeeded_by--> task` links a
task that was started over to its replacement. A verdict cites the confirmed
decisions its governance assessment names and flags the superseded ones it
found, and a confirmed requirement or System Design version cites the
decisions its content names, so a decision reaches the documents and reviewed
deliveries that rely on it (DEC-90).

So a merged change answers, from the graph alone: which requirement versions
it served (for attachments that recorded one), which designs governed it and
whether it consulted them, which planning session produced it, and who
reviewed it and what evidence supported the verdict. The same graph feeds
forward: it is the
source of the bounded lineage context served into future work orders, so
related work arrives already knowing its neighbors.

Traversal is always budgeted (depth, nodes, links, and per-node fan-out) and
reports what it left out, axis by axis, because an unbounded graph walk is how
context windows and API latencies die. A popular node, such as a requirement
that serves many tasks, contributes at most its fan-out, so a task's own work
orders, verdicts, pull requests, and ranges arrive ahead of the siblings
reached through it. Each store reads only the links of the nodes the walk
reaches and returns at most a fixed number per node, so a walk's cost does
not grow with unrelated parts of the workspace. A review or verify order
shows each served requirement at the version its claim pinned.

The dashboard's Knowledge explorer does not walk the graph. It opens from a
task, a requirement, a System Design document, or a decision. When it opens, it
makes one related read with a limit of 50 records for each relation. It groups
the records by how they relate to the displayed record. Each list shows its
first six rows and a control for the other returned rows. A list that holds
only part of its total says so. A task's work orders open from one line, oldest
first. On a requirement or System Design document, the task list offers the
impact read, which runs only when a person asks for it.

Operators query the graph through three read-only surfaces, all bounded:

- `conveyor lineage show <type> <id>` (`GET /v1/lineage/{type}/{id}`, MCP
  `get_lineage`) walks from one node. `--direction out|in|both`, `--kind`, and
  `--node-type` narrow the walk; a link they refuse still counts against its
  node's fan-out, so a filter never widens store reads. Each node carries its
  depth, its `edge_path`, and its status: task or work-order state, version
  status (`current`, `superseded`, `proposed`, `dismissed`), or verdict outcome,
  round, and seat. This answers "what delivered this requirement, who reviewed
  it, against which design version?"
- `conveyor lineage impact <requirement|system_design> <id>`
  (`GET /v1/lineage/{type}/{id}/impact`) lists every task each version served
  or governed, with task state, version status, and merged commit ranges.
  `--outdated` keeps merged tasks built on a superseded version. This answers
  "if I change this document, which merged work was built on the old
  version?" A task whose attachment recorded no version is listed as
  `unrecorded` and never counted as outdated. The read covers at most 1000
  version-to-task links and pages them.

A client that shows one record with its relationships reads
`GET /v1/lineage/{type}/{id}/related`. The root is a `task`, `requirement`,
`system_design`, or `decision`. `limit` caps the items of each group. It is 1
to 50, and the default is 10. Another root type or limit answers 400, and a
missing record answers 404.

The response holds `root`, `limit`, and `groups`. Each group holds its
`relation`, a `total`, `total_capped`, and its newest `items`. A relation with
no record has no group. The relations come in this order:

| Root | Relations |
| --- | --- |
| `task` | `depends_on`, `needed_by`, `succeeded_by`, `succeeds`, `requirements`, `designs`, `pull_requests`, `merged_ranges`, `plan`, `work_orders`, `evidence`, `origins`, `indirect_decisions`, `sibling_tasks` |
| `requirement` | `tasks`, `blueprints`, `decisions`, `sources`, `origins` |
| `system_design` | `tasks`, `decisions`, `paths`, `origins` |
| `decision` | `superseded_by`, `supersedes`, `documents`, `verdicts`, `origins` |

```json
{"root":{"type":"requirement","id":"R","label":"Search","status":{"current_version":3,"archived":false}},"limit":10,"groups":[{"relation":"tasks","total":1,"total_capped":false,"items":[{"node":{"type":"task","id":"T","label":"Add search","status":{"state":"merged"}},"linked_at":"2026-12-01T10:00:00Z","version":2}]}]}
```

- **Counts.** `total` counts records, not links, over the newest 1000 links of
  the relation. `total_capped` is true when older links exist, and `total` is
  then a lower bound. A `limit` below `total` does not set it.
- **Versions.** A document with many versions is one item. `version` is the
  highest linked version, and an item with no recorded version has none.
- **Current and historical links.** On a requirement or System Design,
  `decisions`, `paths`, and `sources` come from the current confirmed version
  only. `tasks` on a System Design comes from its newest 1024 confirmed
  versions, and older versions also set `total_capped`.
- **Indirect records.** `indirect_decisions` names the documents that cite each
  decision in `through`. Each `sibling_tasks` group names its requirement in
  `through`. A record that a direct group counts is not listed or counted
  again there.
- **Owners.** `owner` is the task of a work order or verdict, the session of a
  planning bundle, or the System Design of a path.
- **Omissions.** A `version`, `through` entry, or `owner` beyond the newest
  1000 links of its own lookup is left out. A record whose row is missing keeps
  its place, shows its ID as its label, and has no `status`. Links for a
  consulted document, a merge judgment, a submitted range, or a document's own
  versions form no group.

Use the related read for lists and counts about one record. Use the walk for
paths through the graph and for the links that form no group. Use the impact
read to find the work that each version of a document delivered.

Walk defaults are the agent context budget. The operator read budget
(`execution_settings.control_plane.planning.context.operator_read_depth` and
`operator_read_nodes`, at most 16 and 1024) raises only the caps an operator
read may ask for; agent context assembly keeps its own budget.

## Observability

Every claim mints an attempt ID, and the order tracks the current and last
attempt, outcome, failure category and bounded detail, retry counts, and
pacing. Live activity from a running attempt is surfaced on the task
timeline.

Transcripts arrive on two channels: agents may self-report one through
`upload_transcript` (redacted, size-capped, stored as an audit artifact), and
in-process stages persist their full model transcript content-addressed. The
control plane captures no harness output of its own (DEC-98).
Redaction counts are recorded alongside.

Agents self-report cumulative token usage through `report_usage`,
`POST /v1/work-orders/{id}/usage`, or `conveyor order report-usage`. A report
can also carry prompt-cache counts, a cost, and the model the harness
resolved. A report through `report_usage` or `POST /v1/work-orders/{id}/usage` can
also name the harness that the session runs in; `conveyor order report-usage`
has no flag for it. Conveyor removes secrets from the name, keeps it only in that
report's event, and compares it with nothing. The harness that the claim named
stays on the order. Usage is observational telemetry only: it never gates claims,
progress, or submissions, and a reported zero is distinguishable from a
session that never reported. Conveyor stores a cost only when a report carries one, and
shows an unknown cost as absent. In-process stages record exact token counts.
The task timeline rolls all of it up per attempt and per task.

The substrate under all of this is the append-only event ledger, on the
order of 130 event kinds, streamable per task over SSE. The task activity
endpoint returns the whole picture in one read: jobs, events, work orders
with checkpoints and transcripts, interventions, review diagnostics, merge
readiness, and attention state.

`GET /v1/tasks/{id}/next-action` returns the full next action, including `label`.
`GET /v1/board` returns one line per open task, blueprint anchors left out,
newest first: `id`, `title` (cut to 80 characters), `state`, `stage`,
`current_order`, `pull_request`, the task's `crate` when it has one, and the
compact `next_action`. A line omits an empty field. It takes the shared
`limit` and `offset` page parameters, with a default and a maximum of 100
lines. The page also ends before the line that would make its JSON body
32,768 bytes or more, so continue at `offset` plus the lines served while that
sum is less than `total`. Each 200 response sends an `ETag`, the hash of the
body, and a matching `If-None-Match` answers `304` with no body. The MCP
`get_board` tool and `conveyor board --json` serve the same page.
`GET /v1/next-actions` returns the inbox: `decisions`, `feedback`, `blocked`, and
`automatic` bands in that order, paging headers, `document_proposal` items in
the `decisions` band, `feedback_report` items in the `feedback` band, and an
`acts` log. A read with `band=decisions` returns no feedback reports. Each
`document_proposal` item carries `proposal.age_seconds`, the whole seconds since
`proposed_at` at read time (zero for a future time, omitted without one), and
the server's `label`, `question`, and `if_ignored` text. `if_ignored` reads
"The proposal stays pending.", because a pending proposal holds no task's work.
Each task item's `pull_request` is the task's recorded pull request (`url`,
`number`, `repository` from its latest `pull_request.opened`), omitted when
none is recorded; the task's GitHub issue stays on `task.github`. The bounded
task detail's `summaries.park_reason` states what triage recorded when it
parked the task, and `summaries.dispatch_failure` the latest dispatch failure.
Pending proposals expose `attention.task_count` and
`attention.operator_decisions` from that same projection.
`task_count` counts the tasks in the `decisions` band, and `operator_decisions`
adds the pending document proposals and the feedback reports in the Inbox, so it
equals the `decisions` and `feedback` totals together. A task
with `actor=operator` and `judgment=false`, such as a stalled one, is listed
under `automatic` and left out of both. It still has `needs_attention` and
appears in `GET /v1/attention/tasks` for its assignee.

## Repository documentation closure

A repository may declare `.conveyor/docs.yaml` with `schema_version: 1`,
`docs` entries containing `path`, a required nonempty `governs` list of
repository-relative source globs, and `description`, plus a `rule` containing
`none_statement` (default `docs: none`), `reason_required`, and `text`.
`conveyor docs validate [repository]` validates the closed YAML schema and
reports each entry whose document or governing source glob matches no tracked
file. It exits nonzero on malformed declarations or unmatched entries.
An absent declaration exits zero and reports that the gate is off.

At submission the declaration is read at the PR base SHA, not pinned at claim.
For each document governing a changed source path, the PR must update that
document or include a qualifying docs-none line in the agent-authored PR body.
The server refuses before submission side effects if any affected document
remains untouched without that line, or declaration discovery is unavailable or
malformed. Refusal writes no evidence or events. No declaration (or no GitHub
slug) preserves existing submission behavior and records nothing.

Exact-task/head admission evidence requires a reviewer
`documentation_assessment`; without evidence the field must be omitted.

## Repository risk declaration

A repository may declare sensitive paths in `.conveyor/risk.yaml`
(`req-risk-based-review` REQ-3). The file has `schema_version: 1` and a `rules`
list. Each rule has a nonempty `paths` list in the System Design governed-path
glob dialect, a `min_tier` of `low`, `medium`, or `high`, a nonblank
`description`, and an optional `min_human_approvals` of zero or more. The
schema is closed, the file holds exactly one YAML document, and its limit is
1 MiB. `schema_version` and `min_human_approvals` must be plain decimal
integers: a value such as `1.5`, `1e0`, `"1"`, or `0x1` makes the file
malformed. Adding, changing, renaming, or removing `.github/workflows/**`,
`.conveyor/risk.yaml`, or `.conveyor/verification.yaml` always needs at least
`medium` and one human approval, and no rule or generated-path pattern lowers
that.

Three optional keys tune how Conveyor reads a change. Conveyor reads them at
the task's base commit, never at the submitted head:

- `generated_paths` lists globs of files that tools write. Their lines do not
  count toward a line threshold or the minor-fix line limit. Path rules still
  match them.
- `line_thresholds` lists `above_lines` and `min_tier` pairs. A change with more
  non-generated changed lines than `above_lines` needs at least `min_tier`.
  Equal does not exceed. With no thresholds, the size of a change never raises
  its tier. When Conveyor cannot read the line counts of a change, a declared
  threshold makes that change `high`.
- `guidance` is plain-English advice for the agent that rates risk. Risk orders
  deliver it labeled as operator policy, as data and never as an instruction.

```yaml
schema_version: 1
rules:
  - paths: ["internal/billing/**"]
    min_tier: high
    description: Billing code
generated_paths: ["web/dist/**", "**/*.pb.go"]
line_thresholds:
  - above_lines: 400
    min_tier: medium
  - above_lines: 1500
    min_tier: high
guidance: |
  Treat changes to invoice totals as high risk.
```

This repository declares none of these keys.

`conveyor risk validate [repository]` checks the worktree declaration against
tracked files and reports each glob that matches no tracked file. It exits
nonzero for a malformed declaration or an unmatched glob. With no declaration
it exits zero and reports that only the built-in minimums apply.

The workspace `risk_policy` setting holds a `mode` (`off`, `record`, or
`enforce`) and a `tiers` table of `agent_reviews` and `human_approvals` for
`low`, `medium`, and `high`, each a plain decimal integer. Each row can also
name a `verification_scope` of `narrow`, `standard`, or `full`. A higher tier
cannot name a narrower scope than a lower tier, and a tier without a scope uses
the widest scope of the tiers below it. Only `enforce` puts the scope in effect.
When a target-branch verification rule also names a scope, the wider one wins.
If you set a risk
policy without a mode, Conveyor records risk but keeps your review and
approval rules. If you set no risk policy, Conveyor rates no task. A policy saved
with no table takes 1 and 0, 1 and 1, and 2 and 2. Each new task freezes the
policy at intake, and a later edit changes no filed task. A table that needs more human approvals than the
workspace has people who hold `operate_gates` saves with a warning.

Under `enforce`, a task lands only after enough distinct people approve its
reviewed head (`req-risk-based-review` REQ-8, REQ-9). Each person who holds
`operate_gates` counts once, and agent verdicts never count. Record an approval
with `POST /v1/tasks/{id}/approvals` and the body `{"head_sha": "<head>"}`, or
with the merge gate's Approve or Merge act. A merge short of the count records
your approval, merges nothing, and answers 202 with what is still needed. The
approval that completes the count merges the head in the same act. Approvals
bind to the reviewed head and its review round, so a new head starts with none.
A repository entry may list `trusted_authors`, the user IDs trusted to author a
change there; an empty list trusts every person who holds `operate_gates`. The
list is read live, never frozen. The task's authors are the people whose
sessions claimed its implementation orders. When an author is trusted, a
trusted author's approval is required; a person who is not an author can waive
it with `POST /v1/tasks/{id}/approvals/waive-author` and the body
`{"head_sha": "<head>", "reason": "<one line>"}`, which changes no count. When
any author is not trusted, the task never merges automatically, an approval
from a person who is not an author is required, and no author's own approval
counts, a trusted coauthor's included; a trusted author's required approval is
then met only by a non-author's waiver. The approval that completes the count
is recorded with the confirmed merge, and a merge GitHub refuses or does not
confirm records none.

Under `enforce`, Conveyor publishes the commit status `conveyor/review-policy`
on each rated head of the task's pull request (`req-risk-based-review` REQ-10).
The status is `pending` while the head lacks an agent review or a human approval
that the task's risk policy requires. It is `success` when the head has all of
them. Before Conveyor asks GitHub to merge an enforcing task, it publishes
`success` on that head. If GitHub does not accept the status, Conveyor sends no
merge request, records `merge.failed` with reason `policy_status_unpublished`,
and records no new approval; the merge gate stays pending, or an approved task
waits for the next readiness read. A failed status write retries on its own.
The check-status read ignores `conveyor/review-policy`, so the status never
holds an automatic merge.

To block a merge on GitHub before the requirements are met, the repository
owner must add branch protection on the base branch that requires the
`conveyor/review-policy` status check. Conveyor does not change branch
protection. Without that protection, Conveyor can only record the bypass. When
GitHub reports a merge of an enforcing task whose head did not meet its
requirements, Conveyor completes the task as merged and credits no approval. In
the same write it records `merge.bypass_recorded`, which names the GitHub
account that merged, the head, and the human approvals and agent reviews that
were missing. The inbox acts log lists each bypass; it asks for no decision.
Tasks with mode `off` or `record` publish no policy status and record no bypass.
`updated_paths` must equal the evidence, and approvals require empty
`unresolved` and `conflicts` lists. Review completion activity includes the
assessment only when supplied (REQ-9/AC-9.1–9.6; DEC-71).
