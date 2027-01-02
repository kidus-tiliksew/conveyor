# Filing Conveyor tasks

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

Tasks are the factory's only transition object. Write each task description
for people, not for agents. It states what changes, why it matters, and what
stays the same (`req-short-documents` REQ-6; DEC-292). The execution plan holds
the technical contract for the agents that implement and review.

A reader must be able to judge each result in the description alone. Put stable
IDs on the `Links:` line and `file:line` evidence in the plan. Cite the reason
instead of repeating it.
Apply the sentence rules in ref-260823-f4729f v2 (informative): name the actor,
mechanism, source, field, or measurement, and keep one term per concept and one
idea per sentence. Cut generic praise, filler, hedging, ornamental adverbs,
restating labels, forced groups of three, and conversational framing; prefer
plain words and active voice.

## Investigate before filing

Use the server-specific native MCP connection already configured for the
intended factory. Supply its workspace explicitly on every investigation
call. Use `list_workspaces` from a known workspace scope and
`list_repositories` to verify the destination. These reads require
`view_workspace`; they do not require a claim.

Use `get_task` for a known ID or `list_tasks` with `state: terminal` / `all`
and repository or text filters. An empty `list_work_orders` response says
nothing about task existence. Read `get_task_context` and `list_task_events`
to distinguish a suggestion, its confirmation, and the resulting attachment.
Put the recorded actor/source, event ID, and timestamp in the plan. State
unknown attribution as unknown. Do not infer who attached a document from a
task description.

Discover current authority with `list_documents` and `list_decisions`. Read
an attached design with its explicit `pinned_version` through `get_document`;
compare that with `current_version`. Set `include_archived:true` only to
inspect historical evidence. Archived documents and proposed versions grant
no active authority; reference documents remain informative. Do not replace a
missing confirmed corpus with task prose.

Follow the returned snapshot and offset for repeatable bounded pages. Keep
all filters unchanged and restart after snapshot expiry or refusal. A snapshot
records an observation; refresh document state before citing current authority.
The full tool schemas, output budgets, and terminal-task/archived-design fixture
are documented in `docs/mcp.md` in the Conveyor repository.

Investigation uses reads only. Do not create a task, claim, renew, confirm,
attach, restore, or enqueue work to learn what exists. After the operator
requests filing, use the separate `create_task` mutation. Put the confirmed
authority IDs on the `Links:` line and the evidence in the plan. Preserve the
task's gate defaults and propose-confirm boundary; investigation never grants
permission to mutate.

### Search for an existing task first

Before drafting a body, search for a task that already covers the same scope.
This step is required for every task and for every task in a set:

1. Call `list_tasks` with the destination `repository` and `state: active`.
2. Call `list_tasks` with the same `repository` and `state: terminal`. Read
   the terminal tasks whose `created_at` falls in the recent window: the
   window the operator names, or the last 30 days when the operator names
   none.
3. Pass a `query` for each distinct term that names the scope. `query`
   matches task ID, title, source, or branch, never the body, so use the words
   a generated title for this work would carry.

When a returned task covers the same scope, do not file. Report each match to
the operator with its task ID and state. File only on the operator's
direction, and cite each related task ID on the new description's `Links:` line.

### Investigate the current base

Run `git fetch origin <base>` before reading repository code. Take every
`file:line` anchor and every claim about current behavior from
`origin/<base>`, for example through `git show origin/<base>:<path>` or
`git grep <pattern> origin/<base>`. Never take them from a local checkout,
which may lag the base. Put the anchors and the `origin/<base>` commit that you
read in the plan, not in the description.

### Recheck cited authority before `create_task`

Immediately before each `create_task` call, recheck the authority the body
cites:

1. Re-read every cited DEC-n with `get_decision` and every cited document
   version with `get_document`. Replace a superseded decision, an archived
   document, or a version older than `current_version` with the current
   confirmed version, or drop the citation.
2. Read the confirmed requirements of the touched scope and check the
   requested behavior against them. When a confirmed requirement forbids the
   behavior, do not file an implementation task. Tell the operator that a
   requirement revision comes first, and offer to draft it with the
   `conveyor-plan` skill.

## Mechanics

- File via MCP `create_task`: `body`, `repo`, `idempotency_key`
  (required — kebab slug + date, e.g. `phase8-3-plan-stage-20260807`),
  optional `title`, `base_branch`, `branch`, `consolidation` (requires
  `crate_id`), `depends_on: [task-ids]`, `plan_state`, `plan`,
  `plan_base_commit`, `plan_review_seats`, `merge_approval`, `crate_id`. An
  omitted `plan_state` or
  `merge_approval` takes the workspace default. A task carries no hold or
  other reservation (DEC-125); never send `hold`.
