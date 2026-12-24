# Known limitations

These are the accepted boundaries of the Phase 4.7 implementation. Historical
sandbox-era limitations were retired with the execution-plane demolition, and
launcher-era ones with the removal of the run command, workers, and local
execution setups (DEC-104; DEC-97).

## External work-order usage is self-reported

Operator-owned agents report cumulative token usage, and optional cache counts,
cost, and resolved model, through `report_usage`, the REST usage route, or
`conveyor order report-usage`. Conveyor persists it with `self_reported: true` as
observational audit data; it does not gate claims, progress updates, or
submissions from those values. Wall-clock timeouts remain enforced
independently. Conveyor cannot independently verify an external provider's token
counts or a reported cost.

A report through `report_usage` or the REST usage route can also name the harness
that the session runs in. Conveyor keeps that name only in the report's event and
does not verify it. `conveyor order report-usage` has no flag for it.

In-process stages record exact input/output/cached token counts returned by the
Responses API. Their transcripts pass through the normal redaction path.
Conveyor calculates no USD cost for them.

## Work-order clocks are independent

A claim may request a lease of at most one hour. Expired claims return to the
queue when work orders are listed or claimed, but reclaiming never extends the
fixed execution deadline that began at the first successful claim. An unclaimed
order that reads `stale` past the queue-retention timeout (default `24h`) needs no
agent action: the order clock returns it to the queue with
`work_order.redispatched` (DEC-117(2)). An operator can return one sooner with
`conveyor order recover` (`POST /v1/work-orders/{id}/recover`), and no MCP tool
does this. Phase 4.7 has no heartbeat tool; long work should claim again after
expiry or choose a lease matching the expected operation.

## Legacy task retries cannot add pinned intake context

Tasks created before pinned requirement and governance context was recorded do
not have an intake snapshot to preserve. Retrying one of those legacy tasks
while supplying new context returns HTTP 409 instead of silently changing the
authority of the existing task. Create a new task when new context is required;
retries remain valid only with the task's original context.

## Task worktrees are local operator state

Task intake stores a canonical branch name and selected base as metadata; it
does not create a local or remote ref. The operator-owned implementation agent
must resolve a dedicated checkout with `conveyor checkout <task-id>` and then
push that exact branch before review (component-git-delivery). Worktree registrations and
paths remain local to the operator's clone; Conveyor stores the assigned branch
and base but does not centrally track or clean those local directories. The CLI
therefore performs the safety checks and returns the local path on each use.

## Artifacts are stored in Postgres

Artifacts are content-addressed and limited to 25 MiB per upload. This is
appropriate for context files and dogfood scale, not large binaries. Object
storage is intentionally outside the accepted pre-Beta scope.

Artifact links carry a durable semantic role. `task_context` identifies
operator- or user-supplied context that an in-process stage may receive;
`generated_audit` and `generated_output` remain task/workspace-owned and
downloadable but are never model inputs. In particular, successful, failed,
and self-reported transcripts keep their existing content-addressed,
redacted audit path without accumulating on retries or human redirects.
Migration 027 classifies historical artifact-backed transcripts from their
existing transcript/job/task relationship, while retaining unclassified
historical attachments as task context.

## In-process image and failure diagnostics

OpenAI Responses requests send supported PNG, JPEG, non-animated GIF, and WEBP
artifacts as Base64 data URLs in `input_image.image_url`; images are never sent
as generic `input_file` parts. Conveyor validates the declared image format
before provider submission, while the provider determines whether the
configured model supports image input. Conveyor does not silently switch
models.

Durable failure evidence identifies the phase (`attachment_preparation`,
`attachment_validation`, `client_validation`, `provider_response`,
`retry_exhausted`, or `response_validation`) and records
safe provider/model, attachment type/count, attempt count, HTTP status,
provider code, and upstream request ID fields when available. Credentials,
authorization headers, and binary attachment bytes are omitted and the
transcript still passes through normal redaction. Transport failures, HTTP 429
responses, and retryable 5xx responses retain the bounded three-attempt policy.

## A failed store answers one server error

A request whose store fails gets 500 with no detail, also when the store could
take the same request a moment later. Earlier versions answered some of these
failures with 503 `retryable` and `Retry-After: 1`, on the feedback signal and
report routes, the environment, crate and reply link routes, and the restart of
a task. A sender that waited for that answer now gets the 500. The answer does
not say whether anything was recorded, so read the current state before you send
a write again. A full rate table and a spent limit keep their own answers with
`Retry-After`.

## Mechanical verification is repository-owned

Conveyor opens the pull request and audits review, but repository CI performs
tests and other mechanical verification. The optional verify stage runs
repository-declared verification kits and ordinary checks on an operator's
machine, under a verify claim, and seals the resulting evidence for review.
Conveyor hosts no verification runner, and a passing kit supplies evidence
only. It never grants acceptance or operator approval. See
[Authoring verification kits](playbooks/conveyor-kit.md) and
[Executing verification kits](playbooks/conveyor-kit-verify.md).
