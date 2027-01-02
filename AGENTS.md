# Conveyor — agent notes

The factory's confirmed document corpus is the design authority: confirmed
Requirements and active DEC-n decisions served through the workspace API and
UI. System Designs in this workspace are retired. Rules that bind future work
live in active decisions, product behavior lives in confirmed requirements, and
implementation mechanics live in code with tests (DEC-336). Authority changes
only through propose-confirm revisions; decision supersession replaces the
retired amendment process (DEC-265). Product overview and Roadmap reference
documents are informative and never authority. Current and historical phase
status lives in the "Roadmap" reference document.

## Conventions

- Backend is Go everywhere: `net/http` + chi for the API and cobra for the CLI.
  Persistence is pgx + sqlc for the relational schema; the durable queue is
  the event log (`internal/eventlog`, driver `pglog`) through
  `internal/queue/logqueue`. Do not introduce another persistence or queue
  dependency.
- The whole `internal/store/postgres/db/` package is maintained by hand, as
  each backend's relational tables keep hand-maintained SQL bindings (DEC-267).
  `sqlc generate` cannot parse migration 035's `{{task_states}}` template
  before rendering, so PostgreSQL integration tests are the validation boundary
  for column and query changes. Only the PostgreSQL and SingleStore CI jobs run
  SQL, so schema and query changes need both green (DEC-319 rule 3).
- `cmd/conveyor-shim` and the sandbox execution plane are retired and deleted.
  Do not reintroduce them without confirmed corpus authority.
- Code comments give the reason for the code in plain English and hold no
  REQ-n, AC-n.m, or DEC-n ID. `// case: <ID>` test-case links stay allowed.
  The implementer names the served statements in the submission notes
  (`conveyor submit --notes` or `--notes-file`, or `submission_notes` on
  `submit_for_review`), not in the pull request description. The former
  specification-section citation convention is retired.
- `TODO(phase1)` was the blocking-gap marker; none may remain on the closed
  Phase 1 baseline. `TODO(phase1-followup)` marks accepted deferred work.
- Build/test: `make build`, `make vet`, `make fmt-check`, `make test`,
  `make validate`, `make test-integration`, and
  `make test-integration-singlestore-ci` are available locally for focused
  iteration and CI-failure diagnosis. `make test` is the ordinary local
  aggregate: Go tests plus web typecheck, Biome lint/format checking, and
  Playwright. Review evidence for these heavy gates — including the CI split of
  `make test` (`Go tests and web lint` and both `Playwright tests` shards) — is
  a green run of every `.github/workflows/ci.yml` job on the task pull request
  at the exact reviewed head (DEC-200), and repository test evidence follows
  DEC-319; the CI PostgreSQL service uses the CI-only
  `make test-integration-ci` entrypoint. Do not run full local `make test` (or
  the full Playwright suite), `make validate`, `make test-integration`, or
  `make test-integration-singlestore-ci` to satisfy review; locally, run
  targeted `go test` on touched packages plus `make fmt-check`, `make vet`, and
  `make build` (and touched Playwright specs plus required visual checks when
  `web/` changes), then open the pull request so CI runs the full matrix.
  Reviewers read each job's conclusion in the GitHub checks of the pull
  request at the reviewed head, so do not copy a CI job table into the pull
  request body. Record the CI run URL and any failed or repeated attempts on
  the head in the submission notes. With the merge gate off, Conveyor reads the
  approved head's check status before an automatic merge and holds it on a
  failed or pending check (DEC-200 rule 3). With the merge gate on, the
  operator decides, and no code path reads check status.
- Automated review bots (such as CodeRabbit): while CI runs, wait for any
  review-bot findings posted before CI finishes and address or answer them.
  Never sleep waiting out a review-bot rate-limit cooldown; if a review bot
  reports a rate limit on the head, record the rate limit in the submission
  notes and proceed to `conveyor submit` once CI is green.
- Run local validation in this repository only through the Make targets
  above. Never run raw `docker compose down` commands here: validation
  resources are removed by ID after their labels and project are rechecked
  (DEC-320).
- Local validation evidence (task scratch space, records for local-only
  acceptance gates such as `make test-validation-docker`, retained diagnostic
  runs, and validation resource recovery) follows
  [docs/validation-evidence.md](docs/validation-evidence.md).
