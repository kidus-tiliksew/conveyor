# The document corpus

The corpus is the factory's design authority: the confirmed Requirements,
System Design documents, and decisions that tasks are implemented and
reviewed against. Everything else in Conveyor is machinery for getting work
to agree with these documents, or for noticing when it doesn't.

That makes the corpus the center of the factory in a concrete sense. Served
requirements become the acceptance criteria a reviewer must classify the
delivery against. Governing designs are pinned into review context and armed
as drift tripwires. Confirmed decisions are citable
authority. 

When the corpus is empty, reviews have nothing
to hold work to and the misalignment machinery has nothing to detect, and
Conveyor degrades into a task queue.

## The two tiers

Documents are either normative or informative.

Normative documents can be cited, gate reviews, and arm drift: Requirements,
System Design documents, and decisions.

Informative documents are reference material: product overviews, roadmaps,
anything uploaded as Markdown. They cannot be cited, on purpose. When a claim
in an overview should become enforceable, an operator promotes it into a
requirement, and Conveyor records a `derived_from` link back to the overview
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

A System Design document is Markdown describing a mechanism, with exactly one
`conveyor:governs` code block declaring the code it governs:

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
document also has a category; the operator names it at creation and it never
changes.

The governs block does double duty. It selects which designs are served as
pinned authority when a task touches those paths, and it arms
[drift detection](misalignment.md): a merge whose task held the design records
a merge judgment with no drift, and any other change to the governed paths
records drift (`component-monitor-drift`).

A document that owns no code, such as a feature design (DEC-194(3)), declares
its repository with an empty path list:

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

## The document standard

[Writing requirements, designs, and decisions](writing-documents.md) is the one
guide to what a document holds, its shape, its length ceilings, and its prose
(DEC-295(1)). Conveyor's planning playbooks and skills teach every factory that
standard (DEC-201). Conveyor encodes neither design shape as a document kind or
lifecycle state, and a category selects no behavior.

### Categories and IDs

A component design has the category `Component design` and an ID
`component-<name>`. A feature design has the category `Feature design` and an ID
`feature-<name>`, and it governs no path (DEC-194). The `conveyor` workspace's
HTTP API, MCP protocol, and web dashboard documents count as platform components
although they name specific features (DEC-201(5)).

When a feature design closes, it is archived naming its successors
(DEC-194(4)). Operator-side planning authors the component versions that take
over its rules, because a task authors none (DEC-195(1)).

### Path ownership

Every source, test, build, configuration, and mechanism-documentation path is
governed by exactly one component design (DEC-194(5)). Historical evidence
(point-in-time measurements, incident reconciliations, retained screenshots) and
narrative guides that restate no mechanism are governed by no document
(DEC-194(5)).

## Decisions

A decision (DEC-n) records a settled judgment: a statement, its context, and
the alternatives rejected. All three fields are required, which is the point;
a decision without recorded alternatives is just an opinion. Decisions are
workspace-wide and citable even where no System Design governs.

Decisions are never edited. A decision changes by supersession: propose a new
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
dismissing it ends that wait. A merge also waits when a person owns the decision
to be replaced, or when something else already replaced it. Then only dismissing
the task's decision ends the wait, and a person can propose the replacement. No released setting lets the factory record decisions
yet, so every decision is written by a person today.

The server mints DEC-n IDs from a per-workspace sequence; like requirement
IDs, they are never recycled.

## Precedence and confirmation order

When confirmed documents disagree, read requirements first, decisions second,
and System Design documents third (`component-document-corpus` rule 1).
Requirements hold the public contract, decisions constrain the chosen direction,
and designs describe the mechanism within those constraints.

Confirm requirements before the decisions that cite them, then confirm
decisions before the designs that cite both (DEC-201(3)). A pending document has no
authority, so this order prevents a proposal from depending on an unconfirmed
premise.

## Propose, then confirm

No document changes directly. Every write is a proposed version, and a
proposal confers no authority until an operator confirms it. This one rule is
load-bearing enough that it shows up in several places:

- A task never proposes. A session holding a work order implements confirmed
  documents and authors no version (DEC-195); when its work would require
  changing one, it stops at an authority-conflict checkpoint and describes the
  conflict. Versions a task authored earlier keep that origin in history.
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
pending proposals queue. The same discipline covers new documents,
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
