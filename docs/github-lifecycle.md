# GitHub lifecycle coordination

Phase 5.3 projects Conveyor's durable lifecycle onto GitHub without making
GitHub the source of truth (component-git-delivery).

## Issue on spec approval

Issue publication is a workspace setting, `issue_publication.enabled`, that is
off until an operator turns it on in the workspace settings General tab
(req-delivery-and-forge REQ-8; DEC-91). While it is off, an approval queues no
publication and Conveyor neither creates nor edits an issue for the task,
including a source issue; submission for review then waits for no issue
association. Turning it on publishes only for plans approved afterward, never
for a task approved earlier, including through restart reconciliation.
Turning it off ends a queued publication that has no issue as `skipped`, with a
`github_issue.publication_skipped` event and no GitHub write, and leaves
published issues unchanged. The rest of this section describes publication
while the setting is on.

Approving a spec transactionally records the approved version before Conveyor
queues one workspace-scoped GitHub publication intent. The issue contains the
exact approved specification, including its intent and acceptance criteria,
and an HTML task marker. The task detail, activity, requirements, and REST task
read models expose the publication state, repository, source provenance, issue
number, and URL.

For `github:<owner>/<repo>#<number>` intake, Conveyor validates that the source
repository matches the configured task repository, preserves the original
issue body, and appends or updates the approved-spec section on that issue.
Other tasks create a new issue. Before creating, the publisher exhaustively
pages the repository's issues in stable creation order and looks for the exact
task marker; it does not rely on GitHub's eventually indexed or capped search.
Immediately before the external create call, Conveyor durably advances the
create state from `not_started` to `reconciling`, increments the durable create
attempt count, and clears the reconciliation-miss count. If GitHub accepts
creation but Conveyor loses the acknowledgement, retries are initially
reconciliation-only: each one exhaustively checks every issue for the exact
marker. The first two no-marker passes cannot authorize another create. After
those two durable misses establish a bounded no-marker window, exactly one new
create attempt is authorized and the miss counter resets. This also recovers when
the original command genuinely failed before GitHub created anything, without
turning every retry into a possible duplicate. Finding the marker advances the
state to `confirmed` and clears the misses. The queue's bounded attempts expose a
durable failure if the remote issue does not converge in time, and startup
reconciliation resumes the same durable state machine safely.

Publication failures are visible as `github_issue.publication_retry` or
`github_issue.publication_failed` events. Startup reconciliation recreates a
missing approval outbox record and re-enqueues unfinished publications in the
same workspace. Operators should fix GitHub authentication or repository
configuration and allow reconciliation to retry; they should not create a
second issue manually.

## PR at submit

The executing machine commits, pushes, and opens or reuses the task pull
request with its local GitHub credential. At submission, Conveyor reads that
pull request with the workspace GitHub App, verifies its pushed head and base,
and records the association. The body includes `Closes #N`; a successful merge
closes the associated issue.

## Merge from Conveyor or GitHub

Conveyor merges use the workspace GitHub App installation token. The merge
commit includes `Approved-by: <display name> <email>` for the approving
operator, whose user ID and display name appear in the merge event. The
server stores no personal or workspace GitHub token.

If GitHub already merged the pull request, Conveyor records an observed merge
with its GitHub actor and merge commit SHA. The monitor also reconciles an
approved task merged on GitHub when its repository, pull request, recorded
lineage, and approved head match. That observation completes the task without
filing an external-merge occurrence. Unapproved, mismatched, or changed-head
merges remain outside the approved pipeline.

### Merged branch deletion

The workspace setting `delete_merged_task_branch` turns on branch deletion
after a merge. It is off when the workspace never set it. When it is on and
Conveyor records `merge.confirmed`, whether from an automatic merge or an
operator's merge at the merge gate, Conveyor deletes the task branch on GitHub
with the workspace GitHub App. A branch that GitHub already deleted counts as
deleted.

Conveyor never deletes these branches:

- a branch equal to the base branch of any configured repository of the
  workspace;
- a branch equal to the `branch` of any crate of the workspace, open or
  closed.

Conveyor records one event for each merge it confirms while the setting is on:

- `merge.branch_deleted` when GitHub deleted the branch;
- `merge.branch_delete_skipped` with `reason` `base_branch` or `crate_branch`
  when the branch is exempt, or `crate_lookup_failed` when Conveyor could not
  read the crate branches; a failed lookup deletes nothing;
- `merge.branch_delete_failed` with `forge_error_category` when GitHub refused
  the deletion or could not be reached.

Each event names the repository, pull request, branch, and merge commit SHA. A
failed or skipped deletion never rolls back or blocks the merge, and Conveyor
does not retry it. A merge that Conveyor only observes on GitHub
(`merge.reconciled`) deletes no branch.

GitHub's own repository setting "Automatically delete head branches"
(`delete_branch_on_merge`) deletes the head branch of every merged pull
request, whatever Conveyor decides. A repository that uses crate branches must
turn that GitHub setting off. Otherwise GitHub deletes a crate branch when a
pull request from the crate branch into the base branch merges.

