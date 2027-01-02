# The document corpus

The corpus is the factory's design authority: the confirmed requirements and
active decisions that tasks are implemented and reviewed against. System Design
documents are retiring. Conveyor accepts no new ones, and each existing one
stays active until it retires (DEC-304). Everything else in Conveyor is machinery
for getting work to agree with these documents, or for noticing when it doesn't.

That makes the corpus the center of the factory in a concrete sense. Served
requirements become the acceptance criteria a reviewer must classify the
delivery against. Confirmed decisions are citable authority. The remaining System
Designs that govern paths are pinned into review context and armed as drift
tripwires.

When the corpus is empty, reviews have nothing
to hold work to and the misalignment machinery has nothing to detect, and
Conveyor degrades into a task queue.

## The two tiers

Documents are either normative or informative.

Normative documents can be cited and gate reviews: requirements, decisions, and
the System Design documents that have not retired. Requirements and decisions
take precedence over a System Design. Only a System Design that governs paths
arms drift.

Informative documents are reference material: product overviews, roadmaps,
anything uploaded as Markdown. They carry no authority (DEC-304(5)) and cannot be
cited, on purpose. When a claim in an overview should become enforceable, an
operator promotes it into a requirement, and Conveyor records a `derived_from` link back to the overview
when that requirement is confirmed. Informative documents never restate
acceptance criteria (DEC-201(2)).

## Requirements

A requirement document has two parts: an explanation written for people, and
one `conveyor:requirements` code block that Conveyor parses. The explanation
can say whatever helps a reader.
At proposal time, the first non-blank line must be a non-empty `# <title>` heading, and lines beginning with `REQ-n:` or `AC-n.m:` or a YAML `- id: REQ-`/`- id: AC-` item must stay inside the requirements fence; inline identifier citations remain legal.

A requirement is a black-box contract and each requirement document covers
one capability. It does not prescribe storage, services, queries, queues, or
algorithms unless that mechanism is itself a public contract (DEC-201(1)).

````markdown
# Sign-in recovery

Operators need to recover a lost sign-in without database surgery.

```conveyor:requirements
- id: REQ-1
  statement: The system shall issue a fresh sign-in link for an existing account.
  user_story:            # optional, all three fields or none
    as_a: operator
    i_want: to reissue a sign-in link from the host
    so_that: a locked-out teammate can get back in
  acceptance_criteria:   # IDs are AC-<parent>.<m>
    - id: AC-1.1
      statement: When the email has no account or invitation, the system shall issue no token.
```
````

A requirement can name one parent requirement of its workspace in `parent_id`,
so requirements form a tree. The parent is outside the Markdown text. Each
version stores its own parent, and only a confirmation changes the current one.
A proposal that states no `parent_id` keeps the current parent, and an empty
`parent_id` makes the requirement a root. Conveyor refuses a parent that does
not exist or is archived, and a link that makes a cycle. It checks the link
again at confirmation, when the parent must also have a confirmed version. A
link that already holds stays valid after its parent is archived, so the text of
the requirement can still change.

### The story format

Each version has a `format`. A version without one is `legacy`, and the rules
above are all that apply to it. A version in the `story` format has exactly one
statement in its code block. That statement carries the complete `user_story` and
at least one acceptance criterion. The block holds one YAML list with only the
fields shown above. Conveyor refuses any other `story` proposal. Conveyor cannot check that a criterion states one result that people can
observe, so a reviewer does.

These fields are outside the Markdown text, beside `parent_id`, on
`POST /v1/requirements` and `POST /v1/requirements/{id}/versions`:

| Field | Meaning |
| --- | --- |
| `format` | `legacy` or `story`. A confirmed `story` requirement cannot return to `legacy`. |
| `related_requirement_ids` | Requirements elsewhere in the tree, as references. Two requirements can name each other. |
| `legacy_replacements` | What replaced each old statement and criterion, in a `story` version only. |

A proposal that leaves out a field, or sends `null`, keeps the confirmed value. An
empty list removes the links. A new link needs a requirement that is not archived,
and confirmation also needs that requirement to have a confirmed version. A link
adds nothing to a task. A task receives a related requirement only when the task
names it.

### Old statement numbers after a conversion

The first confirmed `story` version of a legacy requirement converts it. That
version needs one `legacy_replacements` entry for each statement and criterion of
every confirmed legacy version, also for a number that stays in use. A number
that only a draft used has no entry:

```json
{"source_id": "AC-2.1", "target_requirement_id": "req-export", "target_criterion_id": "AC-1.1"}
```

A statement is replaced by a requirement, and a criterion by a criterion. The
target is the converted requirement itself or a confirmed `story` requirement
below it in the tree. Later versions keep every entry. Such a version can give an
entry another target but cannot remove it. Confirmation records the version of
each new target in `target_version`.

