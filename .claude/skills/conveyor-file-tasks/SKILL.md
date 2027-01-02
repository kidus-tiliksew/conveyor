---
name: conveyor-file-tasks
description: File implementation work on the Conveyor factory — single tasks or dependency-ordered task sets — via the MCP create_task tool, in the house style the factory's agents implement and review well. Use when the operator says to file a task, a fix wave, or a phase's work breakdown.
---

# Filing Conveyor tasks

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

Read and follow [docs/playbooks/conveyor-task-filing.md](../../../docs/playbooks/conveyor-task-filing.md)
— the canonical, tool-neutral playbook (short descriptions for people,
technical detail in the plan, dependency ordering).

Non-negotiables, restated: phase-sized work is never one task — file a
dependency-ordered set; sibling plans declare file ownership and migration-
number starts; no acceptance criterion may require an operator-only act
(use checkpoint phrasing instead). Before filing, search active and recent
terminal tasks with `list_tasks` repository and text filters, and when a match
exists report its ID and state to the operator and file only on the operator's
direction. Immediately before `create_task`, re-read every cited DEC and
document version, replace or drop superseded or archived citations, and when a
confirmed requirement forbids the requested behavior file no implementation
task and offer the operator a requirement revision with `conveyor-plan`.
The confirmed factory document corpus is
the authority: cite confirmed REQ-n/AC-n.m, DEC-n, and governing System Design
document names or IDs on the `Links:` line, and never direct a task to propose or revise a document;
a document change goes through `conveyor-plan` and is confirmed first. Follow the target repository's own filing and
generated-artifact guidance, and never ban a directory whose generated output
the change must regenerate; if implementation discovers an approved-plan
conflict, require the operator-gated `request_plan_revision` path rather than
an acceptance-criteria exception.

Write task descriptions for people, not for agents. State what changes, why it
matters, and what stays the same. Use at most 200 words, and at most 25 words in
a sentence. These limits are ceilings, not targets. Put IDs on one optional
`Links:` line, and leave it out only when there is nothing to cite. Put
evidence, file paths, line anchors, edit steps, and done checklists in the
execution plan. When a task needs no plan, describe the observable result and
what must stay the same. A warning about length or implementation detail refuses
no task.

Choose a plan or a short description by the task's decision mode. A task's own
mode comes first, then its crate's mode, then the workspace mode. In Ask mode,
attach a plan that holds the choices the person settled. In Auto mode, attach a
plan for settled architecture and fixed limits only. In Product-only mode, file a
short outcome with checks a person can observe, and ask no technical question.
When nothing technical is settled, attach no plan. Read the plan state that the
server returns after filing, and promise no result. After filing, read each task
back from the sources in the "After filing" table, because `get_task` does not
return a task's plan text, requirement links, dependencies, or crate. Keep the
local list until every check passes. When a task is missing or differs, or a
read fails, keep the list and report the gap. The playbook sections "Choose a
plan or a short description" and "After filing" have the full rules.

People who never saw the filing session read the description:
attribute actions and observations to people by name, never personal host aliases,
SSH config names, home-directory paths, or IP addresses. In the plan, carry
evidence inline or cite an uploaded artifact or a PR/task/event reference. Never
point to a file only one machine can read. Never require anyone to preserve or
rely on state only the filer has.
