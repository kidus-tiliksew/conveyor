# CLI reference

Two binaries: `conveyor` (the user CLI) and `conveyord` (the server daemon).
Both load a `.env` file from the working directory before anything else
(`CONVEYOR_ENV_FILE` selects a different file), and process environment values
always win over file values.

## Global flags and resolution

Every `conveyor` command accepts:

- `--server`: the Conveyor server URL
- `--workspace`: workspace id, required when the server has more than one
  workspace

Values resolve in a fixed order, and `conveyor config list` reports which
source won for each:

| Value | Order |
|---|---|
| server | explicit `--server`, then `CONVEYOR_ADDR`, then `http://localhost:8080` |
| token | `CONVEYOR_API_TOKEN` for the environment server (normalized `CONVEYOR_ADDR`, else `http://localhost:8080`); otherwise the stored credential for the resolved server |
| workspace | explicit `--workspace`, then `CONVEYOR_WORKSPACE`, then the stored file, then the singleton fallback |

An explicitly typed flag beats the environment; an untouched flag default does
not. A one-off `--server` flag saves no default server, and
`conveyor config set workspace` saves the workspace default for the selected
server only. Server URLs are normalized, so a `CONVEYOR_ADDR` that ends in
`/mcp` names the same server; credentials are stored per normalized URL, so
use one hostname for a server everywhere. An environment token is ignored
when `--server` names a different server, and the source that won is reported by `conveyor auth status` and in 401
errors, never the credential itself. Requests carry
`Authorization: Bearer <token>` and `X-Workspace-ID`.