- Or file via CLI `conveyor task new`: `--repo`, `-m`/`--message`, optional
  `--title`, `--base` (defaults to the crate branch or repository base),
  `--crate`, `--branch`, `--consolidation` (requires `--crate`), `--depends-on`,
  `--plan-state`, `--plan-file`, `--plan-base`, `--approve-plan`, and
  `--merge-approval`. `conveyor task new` cannot attach `requirement_ids`; use
  MCP `create_task` or a planning bundle (`conveyor plan push`) when filing
  tasks that serve requirements.
- `crate_id` names an open crate of the workspace. The task joins that crate
  when it is created. Send it only when the operator names the crate; omit
  `crate_id` to file an independent (uncrated) task. A crate
  attaches no requirement, so name each requirement the task serves in
  `requirement_ids`. A closed or missing crate refuses the call, and no task
  is recorded. A crate may set an optional `branch`: when `crate_id` names a
  crate with a `branch` and `base_branch` is omitted, task intake defaults
  `base_branch` to the crate's `branch` (`req-crates` v6; `component-crates`
  v11). A crate with a branch holds tasks from one repository only. A task
  from another repository fails with `crate_repository_conflict`, and no task
  is recorded (`req-crates` AC-7.9). A crate is background for tracking and reporting. It is not
  authority, and it changes no gate, plan state, or claim order
  (`req-crates` AC-6.1; DEC-141).
- In a planning draft, a task item names its crate with `crate: <crate-id>`
  in its front matter. `conveyor plan push` sends it as `crate_id`. An item
  without `crate` sends no `crate_id`, files an independent (uncrated) task,
  and keeps its digest. `conveyor plan check` refuses an empty `crate`. Push
  reads each named crate before the first task of the layer posts. A missing
  or closed crate refuses the whole tasks layer, names the item, and posts no
  task (`req-crates` AC-6.4).
- A consolidation task merges a crate's branch into the repository's base
  branch. File one in a planning draft with `crate: <crate-id>` and
  `consolidation: true`, via `conveyor task new --crate <crate-id> --consolidation`,
  via MCP `create_task` with `crate_id` and `consolidation: true` (and optional
  `branch`), or through `POST /v1/tasks` with `crate_id` and
  `consolidation: true` (`req-crates` AC-7.8).
  - An omitted `branch` takes the crate's branch. A crate without a branch
    needs an explicit `branch`. An omitted `base_branch` takes the
    repository's configured base branch, not the crate's branch.
  - The task can take its own crate's branch only when no other crate, open or
    closed, has the same branch (`req-task-branch-assignment` AC-2.13).
  - Conveyor creates the task and sets the crate's `consolidation_task_id`
    together. A refused request records neither.
  - The crate must be open and must name no consolidation task. Intake never
    replaces one. To file another, first clear the link with
    `PATCH /v1/crates/{id}` and `"consolidation_task_id": null`.
  - When the consolidation task merges, the open crate reads `shipped` true,
    also when other member tasks are open. The crate stays open and takes new
    tasks until a person closes it (`req-crates` AC-5.2, AC-8.1).
- An explicit `branch` also works for a task that is not a consolidation
  task. It must be a legal git branch name. It must not be the task's
  `base_branch`, the repository's base branch, a `conveyor/task-` name, a
  crate's branch, or the branch of another open task of the repository
  (`req-task-branch-assignment` AC-2.13).
- No MCP tool creates or edits a crate, or adds a task to a crate or removes
  it. Read crates with `list_crates` and `get_crate`. To list only
  independent (uncrated) tasks, filter `list_tasks` with `no_crate=true`. A
  person adds an existing task to a crate with `conveyor crate add` or the
  dashboard.
- A plan filed through MCP `create_task` becomes plan version 1. The server
  decides if it waits at plan awaiting approval for a person's approval or
  starts ready (DEC-335(5)). Read the task's plan state after filing and
  report it. Do not promise either result. `create_task` never approves a
  plan, and any `plan_approved` argument is refused (`req-task-plan-state`
  AC-2.4; DEC-125(6)). Send no `plan_state` with a `plan`, and set
  `plan_base_commit` to the full commit ID the plan was read against.
- A filed `plan` states no risk tier, and intake applies no tier rule. When
  the workspace's risk mode is record or enforce, a plan that waits for a
  person's approval gets a risk order. A plan filed as approved gets none.
  The risk policy never changes a task's plan state: `plan_state` and the
  plan decide it, as below (`req-risk-based-review` REQ-4, AC-4.7).