- UI changes get a visual check wherever this repository's Playwright tests
  run. When a change under `web/` alters what a page shows, render each
  changed screen with a Playwright page that mocks the API, at 375 px wide and
  at a desktop width. Save the screenshots in the task scratch root's `tmp`
  child, `$CONVEYOR_TASK_CACHE/tmp`, which
  [docs/validation-evidence.md](docs/validation-evidence.md) defines ("Keep
  scratch data outside checkouts"), and open and inspect each one before
  submitting. Attach them to the task or upload them as a CI artifact, and
  link them from the pull request body; the uploaded copy is the record. Do
  not pass a screenshot as a retained `--reference` to
  `scripts/validation_evidence.py cleanup`, so the cleanup at the end of the
  claim removes it with the rest of the `tmp` child. Never commit screenshots.
- Playwright specs under `web/tests/` are smoke specs (DEC-319 rule 4). A
  spec file holds at most 20 tests that run in CI. Its tests cover the primary
  render of a surface, the main act a person takes there, and one failure or
  empty state. A test that skips
  unless `CONVEYOR_SCREENSHOT_DIR`, `CONVEYOR_VISUAL_CHECK_DIR`, or
  `CONVEYOR_REPORT_SCREENSHOTS` is set does not count toward the 20. A table
  of values runs inside one test, never as one test per value. A review
  finding can ask for a missing case of a rule. Answer it with a Go test or a
  one-test table, not with a new Playwright test per case.
- New and changed text in a skill wrapper, a playbook, the web dashboard
  interface, a task description, or a `conveyor` or `conveyord` message follows the
  `conveyor-plain-english` profile in
  [docs/playbooks/conveyor-plain-english.md](docs/playbooks/conveyor-plain-english.md)
  (DEC-291). A profile finding is advice. No gate, CI job, or validator fails
  on a profile finding alone.
- Code changes reach `main` only through a Conveyor task. Documentation-only
  changes may reach `main` without a Conveyor task. Documentation-only means
  `README` files, files under `docs/`, and `*.md` files outside `internal/`.
  The monitor still records drift when such a change touches a governed scope.
  An operator closes that drift as `conflict_resolved` only when the change
  alters no confirmed intent and no documented mechanism. Otherwise the
  operator uses another audited outcome. The monitor never closes this drift
  by itself. (Drift detection: `req-260811-228be6` REQ-4 and DEC-325.
  Audited closure: DEC-198.)

## Worktrees and branches

Task branch names are assignments, not pre-created refs. Immediately after
reading a work order, the implementing agent uses `conveyor checkout <task-id>`
to resolve a dedicated sibling worktree and performs every edit, test, commit,
and push there. Conveyor does not mutate the primary checkout or reset task
history. Workspace context is explicit across REST, CLI, MCP, dispatch, and
reconciliation; omission is compatible only for a singleton workspace.

## Local planning & filing

Planning documents (requirements, decisions, overviews) and task
filing can be driven from an operator-side agent session, the headless twin of
in-product planning. The canonical playbooks are
[docs/playbooks/conveyor-planning.md](docs/playbooks/conveyor-planning.md) and
[docs/playbooks/conveyor-task-filing.md](docs/playbooks/conveyor-task-filing.md);
`.claude/skills/` wraps them for Claude Code. This file, a regular `AGENTS.md`
with no `CLAUDE.md` beside it, is the repository's only guidance file; Claude
Code, Codex, and other AGENTS.md-convention tools read it.
Every push is a proposal — operators confirm; agents never perform
operator-only acts.

## Filing tasks for this repository

These rules extend the filing playbook for this repository. Put the technical
detail that they ask for in the execution plan, not in the task description:

- Standing boundary: each new edge kind ships in one change with projector +
  conformance across memory, PostgreSQL, and SingleStore + vocabulary
  lockstep + rebuild proof (DEC-324 rule 3). List it in the plan when the task
  touches edge kinds.
- Source boundaries: for web-only work, state in the plan that regenerating
  `internal/httpapi/dashboard` is expected build output of the web change
  under DEC-238. Never impose a blanket "no changes under `internal/**`"
  boundary; exclude unrelated internal source explicitly without excluding the
  generated dashboard bundle.

## Scope bars

- Memory-store scope is defined by DEC-9.
- Task priority, phase, assignment, queue-order, and hold-retirement scope is defined by DEC-247.

This repository maintains the Conveyor skill sources and keeps its guidance
in a regular `AGENTS.md` with no `CLAUDE.md`. Refresh its guidance directly in
the task worktree with
`conveyor --server 'https://conveyor.kidus.sh' --workspace 'conveyor' repo init --guidance-only`.
This preserves the source skill wrappers and creates no `CLAUDE.md`. Deliver
the updated guidance through the task's review lifecycle.
<!-- conveyor:repo-init owner=v1 version=v0.60.0 -->
## Conveyor factory work

Repository: `conveyor`. Base branch: `main`.
Server: `https://conveyor.kidus.sh`. Workspace: `conveyor`.
Select a native MCP connection whose endpoint matches this server and pass workspace `conveyor` on every call. MCP registration names vary by machine; registering MCP does not set CLI defaults.
CLI example: `conveyor --server 'https://conveyor.kidus.sh' --workspace 'conveyor' task list`.
Refresh this owned section and the project-scoped skills through ordinary task delivery with `conveyor --server 'https://conveyor.kidus.sh' --workspace 'conveyor' repo init`. To preserve maintained source skill wrappers, refresh only guidance with `conveyor --server 'https://conveyor.kidus.sh' --workspace 'conveyor' repo init --guidance-only`.
On connection failure, report the failed endpoint and missing context. Do not infer a replacement host from localhost defaults, SSH configuration, or release instructions.

The confirmed document corpus is the design authority: Requirements, System Design documents, and DEC-n decisions.
Changes are filed as tasks through Conveyor.
An agent edits only under a live claim in a task worktree resolved by `conveyor checkout <task-id>` inside the machine's configured worktree location, never on the base branch, and never in a separate clone made to get around uncommitted changes in the primary checkout.
Follow the `conveyor-plan` skill for planning, `conveyor-file-tasks` for filing tasks, and `conveyor-work` for task work.
This section and the project-scoped skills are versioned with the CLI. Re-run `conveyor repo init` after an upgrade to refresh both, or use `conveyor repo init --guidance-only` to preserve maintained source skill wrappers.
<!-- /conveyor:repo-init -->
