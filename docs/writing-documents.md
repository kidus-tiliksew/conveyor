# Writing requirements and designs

The [planning guide](planning-guide.md) shows how you and an agent write
documents together. This guide shows what a good document looks like.

The code and tests hold the details that you do not need to decide.

## Four kinds of document

Each kind of document has one job. Do not put one job in a different kind of
document.

| Document | It tells the reader | It changes when |
| --- | --- | --- |
| Requirement | What users get | You change what you promise to users |
| Decision (DEC-n) | Why you made a choice, and what you did not choose | You change the choice |
| Component design | What must stay true in one part of the system | A rule or a public surface of that part changes |
| Feature design | How one large change will go into the system | Before the work starts. Then it closes. |

The code tells how the system works today. Do not copy that into a document.
A copy of the code becomes incorrect when the code changes.

## What a document holds

A requirement, a design and a decision hold only what a person would want to be
asked about before it changes. Keep routes, fields, tables and limits in code.
Keep edge cases in tests.

Each kind of document has a limit. Requirement: 250 words. Design: 600 words.
Decision: 120 words. A sentence has at most 25 words. These limits are
ceilings, not targets.

After the opening, put dependencies on one line:
`Links: <requirements, decisions and designs>`. Use words elsewhere, not
requirement, criterion or decision numbers.

## Requirements

A requirement tells what users get. It does not tell how the system does it.
Write one capability in each requirement document.

After the title, say what people get and why. Write at most 7 statements of one
plain sentence each. Add a criterion only to rule out a mistake the statement
permits. Use "When _X_, the system shall _Y_."

A good criterion:

> When a search has more matches than one response holds, the response shall
> state that it is truncated and how to narrow or continue it.

It gives one condition and one result. You can write a test for it, and you do
not have to speak to a person.

Criteria with problems:

| Criterion | Problem |
| --- | --- |
| The search shall be fast. | You cannot prove that it is false. |
| Search results shall be cached in Redis for 30 seconds. | It tells how, not what. Users do not see the cache. |
| Results are truncated because long responses fill the agent context. | It gives a reason. Put the reason in a decision. |

More rules:

- Do not use a REQ or AC ID again after you delete it. Old code comments and
  reviews still refer to it.
- Write each rule in one document only.

## System Designs

Give both designs a title and one or two sentences about their purpose. Add the
Links: line. Under How it works, number up to 8 steps that show how the parts
fit. Under Rules, number up to 10 rules that apply across files. End with one
governed paths block.

The rules are the most important part. Give each rule a number. Then a
review can refer to it. This rule is from Conveyor:

> A rating that could not be completed never counts as low. A malformed or
> unreadable declaration gives high.

Do not put these items in a design:

- descriptions of functions, queries, or cache keys
- lists of tests (give the name of the test suite)
- task IDs, pull request numbers, or plans for future work
- descriptions of features that you removed

Each design also lists the code that it governs. Use directories, not
individual files. Then a new file in that directory does not change the
design. Each path must have only one design.

## Component designs and feature designs

There are two types of System Design. This split is the most important rule
in this guide.

### Component designs

A component design is for one part of the system that will stay for a
long time. Use a component design when all of these are true:

- The part will continue to exist if you add no new features.
- You can tell its purpose in one paragraph.
- It owns code in one or more directories.

There are two kinds of component:

- A **domain component** owns one capability from the database to the
  screen. Examples: review, lineage, risk review.
- A **platform component** gives the rules that all other components obey.
  Examples: storage, the HTTP API. It does not give the name of a specific
  feature.

Do not split one capability across many layers.

### Feature designs

A feature design is a plan for one large change. The change has many tasks,
or it changes many components. Name the component versions the change affects.

A feature design obeys three rules:

- **It governs no code.** All code has a component owner. Thus, no other task
  has a reason to change the feature design.
- **It closes.** The last task moves each permanent rule into its component.
  Then the feature design goes into the archive. A new capability becomes a
  new component.
- **A small change does not have one.** If one task does all the work, the
  task and its plan are sufficient.

```mermaid
flowchart LR
  P["Plan the<br>change"] --> F["Feature design"]
  F --> T["Tasks do<br>the work"]
  T --> C["Rules move into<br>components"]
  C --> A["Feature design<br>goes to archive"]
```

File the last task, which closes the feature design, with the other tasks.
If you do not, the feature design stays open. Before we made these rules, six
of our feature designs stayed open after all of their work was complete. Other
tasks continued to change them, and no person was able to find the current
rules.

### Which document is necessary?

| Change | Document |
| --- | --- |
| A bug fix that gives the behavior that a design already states | None |
| A change in one component that changes no rule | None |
| A change to a rule or a public surface | A new version of the component design |
| A change with many tasks in many components | A feature design |
| A new capability that will stay | A feature design that closes into a new component |
| A choice that is important for future work | A decision |
| New behavior that users will see | A requirement first |

## Tasks do not change documents

A design is a contract. The task that it controls cannot change it.

Change the document first, with your agent. Then confirm the new version and
file the tasks. If an agent finds an incorrect document during a task, the
agent stops and tells you.

We tried the other method first. The tasks changed almost three documents
each, and no person had time to read all the changes. A task that writes its
own rules gets no real review.

## What we learned

- **Detail makes more changes.** Our designs increased from 75,000 to 227,000
  words in four weeks. Each cache key or test name in a design made the next code
  change into a design change.
- **Reviewers use the rules.** When a review referred to a design, it almost
  always referred to a rule. The descriptions around the rules did not help.
- **Compare each sentence with the code.** When we wrote our designs again,
  checkers found 28 errors in the first two documents. Eight of these errors
  were bugs in the code, not in the document.
- **Small components stay stable.** Our narrow designs have few versions.
  One broad design has more than a hundred.

## Before you approve a draft

- Does each item need your agreement before it changes?
- Does the draft follow its shape and limits?
- Do the paths match the design?
- Is the same rule in two documents?
- Does a feature design govern no code? Does it have a last task that closes
  it?
- Did you compare each statement about the system with the code?

## More information

[The document corpus](document-corpus.md) gives the format of each document
and tells how you confirm a proposal. The
[planning playbook](playbooks/conveyor-planning.md) has the templates that
your agent uses.