- `title` is optional. Omit it, and Conveyor generates a title from the body.
  - Send a title when you file a batch or when the operator gives one. Conveyor
    then calls no model for that task, so the batch files faster.
  - Write one line of at most 200 bytes. Conveyor trims and redacts the title.
    It refuses an empty title, a title with a line break, and a longer title
    with `invalid_title`, and records nothing (`req-intake-and-triage` AC-1.3).
  - Send the same title on each retry with the same `idempotency_key`. Omit it
    on each retry when the first call omitted it. Conveyor refuses any other
    retry as different input.
  - In a planning draft, write `title: <title>` in the front matter of the task
    item. Conveyor never reads a heading in the body as a title (DEC-176).
- `plan_review_seats` states how many review seats the plan asks for. Its alias
  is `review_seats`.
  - Send it only with a `plan`. Send only one of the two names.
  - Conveyor refuses a count below the task's minimum with
    `review_seats_below_minimum`, and records nothing.
  - The count raises the number of review seats after a person approves the plan
    (`req-task-plan-state` AC-2.7; `req-review-gates-evidence` REQ-2).
  - In a planning draft, write `plan_review_seats: <count>` in the front matter
    of a task item that has a plan file.
- A person can approve every waiting plan of a crate in one act with
  `conveyor crate approve-plans <crate-id>`. The act needs `operate_gates`. No
  MCP tool does it (`req-task-plan-state` AC-3.6).
- When tasks are filed out of order, use the human-only MCP
  `add_task_dependency` tool with `task_id`, `depends_on_task_id`, optional
  `reason`, and a stable `request_id`. It applies the same open-task and
  same-workspace rules as intake, rejects cycles, and changes ordering only;
  it never changes branches or interrupts claimed work.
- **Phase-sized work is never one task.** File a dependency-ordered set —
  each task one coherent slice with its own observable result, `depends_on`
  expressing the real order. (Lesson: a phase filed as a single 11-item
  task → one 4-hour session, whole-phase review, migration collision.)
