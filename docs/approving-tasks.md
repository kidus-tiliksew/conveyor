# Approving and managing tasks

This page is for a person who approves plans, approves merges, and keeps
tasks moving. It says what each card asks you, what each button does, and
what to do when a task stops. You need only the dashboard. Each section also
gives the command for people who prefer a terminal.

For how tasks work inside, read [Tasks](tasks.md). You do not need it to use
this page.

## How a task moves

A task is one change to one repository. Agents do the work in steps:

1. **Triage.** Conveyor reads the new task and decides if work can start.
2. **Plan.** An agent writes a plan, when the task needs one.
3. **Implement.** An agent changes the code and opens a pull request.
4. **Verify.** An agent runs the repository's checks, when the workspace uses
   this step.
5. **Review.** Reviewer agents read the change. They approve it or send it
   back to the agent that made it.
6. **Merge.** The pull request merges.

A workspace chooses if a person approves the plan and if a person approves
the merge. Those two approvals are the decisions you meet most often.

Conveyor's server starts no agent. A step waits until an agent session takes
it, so a task can read "Queued" for some time.

## Where to look

- **Inbox.** It has three groups. "Decisions" holds what needs your
  judgment. "Waiting on other tasks" holds tasks that wait for another task
  to merge. "Automatic work" holds what Conveyor does by itself. "Automatic
  work" also holds stops that need one act by a person and no judgment, such
  as putting stopped work back in the queue. Look there when a task seems
  idle.
- **The task page.** The card at the top says what the task waits for.
- **A terminal.** `conveyor task status <task-id>` prints the same statement.
  `conveyor inbox` lists the Inbox, and `--band decisions`, `--band blocked`,
  or `--band automatic` shows one group.

## Three facts that hold for every decision

1. **Closing is final.** "Reject" and "Close" both end the task. Nothing
   reopens it. To try again later, make a new task. "Start over" works
   only on a task that is not closed.
2. **Closing does not change GitHub.** The pull request stays open. Only
   "Start over" tries to close the old pull request.
3. **Roles.** A maintainer or an operator decides at every card on this
   page. Only an operator confirms or dismisses a document proposal.

## The decisions

Each heading below is the title the card shows.

### Approve plan

An agent wrote a plan and no code exists yet. The card asks if this plan is
the right way to do the task.

| Button | What it does |
| --- | --- |
| Approve plan | Approves this plan. An agent can then start the work. |
| Ask for changes… | Sends the plan back to the planning agent with your notes. The new plan comes back to you. |
| Reject | Closes the task for good. No work starts. |

Some workspaces rate the risk of a plan first. The task then reads "Rating
plan risk", and this card shows when the rating is done.

Commands: `conveyor task approve <task-id>`,
`conveyor task redirect <task-id> --reason changes-requested -m "<notes>"`,
`conveyor task reject <task-id> --reason rejected`.

### Approve plan revision

The agent doing the work stopped and says the approved plan must change. The
card shows its request.

| Button | What it does |
| --- | --- |
| Approve revision | Stops the current work. A planning agent writes a new plan, and you approve that plan at "Approve plan" before work restarts. So you decide two times. |
| Decline… | Keeps the plan. The same work continues with the direction you type. |
| Reject | Closes the task for good. |

Commands: `conveyor task plan-revision approve <task-id>`,
`conveyor task plan-revision decline <task-id> -m "<direction>"`,
`conveyor task plan-revision reject <task-id>`.

### Approve merge

The review passed. The card asks if the change merges.

| Button | What it does |
| --- | --- |
| Merge | Approves the change and merges the pull request now. The button shows only when GitHub says the pull request can merge. |
| Approve only | Records your approval and merges nothing. The card becomes "Merge branch", and a person must still press "Merge". |
| Request changes… | Sends the change back to the agent with your notes. A new review runs, and the task returns to this card. Your request counts as one bounce. |

When a workspace needs more than one approval, the first button reads
"Approve" until enough people have approved.