## Review trail and resolutions

Each reviewed commit receives one idempotent aggregate `Conveyor / Code review`
commit status. It remains pending until the round completes, then reports
unanimous approval or requested changes. The factory PR comment is a
deterministic aggregate of all single-review or panel-seat verdicts. Each entry
identifies its review round, seat/work order, verdict, reason, and feedback.
Requested changes remain in the history and are labelled `unresolved`,
`resolved`, or `superseded` as later rounds arrive; a retry updates the same
status/comment instead of duplicating it.

The durable `review_work_order_id` identifies a publication. Review round and
seat describe its lifecycle context; row and event timestamps never suppress
its required comment. An eligible publication reaches `published` only after
both projections succeed and the comment upsert returns a nonzero
`comment_id`. Startup reconciliation and queue retries rebuild both projections
from durable events and converge on the same task-marked comment. Reconciliation
also reopens legacy `published` rows whose required comment ID is zero and
re-enqueues that same publication identity.

The durable Conveyor review state is authoritative. GitHub is the auditable
projection and can be rebuilt after partial forge failures. Repository slugs,
issue associations, and publication jobs are always checked in explicit
workspace scope.

PostgreSQL-backed worker coverage reproduces the production transaction/event
ordering and verifies single-seat and panel publication, retry/reconciliation
idempotency, requested-changes-to-approval resolution history, and preservation
of internal state when GitHub fails. Categorizing those failures under the
forge error taxonomy (component-git-delivery) remains the non-overlapping responsibility of parked task
`260728-c0f858`.

## Deployment reports

The workspace GitHub App receives deployment reports for
[production feedback](production-feedback.md#deployment-reports-from-github)
(DEC-149(5)). Two settings on GitHub admit them:

- The repository permission **Deployments** with read access.
- The `deployment_status` webhook event.

A GitHub App that Conveyor creates from workspace settings asks for both. Its
manifest adds `deployments: read` to `default_permissions` and
`deployment_status` to `default_events`. Conveyor changes no other permission
or event for this, and it never changes the access of an App by itself.

An App connected before this change keeps its old access. Its owner on GitHub
adds the access in three steps:

1. In the App's settings, under **Permissions & events**, set the repository
   permission **Deployments** to **Read-only**.
2. On the same page, under **Subscribe to events**, select
   **Deployment status**, and save the changes.
3. Approve the new permission on each installation of the App. GitHub asks the
   account that installed the App to accept the change.

`GET /v1/workspaces/{workspace}/github-app` states the result in
`deployment_reports`. Conveyor takes the access from the permissions that GitHub
grants the installation token. It takes the events from the signed
`installation` messages that GitHub sends to the webhook receiver. It reads
neither from the manifest, and it never uses the App key to read the
installation:

| Value | Meaning |
| --- | --- |
| `on` | The installation grants read access to deployments and subscribes to `deployment_status`. Write access to deployments also counts |
| `event_unknown` | The installation has access to deployments, but Conveyor has not yet seen which events it sends. The dashboard shows "not confirmed" |
| `missing_permission` | The installation has no access to deployments. It subscribes to the event, or Conveyor has not yet seen which events it sends |
| `missing_event` | The installation has access to deployments, but it does not subscribe to the event |
| `missing_permission_and_event` | The installation has neither |

Conveyor has seen the events when a signed message for the recorded installation
lists them. It keeps a message that arrives before setup finishes, and it uses
that message only after setup records the same installation. When you accept new
permissions for the App on GitHub, GitHub sends an installation message with the
action new_permissions_accepted. See [GitHub's
guidance](https://docs.github.com/en/apps/creating-github-apps/about-creating-github-apps/best-practices-for-creating-a-github-app).

The field is left out when the workspace has no installation. A missing access
or event is status data, not an error, and every other part of the status read
stays the same. A refused installation token answers as a failed coverage read
does. A workspace whose App lacks either setting receives no deployment
report, and nothing else changes.

A deployment report creates no task, changes no task, and raises no task or
Inbox notice.

## Explicit boundary

Phase 5.3 does not create a PR before `submit_for_review`, does not create draft
PRs on first push, and adds no push-event matching, draft-to-ready transition,
or orphan-draft cleanup. Phase 5.4 now extends the existing PR body
reconciliation with one credential-free verification-evidence metadata section;
it does not publish private artifact URLs or make GitHub the artifact store.

## Starting over

Starting over a task queues a durable follow-up to close its open pull request with one comment naming the successor task, successor branch, and restart reason. The comment and closure use the workspace GitHub App; the retired task records `forge_author_class: workspace` and the restarting operator separately. Conveyor keeps the retired branch. Missing, closed, or merged pull requests require no write. The publication reconciles uncertain writes before retrying and stops after five attempts; task JSON and activity record the PR details, outcome, and forge error category. A missing App or repository permission requires connecting or repairing the App in workspace settings. A forge failure never rolls back the restart or changes the successor.