The [workspace](#workspace) commands name their workspace as an argument.
These commands use no default workspace and ignore --workspace.

### Refusals

Some server refusals have a typed body. The body holds a stable code in
`error`, the `message`, the `unchanged` text, and a `next_step` with its
actor. For such a body, the command prints one line on standard error and
exits non-zero:

```text
error: <message> <unchanged> Next: <actor>: <step> (<command>)
```

- The actor is `You`, `Another agent`, `The operator`, or `Conveyor`.
- When the step has an earliest time, `Not before <time>.` follows the step.
- When the step names no command, the tool call is in the parentheses.
- When the step names neither, the line has no parentheses.
- When the refusal has no next step, the line has no `Next:` part. The
  `unchanged` text then names `conveyor task status <id>`.

Run the command in the parentheses with its IDs as printed. The error keeps
the code for a caller in the CLI. The server also sends the code in the
`X-Conveyor-Error-Code` header.

Every other refusal prints as before: `error: <status>: <body>`. A 401 still
names the credential source. A body that is not a complete typed refusal
prints as the server sent it.

`checkout`, `config`, and `kit verify` also resolve a local configuration
file, in this order: explicit `--config`, `CONVEYOR_CONFIG`, an existing
`./conveyor.yaml`, then the per-user default at
`<user-config-dir>/conveyor/conveyor.yaml`. It holds the worktree location and
local verification records, never a harness or model. See
[Configuration](configuration.md) for what goes in it.

Tasks run in agent sessions you start yourself. Open Claude Code, Codex,
Cursor, or OpenCode with the Conveyor MCP connection and skills installed, and
ask it to work a task; the `conveyor-work` skill claims the task's order over
MCP, works in the worktree `conveyor checkout` resolves, and submits with
`conveyor submit`. You choose the harness and model when you start the
session. The CLI launches no agent and keeps no execution settings.
`conveyor skills install` also installs the skills for Antigravity (`agy`).
`conveyor mcp install` registers each client for OAuth sign-in by default.
With `--auth pat`, it registers Antigravity as a local stdio server that runs
`conveyor mcp stdio`.

## auth

Manage local login credentials, stored per server in
`<user-config-dir>/conveyor/credentials.json` (plaintext by design, mode 0600,
same trust model as `gh` and kubeconfig).

| Command | What it does |
|---|---|
| `conveyor auth login [--token-file <absolute-path>]` | Verify a personal access token against `/v1/me` and store it. The token never appears in process arguments. Without the flag, the command prompts for the token with hidden input and refuses piped input. With `--token-file`, it reads the token from that file and never prompts. The server then comes from `--server` or `CONVEYOR_ADDR`, and the command refuses when neither is set. Before it opens the file, it refuses a relative path, the credentials file under any name, a symbolic link, anything but a regular file, a file that another user owns, and a file with any group or other permission. It checks the open file again before it reads, and refuses a file that changed. It refuses a file over 4096 bytes, trims surrounding whitespace, and refuses an empty token. A refusal sends no request. A failed check or save stores nothing and leaves the file. After the token is stored, the command removes the file if the path still names the same file. Otherwise, or when removal fails, sign-in still succeeds and a warning names the file. |
| `conveyor auth status` | Show the effective server, your identity, the resolved token's source, and the token's label. |
| `conveyor auth token` | Print the selected stored token for command substitution. `--format http-headers` emits a JSON Authorization header for native MCP helpers; `--credentials-file <absolute-path>` selects their saved-credential file. Both forms are explicit secret output. |
| `conveyor auth logout [--revoke]` | Remove the local entry; `--revoke` also revokes the token on the server. |

## preferences

Your stage preferences are the harness, model, and effort that your agent
sessions use for the plan, implement, verify, risk, and review stages. Conveyor
keeps one set for each person, and the set applies in every workspace. It is
advice to your own sessions: no dispatch, claim, review, or merge decision
reads it. The commands call `GET` and `PUT /v1/me/stage-preferences` with your
own credential, and the dashboard Settings page and the MCP tools
`get_stage_preferences` and `set_stage_preference` show the same set.

| Command | What it does |
|---|---|
| `conveyor preferences show [--json]` | Print every stage, or `not set`, with the set's version. |
| `conveyor preferences set <stage> --harness <h> --model <m> [--effort <e>] [--primary \| --seat <n>] [--json]` | Set the entry for `plan`, `implement`, `verify`, or `risk`. For `review`, set the primary (the default, or `--primary`) or seat N (`--seat N`, 1 to 8). Seat N can be set when seats 1 to N-1 are set. A seat without its own entry uses the primary. |
| `conveyor preferences clear <stage> [--primary \| --seat <n>] [--json]` | Clear `plan`, `implement`, `verify`, `risk`, or the whole `review` stage. For `review`, `--primary` clears only the primary and `--seat N` removes seat N, and later seats move up one position. |

The `risk` stage names the agent that rates a task's risk. `--primary` and
`--seat` apply only to `review`, so `set risk` and `clear risk` refuse them.

Each change prints the resulting set. Harness, model, and effort are free
text: harness and model must not be blank and hold at most 128 bytes, effort
holds at most 32 bytes, and no value holds a control character. A change
reads the current set and writes it back with `If-Match`. When another change
lands first, the command reads the set again and repeats only its own edit, so
it never overwrites the other change. A seat change stops and saves nothing
when the other change moved, removed, or edited that seat, so it never lands
on a different entry. After five such conflicts it stops and saves nothing.

## init

`conveyor init` initializes an organization and first workspace interactively:
organization name, first operator identity, workspace id, and the target
repository. It requires `CONVEYOR_DATABASE_URL` and `CONVEYOR_API_TOKEN` in
the environment, plus `CONVEYOR_LLM_API_KEY` when the server will run triage or
planning itself, which it does by default. It also requires the
[public address](#public-address) of the dashboard. It registers the repository
by name, URL, and default branch without requiring a local clone or forge tool.
It writes a policy-only deployment `conveyor.yaml` (mode 0600) with no models,
time limits, harnesses, or database URL; the server
[supplies the models and time limits](configuration.md#deployment-config-server).
It then prints the first operator's full sign-in link. `--config` names that
server file and picks a different output path. `conveyord` then needs
`CONVEYOR_DATABASE_URL`; see
[Database selection](configuration.md#database-selection).

Init checks the answers first, then `CONVEYOR_DATABASE_URL`,
`CONVEYOR_API_TOKEN`, the public address, the deployment file, and
`CONVEYOR_LLM_API_KEY`. Each refusal comes before init writes anything.

Init exits nonzero, publishes no file, and issues no sign-in link when the
workspace name is taken by another workspace or the workspace ID exists under a
different name. A rerun with the same workspace ID and name stays safe and
prints a fresh link. The link always belongs to the account that owns the
deployment token, also when the rerun gives another operator email.

Each answer also has a flag:

| Flag | Answer | Default when the flag is absent |
|---|---|---|
| `--organization` | Organization name | `$CONVEYOR_ORGANIZATION_NAME`, else `Conveyor` |
| `--operator-name` | First operator display name | `$CONVEYOR_FIRST_OPERATOR_DISPLAY_NAME`, else `Local Operator` |
| `--operator-email` | First operator email | `$CONVEYOR_FIRST_OPERATOR_EMAIL`, else `operator@localhost` |
| `--workspace-id` | Workspace id | `default` |
| `--workspace-name` | Workspace name | `Default` |
| `--repository-name` | Repository name | the working directory's name |
| `--repository-url` | Repository URL | none; required |
| `--default-branch` | Default branch | `main` |

With no answer flag at a terminal, `conveyor init` asks the eight answers in
one form. The form has a page for the organization and first operator, one for
the workspace, and one for the repository. Each question shows its default.
Enter or Tab goes to the next question. Shift+Tab goes back to any earlier
question. An empty answer is refused on its question. Ctrl+C or Escape cancels:
init discards the answers, writes nothing, prints `error: init canceled`, and
exits nonzero.

Init asks line by line when standard input or standard output is not a
terminal. It also does so when `TERM` is `dumb`, because such a terminal cannot
redraw a form. The line prompts accept the eight answers piped on standard
input, and a blank line takes the default. Input that ends early gives each
remaining answer its default. Init then exits nonzero, names the flag of every
answer that is still empty, and writes nothing.

`--public-url` is not an answer flag, so it leaves the questions on. With at
least one answer flag, init reads nothing from standard input: each answer comes
from its flag or, when the flag is absent, from the default above. A flag given
with a blank value is not replaced by a default. When any answer is empty, init
exits nonzero, names every empty answer's flag, and writes nothing. No answer flag
carries a secret; the database URL, operator token, and LLM key stay in the
environment variables above. `--workspace-id` names the workspace init creates
and is separate from the global `--workspace` flag.

```sh
conveyor init --organization 'Example Org' --operator-email owner@example.com \
  --workspace-id demo --workspace-name Demo \
  --repository-name app --repository-url https://github.com/example/app
```

## task

Create and inspect tasks. Titles are generated from the body when `--title` is omitted.

| Command | What it does |
|---|---|
| `conveyor task new` | Create a task. `--repo` (required), `-m/--message` for the body, `--title` (generated when omitted), `--crate <id>`, `--branch <name>`, `--consolidation` (requires `--crate`), `--base` (defaults to the crate branch or repository base), `--depends-on <id>` (repeatable), and `--merge-approval` (`default`, `on`, or `off`). `--plan-state needed\|not-required` sets the plan state; without it the workspace default applies. `--plan-file <path\|->` files an execution plan from a file or standard input, `--plan-base <commit>` names the full commit ID it was read against, and `--approve-plan` approves it as you file it (`operate_gates`). Without either choice, a plan filed by a person with `operate_gates` starts ready in planning completed, and a plan filed by anyone else waits for approval. `--pause-plan` keeps the plan waiting for approval, and `--review-seats <n>` sets its minimum review seat count. `--plan-base`, `--approve-plan`, `--pause-plan`, or `--review-seats` without `--plan-file`, `--approve-plan` with `--pause-plan`, `--plan-state` with `--plan-file`, and explicit blank `--title` or `--branch` fail before any request. Each flag sends its field only when given. The command prints a warning to standard error when the description passes a size limit or holds implementation detail, and the task is still created. |
| `conveyor task list` | List one page of tasks, newest first: ID, state, repo, source, title. Without `--limit` the server returns its default page of 100. Optional repeated `--state <state>`, `--limit <1-200>`, and `--offset <n>` (requires `--limit`). When more tasks match, standard error names the shown range and the total. |
| `conveyor task events <task-id>` | List one page of a task's recorded events, oldest first: time, kind, actor ID, actor role, actor owner, and payload. Each value is as the server sends it, and the payload is compact JSON. Without `--limit` the server returns its default page of 100. Optional `--limit <1-200>` and `--offset <n>` (requires `--limit`). When more events match, standard error names the shown range and the total. |
| `conveyor task show <id>` | Show a task and its jobs as JSON on stdout, including `plan_state` and `usage`. Stderr names the plan state, and supersession links and successor operator reason/note also appear there. `usage` holds token totals by source. `provider` holds the counts from the model provider. `self_reported` holds the counts that agents report about themselves. The totals cover only counts whose source is known. The command leaves out the figures of a job when no matching work order names their source. A source with no usage is absent. A total has `cost_usd` only when the cost of every job of that source is known. A total is not limited to the range of a 64-bit integer or a double. |
| `conveyor task plan-state <id> needed\|not-required` | Set whether a task requires a plan (`POST /v1/tasks/{id}/policy` with `plan_state`, `operate_gates`). `--reason` is required, and the command refuses a blank one before any request. Each run sends a fresh request ID. The server opens or cancels the task's plan work order to match and refuses the change while an implementation order is claimed. Prints the request ID; a refusal prints the server's message and exits non-zero. |
| `conveyor task set-later-round-review <id> --full\|--delta` | Set what the task's later review rounds compare (`POST /v1/tasks/{id}/policy` with `later_round_review`, `operate_gates`). `--full` reviews the whole change in a round after a bounce. `--delta` reviews only the changes since the last complete round. `--reason` is required, and the command checks it and the flags before any request. Each run sends a fresh request ID. The new value applies only to the next implementation submission. It opens no review round and changes no verdict or recorded comparison. The server accepts the change while an order is claimed and refuses it only for a merged or closed task. Prints the request ID. A refusal prints the server's message and exits non-zero. |
| `conveyor task attach-plan <id>` | Attach or replace a task's execution plan in one step (`POST /v1/tasks/{id}/plan`, `operate_gates`). `--plan-file <path\|->` and `--reason` are required, and the command refuses a blank reason before it reads the plan or sends a request. `--plan-base <commit>` names the full commit ID the plan was read against. The plan becomes the next plan version and starts ready in planning completed in every decision mode, and the task goes on to implementation. `--pause-plan` keeps it waiting at the plan approval gate instead. `--review-seats <n>` sets a minimum review seat count for the version; it never lowers the reviews the task's risk tier requires. The server refuses the act for a closed or merged task, once an implement, verify, or review work order of the task has been claimed, and from a work-order session. Prints the plan version, the plan state, and the request ID; a refusal prints the server's message and exits non-zero. |
| `conveyor task edit <id>` | Edit an open task before work starts (`PATCH /v1/tasks/{id}`, `operate_gates`). `--title`, `-m/--body` or `--body-file <path\|->`, `--repo`, and `--base` change one field each. `--requirement <id>` and `--design <id>` replace a whole link list; `--add-requirement`, `--remove-requirement`, `--add-design`, and `--remove-design` change one link. The command refuses a call that names no field before it sends a request. `-r/--reason` defaults to `operator edited task before claim`; `--request-id` sets the retry key, and one is generated otherwise. Prints the changed fields and the request ID, or the server's answer with `--json`. The server refuses the edit, and changes nothing, once an implement, verify, or review work order of the task has been claimed, when the task has a pull request, or when the task is merged or closed. See [Edit a task before work starts](tasks.md#edit-a-task-before-work-starts). |
| `conveyor task status <id>` | Print the server's next-action statement for the task (`GET /v1/tasks/{id}/next-action`). `--json` prints the server body verbatim. See [task status](#task-status). |
| `conveyor task wait <id>` | Block until the task's state, pending gate, or next claimable order changes, the task is merged, closed, or parked, or the timeout elapses. `--timeout` (default `5m`, must be positive), `--json`, and `--until operator\|terminal\|stage=<stage>`. See [task wait](#task-wait). |
| `conveyor task restart <id>` | Start a non-terminal task over. Required `--reason <text>`; optional `--note <text>` or `--note-file <path>`, `--request-id <id>`, and `--yes`. Preview affected orders and the open pull request, then require terminal confirmation. |
| `conveyor task close <id>` | Cancel a non-terminal task (`POST /v1/tasks/{id}/close`). `--reason` is optional and holds at most 255 characters. With no reason, the server records the reason code `cancelled`. |
| `conveyor task link <task> <dependency>` | Make an existing open task depend on another open task. `--reason` and `--request-id` are optional (a request ID is generated and printed to stderr when omitted); cycles are rejected. |
| `conveyor task unlink <task> <dependency>` | Remove one blocking dependency edge. `--reason` and `--request-id` are optional (a request ID is generated and printed to stderr when omitted). |
| `conveyor task context confirm\|dismiss <task> <kind> <target>` | Decide one historical pending task-context proposal only. New triage and planning attachments do not create these proposals. Body-less `POST /v1/tasks/{id}/context/proposals/{kind}/{target}/confirm` or `/dismiss` (`operate_gates`). `<kind>` is `requirement` or `system_design`. Prints the decided proposal's kind, target, and state. A refusal prints the server's status, error code, and message and exits non-zero. |
| `conveyor task approve <id>` | Approve at a human gate. `--reason` defaults to `approved`; `-m` adds a comment. |
| `conveyor task merge <id>` | Merge an approved task's pull request: the separate merge act at the merge gate (`POST /v1/tasks/{id}/merge`). `approve` never merges. Prints the task ID and `merged` only when the server reports `merged`; a refusal prints the server's message and exits non-zero. |
| `conveyor task request-changes <id>` | Bounce work at the merge gate. `-f/--feedback` is required and goes verbatim to the next implementation order. |
| `conveyor task reject <id>` | Reject at a human gate. `--reason` required. |
| `conveyor task redirect <id>` | Redirect at a human gate. `--reason` and `--message` required. |
| `conveyor task recover <id>` | Recover a stalled, parked, or interrupted task (`POST /v1/tasks/{id}/recover`). Optional `--direction <text>`, `--request-id <id>`, `--disposition <applied\|not_applied\|unknown>`, `--run <run-id>=<disposition>`, `--reason <text>`, and `--json`. |
| `conveyor task redispatch <id>` | Put a parked or queued task back in the queue (`POST /v1/tasks/{id}/redispatch`). Optional `--json`. |
| `conveyor task plan-revision approve\|decline\|reject <id>` | Decide a pending `plan_revision` gate (`POST /v1/tasks/{id}/review`). `approve` accepts optional `-m/--comment`; `decline` requires `-m/--direction`; `reject` closes the task at the gate. Refused before any write when the task is not at a `plan_revision` gate. |
| `conveyor task risk raise <id> <low\|medium\|high> --reason <text>` | Raise a task's risk tier (`POST /v1/tasks/{id}/risk-tier`, `operate_gates`). `--reason` is required. |
| `conveyor task approve-head <id> --head <sha>` | Record a human approval for a task's reviewed head (`POST /v1/tasks/{id}/approvals`). Prints whether more approvals are still needed (HTTP 202) or whether `risk.approvals_satisfied` is met. |
| `conveyor task waive-author <id> --head <sha> --reason <text>` | Waive the trusted author's approval for a task's reviewed head (`POST /v1/tasks/{id}/approvals/waive-author`, `operate_gates`). `--reason` is required. |

`task restart` prints a request ID before reading the preview. Reuse it with
`--request-id` and the same reason and note if the request fails or its response
is lost. Reasons and request IDs allow at most 200 characters; notes allow 2000.
The preview reads task activity through the authenticated API. Starting over
decides no document proposal: a pending version stays pending for the operator. It reads current open pull request state from
GitHub using `CONVEYOR_GIT_TOKEN` or the local Git credential helper and the
workspace's repository configuration. Recorded pull request events are shown
as history. An unavailable read stops the command; an unknown pull request state
cannot be confirmed, even with `--yes`.

Without `--yes`, stdin must be a terminal and the operator must type `y`.
Non-terminal stdin exits without restarting. After confirmation, the CLI sends
one restart request and prints the successor ID and branch. Its third output
line, `Next:`, names the successor task and workspace and the `conveyor-work`
skill: work the successor from an agent session that claims its orders. The
server cancels the retired task and its non-terminal orders and attempts to
close its open pull request. Its pending document proposals stay pending. Its branch and worktree are preserved. Server refusals retain the
server's message and exit non-zero.

A task carries no execution setup. The person who starts the agent session
that works the successor chooses its harness and model.

### task status

```sh
conveyor task status <task-id> [--json]
```

Reads `GET /v1/tasks/{id}/next-action` and prints, in order: the catalogue
label and summary, the actor (with `judgment required` when the server says
so), the question, each offered choice with its effect and CLI equivalent
(marked `not permitted for this credential` when the server reports
`allowed: false`), what happens if ignored, the deadline (or `none`),
blockers, the current work order, the attempt, and refused choices. Machine
identifiers (`kind`, gate kind, reason code, stall reason, release outcome)
print last. Only choices present in the payload print; the CLI never
derives one. `--json` writes the server body verbatim.

| Choice | CLI equivalent |
|---|---|
| `approve` on `/v1/tasks/{id}/review` | `conveyor task approve <task-id>` |
| `redirect` on `/v1/tasks/{id}/review` | `conveyor task redirect <task-id> --reason changes-requested -m <direction>` |
| `approve_revision` on `/v1/tasks/{id}/review` | `conveyor task plan-revision approve <task-id>` |
| `decline` on `/v1/tasks/{id}/review` | `conveyor task plan-revision decline <task-id> -m <direction>` |
| `reject` on `/v1/tasks/{id}/review` (at a `plan_revision` gate) | `conveyor task plan-revision reject <task-id>` |
| `merge` | `conveyor task merge <task-id>` |
| `request_changes` | `conveyor task request-changes <task-id>` |
| `start_over` | `conveyor task restart <task-id>` |
| `close` | `conveyor task close <task-id>` |
| `remove_dependency` | `conveyor task unlink <task-id> <dependency-id>` |
| any other choice | none; the rendered `method path` prints with "use the dashboard" |
| `recover` on `/v1/work-orders/{order_id}/recover` | `conveyor order recover <order-id>` |
| `answer` | `conveyor order recover <order-id> --direction "<answer>"` |
| `record_dispositions` | `conveyor order recover <order-id> --disposition <applied\|not_applied> --reason "<reason>"` |
| `recover` or `redispatch` on `/v1/tasks/{id}/redispatch` | `conveyor order redispatch <current-order-id>` when a current order exists, otherwise `conveyor task redispatch <task-id>` |
| any other choice | none; the rendered `method path` prints with "use the dashboard" |

### task wait

```sh
conveyor task wait <task-id> [--timeout 5m] [--json]
```

`task wait` lets an agent session or script wait for an operator decision
without polling turn by turn. It never claims, approves, or changes the task.

Each poll reads `GET /v1/tasks/{id}/observation`, which carries only the
task state, the frozen merge approval, the compact next action, and the task's
own claimable orders. At a plan or plan-revision gate the wait also reads
`GET /v1/tasks/{id}/spec` for the plan version, and at a `merge_execution`
gate it reads `GET /v1/tasks/{id}/activity?view=bounded` for the merge
readiness. It never reads the workspace work-order listing. Every read uses the
ordinary server, workspace, and credential resolution. A poll sends the last
`ETag` in `If-None-Match`, so a poll the server certifies unchanged answers
`304` and transfers no body. A pending document proposal is no task gate, so
the wait neither reads nor compares proposals. Each observation holds these
fields:

| Field | Meaning |
|---|---|
| `task_id` | The task ID. |
| `state` | The task state. |
| `pending_gate` | The pending human gate, or `null`. `kind` is `plan`, `merge`, `merge_execution`, `check_hold`, `plan_revision`, or `human`; `plan_version` appears for plan and plan revision gates. `merge_execution` is an approved task behind the merge gate waiting for `conveyor task merge`; its `merge_readiness` is the pull request's readiness state (`MERGEABLE`, `STALE`, `CONFLICTING`, or `UNKNOWN`), absent when the server could not read it. `check_hold` is an approved task with the merge gate off whose merge a failed or stuck check, or a refused check-status read, holds; the next action names each check and offers `conveyor task merge`, request changes, and close. |
| `next_order` | The next claimable work order `id` and `stage`, or `null`. Stages rank `spec`, `implement`, `verify`, `review`, then `risk`, then queue entry and ID, so ordinary work beside a risk order is reported first, and a lone claimable risk order is reported. It is the first entry of `claimable_orders`. |
| `claimable_orders` | Every claimable work order of the task, each with `id` and `stage`, in the same rank as `next_order`. It is an empty list, never `null`, when no order is claimable. A risk order that is claimable beside a verification order is listed with it. The list is reported and is not compared, so a change in the list alone does not end the wait. |
| `observed_at` | The time of the observation. It is not compared. |

The first successful observation is the baseline. The command re-reads with
a jittered backoff that starts at 2s and doubles to a 15s ceiling while
nothing changes, and a change resets it to 2s. It returns when any compared
field differs from the baseline. A readiness change
on a `merge_execution` gate counts. Titles, labels, summaries, capability
flags, and progress text are not compared. A merged, closed, or
parked task returns at once, whether it is terminal at start or becomes
terminal during the wait. A task at a `check_hold` gate also returns at once,
with `reason` `held`, because it needs an operator and no wait resolves it.

Transport errors and server 5xx responses after the baseline are retried
within the timeout and never replace the last successful observation.
Authentication, authorization, not-found, and malformed responses end the wait
at once. A failure before the baseline also ends it, because there is nothing
to compare against.

Output reports the observation, `reason` (`changed`, `terminal`, or
`timeout`), and `timed_out`. The text output prints `claimable_orders` on one
`claimable orders:` line as `<id> (<stage>)` entries in list order, or `none`.
`--json` prints the same fields as one JSON object. On timeout, the values are the last successful observation, and
`last_read_error` names the most recent failed read when the final poll
failed.

With `--until operator|terminal|stage=<stage>`, the wait ignores other
changes and ends with reason `reached` when the task's `next_action.actor`
is `operator`, when the task is merged, closed, or parked (`terminal`), or
when `next_action.current_order.stage` equals the named work-order stage
(`spec`, `implement`, `verify`, `review`, or `risk`). Each poll decodes the
`next_action` embedded in `GET /v1/tasks/{id}/observation`; no extra request
is made. A
task that turns terminal before another target ends with reason `terminal`.
Every observed change of actor, kind, or current-order stage prints one line,
`<observed_at> <label>: actor=<actor> kind=<kind> stage=<stage>` (to stderr
under `--json`); label-only changes print nothing. The result adds
`next_action` and `until`. An invalid `--until` value exits `1` before the
first read. Without `--until`, output is unchanged.

| Exit status | Meaning |
|---|---|
| `0` | The observation changed, the `--until` target was reached, or the task is merged, closed, parked, or held at a `check_hold` gate. |
| `2` | The timeout elapsed. The result is printed and nothing is written to stderr. |
| `1` | Failure: invalid arguments or timeout, configuration, authentication, authorization, not found, malformed response, or a failed first observation. |

## crate

```sh
conveyor crate list [--state open|closed|all] [--json]
conveyor crate show <crate-id> [--json]
conveyor crate create --name <name> [--target-date YYYY-MM-DD] [--branch <name>] [--requirement <id>]... [--json]
conveyor crate edit <crate-id> [--name <name>] [--target-date YYYY-MM-DD] [--branch <name> | --clear-branch] [--requirement <id>]... [--json]
conveyor crate approve-plans <crate-id> [--reason <reason>] [--json]
conveyor crate close <crate-id> [--json]
conveyor crate reopen <crate-id> [--json]
conveyor crate add <task-id> <crate-id> [--json]
conveyor crate remove <task-id> [--json]
conveyor crate decision-mode <crate-id> [ask|auto|product-only|inherit] [--json]
```

A crate groups tasks for tracking and reporting. It is not authority and
changes no gate, plan state, or claim order; its optional branch sets the
default `base_branch` for new member tasks, is ensured on GitHub at first
implement claim, and is exempt from merged task-branch deletion. Each command
calls one crate route and adds no rule of its own. The server checks every
field, state, and membership act, and a refusal prints the server's status and
message and exits non-zero. `--json` prints the route's response body as the
server sent it (`component-crates` invariant 15; `req-crates` AC-6.3, AC-7.4).

| Command | Route | Notes |
|---|---|---|
| `conveyor crate list` | `GET /v1/crates` | Without `--state` the server lists open crates. Prints one line per crate: ID, state, target date, branch (or `no branch`), the open, merged, and total task counts, and name. |
| `conveyor crate show <crate-id>` | `GET /v1/crates/{id}` | Prints the crate (including its branch or `no branch`), its declared requirements with the number of tasks that carry each, the requirements tasks carry that the crate does not declare, and each task with its state, title, and next action. |
| `conveyor crate create` | `POST /v1/crates` | `--name` is required by the server. `--branch` sets an optional crate branch (must not match a configured repository base branch). Repeat `--requirement` for each declared requirement. Requires `create_tasks`. |
| `conveyor crate edit <crate-id>` | `PATCH /v1/crates/{id}` | Sends only the fields you give. An empty `--target-date` removes the target date. `--branch` sets the crate branch and `--clear-branch` removes it; do not pass both. A list of `--requirement` values replaces the declared list, and one empty `--requirement` removes every declared requirement. Requires `create_tasks`. |
| `conveyor crate approve-plans <crate-id>` | `POST /v1/crates/{id}/approve-plans` | Approves each plan of the crate that waits for approval, at the plan approval gate or before triage finishes, and skips every other task. The server approves one task at a time and stops at the first failure. The command prints the approved task IDs and the skip count, also after a failure, and then exits non-zero. A plan that waits for its risk order fails with `plan_risk_rating_open` and the order's ID. `--reason` is recorded with each approval. Requires `operate_gates`. |
| `conveyor crate close <crate-id>` | `PATCH /v1/crates/{id}` with `state: closed` | A closed crate keeps its tasks and its page. No task can join it. Requires `create_tasks`. |
| `conveyor crate reopen <crate-id>` | `PATCH /v1/crates/{id}` with `state: open` | Requires `create_tasks`. |
| `conveyor crate add <task-id> <crate-id>` | `PUT /v1/tasks/{id}/crate` | The task joins the open crate and leaves the crate it was in. Prints the task's crate. Requires `create_tasks`. |
| `conveyor crate remove <task-id>` | `DELETE /v1/tasks/{id}/crate` | The task leaves its crate. Requires `create_tasks`. |
| `conveyor crate decision-mode <crate-id>` | `GET` or `PUT /v1/crates/{id}/decision-mode` | Shows the crate's [decision mode](#decision-modes), or sets it when you name a mode. A change requires `confirm_documents` and `create_tasks`. |

To create a task in a crate, pass `crate_id` to `POST /v1/tasks` or MCP
`create_task`, or state `crate: <crate-id>` in a planning draft's task item.
`conveyor plan check` warns when a task description has more than 200 words, and
refuses an empty `crate`. `conveyor plan push` reads
each named crate before the first task of the layer posts, and a missing or
closed crate refuses the whole tasks layer and names the item.

## Decision modes

```sh
conveyor workspace decision-mode <workspace-id> [ask|auto|product-only]
conveyor crate decision-mode <crate-id> [ask|auto|product-only|inherit]
conveyor task decision-mode <task-id> [ask|auto|product-only|inherit]
```

Without a mode, each command shows the mode. With a mode, it changes the
workspace's, crate's, or task's own choice. `inherit` removes the choice of a
crate or a task. A mode sets which choices agents can record
and which approvals new tasks start with.
[Decision modes](tasks.md#decision-modes) says what each mode means and which
one applies.

```text
Decision mode of task 261229-cf7c06
Set here: none
In effect: auto
Source: crate
```

`Source` is `task`, `crate`, `workspace`, or `default` when nobody set a mode.
A change requires `confirm_documents`. An agent that holds a work order cannot
change a mode: the command sends nothing when `CONVEYOR_WORK_ORDER_ID`,
`CONVEYOR_SESSION_ID`, or `CONVEYOR_CLIENT_TOKEN` is set. The workspace command
uses the ID you name and ignores `--workspace`.

## decision set-scope

```sh
conveyor decision set-scope <decision-id> --file <json-file> [--json]
```

The command replaces the requirements and code paths of an active decision
with the whole set in the file. It calls `POST /v1/decisions/{id}/scope` and
prints the saved links. An empty list clears that kind of link.
A change requires `confirm_documents`. The command sends nothing when
`CONVEYOR_WORK_ORDER_ID`, `CONVEYOR_SESSION_ID`, or `CONVEYOR_CLIENT_TOKEN` is
set. When it cannot confirm the change, check the decision's current links
before you run it again. A repeat records nothing only while the links still
match the file, and otherwise it replaces whatever someone else set.
[Decisions](document-corpus.md#decisions) gives the file format and the rules.

## inbox

```sh
conveyor inbox [--band decisions|feedback|blocked|automatic] [--limit N] [--offset N] [--json]
```

Reads `GET /v1/next-actions`, passing `band`, `limit`, and `offset` through.
Items print in server order under band headings; the CLI never sorts, bands,
or filters. Feedback reports print under `feedback`, after the decisions, so
`--band decisions` leaves them out. Blocked items name each blocker's task ID
and title. The listing ends with `showing <n> of <total>` (from
`X-Conveyor-Total`) and the count of recent factory acts; `--band automatic`
also lists each act. `--json` writes the server body verbatim.

A feedback report prints on one line: its kind, its ID, a reason, where it came
from, and its summary, labelled as untrusted:

```text
  feedback_report rpt-261130-abc123 reopened, environment "Production": untrusted summary "Checkout timed out"
  feedback_report rpt-261130-def456 message from a reply link: untrusted summary "The export button does nothing"
```

The reason is `reopened,` for a report that a later entry reopened and
`seen on a build with the fix,` for a report that came back to the Inbox. A
new report prints no reason. A report from a watcher names its environment
with `environment "<name>"`. A message that a person sent through a crate's
reply link has no environment, so its line says `message from a reply link`
in that place. The environment name and the summary are quoted, and a line
break, a tab, or a terminal control character in them prints as an escape.
See [Feedback reports](feedback-reports.md).

## board

```sh
conveyor board [--limit N] [--offset N] [--json]
conveyor board diff [--json] [--consumer NAME] [--since POSITION | --reset]
```

`board` lists open tasks and their next actions. `board diff` reports changes
since the last check. Its first run prints a summary and saves a local snapshot
for the server and workspace. The snapshot contains no credential.

Use `--reset` to replace the snapshot and print a new summary. Use `--since`
with a second-precision RFC 3339 position to read changes without reading or
writing the snapshot. An unchanged board prints nothing in text mode.
`--json` prints the position and changes, plus a summary on the first run or
reset. Incomplete histories appear in `incomplete`.

Use `--consumer NAME` to keep a snapshot for one consumer. Each consumer has
its own position, so two sessions with different names do not take changes
from each other. Without `--consumer`, or with `--consumer default`, the
command uses the default snapshot, `board.json`, as before. A named consumer
uses `board-NAME.json` in the same directory. An empty name, `.`, `..`, or a
name that contains `/` or `\` is a usage error, and the command then sends no
request and changes no snapshot. A run locks its snapshot from before it reads
it until after it writes it, `--reset` included. A second run on the same
snapshot waits until the first ends. The lock ends when its process exits. A
`--since` run takes no lock.

## order

| Command | What it does |
|---|---|
| `conveyor order list` | List a page of live orders. Optional `--stage`, `--state`, `--limit`, `--offset`, and `--json`. |
| `conveyor order ops <order-id>` | Inspect verification operations for a work order by joining paginated contexts, operations, and attempts. Optional `--json`. |
| `conveyor order recover <order-id>` | Post `{request_id, direction}` to `POST /v1/work-orders/{id}/recover`. Optional `--direction <text>`, `--request-id <id>`, and `--json`. `--disposition applied\|not_applied\|unknown --reason <text>` reads the disposition set from the next action of the order's task and adds a `verification` object with one entry for each attempt in the set. A repeatable `--run <run-id>=<disposition>` gives one attempt a different answer. The command sends nothing when the next action states no set or when `--run` names an attempt outside the set. On success it prints each run with its disposition. |
| `conveyor order redispatch <order-id>` | Resolve the order's task from `GET /v1/work-orders/{id}`, which serves an order in any state, then post to `POST /v1/tasks/{task_id}/redispatch`. On a 404 the command searches `GET /v1/work-orders` once, so a server without the exact read still resolves a live order. An order found by neither read exits `1` with `work order <id> not found`. Optional `--request-id <id>` and `--json`. |
| `conveyor order retire <order-id> --reason <text>` | Read the order from `GET /v1/work-orders/{id}`, with the same list fallback on a 404, then post `{reason, request_id}` to `POST /v1/work-orders/{id}/preempt`, which retires a queued or stale order to `cancelled`, except a review seat, which the command and the route both refuse. Prints `retired work order <id>: state cancelled (request <id>)`. Optional `--request-id <id>` and `--json`. |
| `conveyor order report-usage <order-id> --session-id <id> --tokens-in <n> --tokens-out <n>` | Post cumulative usage to `POST /v1/work-orders/{id}/usage` for the session that claimed the order, while the order is claimed, submitted, or completed. Optional `--cache-read <n>`, `--cache-write <n>`, `--cost-usd <usd>`, `--model <model>`, and `--json`. Only the flags you give are sent, so an omitted one keeps its stored value. |

`order list` accepts stages `spec`, `implement`, `verify`, `review`, and `risk`.
Its states are `queued`, `claimed`, `timed_out`, and `claimable`.
The `claimable` selector includes queued orders claimable for this caller; `queued` also includes held orders.
The command defaults to 50 rows and requires `--limit` with an explicit `--offset`.
JSON output contains `items`, `total`, `limit`, `offset`, and an optional `next_offset`.
Repeat the filters and limit with that offset until it is absent.
Pages read current data without a snapshot, so concurrent changes can skip or repeat orders.
Deduplicate by order ID and restart at zero on each poll.
The list does not grant a claim; only a claim decides admission.

Each mutating order command generates a 32-hex request ID unless `--request-id` is
given and sends it as body `request_id` and as `X-Request-Id` and
`X-Idempotency-Key` headers. The server enforces the `recover_work`
capability; a refusal prints the server's status and message unchanged and
exits `1`.

`order retire` sends nothing and exits `1` when the
order is missing from the list (`work order <id> not found`), when it is
`claimed` (stop a live attempt with operator preemption instead), when it is
in any state other than `queued` or `stale`, or when it is a review seat
(`work order <id> is a review seat`). A round requires every seat it opened, so
a retired seat would keep the round from settling; the preempt route answers 409
for a queued or stale review seat, including when the command's read is out of
date. If the order is claimed between
the read and the post, the preempt route revokes the claim and requeues the
order instead of retiring it. The command then prints the state the server
returned and exits `1` with `work order <id> was not retired`. Retirement
touches no branch, worktree, or pull request.

## repo init

```sh
conveyor --server 'https://conveyor.example.com' --workspace 'my-workspace' repo init
```

Prepare the current Git checkout for factory work. The command writes only
files at the checkout root and below it; it creates no commit, branch, or push.
Outside a checkout it refuses with `req-agent-guidance-install REQ-2/AC-2.6`.

The command adds or refreshes an owned section in the root guidance files
`AGENTS.md` and `CLAUDE.md` that the repository uses, leaving every byte outside
the markers unchanged. The opening marker is
`<!-- conveyor:repo-init owner=v1 version=<release> -->`; the closing marker is
`<!-- /conveyor:repo-init -->`. The file forms follow
`req-agent-guidance-install` AC-2.1:

- Only a regular `AGENTS.md`: the command writes the section into it and
  creates no `CLAUDE.md`.
- Only a regular `CLAUDE.md`: the command writes the section into it and
  creates the relative symlink `AGENTS.md -> CLAUDE.md`.
- Two regular files: each receives the same section.
- Neither file: the command creates a regular `AGENTS.md` only.
- Either direct root symlink direction (`CLAUDE.md -> AGENTS.md` or
  `AGENTS.md -> CLAUDE.md`) beside a regular target: the command preserves the
  link and its target text and writes the regular target once.

The report names each file written, updated, unchanged, or refused. An absent
`CLAUDE.md` that the command leaves absent has no report line. Dangling, cyclic,
indirect, escaping, unrelated, or nonregular guidance paths and malformed or
multiple marker spans refuse before any writes. A failed write restores changed
files with their old permissions. It also removes the files, links and folders
that the run created.

Every run also prints one `repo` line about its connection context. A successful
run prints it before the file lines. The second column holds the status, and the
third column holds the detail:

| Status | Detail | Meaning after a successful run |
|---|---|---|
| `context verified` | `<server> workspace <workspace-id>` | The server confirmed this server and workspace, and the guidance records them. |
| `context unresolved` | `no verified server and workspace` | The guidance records no server and workspace. |
| `context retained without reverification` | `prior verified guidance` | The run could not verify the context and kept the earlier verified details. |

A refused run prints its context line before its `refused` line. The status then
does not describe the guidance on disk. A run that stops before it has checked
the earlier context reports the context that it was given. This context is
verified or unresolved. A run that stops later reports the context that it would
have recorded or kept.

The end of the status shows whether the run left anything behind:

- `, nothing written`: nothing that the run wrote is left.
- `, rollback incomplete`: the run could not undo all its changes. The error names
  each path that is still changed. The run leaves a path alone when another
  program replaced it or changed its content after the run wrote it.

A run outside a repository checkout prints only `context unresolved, nothing
written` with the detail `no repository checkout`, and then the error. The
context line never holds a credential, a credential path or a lookup error.

To refresh guidance while preserving maintained project skill sources, select:

```sh
conveyor --server 'https://conveyor.example.com' --workspace 'my-workspace' repo init --guidance-only
```

This explicit mode does not inspect, install, adopt, or copy project skills.
Default full installation still installs all supported tools and refuses unowned
skill collisions. Registration-triggered installation uses the default full mode.
Both modes preserve target permissions and operator text and use the same context
verification, preimage checks, atomic replacement, and rollback. Guidance-only
reports guidance and connection status, without skill rows or a legacy-plugin
notice. A preserved symlink reports its target's logical content status; the
link itself is not replaced.

The command records the canonical server URL, immutable workspace ID, repository
name, and base branch only after an authenticated workspace configuration read
matches the selected workspace and exactly one registration matches origin.
Use explicit flags as above, or the equivalent `CONVEYOR_ADDR` and
`CONVEYOR_WORKSPACE` supplied to a dispatched install task. Existing credential
resolution is unchanged. Loopback endpoints, implicit defaults, missing
credentials, mismatched workspaces, ambiguous registrations, and unsafe values
leave context unresolved. No credentials or raw lookup errors enter the section.

Generated guidance selects a native MCP connection by matching the recorded
endpoint and passes the recorded workspace on calls. MCP registration names are
machine-specific; registering MCP does not set CLI defaults. The section includes
an explicit `--server`/`--workspace` CLI example. On failure, report the failed
endpoint and missing context; do not infer another host from localhost defaults,
SSH configuration, or release instructions.

Rerun the command with explicit verified context to refresh existing repositories,
including older owned sections. No manual block maintenance is needed. An initial
unverified installation uses unresolved placeholders. If verification fails during
a refresh, a structurally valid prior verified section is retained byte for byte,
and the context line reports `context retained without reverification`.
Conflicting or malformed prior contexts refuse before writes, including when
fresh context is available.

In full mode, embedded skills install under `.claude/skills`, `.codex/skills`,
`.cursor/skills`, `.opencode/skills`, and `.agents/skills` (Antigravity) for every supported tool, regardless of installed binaries.
Unowned skills, newer managed versions, and unsafe paths are refused. Tool
root symlinks are refused so all writes stay in the checkout. Full mode
preflights guidance and skills together and rolls back changed files on a
write failure. Each output line has three tab-separated columns. A file line holds
the tool, the status (`written`, `updated`, `unchanged`, or `refused`), and the
absolute path. The context line holds `repo`, the context status, and its detail.

The section and project-scoped skills are versioned with the CLI. Re-run the
command after an upgrade to refresh them and deliver the refreshed files
through a task, as DEC-40 defines. `conveyor skills install` retains its
user-global default, `--project` flag, and tool detection.

## checkout and done

```sh
conveyor checkout <task-id>
```

Create or reuse the task's dedicated worktree and print its absolute path
(designed for `cd "$(conveyor checkout <id>)"`). An explicit `--path` wins.
Otherwise a new worktree goes to `<container>/<repo>-task-<id>`, where the
container comes from the `worktree_location` your local configuration file
records:

- `repository`: `<primary checkout>/_worktrees` (or the configured `dir`).
  Checkout adds `_worktrees/` to `.git/info/exclude` once, even when another
  ignore rule already hides the folder. It refuses a `dir` with tracked files
  and a `dir` that resolves outside the repository. It never edits
  `.gitignore`.
- `machine`: the configured `root` (`~/.conveyor/worktrees` by default).

There is no silent default. With no location, an interactive checkout (both
stdin and stdout are terminals) asks once, shows the exact path each choice
gives, and saves the answer; any other checkout creates nothing and exits
naming both choices and `conveyor config set worktree_location
<repository|machine>`. Reusing a task's registered worktree needs no
location.

Checkout is deliberately conservative. It must run inside the target
repository, verifies the repository's identity before fetching, refuses a
diverged task branch, and never resets, rebases, or force-recreates anything.
If the branch already has a registered worktree it is reused; if the remote is
strictly ahead the worktree is fast-forwarded.

Unrelated work in the primary checkout does not stop a new worktree. Checkout
leaves that work as it is. After it creates the worktree, it prints one line on
standard error for each condition that it found:

```text
warning: primary checkout <path> has uncommitted changes
warning: primary checkout <path> has untracked files
warning: primary checkout <path> has a detached HEAD
```

Only four conditions of the primary checkout stop a new worktree:

- A Git operation, such as a merge or a rebase, is in progress there. This
  condition also stops reuse of a registered worktree.
- The task branch is checked out there.
- The destination is the primary checkout itself.
- A worktree folder inside the primary checkout has no entry in
  `.git/info/exclude`. Without the entry, `git add -A` in the primary checkout
  could stage the nested worktree.

The last check covers the destination and every registered worktree inside the
primary checkout, including the worktrees of other tools. A rule in
`.gitignore` or in a global ignore file does not count. The entry must name a
folder that holds the worktree, such as `.trees/`, without wildcards. Checkout
adds the entry only for its own configured folder. For any other folder, add
the entry yourself.

Reuse of a registered worktree prints no warning and does not check these
entries.

```sh
conveyor done <task-id>
```

Remove the task's worktree after the task is `merged` or `closed`. It must
run in the repository's primary checkout, and it keeps the branch, so
unmerged history is never deleted. A self-claimed agent session runs `done`
itself after its own task merges or closes, still from the primary checkout.

## config

| Command | What it does |
|---|---|
| `conveyor config set worktree_location <value>` | Record where new task worktrees go: `repository`, `repository:<dir>`, `machine`, or `machine:<root>`. |
| `conveyor config set workspace <id>` | Set the default workspace for the effective server. |
| `conveyor config list` | Show every effective setting and which source supplied it. |
| `conveyor config export` | Write the server-side workspace config as YAML. |
| `conveyor config import <path\|->` | Replace the workspace config from YAML, with optimistic concurrency via the current version. Unknown keys are rejected. |

## workspace

An operator archives a workspace, lists the archived ones and restores one, or
sets its [decision mode](#decision-modes). An archive hides the workspace and
stops its work. It deletes nothing.

| Command | What it does |
|---|---|
| `conveyor workspace` | Archive, list or restore workspaces, or set a decision mode. |
| `conveyor workspace archive <id>` | Check unfinished tasks and live claims. Type the exact workspace name in a terminal to archive it. |
| `conveyor workspace archived` | List the archived workspaces you operate. |
| `conveyor workspace restore <id>` | Restore an archived workspace. |
| `conveyor workspace decision-mode <workspace-id> [mode]` | Show or set the decision mode of a workspace. |

These commands use no default workspace and ignore --workspace. `archive` sends
its own ID in `X-Workspace-ID`. `archived` and `restore` send no workspace, so
they also work when your default workspace is the archived one.

`archive` needs a terminal and has no flag that skips the name. After the
archive, it prints the restore command with the server in use:

```text
To restore this workspace, run conveyor --server <url> workspace restore <id>.
```

`archived` prints one row for each workspace, with tabs between the columns. The
person's stable ID follows the display name in parentheses. Times are in UTC.

A refusal without a typed body prints what to do next in place of the status
and the body. When the server cannot load the settings of an archived
workspace, `restore` prints the server's own text, and the workspace stays
archived.

## mcp and skills

| Command | What it does |
|---|---|
| `conveyor mcp install` | Install a named personal connection for the selected server. `--auth oauth\|pat`, `--server <base>`, `--name <name>`, `--tool claude\|codex\|cursor\|opencode\|antigravity`, read-only `--list`, and endpoint-checked `--adopt` are supported. `--auth oauth` is the default. It writes only the remote `<base>/mcp` endpoint for all five clients (`serverUrl` for Antigravity, `url` for the others) and prints each client's OAuth sign-in step and no export line. `--server` or `CONVEYOR_ADDR` then needs no stored token. The server comes from `--server`, then `CONVEYOR_ADDR`, then the stored servers. Neither mode uses the `http://localhost:8080` fallback: without a server, the command refuses. `--auth pat` needs the server's stored token. With it, Codex and Claude use native header helpers, and Cursor and OpenCode use distinct server-specific token variables and literal endpoints. Antigravity then gets a stdio entry in `~/.gemini/config/mcp_config.json` that runs `conveyor mcp stdio --server <base> --credentials-file <absolute-path>`, with no token and no export line. A rerun in the other mode changes only the owned fields. The installed OpenCode checks the staged file with `debug config` (OpenCode 1) or `debug config --standalone` (OpenCode 2) in private Linux namespaces. This check never uses your OpenCode service. A host without these namespaces, such as macOS, refuses the write when OpenCode is installed. `codex mcp get` and `agy mcp list` check the staged file for the mode before the installer writes it. See [MCP personal connections](mcp.md#personal-connections). |
| `conveyor mcp stdio` | Run a local stdio MCP bridge for an agent tool that can neither run a header helper nor expand an environment reference in a header value. `--server <base>` and an absolute `--credentials-file <path>` are required. Before each request, the bridge reads the token for the canonical server from that file, never from `CONVEYOR_API_TOKEN`. It sends each JSON-RPC line from standard input to `<base>/mcp` and writes each answer as one line to standard output. See [stdio bridge](mcp.md#stdio-bridge). |
| `conveyor skills install` | Install the nine embedded agent skills (`conveyor-work`, `conveyor-plan`, `conveyor-file-tasks`, `conveyor-testing-doc`, `conveyor-kit`, `conveyor-kit-verify`, `conveyor-coordinate`, `conveyor-install`, `conveyor-plain-english`) into the native roots for detected Claude Code, Codex, Cursor, OpenCode, and Antigravity (`agy`) clients. OpenCode uses `~/.config/opencode/skills` globally and `.opencode/skills` with `--project`. Antigravity uses `~/.gemini/config/skills` globally and `.agents/skills` with `--project`. `--tool claude\|codex\|cursor\|opencode\|antigravity` narrows the detected client, and `--force` allows downgrading only skill files that Conveyor manages and a newer release installed. Conveyor refuses to replace a skill file it did not write. |

See [MCP personal connections](mcp.md#personal-connections) for naming,
two-server examples, native credential retrieval, migration, restart, and
troubleshooting. Config publication and parser acceptance are separate from a
native initialization/tools-list check. Installs contain no token values and
preserve unrelated entries and nested policies.

## monitor

| Command | What it does |
|---|---|
| `conveyor monitor status` | Workspace monitor health and unresolved drift, as JSON. |
| `conveyor monitor resolve <drift-id> --outcome <outcome>` | Record an audited drift reconciliation. Outcomes: `requirements_amended`, `design_document_updated`, `conflict_resolved`, `change_reverted`. `requirements_amended` proposes a requirement revision and leaves the drift open until that version is confirmed. |

See [Misalignment](misalignment.md) for what drift is and when to use each
outcome.

## lineage

```sh
conveyor lineage rebuild --workspace <id> [--reason '<why>'] [--request-id <key>]
```

Replay every workspace event and repair the lineage projection in one
transaction. `--reason` and `--request-id` are optional; a request ID is
generated and printed to stderr when omitted. Rows that cannot be regenerated
from events are preserved and reported, never deleted.

## user

```sh
conveyor user issue-link <email> [--public-url <url>]
conveyor user reactivate <email>
```

`conveyor user issue-link <email>` issues a fresh sign-in link for an existing
account or pending invitation. Host-local: it needs `CONVEYOR_DATABASE_URL` and
talks to the PostgreSQL or SingleStore database directly, which is what makes it
work as the lockout-recovery path. It needs the
[public address](#public-address) too, and prints one full link.

`conveyor user reactivate <email>` turns a deactivated account on again. It
also needs `CONVEYOR_DATABASE_URL`, but no sign-in and no public address, so it
is the way back when the account of the deployment owner is off. It prints the
account status, and an account that is already active stays as it is. The act is
recorded under `conveyor-cli`. See
[auth.md](auth.md#turn-an-account-off-and-on) for the routes that turn an
account off and on.

### Public address

`conveyor init` and `conveyor user issue-link` print a full sign-in link,
`<public address>/sign-in#token=<value>`. Both take the address from
`--public-url`, or from `CONVEYOR_PUBLIC_URL` when the flag is absent. A given
flag always wins: an empty or invalid one is refused even when the variable is
valid.

The address is an absolute `http` or `https` URL with a host. A path is allowed
and stays in the link. Credentials, a query, a fragment, a bare `?` or `#`, and
spaces inside the address are refused. Without a valid address both commands
stop before they open the database, and the message does not repeat the address.

## conveyord

The daemon takes single-dash flags:

| Flag | Default | Meaning |
|---|---|---|
| `-addr` | `127.0.0.1:8080` | Listen address. An explicit flag overrides `CONVEYOR_LISTEN_ADDR` and `PORT`. |
| `-config` | `conveyor.yaml` | Deployment config path |
| `-poll-github` | `0` | Poll interval for timed `conveyor:ready` issue intake; `0` disables it, and labeled issues then arrive only through the GitHub webhook |
| `-worker-retry-delay` / `-worker-retry-max` | `1s` / `4s` | Work-order release retry backoff; the names are kept for deployment compatibility |

Service verbs run before flag parsing:

| Command | What it does |
|---|---|
| `conveyord install --config <path> [--env-file <path>]` | Install and start the daemon as a user service. The env file (default `.env` beside the config) must be owner-readable, mode 0600 or stricter. |
| `conveyord uninstall` / `conveyord status` | Remove the service, or report `{installed, state, unit_path, stdout_log, stderr_log}` as JSON. |
| `conveyord version` | Print the release version. |

Startup requires `CONVEYOR_DATABASE_URL`, `CONVEYOR_API_TOKEN`, and
`CONVEYOR_LLM_API_KEY`, applies pending migrations, and creates the
organization and first operator on a fresh database. It refuses to start
against a database that a newer release already migrated, so an upgrade
replaces the binary before the database moves ahead of it.