Commands: `conveyor task merge <task-id>`, `conveyor task approve <task-id>`,
`conveyor task request-changes <task-id> -f "<notes>"`.

### Merge branch

The change is approved and waits for a person to merge it.

| Button | What it does |
| --- | --- |
| Merge | Merges the pull request. If the pull request changed after the review, Conveyor starts a new review instead, and the task returns here when that review approves. If the change conflicts with newer changes, Conveyor asks an agent to fix the conflict. |
| Close… | Closes the task for good. |

Command: `conveyor task merge <task-id>`.

### Checks hold the merge

This card shows when a person does not approve merges in the workspace.
Conveyor was about to merge, and a check on the approved change failed, is
stuck, or could not be read.

The usual fix is not a button. Run the check again on GitHub. When it
passes, Conveyor merges by itself.

| Button | What it does |
| --- | --- |
| Merge | Merges the pull request without the checks, and records that you chose to. |
| Close… | Closes the task for good. |

A card titled "Grant Checks read" means GitHub refused to show Conveyor the
checks. Give the workspace GitHub App permission to read checks.

### Settle review

The agent and the reviewers did not agree within the number of rounds the
task allows. You break the tie.

| Button | What it does |
| --- | --- |
| Approve | Accepts the change as it is, against the last review. It does not merge at once. Where a person approves merges, the next card is "Merge branch". Elsewhere Conveyor merges when the checks allow. |
| Ask for changes… | Sends the change back to the agent with your direction, and allows a fresh set of rounds. |
| Reject | Closes the task for good. |

A card titled "Settle planning output", or a similar title that names
another step, means that step gave a result Conveyor could not use, several
times. "Ask for changes…" runs that step again with your notes.

Commands: `conveyor task approve <task-id>`,
`conveyor task redirect <task-id> --reason changes-requested -m "<direction>"`,
`conveyor task reject <task-id> --reason rejected`.

### Resolve finding dispute

The agent that made the change disagrees with a problem a reviewer reported.
The card lists each disputed problem. For each one, choose "Upheld",
"Overruled", or "Won't fix", and write your reason. An upheld problem goes
back to the agent to fix. When you uphold none, you can approve the task in
the same act.

### Agent question

An agent stopped and asks you something. The card shows its question.

| Button | What it does |
| --- | --- |
| Answer… | Sends your text to the stopped work. An agent can then take the same work again. Nothing is lost. |

Three titles mean the question is about a document the task follows:

| Title | Meaning | What to do |
| --- | --- | --- |
| Cited revisions need a decision | A document the task follows has a proposed change. | Confirm or dismiss that proposal on its Inbox card or on the document page. Then answer the agent. |
| Cited revisions are confirmed | The documents are now up to date. | Often nothing: Conveyor continues the work by itself. If the card stays, press "Recover with direction…". |
| Cited documents need a revision | The agent says a document is wrong or out of date. | Someone must propose a corrected document first. Then answer the agent. |

Command: `conveyor order recover <order-id> --direction "<answer>"`.
`conveyor task status <task-id>` shows the order ID.

### Confirm an outcome

A verifying agent ran a step that changes something outside Conveyor, such
as a deploy, and could not see the result. Look at the real system. Then
press "Record dispositions…" and answer "Applied" or "Not applied" for each
attempt, with a reason. You cannot change these answers later.

Command:
`conveyor task recover <task-id> --disposition applied --reason "<text>"`,
or `--disposition not_applied`.

### Decide on a parked task

Triage decided that work cannot start. "Why it is parked" gives the reason.

| Button | What it does |
| --- | --- |
| Recover | Runs triage again. Nothing about the task changes first, so triage can park it again. |
| Start over | Closes this task and makes a fresh copy that starts at triage with the reason and note you type. Conveyor also tries to close the old pull request. The copy needs its own plan approval. Tasks that waited for the old task do not move to the copy. |
| Close | Closes the task for good. |

Commands: `conveyor task recover <task-id>`,
`conveyor task restart <task-id> --reason "<text>" --note "<text>"`,
`conveyor task close <task-id>`.