`GET /v1/requirements/{id}/resolve/{localID}` answers what an old number names
now. The original requirement ID is part of the question, because numbers repeat
across requirements. The answer gives the target requirement, its version, the
statement or criterion, and whether the target is active authority. A
confirmed replacement answers before a new statement with the same number. When a
later version dropped the criterion, the answer shows the recorded version and is
not active authority. `?version=N` reads only that version of the original
requirement, so a later conversion does not change its answer. Agents use
`local_id` on the MCP tool `get_document` for the same lookup.

## System Design documents

Conveyor rejects each new System Design (DEC-304(3)). You can still revise or
[retire](#retiring-a-system-design) an existing one. Put each new rule in one of
these places instead:

- **A requirement** and its acceptance criteria hold new public behavior.
- **A decision** holds a durable choice that constrains future work.
- **Code with tests** holds implementation detail.

An existing System Design document is Markdown describing a mechanism, with
exactly one `conveyor:governs` code block declaring the code it governs. Each
revision is a complete replacement and keeps that block:

````markdown
```conveyor:governs
- repo: api
  paths:
    - internal/dispatch/**
    - internal/httpapi/mcp.go
```
````

Conveyor reads the governed paths from this code block and nowhere else;
there is no separate scope field to fill in. That means a document cannot
describe one scope in its text and register a different one. Paths are
relative to the repository root, and `**` matches across directories. Each
document also has a category, which a revision never changes.

The governs block does double duty. It selects which designs are served as
pinned authority when a task touches those paths, and it arms
[drift detection](misalignment.md): a merge whose task held the design records
a merge judgment with no drift, and any other change to the governed paths
records drift (`component-monitor-drift`).

A document that owns no code, such as an existing feature design (DEC-194(3)),
declares its repository with an empty path list:

````markdown
```conveyor:governs
- repo: api
  paths: []
```
````

The empty list is a scope that matches nothing, not a repository-wide wildcard
(`req-task-authority-boundary` REQ-5). Conveyor does not serve the document as
repository authority, no submitted diff attaches it, and no merge raises drift
against it. A task receives the document only through explicit attachment,
which pins a version as usual. The document still has exactly one code block,
and the list must be written out: a repository entry with an absent or null
`paths` is refused, so a misspelled key cannot empty a scope.

### Retiring a System Design

A System Design stays active until each of its rules has one of these outcomes
(DEC-304(3); `req-task-authority-boundary` REQ-6):

- The rule moves to an acceptance criterion of a requirement.
- The rule moves to a decision.
- The rule moves to code with tests.
- The rule is retired, because nobody needs it.

An operator then archives the design. Some active decisions that the design
cites can have no link to a requirement or a code path. Conveyor lists those
decisions in a warning, so that you can link them with
`conveyor decision set-scope`, as [Decisions](#decisions) describes. The warning does not block
the retirement (`req-task-authority-boundary` AC-6.1). The
[planning playbook](playbooks/conveyor-planning.md#retire-a-system-design) gives
the steps.

## The document standard

[Writing requirements, designs, and decisions](writing-documents.md) is the one
guide to what a document holds, its shape, its length ceilings, and its prose
(DEC-295(1)). Conveyor's planning playbooks and skills teach every factory that
standard (DEC-201). Conveyor encodes neither design shape as a document kind or
lifecycle state, and a category selects no behavior.

### Categories and IDs

These conventions describe the designs that exist. They are not a reason to
create one. An existing component design has the category `Component design` and
an ID `component-<name>`. An existing feature design has the category
`Feature design` and an ID `feature-<name>`, and it governs no path (DEC-194).
The `conveyor` workspace's HTTP API, MCP protocol, and web dashboard documents
count as platform components although they name specific features (DEC-201(5)).

A feature design retires when its change is done, as
[Retiring a System Design](#retiring-a-system-design) describes.

### Path ownership

Two component designs never govern the same path (DEC-194(5)). A path that no
design governs needs none, so do not widen a design to cover new code. Historical
evidence (point-in-time measurements, incident reconciliations, retained
screenshots) and narrative guides that restate no mechanism are governed by no
document.

## Decisions

A decision (DEC-n) records a settled judgment: a statement, its context, and
the alternatives rejected. All three fields are required, which is the point;
a decision without recorded alternatives is just an opinion. Decisions are
workspace-wide and citable even where no System Design governs.

The text of a decision is never edited. A decision changes by supersession: propose a new
decision naming the confirmed one it supersedes, and when the new one is
confirmed, one transaction marks the predecessor `superseded` and the
successor `confirmed`. Two confirmed decisions can never supersede the same
predecessor. Superseded decisions stay visible and stay in review context,
labeled as superseded, so a reviewer can tell a stale citation from an
unknown one.

A decision also states its `kind`, `standard` or `architecture`, a plain
`summary`, and what it governs: `requirement_ids`, and `governs` with a
repository and its path globs. A proposal that uses any of these fields must
give a summary and at least one requirement or path. The requirements must be
confirmed, and the repositories must be in the workspace. An architecture
decision also requires `target_state`, `transition_rules`, and `rollback_plan`,
or text under a heading in its `context` for each one that is missing.
A proposal without these fields stays valid as a standard decision, and one
short line of its statement serves as its summary.

A person who can confirm documents can replace what an active decision
governs without replacing the decision. Send the whole new link set with
`conveyor decision set-scope <id> --file <json-file>` or
`POST /v1/decisions/{id}/scope`:

```json
{"requirement_ids": ["req-example"],
 "governs": [{"repository": "app", "paths": ["src/**"]}]}
```

- Send both lists. An empty list clears that kind of link.
- The decision must keep at least one requirement or code path.
- The same checks as a proposal apply. Each requirement must be confirmed in
  this workspace, each repository must belong to it, and each path must be a
  repository-relative glob.
- A pending, dismissed, or superseded decision keeps its links.
- The statement, context, rejected alternatives, status, owner, and
  replacement chain stay as they were. No supersession flag opens.
- Conveyor records a `decision.scope_updated` event. It names the person and
  holds the old links and the new links.
- A repeat with the same links changes nothing and records nothing. The
  request has no version check, so a repeat after someone else's change
  replaces it. After a lost answer, read the decision's current links before
  you send the file again.
- Only a person's sign-in or personal access token can make the change. A
  Companion token, an environment key, and every MCP tool are refused. The
  server refuses a request that carries a work order's client token, and the
  command sends nothing while a work order's variables are set.

Every decision shows who wrote it (`author_kind`) and who owns it now
(`owner_kind`), each `human` or `factory`. A person who can confirm documents
adopts a factory decision with `POST /v1/decisions/{id}/adopt`. The decision
then belongs to people, and its factory authorship stays on the record. The
factory cannot replace a decision that a person owns.

The `lifecycle` follows from the status. A `proposed` decision is `pending`, a
`confirmed` one is `active`, and a `dismissed` or `superseded` one is `lapsed`.
Only an active decision is authority. A decision that the factory records for a
task stays pending through review. It becomes active when the task merges and
lapses when the task closes without a merge. Nobody can confirm it earlier. A
merge waits when the mode does not permit such a decision, and adopting or
dismissing it ends that wait. A merge also waits when no passed review judged the
decision, which an adoption does not replace, when a person owns the decision
to be replaced, or when something else already replaced it. Then only dismissing
the task's decision ends the wait, and a person can propose the replacement. The
merge refusal names every waiting decision with the act that ends its wait. An
agent records one with its plan or its change, as
[Factory decisions](mcp.md#factory-decisions) describes.

The server mints DEC-n IDs from a per-workspace sequence; like requirement
IDs, they are never recycled.

## Precedence and confirmation order

When confirmed documents disagree, a requirement wins over a decision, and both
win over an existing System Design (DEC-304(2); `component-document-corpus`
rule 1). Requirements hold the public contract, decisions constrain the chosen
direction, and a remaining design describes the mechanism within those
constraints. Reference documents carry no authority.

Confirm requirements before the decisions that cite them, then confirm
decisions before the design revisions that cite both (DEC-201(3)). A pending
document has no authority, so this order prevents a proposal from depending on an
unconfirmed premise.

## Propose, then confirm

No document changes directly. A person confirms each new or changed requirement
and each revision of an existing System Design (DEC-304(1)). Until then, the
proposal confers no authority. This one rule is load-bearing enough that it shows
up in several places:

- A session holding a work order authors no requirement and no System Design
  (DEC-300(1)). When its work would require changing one, it stops at an
  authority-conflict checkpoint and describes the conflict. A plan or
  implementation order can record a pending factory decision, but only when the
  task's decision mode permits that engineering choice (DEC-300(2)). That record
  is not a document proposal: review judges it with the change, and it takes
  effect at merge, as [Decisions](#decisions) describes. Versions a task authored
  earlier keep that origin in history.
- Planning sessions push proposals over REST: an operator-side agent session
  drafts the document and submits it, following the
  [planning playbook](playbooks/conveyor-planning.md).
- The monitor drafts amendment proposals when an operator resolves drift as
  intentional.

Every version records its origin (the task, drift record, or operator
session that authored it) as provenance. Origin is never authority; no
origin confirms itself.

Confirmation is operator-only (`confirm_documents`) and moves forward only.
Confirming version N retires every earlier unconfirmed version (for
requirements) or dismisses it (for designs); the content survives, it just
becomes permanently unactionable. Attempting to confirm a version older than
the current one returns a conflict. Versions are immutable and strictly
monotonic per document.

A requirement or System Design document's listed title follows the heading of
the version an operator confirms. When the confirmed version's first non-blank
line is a non-empty `# <title>` heading that differs from the listed title,
the confirmation updates the title in the same transaction and records a
`requirement.title_changed` or `system_design.title_changed` event naming the
previous title, the new title, the confirmed version, and the confirming
actor. Proposing a version never changes the title, and the document ID and
slug never change, so citations, URLs, and lineage keep working
(`req-document-operating-surfaces` AC-6.1).

The same capability may dismiss one pending requirement or System Design
version directly. The version keeps its immutable content, statement IDs,
dismissal actor, and dismissal time in history, but leaves pending and
attention projections and can never be confirmed later. Direct dismissal does
not archive or delete the document, and confirmation still resolves earlier
pending versions as described above. The Dismiss and Revise dialogs accept an optional
operator note, shown beside the dismissal record in version history.

Operators holding both `propose_documents` and `confirm_documents` can use
Revise on a pending requirement or System Design proposal in the queue or its
document attention surface. The dialog loads the full proposal, names its origin
and version, and compares edits with the confirmed version. Submit proposes a
new operator-origin version, then confirms it with the reviewed current version
in `If-Match`; confirmation dismisses earlier pending versions. Validation errors
keep the edits open. If confirmation fails, the replacement remains pending and
the dialog directs the operator to review it again. Decisions have no Revise action.

The Pending proposals page collects every undecided proposal, with its age,
its origin, and confirm and dismiss actions, so an operator can see at a glance how
much authority is undecided. A pending proposal holds no task's work, including
one a task authored before DEC-102; see
[Misalignment](misalignment.md#pending-proposals).

## How documents reach a task

Requirements and designs attach to tasks, at intake (`requirement_ids` /
`system_design_ids` on task creation) or later from the task page. The two
attachment kinds age differently, on purpose:

- A requirement attachment stays live: the task is always served the
  document's current confirmed version.
- A design attachment pins the confirmed version current at attach time.
  Reviews judge against the pinned version even if a newer one is confirmed
  later. The pin only moves forward at a recorded step when the task next
  enters implementation, never silently.

Triage may suggest attachments but never makes them; its suggestions wait as
proposals for an operator to confirm or dismiss.

A work order carries the session's instructions, plan, done criteria, and served
requirement statements with their REQ and AC IDs. It names the governing System
Design documents and decisions without carrying their bodies (DEC-196). A
session finds and reads design text over MCP by search, outline, and section
read, each of which accepts a version (DEC-196(1)). Review orders get a snapshot
frozen at claim time, and reviewers must return structured assessments
classifying their citations against exactly that authority. The layers are listed
in [What a work order carries](tasks.md#what-a-work-order-carries).

## Planning from an agent session

You author documents from an agent session in your project checkout,
following the [planning playbook](playbooks/conveyor-planning.md); the
skills installed by `conveyor skills install` wrap it. The session explores the repository and
the existing corpus, drafts the document in full, and pushes it over REST as
a proposed version. Every push is a proposal; you confirm it from the
pending proposals queue. The same discipline covers new requirements,
revisions, decisions, and promotions from reference material.

## Traceability

The implementer names the served REQ-n and AC-n.m IDs in the pull request
description. Code comments give the reason for the code and hold no REQ-n,
AC-n.m, or DEC-n ID. Reviewers classify citations into disjoint lists (cited,
unknown, unserved or ungoverned, superseded) in every verdict, and the server
checks the lists against the pinned authority. The result is that `git blame`
on a governed file leads to a commit and its pull request, the pull request
carries the task link, the task leads to the requirement version it served,
and the requirement leads back to every delivery that served it. That chain is
the [knowledge graph](concepts.md#the-knowledge-graph).

### Operator dismissal notes

The requirement and System Design confirm and dismiss REST routes accept an
optional `note` string under the existing `confirm_documents` capability.
The server trims surrounding whitespace and accepts at most 2000 Unicode
characters; a longer note returns HTTP 400 before any write. Empty or absent
notes preserve the existing response and event shapes. MCP mutations do not
accept notes.

Direct dismissal records the note on that version. Confirmation records it on
every earlier pending version dismissed by the transaction. History exposes
`dismissal_note` beside the existing actor and timestamp, without changing
content or statement identifiers. The existing dismissal events add `note`
only when present; requirement supersession keeps `requirement.version_retired`.
A note stays on the dismissed version's history. It is not document authority,
and no task or work-order context carries it (req-260810-23b69f REQ-5, AC-5.1,
AC-5.3, AC-5.4).
