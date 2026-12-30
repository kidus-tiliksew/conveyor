# Executing verification kits and ordinary checks

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

Use this playbook under a live `verify` claim. Follow the delivered contract,
approved plan and pinned authority. Implementation ends at submission; review
assesses sealed evidence. A successful kit supplies evidence and never grants
acceptance or operator approval.

Authority: `req-verification-kits` REQ-8/AC-8.1 and REQ-8/AC-8.4;
`component-verification-service` (contexts, obligations, coverage, operations,
outcomes and sealing), `component-verification-kit-contract` (discovery and
selection), `component-verification-runner` (execution authority, toolchain
and preflight) and `component-verification-evidence` (typed evidence); DEC-53,
DEC-40 and DEC-43. The `conveyor-kit` skill covers the full authoring
contract. This playbook describes the shipped CLI and MCP protocol, including
ordinary checks when no kit is selected. A live verify claim is the server
authority to start attempts, submit evidence and uploads, report outcomes and
reconcile operations. Local configuration on the verifier host supplies only
the external targets and credentials that an exercise declares. No operator
grant exists (`req-verification-kits` REQ-3/AC-3.2, REQ-7/AC-7.3 and
REQ-8/AC-8.2; DEC-175; `component-verification-runner` "Execution authority").

## Establish the exact context