### Dependency unsatisfiable

A task this one waits for was closed and never merged, so this task can
never start. Decide if it can go ahead alone. If it can, remove the
dependency in the header of the task page. If it cannot, close the task.

Command: `conveyor task unlink <task-id> <dependency-id>`.

### Document proposal

Someone proposed a new version of a requirement or a System Design
document, or a new decision. Agents follow the confirmed documents, so this
card changes what agents do. "Confirm" puts the proposed version in force.
"Dismiss" turns it down for good. Only an operator can press them.
[The document corpus](document-corpus.md) says more.

### Feedback report

A watcher reported a problem from the running product. Decide if it needs a
task. [Feedback reports](feedback-reports.md) says what a report holds
and which acts it offers.

## When a task stops and asks nothing

These stops need no judgment. Most need one act.

| What you see | What happened | What to do |
| --- | --- | --- |
| Needs recovery | An agent gave the work back and asked nothing, or its session ended. | Press "Recover". An agent can then take the work again. |
| Timed out | An agent ran past the time limit of its step. | Often nothing: Conveyor puts the work back by itself a limited number of times. After that the card reads "Recovery exhausted". |
| Recovery exhausted | Conveyor already put this work back as often as it may. | Press "Recover". |
| Dispatch exhausted | Conveyor could not start the next step after several tries. "Why dispatch stopped" gives the cause. | Fix the cause. Then press "Redispatch". |
| Review recovery | The review stopped before it finished. | "Recover round" lets the reviewers who stopped continue, and keeps the verdicts already given. "Retry round" starts the review again with every reviewer, and earlier verdicts of that review no longer count. |
| Merge conflict | The change conflicts with newer changes, and Conveyor's own tries to get it fixed ran out. | Press "Fix merge conflict". An agent fixes the conflict, and the change is reviewed again before it merges. |
| Forge failure | Conveyor could not write to GitHub. | Check that GitHub works and that the Conveyor GitHub App is connected. The card clears when a later write succeeds. |
| Dispatch failing, Claims failing | The server has a fault. | Tell the person who runs the server. |
| Unclaimable | No agent is allowed to take the work. | Read the reason on the task page. |
| Queued | No agent has taken the work yet. | Start an agent session, or wait for one. |
| Blocked | The task waits for another task to merge. | Nothing. |

One command covers most rows:

```text
conveyor task recover <task-id>
```

It reads what the task waits for and does the matching act. When the task
needs nothing, it says so. When it cannot help, it names the command to use.

## When an agent offers a recovery you do not understand

Each stop on this page has one act. An agent sometimes describes a stop in
its own terms, such as claims, leases, and pinned versions, and offers
several plans with many steps. Before you choose one, open the task page or
run `conveyor task status <task-id>`. They state what the task waits for and
which acts exist. If the agent's plan is not one of those acts, tell the
agent to follow the status statement.

## Words on the cards

| Word | Meaning |
| --- | --- |
| stage | One step of a task: triage, plan, implement, verify, or review. |
| work order | The piece of work for one stage. An agent takes it, does it, and hands it in. |
| claim | An agent has taken a work order. No other agent can take it at the same time. |
| lease | The time limit of a claim. The agent extends it while it works. If the agent goes silent, the claim ends. |
| release | An agent gives a work order back before it finishes. |
| checkpoint | A release that comes with a question for a person. |
| recover | Put stopped work back in the queue, so that an agent can take it again. |
| redispatch | Tell Conveyor to try again to start the next step of a task. |
| bounce | A reviewer sent the change back to the agent that made it. |
| gate | A point where a task stops until a person decides. |
| head | The newest commit of the pull request. The "reviewed head" is the commit the reviewers read. |
| parked | Set aside. Nothing happens until a person acts. |
| stalled | Work is stopped and no agent can take it until someone recovers it. |
| disposition | Your answer about one attempt in "Confirm an outcome": it applied, or it did not. |