- Parallel tasks collide on the shared namespaces nobody owns. State it
  explicitly in each plan: which files each sibling owns ("Do NOT touch X
  — sibling task NNN owns it") and where migration numbering starts
  ("migrations start at NNN; the duplicate-version guard enforces this").
  In the description, say in plain words what the sibling task covers.

## Record the plan state and merge policy at intake

Before filing a task or a dependency-ordered queue, record the effective
`plan_state` and `merge_approval` values for every task. Display both values
and their consequences in the filing summary so the operator can correct the
choice before intake records it. Preserve explicit per-task choices;
workspace default changes apply only to later tasks and never change an
existing task's plan state or frozen merge policy.

- `plan_state: needed` opens a plan work order after triage, and the plan
  waits for a person's approval before implementation starts.
  `plan_state: not_required` sends the task to implementation without a
  plan.
- A task filed with a `plan` starts at plan awaiting approval and waits for
  a person's approval at the plan gate, unless the server starts a supplied
  plan ready (DEC-335(5)). Report the plan state that the server returns.
- `merge_approval: true` makes an approved review wait for an authenticated
  operator or user merge decision.
- `merge_approval: false` sends an approved review directly to the runtime
  auto-merge path. That path checks the approved head and forge mergeability,
  reads the approved head's check status, then merges through GitHub's REST API
  as the workspace GitHub App, using the App's cached installation token
  (DEC-59). A failed check holds the merge for an operator, and a pending check
  holds it for the factory. A head with no reported check merges. It lists no
  required checks and does not promise a later merge gate.

Settle these values before filing, not after. State a task's `plan_state` or
`merge_approval` only on the operator's direct instruction; otherwise omit it
so the workspace default applies. Before the first `create_task` of a task or
a set, read the defaults of the mode that the tasks will run in:

1. Read the effective decision mode with `conveyor workspace decision-mode
   <workspace>`, or with `conveyor crate decision-mode <crate>` for a task in
   a crate.
2. Read that mode's keys in the output of `conveyor config export`. Ask uses
   `execution.default_plan_state` and `execution.merge_approval`. Auto uses
   `execution.auto_plan_approval` and `execution.auto_merge_approval`.
   Product-only uses `execution.product_only_plan_approval` and
   `execution.product_only_merge_approval`.
3. Treat an absent Auto or Product-only key as off.

When the filer cannot read them, ask the operator for them. An omitted value takes the
workspace default, and a value you supply applies, `false` included
(DEC-116(5)). A null or non-boolean gate is refused with
`invalid_agent_gate_override`. When the operator wants a value other than the
default, ask the operator before filing and supply it; never file and then
refile a task to change a plan state or gate.

A queue that requires one decision per pull request must set
`merge_approval: true` at intake. A repository's validation documentation may
designate exact-head green CI as a gate's review evidence. A coordinator may
also require exact-head green CI before admitting work to independent review.
Neither is a new task gate, and neither changes the frozen merge policy or
branch protection. Never manually hold a gate-off queue while describing it as
waiting for a later merge decision.

## Choose a plan or a short description

The decision mode of the task tells you how much technical detail to fix at
filing (`req-local-planning` REQ-7; DEC-335).

1. Find the mode that applies. A task's own mode comes first, then its crate's
   mode, then the workspace mode. Run
   `conveyor task decision-mode <task-id>`,
   `conveyor crate decision-mode <crate-id>`, or
   `conveyor workspace decision-mode <workspace-id>`. Each command shows the
   mode in effect and its source. For a task that is not filed yet, use its
   crate's mode, or the workspace mode when it has no crate.
2. Apply the rule of that mode:

| Mode | What you file |
| --- | --- |
| `ask` | An execution plan that holds the implementation choices the person settled. |
| `auto` | A plan for settled architecture and other fixed limits. Leave routine details to the worker. |
| `product_only` | A short description of the outcome and the checks a person can observe. Ask no technical question. |

3. In every mode, keep a fixed technical detail in a plan, not in a long task
   description.
4. When the person settled no technical detail, attach no plan. Do not invent
   one.
5. The mode never overrides the person. Keep the person's explicit
   instructions, the safety stops, the approval defaults of each mode, and the
   risk policy.

A person who may decide gates can supply a plan outside a work order, for
example through `create_task` or `conveyor task new --plan-file`. The server
then decides if the plan waits for an approval or starts ready. Read the task's
plan state after filing and report it. Do not promise either result. A session
that holds a work order never attaches or approves a plan. A plan-stage order
submits its plan with `submit_plan`, and a person approves it at the plan gate.

Examples:

- Ask: the person chose a new table and its index. The plan names both.
  The description states the outcome.
- Auto: the person fixed one rule, that the queue stays on the event log. The
  plan states that limit. The worker chooses the file layout.
- Product-only: the person wants a shorter form on phones. The description
  states the result and how a person checks it. No plan is attached.

## Body house style

Write short task descriptions for people. Lead with what changes for people.
Apply the `conveyor-plain-english` profile as advice (DEC-291).

1. Open with the change in one or two plain sentences. Do not open with a `#` or
   `##` summary heading. The task view shows the title above the body (see
   Mechanics), so a summary heading at the start repeats the title.
2. Give the reason. Say why the change matters to people.
3. State any limits in plain words. Say what stays the same and what the task
   does not cover.
4. Put IDs on one optional `Links:` line at the end, each after its meaning. An
   example is `Links: short task descriptions (DEC-292)`. Leave the line out only
   when there is nothing to cite.

Use at most 200 words, and at most 25 words in a sentence. These limits are
ceilings, not targets. A word is a run without white space that contains a
letter. Every word counts, code blocks included. Exactly 200 or 25 passes.

An example of a complete description:

> Show why a task stopped so you know what to do next. Keep the same choices for
> how to continue.

The filing tools and the dashboard warn when a description passes a limit or
holds implementation detail. The checks look for file paths, file-and-line
anchors, route lists, schemas, code values, edit steps, and checklists. They
find common forms only. A `Links:` line is not implementation detail. A warning
refuses no task.

When a task needs no plan, describe the result that a person can observe and
what must stay the same. That is enough to judge when the task is done. Do not
add a checklist, and do not ask for a plan only to hold one.

For a GitHub issue, summarize the outcome and name the source. Do not copy the
issue text.

People who missed the filing session read task descriptions. Attribute
actions and observations to people by name, never by personal host aliases, SSH
config names, home-directory paths, or IP addresses.
Never point at a file that only one machine can read. Do not tell the
implementer to preserve or rely on state that exists only on the filer's machine.
For example, replace “verified on `<personal SSH alias>`” with “verified by
`<operator name>` on their development server”.

### Put technical work in the plan

The execution plan holds what an agent needs to do and check the work. When you
file a plan with the task, put this detail in it. When you file no plan, the
planner finds the detail in the checkout. Do not move it into the description.

- **Evidence.** Carry evidence inline in the plan, or cite an uploaded artifact
  or a PR/task/event reference. Name each source and the base commit.
- **Technical work.** Give the `file.go:line` anchors, the failure cases, and the
  fix **shape**. Constrain the approach only where it matters. Put schemas, route
  lists, constants, and edit steps here too.
- **Shared ownership.** Name the files each sibling task owns and where migration
  numbers start.
- **Standing boundaries.** State the ones that apply: both gates untouched, no
  priority/assignee/phase fields, events append-only, propose→confirm authority
  unchanged, drift is a signal never a gate, and conformance suites extend,
  never shrink. Add the standing boundaries that the target repository's own
  filing guidance names.
- **Done criteria.** Write observable, agent-satisfiable criteria ending with the
  gates the repository's validation documentation names for the touched scope.
  Where that documentation designates CI as a gate's evidence, the gate is
  exact-head green CI in the GitHub checks of the pull request. Reviewers read
  each job's conclusion there. Ask for no CI job table in the pull request
  body. Ask for the evidence map, local check results, and any failed
  attempts in the implementer's submission notes.
- **Verification notes.** Add them only where they apply.

## Authority boundary in acceptance criteria

Never write a criterion requiring an operator-only act (gate approval,
drift resolution, confirming decisions/designs/requirements,
cancellation). The implementing agent can neither perform nor verify those. If
the work genuinely needs one mid-flight, phrase it as an operator
checkpoint — "pause and report until the operator has done X; the pause
is the success condition" — or scope it out. (Lesson: task 260805-b8b13c
looped through three doomed recoveries on an AC only an operator could
satisfy.)

