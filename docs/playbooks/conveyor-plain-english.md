# Conveyor plain-English profile

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

This playbook defines "plain language" for Conveyor guidance (DEC-291).
The profile is a small subset of ASD-STE100 Simplified Technical English.
It adds a word list for people and a glossary of Conveyor names for agents.
A reader with only this playbook can decide if a sentence meets each rule.

Text for a person and text for an agent follow different word rules. A person
who manages tasks reads text with the word list for people. An agent reads
text that can use every glossary name.

## Scope

The profile applies to new and changed text of these kinds
(DEC-291(1), (2); DEC-186(7), (8)):

- Timeline text: progress messages, release and checkpoint reasons, verdict
  summaries, decision reasons, and verification summaries.
- Questions, gate offers, and status lines that a skill sends to an operator,
  in chat or through an out-of-band channel.
- Task descriptions, which people read before the work starts (DEC-291(2)).
- The text of embedded skill wrappers and playbooks.
- The interface text of the Conveyor web dashboard.
- The messages that the `conveyor` and `conveyord` commands print.
- The opening section of an execution plan, the summary of a pull request
  body, and the note that goes with a document proposal
  (req-readable-agent-text AC-2.5).
- Requirements, System Design documents, and decisions, as
  [Documents for the person who confirms them](#documents-for-the-person-who-confirms-them)
  describes (DEC-186(8)).

The profile does not apply to reference documents (DEC-291(3)).

Apply the profile to new and changed text only. Do not rewrite old text only
to meet the profile. A later change to old text brings that text under the
profile.

## Rules

Each rule is a test that a reader can apply to one sentence or one paragraph.

1. **Instruction length.** Write an instruction in the imperative. Use at most
   20 words in an instruction.
2. **Description length.** Use at most 25 words in a sentence that describes
   or explains.
3. **Paragraph size.** Give each paragraph one topic. Use at most six
   sentences in a paragraph.
4. **Active voice.** Use the active voice. Name the actor that does the
   action.
5. **Helping verbs.** Use only "can", "must", and "will" as helping verbs. Do
   not use "should", "would", "could", "may", or "might". You can use "do
   not" for a negative instruction.
6. **One instruction.** Write one instruction in each sentence.
7. **Punctuation.** Do not use semicolons. Do not use contractions such as
   "don't" or "it's".
8. **One name.** Use one name for one item. In text for a person, use the
   name from [Names for people](#names-for-people). In text for an agent, use
   the glossary name.
9. **Noun clusters.** Write noun clusters of at most three words. This rule
   does not apply to identifiers.
10. **No "-ing" verbs.** Do not use the "-ing" form of a verb. A glossary
    name, such as the `running` task state, keeps its form.
11. **Simple words.** Use the simple word when one exists. The table below
    gives common pairs.

| Do not write | Write |
| --- | --- |
| utilize, leverage | use |
| commence | start |
| facilitate | help |
| prior to | before |
| subsequent to | after |
| in order to | to |
| terminate | stop |
| ascertain | find |
| sufficient | enough |
| approximately | about |
| additional | more |
| numerous | many |
| obtain | get |
| indicate | show |
| in the event that | if |
| due to the fact that | because |

## Text for a person

Text that the factory or an agent addresses to a person who manages tasks
has one reader (DEC-186(1)). Write to that person as "you". The person has not
read the design documents. This text includes task descriptions, questions,
gate offers, status lines, timeline text, dashboard text, and command messages.
It follows rules 1 to 11 and four more rules (req-readable-agent-text AC-2.1 to AC-2.3):

12. **Word list.** Use the words in the
    [word list for people](#word-list-for-people) freely. Give any other
    factory word its meaning in the same sentence (AC-2.1).
13. **Meaning before identifier.** Put each identifier after its meaning in
    words, in the same sentence. Never use an identifier in place of its
    meaning (AC-2.2). This rule covers requirement and criterion numbers,
    decision numbers, design names and versions, and task and work order IDs.
14. **One name for people.** Use the name in
    [Names for people](#names-for-people) for each thing that has several
    names today.
15. **Choice first.** In a question, state the choice in terms of the product
    or the code. Then state what each answer causes. Name the gate only after
    that (AC-2.3).

An example of rule 13:

> Before: See AC-2.1.
>
> After: Explain each unfamiliar factory word in the same sentence (AC-2.1).

### Word list for people

A person can read these 41 words without a meaning in the same sentence
(DEC-186(2)). Each word has one line of meaning.

**Places and things**

| Word | Meaning |
| --- | --- |
| workspace | One shared place for repositories, documents, tasks, and the people who work on them. |
| repository | The code project on GitHub that a task changes. |
| task | One change to one repository. It goes through steps until it merges or closes. |
| crate | A group of tasks that you track together. The tasks can share one branch. |
| pull request | The GitHub page that shows the change of a task and its checks. |
| agent | An AI program that plans, changes, checks, or reviews code for a task. |
| Inbox | The dashboard list of the decisions and questions that wait for you. |

**Steps**

| Word | Meaning |
| --- | --- |
| stage | One step of a task, such as plan, implement, or review. |
| triage | The first step. An agent reads a new task and lets it continue or parks it. |
| plan | The step in which an agent writes how it will do the task. The word also names that written plan. |
| implement | The step in which an agent changes the code and opens a pull request. |
| verify | The step in which an agent runs the checks of the repository and records what they show. |
| review | The step in which other agents read the change and approve it or ask for changes. |
| merge | The act that adds an approved change to the shared code of the repository. |

**People and waiting**

| Word | Meaning |
| --- | --- |
| role | What a person can do in a workspace, for example decide at gates or only read. |
| assignee | The one person or outside program that a task is given to. |
| blocked | A task that waits for another task to merge first. |
| gate | A point where a task stops until a person decides. |
| plan approval | The gate where you approve a plan, ask for changes, or reject it. |
| merge approval | The gate where you decide if an approved change merges. |
| plan change request | A request from an agent to change the approved plan, or to plan a task that had no plan. |
| agent question | A question that an agent stopped to ask, because the work needs your decision. |
| parked | A task that stopped with a reason. It waits until a person recovers or closes it. |

**Acts**

| Word | Meaning |
| --- | --- |
| approve | Accept a plan, a change, or a request, so that the work continues. |
| ask for changes | Send the work back to the agent with your instructions. |
| reject | Refuse a plan or a request. A rejected plan closes its task. |
| close | Stop a task without a merge. A closed task does not start again. |
| recover | Put stopped work back, so that an agent can continue it with your instructions. |
| start over | Close a task and make a new task with the same description. |
| confirm | Accept a proposal, so that it becomes the current requirement, design, or decision. |
| dismiss | Refuse a proposal. The current requirement, design, or decision stays as it is. |

**What you read**

| Word | Meaning |
| --- | --- |
| task state | Where a task is now, for example queued, running, merged, or closed. |
| check status | The result of the GitHub checks on the pull request: passed, failed, or pending. |
| done criteria | The list in a plan of what must be true when the task is done. |
| risk level | How much harm a plan or a change can do: low, medium, or high. |
| approvals needed | How many agent reviews and person approvals a change needs before it merges. |
| evidence | A recorded result that shows what a check did and what it found. |

**Documents**

| Word | Meaning |
| --- | --- |
| requirement | A document that states what a customer can see the system do. |
| design | A document that states the parts, rules, and failure behavior of one part of the system. |
| decision | A record of one choice that people confirmed, with its reasons. |
| proposal | A new or changed requirement, design, or decision that waits for a person to confirm or dismiss it. |

### Names for people

For a person, one thing has one name (DEC-186(4)). This table gives the name
for each thing that has several names today.

| Thing and its other names | Name for people |
| --- | --- |
| The reader: operator, user, human | you |
| Send work back: request changes, bounce, changes requested | ask for changes |
| Put stopped work back: redispatch, requeue, resume | recover |
| An agent returns work: release, checkpoint, hand back | give work back |
| A task that ended with no merge: cancelled, abandoned | closed without a merge |
| The execution plan: spec, specification, plan version | plan |
| A task that waits for a person: `awaiting_human`, Awaiting human, held | needs you |
| The commit that was reviewed: reviewed head, head SHA, judged head | commit the agent reviewed |

When you name a commit, explain it as a saved version of the code. Keep a
reply label, such as `Request changes`, exactly as the gate tables give it.

## Documents for the person who confirms them

A person reads and confirms each requirement, System Design document, and
decision. Write each one for that person first (DEC-186(8)).

- Open the statement of a decision with one sentence that says what is
  decided.
- Write a statement with more than one rule as a numbered list. Put one rule
  in each item.
- **Requirement.** After the title, say what people get and why.
- **Component and feature design.** Give both designs a title and one or two
  sentences about their purpose.
- Requirement: 250 words. Design: 600 words. Decision: 120 words. A sentence
  has at most 25 words. These limits are ceilings, not targets (DEC-191).
- After the opening, put dependencies on one line:
  `Links: <requirements, decisions and designs>`. Use words elsewhere, not
  requirement, criterion or decision numbers (DEC-189).
- Apply the profile to new and changed text of these three kinds, as advice.
  Code, identifiers, commands, paths, quoted text, and official names stay
  exempt.
- Rewrite confirmed documents in batches after the checks and guidance ship.
  Until its batch, keep the current shape. Add no detail that fails the content
  test. In a reference document, list each removed rule and its new home: code,
  a test or nowhere. Find the sensitive areas in that repository's own
  `AGENTS.md` or `docs/AGENTS.md`, and in the confirmed workspace decisions.
  File a task to add a test for each removed rule in those areas that has no
  test, even when its new home is nowhere (DEC-190).

## Exemptions

- **Fixed text.** The profile never changes code, identifiers, commands,
  paths, quoted text, or official names (DEC-291(3)). Keep them exactly as
  they are. A fixed statement that Conveyor ships byte for byte is quoted
  text. The citation-scope statement is an example.
- **Short labels.** A button, a column header, a state badge, or another
  label of one word or a few words follows only rules 8 and 14. A label for a
  person uses the word list for people or a name for people.
- **Advice only.** A profile finding is advice (DEC-291(4)). A reviewer can
  note a finding. No gate, CI job, or validator fails on a profile finding
  alone.

## The timeline rules stay

The first-sentence rules of req-readable-agent-text AC-1.1 to AC-1.3 apply
in full. The profile adds to these rules and does not replace them.

- The first sentence of a triage summary tells what the task asks for. It
  also tells if the task proceeds, or why triage parked it.
- The first sentence of other timeline text tells what happened and what
  happens next.
- The first sentence contains no work order or session identifiers. It also
  contains no file paths, migration numbers, commit SHAs, or REQ, AC, or DEC
  identifiers.
- Put the identifiers that other instructions require in later sentences.

## Glossary

The profile accepts these names as written in text for an agent. Each name
has one entry and one short description. In text for a person, give a name
that is not in the [word list for people](#word-list-for-people) its meaning
in the same sentence.

### Profile names

| Name | Description |
| --- | --- |
| finding | A place where text breaks a profile rule. A reviewer can note it as advice. |
| helping verb | A verb that goes before a main verb, such as "can" in "can start". |

### Factory names

| Name | Description |
| --- | --- |
| agent | The AI program that works in a session. |
| bounce | The return of a task to implement after a reviewer requests changes. |
| checkpoint | A stop where an agent releases its work order and asks an operator for a decision. |
| claim | The act by which a session takes a work order. A claim holds a lease. |
| corpus | The confirmed requirements, System Design documents, and decisions of a workspace. It is the design authority. |
| decision | A record with a DEC-n identifier. It states one confirmed choice and its reasons. |
| drift | A difference between the repository and the confirmed corpus, for example after a merge outside Conveyor. |
| evidence | A recorded result that shows what a check did and what it found. |
| factory | One Conveyor installation: its server, its workspaces, and the people and agents that do its work. |
| finding dispute | A gate where an operator adjudicates disputed review findings after an author escalates a rejected head. |
| gate | A point where a task stops until an operator decides. |
| implement | The stage in which an agent changes the code and opens a pull request. |
| kit | A repository verification kit. It declares checks that the verify stage runs. |
| lease | The time limit of a claim. A session renews it, or the work order returns to the queue. |
| merge approval | The gate at which an operator decides if an approved task merges. Its field is `merge_approval`. |
| operator | A person who decides at gates and confirms documents. |
| plan | The stage that writes the execution plan of a task. The word also names that plan. |
| plan state | The field that tells if a task needs a plan and if its plan has approval. |
| reference document | An informative document, such as a product overview. It is never authority. |
| requirement | A document of REQ-n and AC-n.m items that states what a customer can see the system do. |
| review | The stage in which a reviewer agent reads the change and submits a verdict. |
| review finding | A structured P1-P4 issue recorded on a review verdict, tracked until resolved or adjudicated. |
| review seat | One reviewer place in a review round. Each seat has its own work order and session. |
| session | One agent conversation in a harness. It claims work orders under its own session ID. |
| stage | One step of a task: triage, plan, risk, implement, verify, or review. |
| System Design document | A document that states the boundaries, surfaces, invariants, and failure behavior of one component or feature. |
| task | One change to one repository. It moves through stages until it merges or closes. |
| timeline text | The text that the task timeline shows, such as progress messages and verdict summaries. |
| triage | The stage that reads a new task. It lets the task proceed or parks it with a reason. |
| verdict | The result that a triage or review agent submits. |
| verify | The stage that runs kits and other checks and records their evidence. |
| work order | The unit of work that a session claims for one stage of one task. |
| workspace | One set of repositories, documents, tasks, and members in a factory. |

### State names

The dashboard shows these state names. The second column lists the labels
that the dashboard prints for each name.

| Name | Dashboard labels | Description |
| --- | --- | --- |
| `claiming` | Claiming | A new task before intake completes. |
| `queued` | Queued, Waiting for an agent, Ready | A task or work order that waits for a session to claim its next work order. |
| `running` | Running, Working | A task with a claimed work order, or a check that has started. |
| `awaiting_human` | Awaiting human, Needs you, Plan gate, Merge gate, Finding dispute | A task that waits for an operator decision at a gate. |
| `approved` | Approved | A task that review approved. It waits for its merge. |
| `merged` | Merged, Finished | A task whose pull request merged. The task is done. |
| `closed` | Closed | A task that stopped without a merge. |
| `parked` | Parked | A task that stopped with a reason until an operator recovers it. |
| `claimed` | In progress | A work order that a session holds under a live lease. |
| `submitted` | Submitted | A work order whose session submitted its result. |
| `completed` | Completed, Planning completed | A work order that finished. As a plan state, the task has an approved plan. |
| `cancelled` | Cancelled | A work order that stopped and will not run. |
| `timed_out` | Timed out | A work order that passed its execution deadline. |
| `stale` | Stale, Went stale in the queue | A legacy state of a work order. The factory returns the work order to `queued`. |
| `not_required` | No plan required | A plan state. The task goes to implement without a plan. |
| `needed` | Planning needed | A plan state. The task needs a plan before implement. |
| `awaiting_approval` | Plan awaiting approval | A plan state. A plan waits for operator approval. |

### Status labels

The dashboard also shows these labels for checks, entries, and task map groups.

| Label | Description |
| --- | --- |
| Blocked | A task that waits for a dependency to merge. |
| Failed | A job or check that ended with an error or a failed result. |
| Passed | A check that ended with a pass. |
| Pending | A check that has not started. |

## Examples

Each pair shows the usual shape of timeline text and the same text under the
profile. The "Before" text breaks the profile on purpose. The identifiers in
these pairs are samples.

**Progress message.**

> Before: Claimed 260101-abc123-implement-1, worktree is set up at base
> 1a2b3c4d; now implementing plan step 3 (AC-2.1), should be quick.
>
> After: I added the install check and will test whether it protects your
> files. The check serves the done criterion that the installer leaves files
> you wrote alone (AC-2.1). I started from commit 1a2b3c4d, a saved version of
> the code.

**Release reason.**

> Before: Releasing since done criterion 4 can't be met without amending
> component-example v12 clause 7, which would conflict with DEC-40; operator
> input needed.
>
> After: I stopped because the plan replaces your files without permission,
> and you must decide whether to change the plan. The fourth done criterion
> tells the installer to replace each file. The install design says that the
> installer never replaces a file you wrote (component-example v12, clause 7).
> You can change the plan, or ask for a change to that design.

**Review verdict summary.**

> Before: LGTM overall, tests look solid, though the rollback path might be
> worth a second look; requesting changes on AC-1.3 only.
>
> After: The change installs the skill correctly, but one refusal case has no
> test, so the implementer must add it. AC-1.3 needs a test for an unmarked
> file at the destination. CI holds evidence for the other criteria.

**Operator gate question.**

> Before: Plan for 260101-abc123 is ready. I'd recommend approving since it's
> low risk. Reply approve or changes (default: approve).
>
> After:
>
> 1. Do you want the installer to protect files you wrote?
> 2. Approval starts work. Changes send the plan back with your instructions.
>    Rejection closes the task. If you wait, nothing changes.
> 3. Plan approval gate: [Protect your files](https://conveyor.example/tasks/260101-abc123).
> 4. I can record your reply: Approve · Request changes · Reject · Wait.

The gate question gives no default and no recommendation. It states the
choice first, then the effect of each reply, then the gate and the task link.

## Check list

Read the text once for each item before you send it.

1. In timeline text, check that the first sentence tells what happened and
   what happens next.
2. In timeline text, move each identifier out of the first sentence.
3. Count the words in each instruction. Keep the count at 20 or fewer.
4. Count the words in each description. Keep the count at 25 or fewer.
5. Keep each paragraph to one topic and six sentences or fewer.
6. Name the actor of each action.
7. Replace "should", "would", "could", "may", and "might".
8. Remove semicolons and contractions.
9. Replace each "-ing" verb that is not a glossary name.
10. In text for an agent, use the glossary name for each Conveyor item.
11. Break each noun cluster of four or more words.
12. Replace each hard word with its simple word from the table.
13. Keep code, identifiers, commands, paths, quoted text, and official names
    exactly as they are.
14. In text for a person, give each factory word outside the word list for
    people its meaning in the same sentence.
15. In text for a person, put each identifier after its meaning.
16. In text for a person, use the name from the table of names for people.
17. In a question to a person, state the choice, then the effect of each
    answer, then the gate.

## Source

This profile takes its rule types from ASD-STE100 Simplified Technical
English, Issue 7 (https://www.asd-ste100.org). This profile is not an
official ASD document. ASD owns ASD-STE100 and its dictionary. Conveyor ships
only its own profile text and glossary. Conveyor does not ship the ASD-STE100
dictionary word list or a copy of a third-party skill (DEC-291(5)).
