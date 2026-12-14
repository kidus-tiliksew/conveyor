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
ordinary checks when no kit is selected. The operator grant flow and the grant
wait follow `req-verification-kits` REQ-3/AC-3.2, REQ-7/AC-7.3 and
REQ-8/AC-8.2 and `component-verification-runner` ("Operator grants and
revocations").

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
   outlast one third of the remaining lease, such as the grant wait or a kit
   run. This is the cadence `conveyor-work` states. Renewal never extends the
   fixed execution deadline. If renewal fails or the server no longer reports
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
   - During the grant wait, report at least once in each interval. Name the
     subjects that still have no grant and how many subjects have one.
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
   pins, discovery, selected/excluded kits, reasons, obligations, grants,
   operations and attempts. The server reads the manifest and kit tree from
   the exact forge revision. Never substitute local discovery for that receipt.
7. Call `get_evidence_schemas` for current payload and provenance schemas.
   Register ordinary obligations and build coverage before execution. Obtain
   operator-issued grants through the grant wait below and inspect the local
   configuration file.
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
   Use reason `operator checkpoint reached` and a decision request that names
   each diverged document and both versions.
3. After an operator recovers the order, the next claim pins the task's
   current authority and prepares a new context (`component-work-orders`).
   That re-pin does not happen while an unresolved operation or an unconsumed
   recovery authorization of the order binds the current pins.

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
replaces the order's previous figures. Omit `cost_usd`: the server ignores it,
and an unknown cost is never recorded as zero (req-usage-telemetry AC-2.1).
Leave `source` unset or `self_reported`; `worker_fallback` belongs to workers.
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
obligation citation, so a governing pin's source names a `section_id`: a
statement or acceptance criterion ID of the served requirement version, or a
section heading of the served design version. When the task has an approved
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

## Operator grants and the claim-bound window

An operator grant binds the context's workspace, task, order, claim attempt,
revision set and subject contract digest. The server admits a grant only while
this verify claim is live at the submitted head. Grants become possible after
`prepare_verification` and, for an ordinary subject, after
`register_verification_obligation`. Renewal keeps the window open without
changing the attempt; the execution deadline stays fixed. Release, lease
lapse, deadline expiry, a changed head and a successor claim close the window.
A successor claim prepares a new context, and earlier grants never authorize
it. Preparation, queued orders and manifests confer no permission.

A workspace can also grant kits ahead of time through its
`verification_auto_grant` setting. `prepare_verification` then records an
automatic grant, with source `automatic` and actor `workspace-config`, for each
selected kit subject of a named kit. The snapshot from `prepare_verification`
and `get_verification_context` shows each grant's `Source`, and its
`AwaitingOperatorGrant` list names the subjects that still hold no unrevoked
grant. A subject with an automatic grant needs no operator grant and does not
enter the wait below. The grant carries no target, so the local
`kit_permissions` record still supplies every filesystem root, network origin,
credential handle and container or database target. An automatic grant does
not cover `operator_interaction` on a contract that declares no interaction
slot; that action still needs an operator grant. An ordinary obligation never
receives an automatic grant. Revoking one puts its subject back in the wait.

When a selected subject lacks a matching unrevoked grant, wait for it instead
of releasing at once:

1. Call `report_progress` naming the work-order ID, context ID, each subject
   (`kit:<kit-id>/<exercise-id>` or `ordinary:<obligation-id>`) with its
   declared action kinds and bindings, and the operator command
   `conveyor verification permissions inspect <work-order-id>`. Grants and
   `report_progress` name a kit subject `kit:<kit-id>/<exercise-id>`, with a
   slash; `--inputs` keys use `kit:<kit-id>:<exercise-id>`, with a colon, as
   [Toolchain environment and preflight](#toolchain-environment-and-preflight)
   shows.
2. Keep renewing the claim. Reread `get_verification_context` at most every
   30 seconds. Report progress at least once in each progress report interval
   while you wait, as step 2 of
   [Establish the exact context](#establish-the-exact-context) describes.
3. Continue when every selected subject has a grant. Stop waiting when the
   remaining execution time falls below the longest declared timeout among the
   ungranted subjects plus ten minutes. Then submit the operator checkpoint
   described under "Stage outcome mapping": `feedback` names each missing
   grant and `required_action` names the operator act. The server records each
   ungranted subject as a `missing_grant` ground with no attempt, and releases
   the order at the operator checkpoint.

Never issue, request through MCP or simulate a grant yourself. No MCP tool
grants or revokes; only an authenticated operator user with
`operate_gates` can.

The operator works from the projection of
`GET /v1/work-orders/{id}/verification/permissions`:

```sh
conveyor --server '<server>' --workspace '<workspace>' \
  verification permissions inspect '<work-order-id>'
conveyor --server '<server>' --workspace '<workspace>' \
  verification permissions grant '<work-order-id>' \
  --subject 'kit:<kit-id>/<exercise-id>' \
  --action 'network:<binding>=https://<host>:<port>' \
  --action 'container_use:<binding>=docker-id:<full container ID>' \
  --action 'database:<binding>=postgres://127.0.0.1:<port>' \
  --request-key '<stable-key>'
conveyor --server '<server>' --workspace '<workspace>' \
  verification permissions revoke '<work-order-id>' \
  --grant-id '<grant-id>' --reason '<why>' --request-key '<stable-key>'
```

The task's Verify entry offers the same flow under Permissions. Both surfaces
copy the exact subject and digests from the frozen context. They show the
submitted revisions, the declared action kinds and bindings, the claim's lease
expiry and fixed deadline, and whether a grant can be issued. A filesystem
root, network origin or credential handle depends on the executing machine,
so it stays unresolved until the operator supplies it. A subject without
declared actions takes `--no-actions`, an explicit empty list. The operator
reviews the exact request before sending it and reads the receipt back by
grant ID. Reusing the request key after an uncertain response returns the same
grant; a changed request under that key is refused.

A `container_use` or `database` action names an existing container or
database server that the operator starts and reserves before the run, such as
a local Supabase stack. Starting the stack, and any check that it is reserved
for this run, is the operator's act outside Conveyor. Conveyor never creates,
starts, stops or removes a container. For a local Supabase stack, grant the
database container by its full ID, so the kit runs `psql` through
`docker exec`, add a `database` action for its loopback port on the same
binding, and grant the HTTP API as a `network` binding.

An authorized operator's refusal names a stable reason with recovery text:
`not_claimed`, `claim_expired`, `head_changed`, `context_missing`,
`context_stale`, `subject_unregistered`, `request_conflict`, `grant_unknown`
or `grant_revoked`. Foreign and unauthorized callers receive a generic
refusal. If the window closed before the grant arrived, the operator recovers
the verify order; the next verifier claim prepares a new context and repeats
the wait, and the operator grants against that context. `conveyor kit verify`
prints this remedy in both phases, in its inline refusal and in its checkpoint
guidance: grant against the current context while this claim is live, and
recover and grant against the successor's new context only after the
checkpoint seal releases the order.

## Permission admission and invocation

Local `kit_permissions` entries identify `server`, `workspace`, `repository`,
`binding` and an explicit `actions` list. Actions contain `kind`, `binding`
and, where applicable, `target`: absolute filesystem roots, exact HTTP origins,
credential handle names, `docker-id:<full container ID>` for `container_use`,
or `postgres://<loopback IP>:<port>` or `mysql://<loopback IP>:<port>` for
`database`. `operator_interaction` has no target. The binding
of each action must match its local grant. The work-order grant separately
binds the subject contract and submitted revision. The runner requires both
grants to cover every requested action and checks revocation while running.

Local `kit_permissions` records are honored only from operator-selected
configuration: the file named by `--config`, by `CONVEYOR_CONFIG`, or the user
default, resolving outside the verified checkout and its Git common directory
after symlinks. Records in a working-directory `conveyor.yaml`, in a file
inside the checkout, or behind a symlink into it are refused with
`kit_permissions_untrusted_source` before any attempt starts. Treat that as an
admission refusal: the remedy moves the records to operator configuration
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

The child receives the container ID, without its `docker-id:` prefix, as
`CONVEYOR_KIT_BOUND_CONTAINER_<UPPERCASE_BINDING>`, the database target as
`CONVEYOR_KIT_BINDING_<UPPERCASE_BINDING>`, and the Docker endpoint as
`DOCKER_HOST`. These grants cover the whole container and the whole server: a
`container_use` grant admits any command inside the container, including a
database superuser session, and a `database` grant admits every database and
login on that server that the kit's credentials allow. Conveyor cannot narrow
either one to a database, schema or table. Admission does not confine the
kit's code (`component-verification-runner` invariant 35).

The manifest cannot grant access. Missing grants, prerequisites or interaction
require a truthful blocked/waiting report identifying the needed operator act.
Never approve access or supply an ambient factory/forge credential. Sensitive
inputs use approved `CONVEYOR_KIT_SECRET_*` handles; the runner rejects them in
the safe inputs file. Permission admission does not sandbox arbitrary code;
execute only in an operator-authorized environment that enforces the required
restrictions (`component-verification-runner`).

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
container's Docker record with `docker container inspect` and the granted ID,
before any attempt starts (`component-verification-runner` invariant 41). It
refuses with `bound container check refused`, naming the binding, the ID and
the failed check, when Docker has no container with that ID, the record
carries another ID, the container is not running, a granted database port is
not published on the granted loopback address, or the read itself fails. The
remedy is to start the stack, or to grant the ID of the container that
replaced it. This check catches a stale grant or a stopped stack; it is not a
sandbox and adds nothing to a grant.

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
diagnostic and the operator act it names. With a matching unrevoked grant, it
is the runner's admission refusal for that subject (`admission_refused`;
`component-verification-runner`). A tool or fingerprinted configured location that changes
after preflight or during execution blocks the attempt through the existing
outcome path.

A configured `home` exposes operator-approved tool configuration and can make
caches shared between runs. A configured directory is neither a filesystem or
network grant nor a sandbox; the runner never creates or cleans shared `HOME`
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

Without `--context-id`, the CLI prepares the current claim's context. Without
`--coverage`, it prints that context and exits with a request to register
obligations and grants; this is preparation, not a completed run. Reuse that
context after setup. The shipped CLI accepts exactly one revision for the task
repository. If the context requires additional repositories, report the scope
limitation rather than claim those repositories were executed.

The runner executes selected kit exercises, then covered ordinary obligations.
It checks HEAD and cleanliness before and during execution, supervises process
groups, limits runtime by the exercise and claim deadlines, and stops on claim
loss, cancellation or grant revocation. Children receive the resolved toolchain
environment, approved bindings, JSON `CONVEYOR_KIT_INPUTS`, and a private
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
needs a newly registered obligation and a new operator grant.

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
| A subject never started because admission was refused: a missing grant after the grant wait, or a missing local binding, credential handle or value, host prerequisite or sensitive input binding | `operator_action_required` |
| An external operation is unresolved | `operator_action_required` |

A checkpoint submission keeps the same `context_id` and completed `coverage`:

```json
{"context_id": "<context-id>", "coverage": {"...": "the registered coverage"},
 "outcome": "operator_action_required",
 "feedback": "<the reason, for example: no grant covers network:api after the grant wait>",
 "required_action": "<the exact operator act, for example: recover verify order <id>, then grant network:api for the next claim's context>"}
```

`feedback` and `required_action` are both required and bounded to 4096
characters. The server computes the checkpoint grounds from its own records
and never from this prose: blocked, waiting, timed-out or cancelled attempts,
`missing_grant` for an ungranted subject that never started,
`admission_refused` (labelled verifier-reported) for a granted subject the
runner could not admit, and unresolved operations. `conveyor kit verify`
prints this call for every subject it refused before start; an invalid
contract declaration or claim loss is an ordinary refusal instead. A checkpoint creates no
attempt, grant or evidence, so absent evidence stays visibly absent. It
releases the order with retry suppression, keeps the task on verify, and never
admits review. If a lost response leaves the result unknown, repeat the
identical call from the same claim; it returns the original receipt. Once a
context exists, submit the checkpoint instead of calling `release_work_order`,
except for [Late task context](#late-task-context). Before any context exists,
release with reason `operator checkpoint reached` and a decision request. An
unsupported outcome returns `verification_outcome_unsupported` with this
mapping and changes nothing.

### When no kit is eligible

A repository without a manifest, with only ineligible kits, or with a broken
declaration still has a sealable verify stage (`component-verification-service`).
The examples use an approved plan v1 whose done criteria include `DC-2`, and a
served requirement `req-example` v3 with `AC-1.1`.

**Success.** Register each applicable ordinary obligation, wait for an
operator grant, run it with `conveyor kit verify`, and submit the registered
coverage. A justified empty set needs no run:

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

**Plan feedback.** A finding runs nothing and needs no grant. Each finding
cites the approved plan or a served requirement, and the same source appears
in `coverage.sources`. Registered obligations may stay unstarted; the seal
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

**Missing grant.** A start without a grant answers
`verification_grant_missing at grant_id` with the two-phase grant remedy.
After the grant wait, submit the checkpoint shown above with the registered,
unstarted obligation in `coverage`; the server grounds it as `missing_grant`.

**Unavailable discovery.** Submit `operator_action_required` with the coverage
above; the server grounds it as `discovery_unavailable` even when no subject
exists.

### Reading a refusal

After your claim is authenticated, a refused call names a stable `code`, the
request `field`, the `rule` that failed and a `remedy`. MCP returns
`<code> at <field>: <rule> <remedy>`; REST returns
`{error, code, field, rule, remedy}` with status 400 for invalid input and 409
for state, grant, evidence binding and conflict refusals. Correct that field
and resubmit; a
refused call wrote nothing. Examples: `verification_field_required at
coverage.sources[1].subjects` (send `[]`), `verification_citation_unresolved at
coverage.sources[0].source` (name a section ID the pinned document holds),
`verification_coverage_plan_missing at coverage.sources` (add the
`approved_plan` source). A foreign or stale claim keeps the generic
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
