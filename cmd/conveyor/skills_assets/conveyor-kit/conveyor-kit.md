# Authoring verification kits

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

Use this playbook for two kinds of work:

- After a person confirms a requirement, find the criteria that no kit checks,
  draft a kit, and propose it, as
  [Draft a kit for confirmed criteria](#draft-a-kit-for-confirmed-criteria)
  describes. This work reads the repository and edits nothing.
- Under an approved implementation claim, write or change the kit files, as the
  sections from [Manifest and selection](#manifest-and-selection) on describe.

The `conveyor-kit-verify` skill covers execution under a separate verify
claim. Kit outcomes supply evidence; they never grant acceptance or operator
approval. A manifest's `supports` references route evidence to criteria without
marking those criteria satisfied.

Authority: `req-verification-kits` REQ-8/AC-8.1, REQ-8/AC-8.4 and REQ-10;
`component-verification-kit-contract` (manifest, descriptions, digest and
selection), `component-verification-runner` (execution authority, toolchain
and the loopback UI), `component-verification-service` (operations, coverage
and outcome evaluation) and `component-verification-evidence` (the typed
evidence envelope); DEC-40 and DEC-43. The shipped parser and
runner live in `internal/verification`, `internal/core/verification.go`, and
`cmd/conveyor/kit_*.go`. This playbook describes those interfaces.

## Draft a kit for confirmed criteria

Start this work when you see that a person confirmed a requirement or a revision
of one (DEC-306(2)). A draft, a push, or a pending proposal is not a
confirmation. Do not wait for a request to start.

### Find the criteria without a check

1. Read the current confirmed version with `get_document`. Record its document
   ID, its version, and the ID and text of each acceptance criterion.
2. Read the kits that the repository declares in `.conveyor/kits/manifest.yaml`
   at the head of its base branch. Note each criterion that a kit pins.
3. Read the proposals of the workspace:
   `GET /v1/workspaces/{workspace_id}/verification-kits/proposals`. Follow
   `offset` until you have read `total` items. When you cannot read them, say so.
4. Leave out each criterion that an existing kit or a pending proposal covers.
   Never propose the same check twice. When a person rejected a proposal, read
   its reason before you draft another.
5. Map each remaining criterion to concrete steps and to one result that a
   person can observe. Say so when a criterion has no observable result.

### Write the scenario and the expected result

A person decides on two separate texts (AC-8.5). Write both in plain English for
a person who has not read the kit. Each text holds 1 to 4,000 characters.

- The **scenario** states what the kit does, step by step.
- The **expected result** states what the person sees when the check passes.

Put no code, command, file path, credential, or secret value in either text.

An example for a criterion that lets a reader see a proposed check:

> Scenario: Sign in as a reader. Open the proposed check.
>
> Expected result: You can read both texts. You see no approval buttons.

Show both texts to the person with the criterion that they check.

### Hand the draft to a task

A draft gives no permission to change a repository. When no pushed commit holds
the kit, do these steps:

1. Report each criterion that has no check, with its requirement and version.
2. Give the drafted scenario and expected result to the ordinary task flow. The
   `conveyor-file-tasks` skill files the task when the person asks for it.
3. Stop. Only a session with an implementation claim whose approved plan covers
   the kit can edit the manifest and the kit files.

A separate session verifies the work under its own verify claim.

### Propose a pushed kit

Call `propose_verification_kit` when a pushed commit holds a valid kit and your
credential has the `propose_documents` permission. Send exactly these arguments:

| Argument | Value |
| --- | --- |
| `workspace_id` | The workspace of the repository. |
| `repository` | The repository name in the workspace. |
| `source_sha` | The full ID of the pushed commit: 40 lowercase hexadecimal characters. |
| `kit_id` | The `id` of the kit in the manifest. |
| `kit_digest` | The digest that `conveyor kit validate` prints for the kit in a clean checkout of that exact commit: 64 lowercase hexadecimal characters. |
| `scenario` | The scenario, as a text that is not blank. |
| `expected_result` | The expected result, as a text that is not blank. |

- Never send the hash of a working tree, which starts with
  `working-tree:sha256:`, in place of the commit or the digest.
- Read `created`, `id`, and `state` in the answer. When `created` is false, the
  same proposal already existed. Report its `state`, and do not send a variant to
  get another decision.
- On a refusal, read the commit, the digest, and the confirmed version of each
  pin again. Correct the cause before you send another call.
- When the commit is not pushed, or the permission or the tool is missing, report
  what remains. Never report a proposal that Conveyor did not store.

### Leave the decision to a person

A person who can decide gates approves or rejects the proposal on the Workspace
page (DEC-306(3)). No tool decides it, and a work-order session never decides it.
Never confirm your own proposal, and never ask another agent to do it.

An approval covers only that proposal and that exact kit content. It does not:

- select the kit for a task
- accept a criterion, a task, or the evidence of a run
- permit a later change that weakens the approved checks

A change to an approved kit, exercise, or backing file, or its removal, needs its
own approval on the task before the merge (REQ-12/AC-12.1). New kits and new
exercises need none to merge. They join the approved checks only after a person
approves their scenario (DEC-306(4)).

## Manifest and selection

Put one YAML document in `.conveyor/kits/manifest.yaml`. The top-level fields
are `schema_version` and `kits`. Write `schema_version: 2` for a new manifest.
When you extend a schema-1 manifest, convert it to schema 2: add a description
to every existing kit, exercise and required assertion in the same change
(AC-10.5). The parser still accepts schema 1, which has no descriptions. The parser rejects unknown fields,
duplicate keys, aliases, anchors, duplicate identities, unsupported schemas,
absolute paths and traversal. Limits are 1 MiB, 100 kits and 100 exercises per
kit. Paths must remain inside the repository and the kit root after symlink
resolution; nested repositories and submodules do not expand scope.

Each kit declares these fields:

| Field | Contract |
| --- | --- |
| `id`, `name`, `version` | Nonempty kit identity, display name and readable content version. |
| `description` | Schema 2 only, required: plain text of 1 to 1000 characters after trimming. |
| `path` | Repository-relative kit root containing committed files. |
| `governing_pins` | `requirements` list of `{document_id, version}`, `acceptance_criteria` list of `{document_id, version, acceptance_criterion_id}`, and optional `system_designs` list of `{document_id, version}`. Versions are positive and name confirmed versions. |
| `exercises` | One or more exercise contracts described below. |
| `ui` | Optional `{argv, port, assets}`; assets are kit-relative paths. |

Pin confirmed requirements and acceptance criteria:

```yaml
governing_pins:
  requirements: [{document_id: req-example, version: 3}]
  acceptance_criteria: [{document_id: req-example, version: 3, acceptance_criterion_id: AC-1.1}]
```

- Conveyor selects a kit only when every pin governs the task at the pinned
  version or a newer one (AC-2.5). The task can have more pins than the kit.
- An `acceptance_criteria` list alone is enough. Such a kit needs no requirement
  pin and no System Design pin.
- A criterion pin never stands in for a pin of its requirement, or the other way
  round. Pin both only when both must govern the task.
- `system_designs` is optional. Existing design pins keep working until those
  designs retire (DEC-306(1)). Give a new kit requirement or criterion pins.
- Pins select the kit. The `supports` list of an exercise selects nothing. It
  names the criteria that the evidence of the exercise speaks to.

Replace the example IDs with real confirmed IDs and versions. An unpinned kit or
a pin that does not govern the task makes the kit ineligible, with reasons in the
discovery receipt. Invalid
or unavailable content is unresolved, never passed. A verified absent manifest
is `no_manifest`; it does not waive ordinary verification obligations
(`req-verification-kits` AC-1.2). Only tasks whose frozen policy enables `verify_stage` enter this
stage (DEC-43).

The content digest binds the normalized kit contract and the sorted committed
Git tree entries under its root, including modes, paths and blob IDs. A
readable `version` alone does not identify the bytes or replace the source SHA.

### Fallback command

A schema-2 manifest may declare one top-level `fallback`: a command the
verify stage runs when no kit in the verification context is eligible
(`req-verification-kits` REQ-11). Schema 1 refuses the field. The fallback is
not a kit: it declares no permission, input, operation, assertion, evidence
output, UI, stage, kind or retry policy, and the parser refuses those keys.

| Field | Contract |
| --- | --- |
| `description` | Required plain text of 1 to 1000 characters after trimming. |
| `argv` | Nonempty command. An entrypoint holding a slash is resolved from `cwd` and must be a committed regular file, not a symlink, gitlink or directory. |
| `cwd` | Repository-relative committed directory; `.` is the repository root. |
| `timeout_seconds` | Positive child timeout. |
| `prerequisites` | Optional list of `{id, kind: executable, environment_binding}` with unique IDs; no other kind. |

An invalid fallback makes only the fallback `invalid` in the receipt and adds
a repository diagnostic at `manifest.fallback...`; every kit keeps its own
eligibility and digest. A valid fallback is `selected` when no receipt kit is
eligible and `standby` beside an eligible kit. The service freezes only the
task repository's selected fallback, and only when the context has a
baseline commit; otherwise the selection records `fallback_not_frozen:
no_baseline`. The fallback digest is the SHA-256 of the declaration fields in
table order, so `conveyor kit validate` and forge discovery agree.

The child receives three keys:

| Key | Value |
| --- | --- |
| `CONVEYOR_FALLBACK_BASE` | The context baseline commit. The runner checks it is in the checkout without fetching; a missing commit refuses the subject before start. |
| `CONVEYOR_FALLBACK_HEAD` | The verified head commit. |
| `CONVEYOR_FALLBACK_RESULT` | The path the child writes its result file to, in a private directory outside every spool. |

Write one JSON object, with no duplicate or extra key, to the result path:

```json
{"schema_version": 1, "skip_reason": null,
 "items": [{"kind": "package", "id": "./internal/core", "status": "pass", "summary": "ok"}]}
```

- `skip_reason` is required. Use `null` with 1 to 200 items. If nothing applied,
  use `"items": []` and give a reason of 1 to 1024 UTF-8 bytes after trimming
  leading and trailing whitespace.
- Each item has exactly `kind` (lowercase, `[a-z][a-z0-9_]{0,31}`), `id` (1 to
  256 UTF-8 bytes, no control characters, unique per kind), `status` (`pass`,
  `fail`, `error` or `skipped`) and `summary` (at most 512 UTF-8 bytes,
  `""` allowed).
- The result file must be a regular file of at most 256 KiB, and the recorded
  evidence envelope, after redaction and JSON escaping, must also fit
  256 KiB. A larger result blocks the attempt with `result_too_large`; it is
  never truncated or split.
- A missing, symlinked, non-regular or malformed result blocks the attempt
  with `fallback_result_invalid`. A `fail` or `error` item fails it after a
  zero exit. A nonzero exit, a timeout, a cancellation or a source change keeps
  its own outcome.
- Only the runner records the result. The evidence relay refuses the key
  `fallback-result` and a `state_observation` with target `fallback` and method
  `fallback_result`.

## Exercise fields

| Field | Contract |
| --- | --- |
| `id`, `stages` | Unique exercise ID and `stages: [verify]`. |
| `description` | Schema 2 only, required: plain text of 1 to 1000 characters after trimming. |
| `kind` | `script`, `interactive` or `hybrid`. |
| `argv`, `cwd` | Direct argument vector and kit-relative working directory; no implicit shell expansion or package installation. |
| `timeout_seconds` | Positive timeout, bounded again by the work-order deadline. |
| `prerequisites` | Unique `{id, kind, environment_binding}` entries; kinds are `executable`, `service`, `credential`, `operator_interaction`. |
| `permissions` | `filesystem_read`/`filesystem_write` with kit-relative `path`, `network` with `target_binding`, `operator_interaction`, or, in schema 2, `container_use` or `database` with a `target_binding`. A `database` permission needs a `container_use` permission on the same binding in the same exercise. |
| `inputs` | Unique `{name, type, required, sensitive}` entries; types are `string`, `boolean`, `integer`, `number`. |
| `required_assertions` | Explicit list with unique IDs, including `[]` when none are required. Schema 2 entries are `{id, description}` with a description of 1 to 500 characters; schema 1 entries are bare ID strings. |
| `retry_policy` | `safe_to_replay`, `reconciliation_required`, or `operator_action_required`. An exercise that declares a bound container cannot use `safe_to_replay`. |
| `safety_basis` | Required nonempty explanation for `safe_to_replay`. |
| `run_isolated` | Optional boolean, default `false`. Set `true` when the exercise must not overlap any other exercise, for example because it binds a fixed port or resets shared state. Under `kit verify --parallel N` the runner starts isolated exercises only after every other subject has reported, one at a time in selection order. Omit it otherwise: `false` is not written, so existing contracts keep their digests. |
| `operations` | Explicit list of every external mutation, or `[]` for none. |
| `evidence_outputs` | `{type, schema_version: 1, minimum_items}` entries; manifest minima are nonnegative. |
| `supports` | `{document_id, version, acceptance_criterion_id}` references. Each one names a criterion of a declared requirement pin, at the same version, or a criterion that the kit pins itself. |

Example with illustrative document IDs; replace the pins with the approved
contract and commit the referenced executable before local validation:

```yaml
schema_version: 2
kits:
  - id: fixture-read
    name: Fixture read check
    description: Reads the committed fixture and reports what it contains.
    version: "1.0.0"
    path: .conveyor/kits/fixture-read
    governing_pins:
      requirements:
        - document_id: req-example
          version: 3
      acceptance_criteria:
        - document_id: req-example
          version: 3
          acceptance_criterion_id: AC-1.1
    exercises:
      - id: read
        description: Runs read.sh against the committed fixture file.
        stages: [verify]
        kind: script
        argv: ["./read.sh"]
        cwd: "."
        timeout_seconds: 60
        prerequisites: []
        permissions: []
        inputs: []
        required_assertions: []
        retry_policy: safe_to_replay
        safety_basis: Reads a committed fixture without external mutations.
        operations: []
        evidence_outputs:
          - type: execution_report
            schema_version: 1
            minimum_items: 1
        supports:
          - document_id: req-example
            version: 3
            acceptance_criterion_id: AC-1.1
```

An empty assertion list makes this a process/output check. It does not prove
the cited AC. For a behavior assertion, declare its stable ID before execution
and emit an `assertion_result` supported by actual observations.

Descriptions state in plain language what the kit, exercise or assertion
observes, for a reader who has not opened the scripts. The dashboard shows
them as literal text, so do not rely on Markdown or links. Evidence and
assertion results key on the assertion `id` alone. A description-only edit
changes the kit content digest but never its selection (AC-10.3). Schema-2
fields from the design example:

```yaml
schema_version: 2
kits:
  - id: reporting-api
    name: Reporting API exercises
    description: Creates a report through the public API and reads it back.
    exercises:
      - id: create-and-read
        description: Posts a report fixture and polls the read endpoint until it appears.
        required_assertions:
          - id: created-record-readable
            description: The created report is returned by GET with identical fields.
```

A missing, empty or over-length description, a bare-string assertion under
schema 2, or any description under schema 1 makes that kit an invalid entry.

## Permissions and child inputs

Governance matching and repository content supply no access. A live verify
claim admits the start, and no operator grant exists (DEC-175(2)). The
operator supplies each machine-specific target in a local `kit_permissions`
record, outside the checkout, for the exact server, workspace, repository and
binding. Only a declared `network`, `container_use`, `database` or
`credential` action, or a sensitive input, takes its target or handle from a
record. An exercise with no action, with kit-relative `filesystem_read` or
`filesystem_write` paths, or with `operator_interaction` alone needs no record
(DEC-175(3)).

Unresolved operations on different tasks with the same subject, step and
binding can run in isolated lanes when every target is host-local and their
resource identities differ. Loopback host names are not IP literals and keep
binding-wide protection. A loopback port forwarded to a shared remote service
must not be declared isolated. Container bindings use the container ID, even
when database ports differ; the same loopback port on different hosts still
conflicts. Older operations without resource identities remain binding-wide.

A missing local binding, credential or service binding refuses the subject
before start, and the runner names the operator act. Missing interaction
during a run blocks the attempt with a required action. Never add or widen a
local record on the operator's behalf. These checks admit execution into an
operator-authorized environment. They do not sandbox arbitrary scripts. Block
execution if required restrictions cannot be enforced there
(`component-verification-runner`; `req-verification-kits` AC-7.3).

The runner builds the child environment from the subject's toolchain snapshot
(`component-verification-runner`). It passes typed values as JSON in
`CONVEYOR_KIT_INPUTS` and network
bindings as `CONVEYOR_KIT_BINDING_<UPPERCASE_BINDING>` with hyphens replaced by
underscores. Sensitive inputs use approved `CONVEYOR_KIT_SECRET_*` credential
handles, not the inputs JSON file. Factory, forge and parent-session
credentials must not enter the child, argv, browser assets or evidence.

### Existing containers and databases

A `container_use` permission binds the exercise to one container that already
runs on the verifying machine, such as the database container of a local
Supabase stack. A `database` permission on the same binding adds connections
to the database server that container publishes on a loopback port. The
operator binds the container's full ID and the loopback address in local
`kit_permissions`. The manifest names only the binding. The child receives the
bound ID as
`CONVEYOR_KIT_BOUND_CONTAINER_<UPPERCASE_BINDING>` and the database target as
`CONVEYOR_KIT_BINDING_<UPPERCASE_BINDING>`.

Such a binding covers the whole container and the whole server: any command
inside the container, and every database and login on the server that the
exercise's credentials allow. Conveyor cannot narrow it to one database,
schema or table. The binding admits the kit's code and does not confine it, so
the kit itself must follow these steps (DEC-248;
`component-verification-runner` rules 6 to 8):

1. Address the container by the bound full ID. Run commands only inside a
   container whose ID the local `kit_permissions` record supplied.
2. Make only these discovery calls without an operation: `docker info`, a
   read of a container record by its full ID, and the status command of the
   tool that started the stack, such as `supabase status`, each with the
   delivered environment. They read connection details only. They never select
   a target or prove identity. The bound ID from the local settings is the
   only identity of the container.
3. Declare every change as an operation, with a reconciliation entrypoint
   that only observes. Change, remove or restore only the data the
   exercise's own operations wrote. Never drop, truncate or reset other data.
4. Run one operation for each dispatch: one atomic database transaction, or
   one statement that must stand alone. Send it through one
   `docker container exec` of one database client that names the bound ID, or
   through one connection to the bound loopback target. The operation is what
   that client changes. Each of these statements must stand alone. Make each
   one its own operation, and never put it inside a transaction operation:
   - a statement that commits by itself, such as a schema statement on a
     MySQL-protocol server
   - a statement that cannot be rolled back
   - a statement that acts outside the database
   - a statement that the server refuses inside a transaction, such as
     `CREATE DATABASE` on PostgreSQL
5. Signal completion only after the server acknowledges the commit, with the
   container ID as the provider reference. After a rollback, an error before
   the commit, or a lost acknowledgement, signal nothing.
6. Read the container record by the bound ID before the first command or
   statement, and immediately before and after each operation. Each reading
   must show the same ID, start time and port map, with the container
   running. With a `database` permission, each reading must also show the
   bound port published on loopback over TCP. The published address must be
   the bound address or the unspecified address of the same family. On a
   mismatch before dispatch, ask for no dispatch and fail. On a mismatch after
   the call, signal nothing and fail.
7. Use the delivered `DOCKER_HOST`. Pass no `--host`, `--context` or
   `--config` option, and change no `DOCKER_*` variable.
8. Never create, start, stop, restart, remove, rename or relabel a container,
   and never change a volume or a network. Never pull an image or run a
   stack's stop or reset command.
9. In a reconciliation entrypoint, read the container record by the bound ID
   before and after the check, and compare the two readings as step 6 says.
   On a failed reading or a mismatch, report no observation and fail.

## Toolchain environment and executable prerequisites

The default toolchain is `PATH=/usr/local/bin:/usr/bin:/bin`,
`LANG=C.UTF-8`, and an attempt-private `HOME` and `TMPDIR`. The runner
resolves bare entrypoint, prerequisite and UI executable names through that
`PATH` in order. A name containing `/` resolves against the exercise `cwd`.
Each resolved file must be a regular file with an execute bit after symlink
resolution.

Declare every tool the script runs as an `executable` prerequisite, with the
command name in `environment_binding`:

```yaml
        argv: ["go", "test", "./..."]
        prerequisites:
          - {id: go, kind: executable, environment_binding: go}
          - {id: golangci-lint, kind: executable, environment_binding: golangci-lint}
```

The runner cannot read script text to discover tools. An undeclared tool that
is missing fails inside the child as an ordinary execution failure, after the
attempt has started.

Tools outside the default path, such as a Homebrew prefix or a Go bin
directory, need an operator-owned `verification_toolchains` record in the
operator-selected local configuration file outside the checkout. The kit
cannot select or widen it; a record in a repository `conveyor.yaml` is
refused. The `conveyor-kit-verify` playbook gives the schema. Never ask an
operator to copy a user HOME or install tools for a kit.

Write output beneath `CONVEYOR_KIT_ATTEMPT_DIR`, outside checkout inputs.
Without a configured `home`, child `HOME` is that private directory; `TMPDIR`
always is. Source changes, resolved executable changes, or changes to a
fingerprinted configured location such as the `GOENV` file during execution
block the result. Report unavailable deployment or external-state information
as `unknown`; executable hashes do not prove all external dependencies stayed
unchanged.

## Operations and uncertain execution

Declare each external mutation with a stable `id` and `target_binding` naming
a permission binding. `reconciliation_required` also requires a bounded
`reconciliation: {argv, timeout_seconds}` entrypoint for each operation. That
entrypoint observes status without repeating the mutation. Compensation is a
new declared and authorized mutation, not an implicit reconciliation action.

An exercise that declares a bound container cannot use `safe_to_replay`,
because an unfinished change must be observed before any replay. It uses
`reconciliation_required` with a reconciliation entrypoint on every operation,
or `operator_action_required` (`component-verification-kit-contract`
invariant 26). Runner rule 8 says what one atomic operation is.

```yaml
      - id: seed-and-read
        description: Seeds one report row in the local database and reads it back through the API.
        stages: [verify]
        kind: script
        argv: ["./seed-and-read.sh"]
        cwd: "."
        timeout_seconds: 300
        prerequisites:
          - {id: docker, kind: executable, environment_binding: docker}
        permissions:
          - {kind: container_use, target_binding: supabase-db}
          - {kind: database, target_binding: supabase-db}
          - {kind: network, target_binding: supabase-api}
        inputs: []
        required_assertions: []
        retry_policy: reconciliation_required
        operations:
          - id: seed-report
            target_binding: supabase-db
            reconciliation:
              argv: ["./observe-seed.sh"]
              timeout_seconds: 60
```

Before launch, the runner durably registers every declared operation. The
child reads `CONVEYOR_KIT_OPERATIONS`, a JSON object with `url`, `nonce`, and
an `operations` map from step IDs to durable operation IDs. POST JSON to that
URL with the `X-Conveyor-Kit-Nonce` header:

```json
{"type":"operation.dispatching","step_id":"create-record","captured_at":"2026-09-22T09:00:00Z"}
```

Wait for a successful response with `DispatchAuthorized: true` before the
provider call. Where the provider supports idempotency, use the durable
logical operation identity and honor its scope and validity window. After the
call, send `operation.completed` with the same step and a fresh capture time,
plus a sanitized `provider_reference`. Do not retry a provider call merely
because the local response was lost. A duplicate start receipt or dispatch
acknowledgement never authorizes another mutation.

Missing completion, timeout and claim loss leave uncertainty, including for
registered steps that never sent a dispatch signal. Inspect the durable record.
Run the declared observation procedure only with approved read access, then
record `applied`, `not_applied` or `unknown` through
`reconcile_verification_operation`, with source, capture time and safe provider
reference. The CLI does not automatically run reconciliation entrypoints.
`applied` preserves the original operation and allows only remaining safe
steps; `not_applied` can admit a fresh dispatch under the replay checks;
`unknown` remains blocked. `operator_action_required` needs authenticated
operator recovery authorization. Changing attempt IDs, context or source SHA
does not clear an unresolved predecessor (`component-verification-service`).

## Evidence and assertions

Call `get_evidence_schemas` under the claim to inspect the closed schema-1
payloads and envelope. Do not invent fields from these summaries:

| Type | Observation or claim retained |
| --- | --- |
| `api_exchange` | Method, sanitized URL, request/response times, status or transport error and safe summaries. |
| `state_observation` | Target, observation method, capture time and structured value or artifact. |
| `assertion_result` | Stable assertion ID, text, expected/actual summaries, `pass`/`fail`/`unknown`, and supporting references. |
| `execution_report` | Safe argv, tool/runtime identity, start/end, exit/timeout/cancellation and sanitized output hashes/truncation. |
| `visual_capture` | Authorized image/video artifact, verified media type, capture tool, target and time. |
| `operator_observation` | Authenticated operator identity, observed fact, time and supporting references. |

Every item preserves capture time separately from receipt time, capturing
actor/tool separately from authenticated submitter, context, attempt, source
revision, subject, governing pins, safe inputs and environment. Kit subjects
carry kit identity/content digest and exercise ID. Ordinary subjects carry
obligation ID/contract digest, without invented kit fields. Artifact hashes
describe retained sanitized bytes. Missing required provenance fails
validation; optional unavailable context is explicit `unknown`
(`component-verification-evidence`).

A tool observation records what a tool saw. An agent assertion interprets
observations and links its basis. An operator observation comes from the
authenticated user endpoint with the operate-gates capability. A child or
local UI nonce cannot establish human identity. Self-reported tool attribution
must remain labeled as such. None of these evidence types grants approval.

Each required assertion needs exactly one passing result with resolvable
support from the same subject and attempt. Missing, failed or unknown required
assertions prevent success even with exit zero. Duplicate assertion IDs are
invalid; a later passing item cannot erase a failed item. Optional assertions
remain visible but cannot substitute for a required ID. Script/hybrid success
also needs exit zero and a successful execution report; interactive/hybrid
success needs an operator observation. Output cardinalities and resolved
operations remain required. `supports` and output counts do not establish
assertion success (`component-verification-service`).

Children can POST `type: evidence` to the run-local channel with a stable
`key`, `evidence_type`, UTC `captured_at` and schema-valid `payload`. The runner
supplies provenance. This channel refuses `operator_observation` and
`execution_report`; the runner creates execution reports itself. Use the
claim-bound artifact/evidence tools when artifacts or explicit supporting
links are needed. Do not treat stdout as automatic typed evidence.

Sanitize credentials, authorization/cookie headers, query values and provider
payloads before capture/upload. The server repeats filtering and validation.
Typed items are limited to 256 KiB and batches to 100 items within the 8 MiB
request limit. Artifact chunks are at most 512 KiB decoded; finalized artifacts
are at most 25 MiB, with a 10 MiB screenshot limit. Binary media needs a
sanitation record and masking attestation. Upload finalization does not attach
the artifact as evidence. Supporting references must resolve without cycles;
older revision evidence remains context and cannot satisfy current outputs.

## Ordinary checks and optional UI

Required checks outside a selected kit use `register_verification_obligation`
before execution. Register the source document/version/section or approved-plan
citation, description and immutable exercise contract. An ordinary
`observation` contract can use an explicit `observation_procedure` and required
typed outputs instead of argv. A missing demonstrated replay basis defaults
to `operator_action_required`. Coverage must map governing instructions and
done criteria to selected exercises or ordinary obligations, including a
justified empty set when appropriate. See the `conveyor-kit-verify` execution
playbook for the registration and coverage wire fields
(`component-verification-service`).

A kit can be scripts alone, or it can carry its own page (REQ-8). Script-only kits
need no UI. An optional `ui` declares argv, a loopback port
from 1 through 65535 and kit-relative assets. `--ui` launches it alongside the
exercise with interaction permission; it receives `CONVEYOR_KIT_UI_HOST` and
`CONVEYOR_KIT_UI_PORT`. The UI must bind to that loopback address. The runner
does not rewrite arbitrary server code to enforce its bind address.

Show repository, kit name/version and run context in the header. Put the
Conveyor name and exact governing document links in a Governance section.
Use consistent labels, spacing, disabled/busy/error states and keyboard-accessible
controls. Exercise implemented APIs through approved bindings and show their
observed exchanges. Do not present a requirement-implementation or acceptance
status dashboard. The loopback relay checks host, origin and nonce; never
store factory tokens in URLs, assets or browser storage. A button click is
neither an authenticated operator observation nor proof of API success
(`component-verification-runner`).

## Validate and deliver

Run `conveyor kit validate <repository-or-manifest-path> --stage verify` with a
`--pin` for each document that governs the task. The flag repeats and takes
`requirement:<id>:<version>`,
`acceptance_criterion:<id>:<version>:<criterion-id>`, and
`system_design:<id>:<version>`. For the example above:

```sh
conveyor kit validate . --stage verify --pin requirement:req-example:3 --pin acceptance_criterion:req-example:3:AC-1.1
```

This offline command checks structure,
paths, committed kit content and selection against caller-supplied pins. It
does not verify their authority, execute code or contact the server. Draft
manifest identity is `working-tree:sha256:<hash>`; source revision is separate.
Uncommitted or ignored kit files cannot produce a committed content digest.

After you push the commit, propose each new kit, as
[Propose a pushed kit](#propose-a-pushed-kit) describes. Send the digest that
this command prints for that commit. Do not wait for the decision: selection and
verification do not need it.

Complete the repository's required Make gates and submit the implementation.
The verifier later runs the submitted revision under its own claim. Preserve
both operator gates and independent review.