If implementation reveals that the approved execution plan conflicts with
repository reality, direct the implementer to call the operator-gated
`request_plan_revision` surface. Never turn the conflict into an acceptance-
criteria exception or authorize a prose-only departure from the approved plan.
If implementation would require changing a confirmed document, the implementer
stops at an authority-conflict checkpoint, cites the clauses in conflict, and
describes the conflict for the operator.

## Repository filing guidance

Follow the target repository's own filing and generated-artifact guidance,
such as its `AGENTS.md` or `CLAUDE.md`. When a change regenerates committed
build output, state in the plan that the regenerated output is expected. Never
impose a blanket boundary that excludes a directory the change must regenerate;
exclude unrelated source explicitly in the plan instead.

## Citations and context

- The confirmed factory document corpus is the authority for new work. Cite
  confirmed REQ-n/AC-n.m, DEC-n, and the governing System Design document name
  or ID on the `Links:` line. Name the System Design
  document governing the task's paths. A task implements these documents and
  never revises them, so a body never directs a task to propose or revise a
  document (DEC-102; `req-task-authority-boundary` AC-4.1). When the work needs a
  document change, draft it with the `conveyor-plan` skill and have the operator
  confirm it before filing the task that depends on it.
- When authorities disagree, cite requirements over decisions over System
  Design documents, per DEC-109(2), and never cite a pending document as authority.
- Attach the requirements a task serves directly at intake with
  `requirement_ids` (or a planning-bundle task's `context.requirement_ids`).

## After filing

Check that every planned task landed before you finish or delete a local list
(`req-local-planning` REQ-7). Keep the list until every check passes.

1. Read each task back, and match each field with your list. Read each field
   from the source in this table:

| What to match | Where to read it |
| --- | --- |
| ID, title, description, state, and plan state | `get_task`, or `GET /v1/tasks/{id}` |
| Requirement links | `get_task_context`, or `context.requirements` in `GET /v1/tasks/{id}` |
| Crate | `crate` in `GET /v1/tasks/{id}`, or `list_tasks` with `crate_id` |
| Dependencies | `dependencies` in `GET /v1/tasks/{id}`. The field is left out when the task has none. |
| Plan text | `content` in `GET /v1/tasks/{id}/spec`. The route answers 404 when the task has no plan. |

`get_task` does not return the plan text, the requirement links, the
dependencies, or the crate. Use the other reads in the table for them.

2. When a task is missing or differs, keep the list and report the gap to the
   person. Also keep it when a read fails or you cannot check a field. A retry
   with the same `idempotency_key` returns the task that already exists, so it
   never makes a second copy.
3. Record each settled choice that no task holds in a Conveyor document through
   the `conveyor-plan` skill. A choice in chat only is lost.

Tell the operator which gates will come to them and in what order. Don't
watch the queue unless asked — the factory notifies through its own
surfaces.
