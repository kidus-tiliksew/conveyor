# Writing requirements, designs, and decisions

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

This is the one guide to writing a good document, for people and for agents. The
[planning playbook](playbooks/conveyor-planning.md) covers the steps around it:
drafting, checking, and pushing.

Write each document for the person who confirms it. They should understand it in
one reading, without the code or your conversation beside them.

## What belongs in a document

A document holds only what a person wants to be asked about before it changes.

| Document | It says | Length ceiling |
| --- | --- | --- |
| Requirement | One user story: who wants what and why, with criteria that prove it | 600 words |
| Standard decision | One durable choice, why you made it, and what you rejected | 500 words, 5 rules |
| Architecture decision | A structural choice, with its target state, transition rules, and rollback plan | 800 words, 5 rules |
| Existing System Design | How the parts fit, and the few rules that hold across files, until it retires | 600 words, 8 steps, 10 rules |

An older requirement that still holds several statements keeps a ceiling of 7
statements as well as its 600 words. The 800 words of an architecture decision
leave out diagram source.

Internal routes, schema fields, tables, and tuning limits live in code. Edge
cases live in tests. Write each rule in one document only.

Requirements and the decisions in effect are the authority. Where an existing
System Design disagrees with one of them, the requirement or decision wins.
Reference documents, such as product overviews, only give context.

## Split, don't squeeze

The ceilings are advice, not targets, and no document is refused for its length.
A length warning asks whether the document does too much. Answer it in one of
these ways:

- Split a broad requirement or decision into two, each with its own purpose.
- Move rules out of a broad System Design into requirements, decisions, or code
  with tests. You can't split it, because Conveyor accepts no new System Design.
- Move implementation detail to code, and edge cases to tests.
- Leave the text alone when it is clear and every part belongs.

Never answer a warning by dropping articles and verbs, or by packing a second
idea into an acceptance criterion. A sentence over 35 words is probably a
run-on: make it two sentences, not a shorter puzzle.

## Clear, natural English

- Use everyday words and the active voice, and say who or what acts.
- Contractions, "-ing" verbs, semicolons, and words like "should" and "may" are
  all fine when they read well.
- Give each list item one rule, and each thing one name throughout.
- Say what something means before you give its identifier. Put the documents you
  depend on in one `Links:` line after the opening, and use words elsewhere.
- State facts you can check. Replace "robust" or "fast" with what happens.
- Describe the result, not how you got there. Leave out the conversation, the
  earlier draft, and ideas nobody will look for.

These rules apply to new and changed text. Don't rewrite a confirmed document
for style alone.

## Requirements

Cover one capability with one user story: who wants an outcome, what they want,
and why. Open with what people get, then write the story as one statement in one
plain sentence. Say nothing about storage, queues, or algorithms unless people
outside the system rely on them.

Every requirement carries acceptance criteria for the behaviors that prove the
capability. Someone outside the code must be able to check each one. Write
"When _X_, the system shall _Y_", with one condition and one result:

> When a search has more matches than one response holds, the response shall
> say that it is truncated and how to continue.

The statement names something people can do; its criteria show that it works. If
a criterion adds a new ability, that ability is a requirement of its own. Once a
version is confirmed, never reuse its REQ or AC IDs, even after you delete them.

Some confirmed requirements hold several statements from before this shape. They
stay valid, and you can revise one without converting it.

## Existing System Designs

System Designs are retiring, and Conveyor accepts no new ones. Each existing
design stays active until every rule in it has a new home or is dropped on
purpose. Until then you can read and revise it. After that, a person archives it.

Put a new rule where it belongs instead:

| New rule | Where it goes |
| --- | --- |
| An export holds every row that the person can see | An acceptance criterion |
| Only the report service builds reports | A standard decision |
| Reports move to their own store, over several tasks | An architecture decision |
| An export tries three times before it fails | Code, with a test |

**When you revise a design**, keep its shape. Open with one or two sentences of
purpose and the `Links:` line. "How it works" numbers the steps that show how the
parts fit. "Rules" numbers what must stay true across files, so that a review can
cite one. End with one governed paths block that lists directories rather than
single files, or an empty list when the design owns no code. Leave out function
descriptions, test lists, task IDs, and removed features.

**When you retire a design**, list each of its rules and say where the rule lives
now: an acceptance criterion, a decision, or code with tests. If you drop a rule
on purpose, say so. Archive the design only when no rule is left without an
answer.

## Decisions

Open with one sentence that states the choice, then add up to five numbered
rules if you need them. The context explains why, and names the requirement
served and any decision replaced. Give each rejected alternative with the reason
it lost.

- A **standard decision** needs nothing more. Most decisions are standard.
- An **architecture decision** is for a structural change that takes several
  tasks or is hard to reverse. After the reasons, its context adds three
  sections under these exact headings:
  - `## Target state` says how the parts fit when the change is done.
  - `## Transition rules` says what must hold while old and new exist together.
  - `## Rollback plan` says how to go back, and when you no longer can.

Conveyor recognizes an architecture decision by those three headings. If one is
missing, the standard ceiling applies. You can add a diagram in a code block
marked `mermaid`. Its source doesn't count toward the 800 words, but its caption
and any other code block do.

## Which document do you need?

| Change | Document |
| --- | --- |
| A fix that restores stated behavior, or a change that breaks no rule | None |
| New behavior that users will see | A requirement first |
| A choice that will bind future work | A standard decision |
| A structural change that takes several tasks or is hard to reverse | An architecture decision |
| A change to a rule that an existing System Design states | A new version of that design, or the rule's new home |

A task never changes the document it implements. Change and confirm the document
first, then file the task.

## Good and bad examples

**A second capability hidden in a criterion.** Scheduling is not proof that
export works.

> Bad: REQ-1: People can export a report. AC-1.1: When a person sets a schedule,
> the system shall email the report every week.
>
> Good: REQ-1: People can export a report. AC-1.1: When a person exports a
> report, the system shall give them a file with every row they can see.
> A second requirement holds the other story. REQ-1: People can schedule a
> report. AC-1.1: When a scheduled time arrives, the system shall email the
> report to the person who scheduled it.

**Leftovers from the conversation.** The reader never saw the earlier idea.

> Bad: As discussed, we are not using a pop-up after all. Exports now run in the
> background instead of blocking the page like a naive design would.
>
> Good: Exports run in the background, so people can keep working.

**A statement that is really a paragraph.** Nobody can cite or test it as one.

> Bad: REQ-1: People can share a report. Links expire. The owner can revoke a
> link, and viewers without an account see a read-only page.
>
> Good: REQ-1: People can share a report through a link that they control.
> Expiry, revocation, and the read-only page become criteria that prove it.

**Robotic or squeezed prose.** Short sentences are not the goal. Clear ones are.

> Bad: The operator does the start of the export. The system does the creation
> of the file. Link: 7 d expiry, owner-only.
>
> Good: When you start an export, Conveyor builds the file and sends you a link.
> Only you can open the link, and it stops working after seven days.