1. Call `list_work_orders` in the task's workspace and select the claimable
   pending `verify` order whose `task_id` matches the task. Create a fresh
   session ID and secret client token, then call `claim_work_order` for that
   exact order with `agent` and `model` as
   [Claim identity and usage](#claim-identity-and-usage) describes. A failed or
   declined claim is a stop condition.
2. Set `lease_seconds` on the claim to cover the longest expected step, up to
   the 3600-second maximum. Call `renew_work_order` with the same
   `lease_seconds` at each progress milestone and before any step that may
   outlast one third of the remaining lease, such as a kit run. This is the
   cadence `conveyor-work` states. Renewal never extends the fixed execution
   deadline. If renewal fails or the server no longer reports
   the order claimed by this session, stop.

   Also call `report_progress` at least once in each progress report interval
   while the claim is live. This is the report rule `conveyor-work` states:
   - Read the interval from `progress_report_interval_seconds` in
     `get_work_order`. Use 10 minutes when the field is absent. When the
     field is 0, no interval applies.
   - The milestone reports count toward the interval.
   - In every report except the closing summary, state what you did since
     your previous report and what you do next. When no step finished, name
     what the session waits for and how far that has got.
   - When the runner refuses a subject before start, name that subject and
     the operator act in your next report, as
     [Refusal before start](#refusal-before-start) describes.
   - Before a kit run that can run longer than the interval, report first.
     Run `conveyor kit verify` in the background, or wait on it with a timeout
     that you repeat. Report at each return with the exercises that finished.
   - Follow the closing summary rule in `conveyor-work` immediately before
     `submit_verification`.
   - The rule ends with the claim. A submitted or released order needs no
     report.
3. Run `conveyor checkout <task-id>` and use the dedicated worktree it prints
   for every step below.
4. Fetch `get_work_order` with the exact workspace, order and session. Resolve
   relevant artifacts and renew the lease as step 2 describes. Only a task
   whose frozen `verify_stage` policy is enabled enters this stage. Do not add
   verification obligations to tasks whose policy keeps the implement-to-review
   route.
5. Use the dedicated task worktree on its attached task branch. Verify clean
   Git status, submitted HEAD and repository identity. Do not detach HEAD,
   edit or commit implementation files, move the branch or write output into
   checkout inputs.
6. Call `prepare_verification` with an idempotent `request_key`, or inspect an
   existing context with `get_verification_context`. Read exact revisions,
   pins, discovery, selected/excluded kits, reasons, obligations, operations
   and attempts. The server reads the manifest and kit tree from
   the exact forge revision. Never substitute local discovery for that receipt.
7. Call `get_evidence_schemas` for current payload and provenance schemas.
   Register ordinary obligations and build coverage before execution. Read
   the operator-selected local configuration file. Check that it supplies each
   external target and credential that a selected subject declares, as
   [Permission admission and invocation](#permission-admission-and-invocation)
   describes. Do not wait for an operator grant. None exists, and the live
   claim admits the start.
8. Call `refresh_work_order_context` before you execute anything and again
   before you seal. Follow [Late task context](#late-task-context) when it
   reports `comparison_status: authority_diverged`.

The runner needs `CONVEYOR_WORK_ORDER_ID`, `CONVEYOR_SESSION_ID`,
`CONVEYOR_CLIENT_TOKEN` and explicit workspace context. No launcher provides
them (DEC-97(1)): the verifier supplies the work order ID,
session ID and client token it passed to `claim_work_order` as environment
assignments on the single command that runs `conveyor kit verify`, never as
flags or exported shell state. That command is the only one that carries the
token. Keep the token out of argv, logs, files and children. Use the
configured server; a connection failure does not authorize guessing another
endpoint.

### Late task context

The claim pins the task's served requirements and System Designs. A
requirement that the operator attaches after the claim stays outside those
pins until a later claim. The refresh then reports
`comparison_status: authority_diverged`, and each differing document appears
in `authority_divergence` with its pinned and live versions
(`component-context-freshness`).

When a diverged document decides kit selection, re-pin before you seal. One
example is a kit excluded with `pin_not_authoritative` on a requirement the
task now serves. A kit selected with a `pin_version_drift` warning pins an
older version of a document the order holds: it is eligible and needs no
re-pin, so report the warning in your result instead of releasing for it.

1. Do not seal `feedback` or `operator_action_required` for it. Any sealed
   context, a checkpoint included, binds the order's current pins.
2. Release the order with `release_work_order`, even after a context exists.
   Give a plain reason. Do not send a checkpoint or a decision request.
3. Start the reason with a plain sentence that states what happened and what
   happens next. Name each diverged document and both versions in a later
   sentence.
4. The factory recovers a plain release by itself after a delay, up to its
   retry limit (`feature-stops-clear-themselves` change 4). The order clock
   sets the first recovery 1 minute after its first tick that finds the
   release. Later recoveries wait 5, 25, and then 60 minutes.
5. While the recovery waits, the next step says "No one can claim this order
   yet. Conveyor waits before it recovers a plain release." When a recovery is
   set, it says "Conveyor will retry this automatically. The next retry is
   attempt N."
6. At the retry limit, the next step says "Automatic recovery is exhausted."
   and the order keeps your release reason. An operator then recovers the
   order.
7. After a recovery, the next claim pins the task's current authority and
   prepares a new context (`component-work-orders`). That re-pin does not
   happen while an unresolved operation or an unconsumed recovery
   authorization of the order binds the current pins.

A divergence that changes no kit's eligibility needs no release.

## Claim identity and usage

A verifier that claims its own order, including one a self-claimed
implementation session starts, names itself in `claim_work_order`
(req-agent-skills AC-3.2):

- `agent` always names the harness running the session: `claude-code`,
  `codex`, `opencode`, `cursor`, or the harness's own name for itself.
- `model` is the concrete model ID when the session knows it from its own
  runtime, for example `claude-opus-5-5`.
- When the harness selects the model and does not expose it, as Cursor Auto
  does, `model` carries the harness's reported value verbatim, for example
  `auto`. The session never guesses a model ID and never derives one from a
  configured tier, a dashboard logo, or another session's claim.

When the harness exposes token counts, call `report_usage` with the cumulative
`tokens_in` and `tokens_out` for the verify order at natural checkpoints and
immediately before `submit_verification` or `release_work_order`. Each report
replaces the order's previous figures and needs both totals. Also report
`cache_read_tokens`, `cache_write_tokens`, `cost_usd`, and the resolved `model`
when the harness exposes them. Omit one of these optional values when you do not
know it, and never send an unknown cost as zero (req-usage-telemetry AC-2.1,
AC-2.4). The same session can still report
after `submit_verification` completes the order, with `report_usage` or
`conveyor order report-usage`.
Leave `source` unset or `self_reported`; the server refuses the retired `worker_fallback` value.
A session without figures skips the call and invents none. Missing usage never
delays or blocks a verification submission (DEC-1).

## Manifest and selection checks

The manifest lives at `.conveyor/kits/manifest.yaml` and declares
`schema_version` 1 or 2. Schema 2 is schema 1 plus descriptions: every kit and
exercise declares `description`, and every `required_assertions` entry is a
mapping of exactly `id` and `description`. Under schema 1, a `description` key
or a mapping-form assertion is an invalid entry. Assertion results and
required-assertion checks key on the assertion ID alone under both schemas.
The `conveyor-kit` skill carries the full field contract
(`component-verification-kit-contract`).

All declared requirement/design pins must match the authoritative context by
kind, ID and immutable version; extra context pins are allowed. No pins or a
mismatch excludes a valid kit. Invalid manifests or unavailable kit content
block complete success, and only success: the same context can still seal
`feedback` or `operator_action_required`, as
[When no kit is eligible](#when-no-kit-is-eligible) shows. `no_manifest` and
`no_selected_kits` describe discovery, not acceptance or a waiver of ordinary
checks. A malformed manifest's diagnostics appear in the selection receipt as
`discovery.<repository>.<field path>` with the manifest path, kit and exercise
in the message, for example
`discovery.example-service.manifest.kits[0].exercises[2].supports[0]`. The runner checks the local
kit digest against the server receipt before launching it
(`component-verification-kit-contract`).

## Register ordinary obligations and coverage

Call `register_verification_obligation` with `context_id`, a stable
`obligation_id`, `description`, `sources` and `contract`. Each source contains
`document_id`, `version`, and `section_id`. For a plan citation, use
`document_id: approved_plan`, its approved version, and an actual section or
criterion text from that plan. Governing citations must resolve in the pinned
documents. Free-text claims do not create authority.

The contract uses exercise fields, including positive timeout, permissions,
inputs, required assertion IDs, operations and replay policy. Ordinary output
types must be unique and have positive `minimum_items`. A non-executable check
uses `kind: observation`, an `observation_procedure` on the registration
request, and declared evidence outputs. The shipped CLI waits for those
outputs; it cannot run an argv-free `interactive` contract. Use an executable
interactive contract when the CLI must launch an interaction tool. Without a
demonstrated replay basis, ordinary checks default to `operator_action_required`.
Registration returns the immutable obligation identity and contract digest.

Declare required assertions only for evidence that someone sends while the
attempt runs:

- A plain script, such as `go test ./pkg/...`, registers
  `required_assertions: []` and `execution_report` as its only evidence
  output. It succeeds on exit zero.
- Declare a required assertion only when the exercise itself sends
  `assertion_result` through `CONVEYOR_KIT_OPERATIONS`, or when you submit it
  while the attempt is running.
- The runner creates the `execution_report` after the child exits. An
  assertion that a child sends therefore cites evidence the child sent first,
  never the execution report.
- Exit zero proves only exit zero. A claim such as "no test was skipped"
  needs an assertion from something that inspected the output.

Write the coverage JSON outside the checkout. It contains:

| Field | Content |
| --- | --- |
| `obligation_ids` | Explicit list of all registered ordinary obligation IDs, including `[]` if none apply. |
| `justification` | Explanation of the scope and why the selected checks cover it. |
| `sources` | Source mappings with `source: {document_id, version, section_id}`, `disposition`, `explanation` and `subjects`. |

A `covered` mapping has one or more exact subjects copied from the server
context. A `not_applicable` mapping has `subjects: []` and an explanation.
`sources`, `obligation_ids` and each mapping's `subjects` are required lists:
send `[]`, never `null` or an omitted field. Every source resolves like an
obligation citation. A governing pin source names a `section_id`. Use a
statement or acceptance criterion ID of the served requirement version. For a
design, copy `section_id` from the outline of the served version. A full
heading of that version also resolves. Do not copy a truncated heading. Do
not use a phrase from the body. When the task has an approved
plan, include an `approved_plan` source at its version.
Every selected kit subject and registered ordinary subject must be covered;
every governing pin needs a source mapping. Map the approved plan's done
criteria and verification instructions too. Ordinary subjects contain
`kind: ordinary`, `obligation_id` and `contract_digest`. Kit subjects contain
the selected identity and digest; do not reconstruct them from display labels.

The first attempt start records coverage. Later registration can extend it,
but completion cannot drop an existing source or check and must submit the
recorded coverage. If no checks apply, supply an explicit empty-set assessment
with source dispositions and scope justification. Manifest absence alone is
insufficient. The reviewer judges the adequacy of this interpretation under
DEC-53; mechanical coverage validation does not infer all governing prose.

## Permission admission and invocation

The live verify claim admits execution. No operator grant exists, and no
grant wait comes before a start (DEC-175(2)). At each start, the store
checks the live claim and the registered subject of the unsealed context. It
also checks that each action fits a slot of the frozen contract, and that a
local action covers each external target or credential action
(`component-verification-service` invariant 18). The retry gate in
[Reconciliation, retries and UI](#reconciliation-retries-and-ui) still applies
to a later attempt. Preparation, queued orders and manifests confer no
permission.

An exercise needs a local `kit_permissions` record only for an external target
or a credential that it declares (`component-verification-runner` invariant 13):

| The exercise declares | Local `kit_permissions` record |
| --- | --- |
| No action | None |
| `filesystem_read` or `filesystem_write` with a kit-relative path | None. The runner resolves the path inside the kit root. |
| `operator_interaction`, or the `interactive` or `hybrid` kind | None. The action has no target. The exercise still needs the operator interaction. |
| `network`, `container_use` or `database` | One target for the binding |
| A `credential` prerequisite or a required sensitive input | One `CONVEYOR_KIT_SECRET_*` handle for the binding |

An exercise without an external target or credential starts with an empty
local action list. An optional sensitive input without a record stays absent.

Local `kit_permissions` records identify `server`, `workspace`, `repository`,
`binding` and an explicit `actions` list. The runner uses the records whose
server, workspace and repository match the task. Each action holds `kind`,
`binding` and `target`, and its binding must equal the record's binding. The
target is an exact HTTP origin for `network` and a handle name for
`credential`. It is `docker-id:<full container ID>` for `container_use`, and
`postgres://<loopback IP>:<port>` or `mysql://<loopback IP>:<port>` for
`database`. A record names a credential handle, never its value. Keep secret
values out of the records, the `--inputs` JSON and evidence. The CLI refuses to
load a configuration file that holds an invalid record. Only the operator
edits `kit_permissions`.
Never add or widen a record on the operator's behalf.

Local `kit_permissions` records are honored only from operator-selected
configuration: the file named by `--config`, by `CONVEYOR_CONFIG`, or the user
default, resolving outside the verified checkout and its Git common directory
after symlinks. Records in a working-directory `conveyor.yaml`, in a file
inside the checkout, or behind a symlink into it are refused with
`kit_permissions_untrusted_source` before any attempt starts. The refusal
applies to each subject, also to a subject that needs no record. Treat that as
an admission refusal: the remedy moves the records to operator configuration
outside the checkout. Never copy records into the checkout yourself.

A bound container needs a local `container_use` record and, for its database
server, a `database` record on the same binding:

```yaml
kit_permissions:
  - server: https://conveyor.example
    workspace: demo
    repository: example-service
    binding: supabase-db
    actions:
      - {kind: container_use, binding: supabase-db, target: "docker-id:<full container ID>"}
      - {kind: database, binding: supabase-db, target: "postgres://127.0.0.1:<port>"}
```

A `container_use` or `database` target names an existing container or
database server that the operator starts and reserves before the run, such as
a local Supabase stack. Starting the stack, and any check that it is reserved
for this run, is the operator's act outside Conveyor. Conveyor never creates,
starts, stops or removes a container. For a local Supabase stack, the operator
binds the database container by its full ID, so the kit runs `psql` through
`docker exec`. The operator adds a `database` action for its loopback port on
the same binding, and binds the HTTP API as a `network` binding.

The child receives the container ID, without its `docker-id:` prefix, as
`CONVEYOR_KIT_BOUND_CONTAINER_<UPPERCASE_BINDING>`, the database target as
`CONVEYOR_KIT_BINDING_<UPPERCASE_BINDING>`, and the Docker endpoint as
`DOCKER_HOST`. These bindings cover the whole container and the whole server:
a `container_use` binding admits any command inside the container, including a
database superuser session, and a `database` binding admits every database and
login on that server that the kit's credentials allow. Conveyor cannot narrow
either one to a database, schema or table. Admission does not confine the
kit's code (`component-verification-runner` invariant 35).

The manifest supplies no target and no credential. A missing local binding,
credential or host prerequisite refuses the subject before start, as
[Refusal before start](#refusal-before-start) describes. Interaction that a
running attempt still needs requires a truthful blocked/waiting report
identifying the needed operator act. Never approve access or supply an ambient
factory/forge credential. Sensitive inputs use approved `CONVEYOR_KIT_SECRET_*`
handles. The runner rejects them in the safe inputs file. Permission admission
does not sandbox arbitrary code. Execute only in an operator-authorized
environment that enforces the required restrictions
(`component-verification-runner`).

### Refusal before start

The runner refuses a subject before start when host configuration is missing
or invalid (`component-verification-runner` invariants 31 and 32). The causes
are:

- `kit_permissions` from an untrusted source
  (`kit_permissions_untrusted_source`).
- A missing or ambiguous local binding, such as
  `missing local kit_permissions binding for network binding api`.
- A missing credential handle or value, or no binding for a required
  sensitive input.
- A local action that does not cover a declared action.
- A failed host preflight, such as `toolchain preflight refused` or
  `bound container check refused`.

These texts are runner diagnostics, not server codes. For each refused
subject, the runner sends a `report_progress` message that starts with
`Verification blocked for`. It starts no attempt for that subject and continues
with the other subjects. At the end, it lists the refused subjects, prints the
`submit_verification` checkpoint guidance and exits nonzero. The guidance
names the operator act. The operator corrects the item in operator-selected
configuration outside the checkout on the verifier host. Then the operator
recovers the verify order with `conveyor order recover`.

A refusal before start is not a blocked or waiting attempt. A blocked or
waiting attempt started and then ended in that state through
`report_verification_outcome`. Both map to `operator_action_required`, as
[Stage outcome mapping](#stage-outcome-mapping) shows. An invalid contract
declaration and claim loss are not refusals before start. They end the command
at that subject.

If preparation fails after the attempt starts, the runner reports `blocked`.
No child starts, and earlier unresolved operations remain available for reconciliation.
Submit `operator_action_required`.
The server records `attempt_blocked` and, when an unresolved operation exists, `operation_unresolved`.
For `verification_operation_resources_changed`, use the original resources or new revisions.
For `verification_operation_held_by_another_task`, follow the refusal's recovery steps for the named task and verify order.
After the holder's operation is reconciled, recover this verify order.
If the runner reports that it could not confirm authority, it does not report an outcome.

After a refusal before start:

1. In your next `report_progress`, name each refused subject and the operator
   act. Name a kit subject `kit:<kit-id>/<exercise-id>`, with a slash, and an
   ordinary subject `ordinary:<obligation-id>`. `--inputs` keys use
   `kit:<kit-id>:<exercise-id>`, with a colon, as
   [Toolchain environment and preflight](#toolchain-environment-and-preflight)
   shows.
2. Do not wait for the operator to correct the host. The checkpoint gives
   that act to the operator.
3. Submit `operator_action_required` with the `context_id`, the registered
   coverage including the unstarted subject, `feedback` and
   `required_action`, as [Stage outcome mapping](#stage-outcome-mapping)
   shows.

For example, the host has no `network` target for the binding `api`. The
runner refuses the subject before start, and the verifier submits the
checkpoint. The operator sets the `api` target in the local `kit_permissions`
outside the checkout, then recovers the verify order. The next verifier claim
prepares a new context. The server records the unstarted subject as an
`admission_refused` ground, verifier-reported and not server-verified.

## Toolchain environment and preflight

Verification children use the default toolchain unless the local execution
configuration has a `verification_toolchains` record for the exact server,
workspace and repository (`component-verification-runner`). The default is
`PATH=/usr/local/bin:/usr/bin:/bin`, `LANG=C.UTF-8`, and an attempt-private
`HOME` and `TMPDIR`. Repository content, workspace or task policy, and the
parent environment cannot select, create or widen a record.

Records are honored only from operator-selected configuration: the file named
by `--config`, by `CONVEYOR_CONFIG`, or the user default, located outside the
verified checkout. A working-directory `conveyor.yaml` keeps its existing
precedence for other settings, but a matching `verification_toolchains` record
in it, or in any configuration file inside the checkout, is refused with
`toolchain preflight refused` before any attempt starts. The remedy moves the
record to operator configuration outside the checkout.

```yaml
verification_toolchains:
  - server: https://conveyor.example
    workspace: demo
    repository: example-service
    search_paths: [/opt/homebrew/bin, /Users/operator/go/bin, /usr/local/bin, /usr/bin, /bin]
    home: /Users/operator          # optional; omit to keep the private HOME
    settings:                      # optional; only these keys are accepted
      GOPATH: /Users/operator/go
      GOMODCACHE: /Users/operator/go/pkg/mod
      GOCACHE: /Users/operator/Library/Caches/go-build
```

For an exercise with a bound container, preflight also reads each bound
container's Docker record with `docker container inspect` and the bound ID,
before any attempt starts (`component-verification-runner` invariant 41). It
refuses with `bound container check refused`, naming the binding, the ID and
the failed check, when Docker has no container with that ID, the record
carries another ID, the container is not running, a bound database port is
not published on the bound loopback address, or the read itself fails. The
remedy is to start the container, or to set the `container_use` target in the
local `kit_permissions` record to the full ID of the container that replaced
it. This check catches a stale container ID or a stopped stack. It is not a
sandbox and adds nothing to a binding.

The Docker endpoint is the default socket `unix:///var/run/docker.sock`. For
another local socket, set `DOCKER_HOST` in the `settings` of the
`verification_toolchains` record. Only a Unix socket on the verifying machine
is accepted; a remote daemon or a Docker context is not supported. The runner
delivers the endpoint to the child as `DOCKER_HOST` (invariant 42).

A record replaces `PATH` with `search_paths` in order. The closed setting keys
are `DOCKER_HOST`, `GOPATH`, `GOROOT`, `GOENV`, `GOCACHE`, `GOMODCACHE`,
`XDG_CONFIG_HOME`, `XDG_CACHE_HOME` and `npm_config_cache`. The section holds
at most 32 records; a record holds at most 32 search paths; each path is at
most 4096 bytes. Values are literal absolute paths: `$` variables, a leading
`~`, relative paths, empty `GOPATH` list elements, control characters and a
`:` inside one search directory are refused at load. `GOENV` also accepts
`off`, and `DOCKER_HOST` takes `unix://` followed by an absolute socket path.
Two records
for one scope are refused. Values equal to a parent factory, forge or session
credential, or to an approved `CONVEYOR_KIT_SECRET_*` value, are refused
without echoing the value. The runner never discovers package-manager
prefixes, sources shell startup files, installs tools or copies user
configuration. Only the operator edits this section; never add or widen a
record on the operator's behalf.

Before `start_verification_attempt` and before any operation registration,
the runner preflights each subject. It resolves the entrypoint, every
`executable` prerequisite and a requested UI entrypoint through the snapshot.
For a configured record it also checks the search directories, `home`,
`GOROOT`, the `GOENV` file and `XDG_CONFIG_HOME`, and each configured cache
location that already exists. It fingerprints the `GOENV` file's content and
file identity and the resolved identity of `home`, `GOROOT` and
`XDG_CONFIG_HOME`; a `GOENV` file containing a credential value or credential
pattern is refused, because credentials travel only through approved
`CONVEYOR_KIT_SECRET_*` handles. A failure prints `toolchain preflight refused`
with the subject, the failed prerequisite or configuration field, the search
path and the `verification_toolchains` remedy. It starts no attempt, registers
no operation, launches no child and reports no execution. Report that
diagnostic and the operator act it names. It is the runner's admission refusal
for that subject, as [Refusal before start](#refusal-before-start) describes
(`component-verification-runner` invariant 31). A tool or fingerprinted
configured location that changes after preflight or during execution blocks
the attempt through the existing outcome path.

A configured `home` exposes operator-approved tool configuration and can make
caches shared between runs. A configured directory is neither a filesystem or
network binding nor a sandbox. The runner never creates or cleans shared `HOME`
or cache directories.

Run from the dedicated worktree, substituting the actual context and paths:

```sh
conveyor --server '<server>' --workspace '<workspace>' kit verify '<task-id>' \
  --context-id '<context-id>' --config '<local-config>' \
  --coverage '<outside-checkout>/coverage.json' \
  --inputs '<outside-checkout>/inputs.json' \
  --attempt-root '<private-outside-checkout-directory>'
```

Omit `--inputs` when there are no supplied inputs. Its JSON maps
`kit:<kit-id>:<exercise-id>` or `ordinary:<obligation-id>` to safe input values.
Omit `--attempt-root` to use the task cache's `verification/<context-id>`
directory. The directory must be private and outside both task and primary
checkout inputs. Keep task caches on disk-backed storage and remove disposable
data only after preserving required evidence and completing the claim.

Each control-plane call the runner makes is bounded by a transport ceiling,
30 s by default. Server processing alone can take several seconds, and a
remote deployment adds network time, so a slow server lengthens a call instead
of failing it. Raise the ceiling for a slow or distant server with
`--rpc-timeout`, for example `--rpc-timeout 60s`; accepted values run from
`1s` to `10m`, and any other value refuses before the runner calls the server.
The claim still bounds every call: renewals and context reads end at the
lease or the execution deadline, whichever comes first. When the runner itself
is interrupted, its remaining outcome report gets a short 5 s bound so child
teardown never waits on the server (`component-verification-runner`).

By default the runner runs one subject at a time. Pass `--parallel N`, from
1 to 8, to run up to N kit exercises and ordinary obligations at once under the
same claim; any other value refuses before the runner calls the server.
`--ui` runs one exercise at a time, so `--ui` with `--parallel` above 1 refuses.
Exercises that declare `run_isolated: true` run after every other subject has
reported, one at a time. Each attempt keeps its own inputs, sensitive values,
evidence channel and attempt directory, and output lines never interleave.
The first failed exercise stops new starts: subjects already running report
their own outcomes, and queued subjects print `not started after an earlier
failure`. A lost or expired claim, SIGINT or SIGTERM stops every running child
at once, and no outcome is reported after a claim loss. Use `--parallel` only
when the selected exercises can share the host without interfering; mark the
ones that cannot with `run_isolated`.

Without `--context-id`, the CLI prepares the current claim's context. Without
`--coverage`, it prints that context and exits with a request to register
ordinary obligations. This is preparation, not a completed run. Reuse that
context after setup. The shipped CLI accepts exactly one revision for the task
repository. If the context requires additional repositories, report the scope
limitation rather than claim those repositories were executed.

The runner executes selected kit exercises, then covered ordinary obligations.
It checks HEAD and cleanliness before and during execution, supervises process
groups, limits runtime by the exercise and claim deadlines, and stops on claim
loss or cancellation. Children receive the resolved toolchain
environment, the local bindings, JSON `CONVEYOR_KIT_INPUTS`, and a private
`CONVEYOR_KIT_ATTEMPT_DIR`. Each child environment key is unique; a collision
with a toolchain or runner key is refused. Evidence environment attributes
record the toolchain scope and search path, the `HOME` mode, fingerprints of
`home` and setting values, the `GOENV` content digest
(`toolchain_config_GOENV_sha256`), the child environment key names, and the
resolved entrypoint, prerequisite and UI paths with SHA-256 digests. The runner
checks those identities and configured locations again after execution and
records `toolchain_after` as `unchanged` or `changed`. No credential value or
credential hash is recorded. Configured directory contents
(`toolchain_directory_contents`), transitive dependencies and
deployment/external state stay `unknown`.

## Evidence and success

| Type | Required basis |
| --- | --- |
| `api_exchange` | Sanitized request/response details, times, status or transport error. |
| `state_observation` | Target, method, capture time and observed value or artifact. |
| `assertion_result` | Assertion ID, expected/actual summaries, pass/fail/unknown and supporting references. |
| `execution_report` | Argv/tool/runtime, start/end, exit/timeout/cancellation and output hashes/truncation. |
| `visual_capture` | Authorized image/video artifact, verified media, capture tool, target and time. |
| `operator_observation` | Authenticated operator fact, time and supporting references. |

Keep observed tool results separate from an agent's assertions about them.
Keep authenticated operator observations separate from both. Capturing actor
and submitting actor are distinct provenance fields. The runner's tool label
does not let an agent claim authenticated human identity or change
self-reported attribution. No evidence type, passing assertion, process exit
or kit result grants acceptance or operator approval (REQ-8/AC-8.4).

The server binds evidence to context, run, subject, revisions and governing
pins. Capture time is UTC and remains separate from server receipt time.
Include safe inputs and environment; name unavailable optional context
`unknown`. Missing required provenance fails validation. Do not invent a kit
identity for ordinary evidence or relabel evidence from another revision.

Sanitize before upload. `submit_verification_evidence` validates a batch and
returns durable references; repeated identical submission keys are idempotent,
while changed content conflicts. Use `upload_verification_artifact` for bounded
chunks and finalization, then reference the finalized artifact in evidence.
Use `read_verification_evidence` to inspect retained items and authorized
artifact bytes. Limits are 256 KiB per typed item, 100 items per batch, 8 MiB
per request, 512 KiB decoded per artifact chunk, 25 MiB per artifact and 10 MiB
per screenshot. Binary media requires sanitation and masking attestations.

The runner creates execution reports and retains bounded sanitized output.
Children send other supported payloads through the nonce-protected loopback
channel in `CONVEYOR_KIT_OPERATIONS`; child signals cannot submit operator
observations or execution reports. The runner answers an evidence signal with
`{"state":"recorded"}` once the item is durably written to the attempt spool,
so the child never waits on the server. An uploader then sends the items in
relay order, retrying transient failures, and the attempt reports its outcome
only after the spool is empty. A full spool (8 MiB) answers 409. A spool file
is still not durable server evidence: when an upload stays unavailable or the
claim is lost before the spool drains, the command fails naming the retained
spool, reports no outcome, and the attempt never counts as `succeeded`. On
upload failure, retain the reported spool and inspect server receipts before
retrying. Claim loss forbids further writes. Never upload an old spool as
observations of a successor attempt.

Success requires valid output cardinalities and exactly one passing result
for every frozen required assertion ID, with support from the same subject
and attempt. Missing/unknown required assertions leave the runner waiting;
failed required assertions fail it. Duplicate IDs are invalid. Optional
assertions remain reviewable and cannot replace a missing required one.
Scripts/hybrids also require exit zero and a successful execution report;
interactive/hybrid contracts require an authenticated operator observation.
Ordinary observations require their declared completion evidence. Every
declared operation must be completed or reconciled as applied. Neither
`supports` references nor an explicit empty assertion set claims AC acceptance
(`component-verification-evidence`; `component-verification-service`).

A `waiting` attempt has ended. It refuses new evidence and its outcome can't
change, so only a new attempt can succeed. Its explanation names the required
assertions without a passing result, the outputs below their `minimum_items`,
and a missing operator observation. A changed contract has a new digest, so it
needs a newly registered obligation.

When you submit evidence yourself, use the running attempt's `run_id`. That is
the verification attempt's ID, not the work order's `attempt-...` ID. Copy
workspace, task, order, work-order attempt, context, revisions, and the full
governing pins from the verification context, and copy the subject from the
attempt.

## Reconciliation, retries and UI

The runner registers the closed `operations` set before launch. A child sends
`operation.dispatching` with its step ID and capture time through the local
channel, waits for `DispatchAuthorized: true`, performs the provider call,
then sends `operation.completed` with a sanitized reference. The runner, not
the verifier, calls `prepare_verification_operation`: it prepares each
operation before launch and relays each child signal. A verifier never calls
that tool itself. A lost response or an unresolved operation requires
inspection, not another provider call.

When a start is refused because an earlier operation is unresolved, do not
rerun the exercise. For a bound container, run the declared reconciliation
entrypoint, which only observes the container or database and can run while
the container is gone, then record its outcome as below. The runner makes no
container check before a reconciliation entrypoint.

Read operation history with `get_verification_context`. For
`reconciliation_required`, execute the declared bounded observation-only
reconciliation under approved read access and record the result using
`reconcile_verification_operation`: `context_id`, `operation_id`, `outcome`
(`applied`, `not_applied`, `unknown`), `source`, UTC `captured_at` and optional
safe `provider_reference`. The CLI does not invoke reconciliation entrypoints
automatically. Applied operations preserve original provenance and permit only
remaining safe work. Definitively not-applied operations can admit a new
dispatch; unknown stays blocked. Operator-action policy requires a recorded
operator disposition and authorization. A new source/context does not erase
unresolved prior operations (`component-verification-service`).

Repeating a CLI invocation with the original start key retries retained spool
uploads under the live claim but refuses to relaunch an existing attempt.
After replay admission, use an explicit new `--retry-key`. When the latest
attempt's retry policy is `operator_action_required`, the start is refused with
`verification_retry_authorization_required` until an operator authorizes one
retry. The operator runs `conveyor order recover <order-id> --disposition
applied|not_applied --reason <text>` or uses the order's disposition card. The
next `conveyor kit verify` run uses the operator's authorizations and needs no
flag. The server selects the authorization for each start. A verifier never
issues the authorization itself. Safe replay needs
the declared safety basis. A relayed upload failure in a passing exercise is
one such case: when the child's own assertions passed but an attempt ended
`failed` because a relay was refused, and the contract's retry policy is
`safe_to_replay`, rerun in the same claim with a new `--retry-key`. The server
starts a new attempt once the earlier one has ended, and the earlier attempt
stays visible. Timeout or successful process teardown is not proof
that the external mutation failed. Earlier attempts remain visible; only a
fresh successful attempt for the same contract/context resolves prior failure.

Use `--ui` only when the kit declares optional `ui: {argv, port, assets}` and
interaction is authorized. It starts a companion process from the kit root
with loopback host/port variables and stops it with the exercise. The UI must
honor those variables; the runner does not sandbox its network listener. UI
startup failure blocks that invocation. Script-only execution needs no UI.
The presentation identifies repository, kit/version and run, with Conveyor and
exact document links in Governance. Use consistent accessible controls and
show observed API results, not acceptance status. The relay enforces host,
origin and nonce checks. Its nonce proves local session access, not operator
identity; a visual click alone proves neither operator approval nor API success.

## Seal, report and exit

`conveyor kit verify` records exercises; it does not seal the stage. Inspect
the latest attempts, assertions, outputs, operations and coverage. Send the
closing summary as step 2 of
[Establish the exact context](#establish-the-exact-context) describes. Report
available usage as [Claim identity and usage](#claim-identity-and-usage)
describes, then call `submit_verification` with `context_id`, `outcome`, the completed `coverage`
and truthful `feedback` where needed. Complete success requires every selected
subject and ordinary obligation to satisfy its contract. No-kit discovery
still needs valid ordinary coverage. Sealing binds the result to the submitted
head, scope and pins and closes the context to new attempts/evidence.

### Stage outcome mapping

`submit_verification.outcome` accepts only `succeeded`, `feedback` and
`operator_action_required`. `blocked`, `waiting`, `failed`, `timed_out` and
`cancelled` are exercise states for `report_verification_outcome.state`; never
submit them as the stage outcome (`component-verification-service`).

| Verification state at submission | `submit_verification.outcome` |
| --- | --- |
| Every required subject's latest attempt succeeded, coverage is complete and no operation is unresolved | `succeeded` |
| A required subject's latest attempt `failed` and needs a code correction, with no unresolved operation | `feedback`, naming the failure |
| Discovery is `malformed` with copied diagnostics, or a kit is `invalid` (a declaration defect) | `feedback`, naming the declaration to correct |
| The approved plan or a served requirement is unmet in a way you can cite, with no unresolved operation | `feedback` with `findings` |
| Discovery is `unavailable`, `permission`, `unknown_revision`, `truncated` or `transport` | `operator_action_required` |
| A required subject's latest attempt is `blocked` or `waiting` | `operator_action_required` |
| A latest attempt is `timed_out` or `cancelled` and no replay is admitted within the remaining deadline | `operator_action_required` |
| A subject never started because the runner refused it before start: a missing or ambiguous local binding, a missing credential handle or value, an untrusted `kit_permissions` source, a failed host preflight or a missing sensitive input binding | `operator_action_required` |
| An external operation is unresolved | `operator_action_required` |

A checkpoint submission keeps the same `context_id` and completed `coverage`:

```json
{"context_id": "<context-id>", "coverage": {"...": "the registered coverage"},
 "outcome": "operator_action_required",
 "feedback": "<the reason, for example: the verifier host has no local kit_permissions binding for network api>",
 "required_action": "<the exact operator act, for example: add the network target for api to the local kit_permissions outside the checkout, then recover verify order <id>>"}
```

`feedback` and `required_action` are both required and bounded to 4096
characters. The server computes the checkpoint grounds from its own records
and never from this prose: blocked, waiting, timed-out or cancelled attempts,
unresolved operations and unavailable discovery are server-verified grounds.
A subject with no attempt becomes an `admission_refused` ground, labelled
verifier-reported and not server-verified, because no server record shows why
it did not start (`component-verification-service` invariant 40).
`conveyor kit verify` prints this call for every subject it refused before
start. An invalid contract declaration or claim loss is an ordinary refusal
instead. A checkpoint creates no attempt or evidence, so absent evidence stays
visibly absent. It
releases the order with retry suppression, keeps the task on verify, and never
admits review. If a lost response leaves the result unknown, repeat the
identical call from the same claim; it returns the original receipt. Once a
context exists, submit the checkpoint instead of calling `release_work_order`,
except for [Late task context](#late-task-context). Before any context exists,
release with reason `operator checkpoint reached` and a decision request. An
unsupported outcome returns `verification_outcome_unsupported` with this
mapping and changes nothing.

### Safety stops during verification

In every decision mode, stop before an exercise, operation, or reconciliation
does one of these acts (`req-factory-decisions` REQ-3; DEC-302):

1. change a confirmed requirement
2. spend money
3. change who can access data
4. take an action that cannot be undone
5. override a decision that a person owns, which includes a factory decision
   that a person adopted

- When you do not know the effect of an act, do not start it. Ask a person.
- A `kit_permissions` record lets the runner start. It does not clear a stop.
- A mention is not consent. A requirement, plan, or kit that describes a paid
  call does not authorize you to spend money on a run. Only a person's explicit
  recorded answer that authorizes this specific act clears a stop.
- An answer covers only the scope that the person intended. An answer for one run
  does not cover a retry.
- Before a context exists, release with reason `operator checkpoint reached` and
  the question in the decision request.
- Once a context exists, submit `operator_action_required` with the question in
  `required_action`. [Late task context](#late-task-context) stays the one
  exception.
- A failed attempt alone does not support `operator_action_required`. When only
  its retry is stopped, do not start the retry. Submit `feedback` that names the
  failure and holds the question. The next implementation order receives it.
- When the change itself holds a stopped act that no person answered, submit
  `feedback` with a finding that cites the approved plan or a served requirement.
  When neither covers the act, name it in a progress report.
- Report evidence only. Record no decision and answer no stop.

The `Safety stops` section of `role_prompt` states the task's decision mode and
its question form. In Product-only mode, ask only about what people who use the
product see or can do. In Ask and Auto modes, also name a specific alternative
and its engineering cost or benefit before the question.

### When no kit is eligible

A repository without a manifest, with only ineligible kits, or with a broken
declaration still has a sealable verify stage (`component-verification-service`).
The examples use an approved plan v1 whose done criteria include `DC-2`, and a
served requirement `req-example` v3 with `AC-1.1`.

**Fallback.** When the context's selection holds a frozen `fallback` subject
(`get_verification_context` shows it in `selections`), run
`conveyor kit verify` even if the justified ordinary set is empty: the
fallback is a separate attempt, and an unstarted fallback fails the seal with
`verification_subject_unstarted`. Coverage needs no governing source for the
fallback; a `covered` source may still name it. A recorded skip (a
`skip_reason` in the fallback result) is a run that found nothing to check and
seals with disposition `fallback_skipped`; a run with items seals `fallback`;
no frozen fallback seals `no_selected_kits` as before. A fallback refused
before start, such as a baseline commit missing from the checkout, is an
unstarted subject for an `operator_action_required` checkpoint.

**Success.** Register each applicable ordinary obligation, run it with
`conveyor kit verify`, and submit the registered coverage. A justified empty
ordinary set needs no ordinary run:

```json
{"context_id": "<context-id>", "outcome": "succeeded",
 "coverage": {"obligation_ids": [], "justification": "No executable check applies to this documentation-only change.",
  "sources": [
   {"source": {"document_id": "approved_plan", "version": 1, "section_id": "DC-2"}, "disposition": "not_applicable", "explanation": "Reviewed by reading the diff.", "subjects": []},
   {"source": {"document_id": "req-example", "version": 3, "section_id": "AC-1.1"}, "disposition": "not_applicable", "explanation": "No runtime behavior changed.", "subjects": []}]}}
```

Success is refused with `verification_discovery_not_valid` or
`verification_selection_invalid` while discovery failed or a kit is invalid,
and with `verification_subject_unstarted` while a registered obligation has no
attempt.

**Plan feedback.** A finding runs nothing and needs no local binding. Each
finding cites the approved plan or a served requirement, and the same source
appears in `coverage.sources`. Registered obligations may stay unstarted; the seal
records them as missing, never as passed:

```json
{"context_id": "<context-id>", "outcome": "feedback",
 "feedback": "The approved plan omits the operator decision the change depends on.",
 "findings": [{"source": {"document_id": "approved_plan", "version": 1, "section_id": "DC-2"},
   "statement": "DC-2 requires an operator decision on retention that no plan step records."}],
 "coverage": {"obligation_ids": [], "justification": "The finding is in the plan; no check ran.",
  "sources": [
   {"source": {"document_id": "approved_plan", "version": 1, "section_id": "DC-2"}, "disposition": "not_applicable", "explanation": "Plan finding.", "subjects": []},
   {"source": {"document_id": "req-example", "version": 3, "section_id": "AC-1.1"}, "disposition": "not_applicable", "explanation": "Not exercised before the plan is corrected.", "subjects": []}]}}
```

The successor implement order receives the feedback, one line per finding
(`approved_plan v1 DC-2: ...`) and one line per declaration diagnostic. A
feedback with no failed attempt, no declaration defect and no finding is
refused with `verification_feedback_ungrounded`.

**Malformed declaration.** Submit `feedback` with the same coverage shape. The
diagnostics travel to the implementer without a finding; add findings for
anything else you observed. When the declaration lives outside the task's
scope, say so in `feedback` so the implementer can report it.

**Missing local binding.** The runner refuses the subject before start, for
example with `missing local kit_permissions binding for network binding api`.
That text is a runner diagnostic, not a server code. Submit the checkpoint
shown above with the registered, unstarted subject in `coverage`. The server
grounds it as `admission_refused`, verifier-reported.

**Unavailable discovery.** Submit `operator_action_required` with the coverage
above; the server grounds it as `discovery_unavailable` even when no subject
exists.

### Reading a refusal

After your claim is authenticated, a refused call names a stable `code`, the
request `field`, the `rule` that failed and a `remedy`. MCP returns
`<code> at <field>: <rule> <remedy>`; REST returns
`{error, code, field, rule, remedy}` with status 400 for invalid input and 409
for state, action coverage, evidence binding and conflict refusals. Correct that field
and resubmit; a
refused call wrote nothing. Examples: `verification_field_required at
coverage.sources[1].subjects` (send `[]`), `verification_citation_unresolved at
coverage.sources[0].source` (name a section ID the pinned document holds),
`verification_coverage_plan_missing at coverage.sources` (add the
`approved_plan` source), `verification_actions_uncovered at effective_actions`
(fill every slot of the frozen contract and cover each external target or
credential action with a matching local action). A foreign or stale claim keeps
the generic
`verification access refused` with no detail.

`submit_verification_evidence` names two evidence codes. An envelope that does
not repeat its context or attempt answers
`verification_evidence_binding_mismatch` at the first differing field, in the
order `workspace_id`, `task_id`, `work_order_id`, `work_order_attempt_id`,
`context_id`, `run_id`, `subject`, `revisions`, `governing_pins`, such as
`evidence[0].governing_pins`. Copy that field exactly: the workspace, task,
order, work-order attempt, context, revisions and pins from
`get_verification_context`, and the run ID and subject from the attempt that
`start_verification_attempt` returned. A supplied `submitted_by` other than
your own caller answers the same code at `evidence[<index>].submitted_by`; omit
it, because the service derives it. A request `run_id` that names no attempt of
the request's context, such as the work-order attempt ID (`attempt-...`),
answers `verification_evidence_run_unknown` at `run_id`; send the `run_id` that
`start_verification_attempt` returned. Neither rule quotes a submitted or
expected value.

A call that does not match the tool's input schema answers
`verification_request_shape`. Its field is the JSON path of the failing value,
such as `environment.deployment`, `coverage.sources[0].source.version`, or the
name of an argument the schema does not define, and its rule names the broken
schema keyword: `required` for an absent property, `additionalProperties` for
an unknown one, and `type`, `pattern`, `enum`, `const`, `format`, `minimum`,
`maximum`, `minItems`, `oneOf` or `anyOf` for a value. A field of `request`
means the body as a whole failed, or that an unknown property's name was
withheld. Compare the call with the schema from `tools/list`, correct that
path and resubmit. An absent required property, such as a missing
`start_key` or `safe_inputs`, and a blank text the schema refuses, such as
`environment.deployment`, answer this code. A value the schema admits but the
store refuses answers `verification_field_required`: a list or `safe_inputs`
sent as `null`, or a blank `start_key`.

`conveyor kit verify` prints the server's refusal text after its own redactor
removes the CLI credential and claim token, as
`<tool> refused: <code> at <field>: <rule> <remedy>`. Read the code and field
as above. The sentence `<tool> refused or unavailable; inspect the claim and
verification context` means the server sent no refusal text; inspect the claim
with `get_work_order` and the context with `get_verification_context`. A
transport error names the network failure instead.

Report reproducible code failures separately from infrastructure failures and
blocked/waiting operator actions; use the delivered failure/release lifecycle
rather than fabricate success. Check `get_verification_publication` separately:
a publication failure neither erases evidence nor changes an exercise outcome.
After verification submission succeeds, report the handoff and exit. Do not
poll `await_review`, judge acceptance, confirm governance, or merge. Independent
review consumes the sealed result and assesses criterion coverage.
