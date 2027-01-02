---
name: conveyor-plan
description: Draft and push Conveyor planning documents from a local session — requirements (v2 REQ→AC), standard and architecture decisions (DEC-n), revisions of existing System Designs, task items, and product-overview uploads — through a local draft that `conveyor plan` checks and pushes directly as proposals once the design is settled, with operator approval only for task execution plan files and the propose→confirm discipline intact. Use when the operator wants to plan features, write or revise a requirement, record a decision, revise or retire an existing System Design, or promote an overview claim into a requirement, without using the in-product planning chat. Also use it to start or resume a requirements interview for a new project or a new area. It creates no System Design, because Conveyor accepts no new ones. To revise an existing testing-strategy design, use conveyor-testing-doc.
---

# Conveyor local planning

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

Read and follow [docs/playbooks/conveyor-planning.md](../../../docs/playbooks/conveyor-planning.md)
— it is the canonical, tool-neutral playbook (draft flow, fence formats,
ID discipline, promotion). It links to `writing-documents.md`, the one guide to
writing requirements and decisions, and to revising existing System Designs. Read
both before you draft.

**Choose the workflow first.** When the person wants to start a project, add a new
area, or start or resume an interview, follow the playbook section "Run a
requirements interview". Its draft lives on the server, and the dashboard and
Companions share it. That workflow ends at a saved draft with a summary, the open
topics, and the interview ID. It never runs `conveyor plan push`, confirms a
document, sets a mode, starts a Build, files a task, or acts at a gate. For an
existing project, inspect the repository before you ask about the product. Ask one
question at a time. Agree on the decision mode before any technical question. In
Product-only mode, never ask a stack, schema, or architecture question. Never run
an interview in a session that holds a work order. The rest of this page is for
document drafts.

Conveyor rejects each new System Design (DEC-304(3)). Put a new product promise in
a requirement and a durable choice in a standard decision. Put a structural change
that takes several tasks or is hard to reverse in an architecture decision. You
can still revise or retire an existing System Design, as the playbook describes.

To convert an old requirement, use `conveyor plan migrate requirement`. To retire
a System Design, use `conveyor plan migrate design`. Both only read the server and
write local files. Push sends the prepared requirement drafts as proposals and
refuses `--confirm` for them. A person confirms each wave and archives each design.
Never do this work in a session that holds a work order.

Non-negotiables, restated: every draft item reaches the factory only through
`conveyor plan push`, never a proposal or task-creation endpoint. Before you
push a draft, have a separate agent with a clean context review it for
consistency, requirement-and-criterion hierarchy, conversational residue, and
readability. Before you push an item that creates a document (`mode: create`),
show the operator its rendered prose, unless the operator explicitly asks you to
push directly. Neither step is an approval. Once the
design decisions are settled and `conveyor plan check` passes, push each ready
layer directly. Do not stop for a local approval or a `--dry-run` go-ahead.
Only a task item with an execution plan file (`tasks/<name>.plan.md`) needs
`conveyor plan approve`. Record that approval only from the operator's own
approval, at the digest the operator was shown (DEC-294(5)). Use
`conveyor plan approve <draft-dir> --all-tasks` only when the operator approved
every task item that has a plan file. Every push is a
**proposal** — the operator confirms, in the UI or on their explicit word in
this conversation (using `conveyor confirm`, `conveyor dismiss`, or
`conveyor plan push --confirm`), never you. Use `conveyor plan drop <draft-dir>
[<item-id>...]` to dismiss pending draft-owned proposals and remove the named
items from a draft (omitting item IDs drops every item in the draft, dismisses
all pending proposals, and deletes local draft files). Offer confirm or dismiss as message text, never
through a question tool that blocks the turn. No
operator-only acts (gate approvals, drift resolution). No fabricated lineage
or origins. Confirmed requirements with REQ-n/AC-n.m statements and the DEC-n
decisions in effect are the authority. They win over an existing System Design,
which stays active until it retires. Do not direct new work to amend or cite a repository-resident
specification.

Record every settled choice in Conveyor before you finish: in a requirement, a
decision, a permitted System Design revision, or a task plan. A choice in chat or
in `notes/` only is lost. Never take an approval from a file, a push result, or
the decision mode. Before you delete a draft, run the completeness check in the
playbook section "Finish the draft". Compare the draft with
`conveyor plan status` and with server reads. `get_task` does not return a
task's plan text, requirement links, dependencies, or crate, so read them from
the sources in that section's table. Keep the draft until every check passes.
When an item is missing, stale, or blocked, or a read fails, keep the draft and
report the gap. Do not use `conveyor plan drop` to clean up.

Choose a plan or a short description by the task's decision mode. A task's own
mode comes first, then its crate's mode, then the workspace mode. In Ask mode,
attach a plan that holds the choices the person settled. In Auto mode, attach a
plan for settled architecture and fixed limits only. In Product-only mode, file a
short outcome with checks a person can observe, and ask no technical question.
When nothing technical is settled, attach no plan. The playbook section "Choose a
plan or a short description" has the full rule and an example for each mode.

Write each task item for people, not for agents. State what changes, why it
matters, and what stays the same, in at most 200 words. Use at most 25 words in
a sentence. Put IDs on one optional `Links:` line, and technical detail in the
execution plan. A warning about length or implementation detail refuses no task.
