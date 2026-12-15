# Concepts

Three ideas explain most of Conveyor's design: the software factory, the
knowledge graph, and the light-to-dark spectrum of factory operation. If you
understand these, the rest of the docs read as implementation detail.

## The software factory

Generating code is easier than it has ever been. Checking that the code
matches product intent is now the bottleneck, and it is a bottleneck that
gets worse as agents get faster: a queue of unsupervised agents can ship
more unread code per day than a team can read.

A factory is the answer to this shape of problem. You do
not inspect every screw; you fix the process so that inspection happens at
the points where mistakes can happen, and you make every unit traceable
so that when something is wrong you know what else is affected.

Conveyor applies that answer to agent-written software:

- Intent is written down before work starts. Requirements, System Design
  documents, and decisions are drafted by anyone, agents included, but only
  an operator confirms them, and only confirmed documents are authority.
  This is [the document corpus](document-corpus.md).
- Work flows through stations. A [task](tasks.md) passes triage, an optional
  plan gate, implementation, optional kit verification, and independent
  review, each an explicit stage with its own contract. The server rejects self-review and unstructured
  verdicts the way a factory rejects an uncalibrated gauge.
- Inspection is placed where mistakes change the product or its
  architecture: document confirmation, plan approval, merge approval, and
  the review contract that forces every delivery to be judged against
  pinned authority.
- Deviation is detected, not prevented. Merges that touch governed code
  without engaging the design, deliveries that outlive the intent they
  served, changes made outside the pipeline entirely: each raises a
  [signal](misalignment.md) for human judgment rather than a hard stop.

Conveyor coordinates work, it does not execute it. Agents run on your machines with
your credentials, edit in ordinary Git worktrees, and deliver through
ordinary pull requests. There is no hosted sandbox and the server never
holds your agent CLI credentials; the only model key it keeps is its own,
for the in-process triage and planning stages.

If you deleted Conveyor tomorrow, the repository,
the PRs, and the review trail would all still be sitting in Git and GitHub,
readable without it.

## The knowledge graph

A factory that cannot trace its parts is just a fast way to make defects.
Conveyor's answer is that every meaningful act appends an event, and lineage
edges are projected from those events. 

The graph is a projection: a rebuild replays the ledger and regenerates every
edge kind the projector owns. It keeps the rows it cannot regenerate and
reports them, and it leaves retained history of other kinds in place.

The result is one connected graph from intent to delivery. A planning session
produces requirements, designs, bundles, and task blueprints; each document
reaches its versions, and each version supersedes its predecessor. A
requirement and the requirement version current at attachment serve tasks;
design versions govern tasks and repository paths; a blueprint plans its task;
tasks depend on tasks, dispatch work orders, are submitted as pull requests,
and merge as commit ranges; a task that is started over is succeeded by its
replacement; work orders produce verdicts supported by evidence; proposals
point back at the task or session that authored them. Ask it in either
direction:

- "What delivered this requirement, who reviewed it, against which design
  version?" `conveyor lineage show requirement <id> --node-type
  task,work_order,verdict,system_design_version` walks from the requirement
  to the tasks it served, the design versions that governed them, their work
  orders, and the verdicts they produced. Each node carries its depth, the
  edge path that admitted it, and its status: task state, version status,
  and verdict outcome and reviewer seat. The walk is
  `GET /v1/lineage/{type}/{id}` with `include=depth,path,status`, and the
  read-only MCP tool `get_lineage`.
- "If I change this document, which merged work was built on the old
  version?" `conveyor lineage impact requirement <id> --outdated` (or
  `system_design <id>`) lists merged tasks that a superseded version served or
  governed, with their merged commit ranges. The read is
  `GET /v1/lineage/{type}/{id}/impact?outdated=true`.
- "What relates to this record, and how?"
  `GET /v1/lineage/{type}/{id}/related` lists the records linked to one task,
  requirement, System Design, or decision. It groups them by relationship, with
  a count and the newest records first. `limit` sets the items per group, from
  1 to 50, and the default is 10. `total_capped` marks a count that is a lower
  bound. Decisions and code paths come from a document's current confirmed
  version, and a System Design's tasks come from its older versions too. Use it
  for lists about one record. Use the walk for paths through the graph and for
  consulted documents, which form no group. Use the impact read to compare the
  versions that merged work was built on. [Tasks](tasks.md) describes every
  relation.

The graph is a working memory. 

When an agent claims a work order, a traversal of the graph supplies its context:
the served requirements, the governing designs, the neighboring tasks and
artifacts, each item tagged with the edge path that justified serving it.

Conveyor has no separate memory store. Durable knowledge belongs in
the corpus, where it is versioned, confirmed, and citable, not in a pile of
recollections nobody governs.

## Light and dark factories

Manufacturing distinguishes a lit factory floor full of people from a
"lights-out" factory that runs with nobody inside. Agent-driven software
has the same spectrum, and most teams genuinely need both ends of it in the
same week: hands-on for the subtle refactor of the payments code, hands-off
for the long tail of chores.

Conveyor treats the light level as configuration.

Running light, a person is in the loop at every step. Tasks start at
planning needed, so an agent writes a plan and a person approves it at the
plan approval gate, and merge approval is on. The operator starts an agent
session in their own harness, asks it to work the task with the
`conveyor-work` skill, watches it work, and answers each gate in the
conversation or on the dashboard. A task carries no reservation: to keep work
on one person's machines, assign it to them (DEC-125(3)).

Running dark, the queue moves with little attention. Tasks start at no plan
required, or at planning completed with a plan the filer approved at intake,
and merge approval is off. A coordinating agent session following the
`conveyor-coordinate` skill starts a separate agent thread for each claimable
order, review rounds are staffed by isolated reviewer agents, and approved
work merges without a click. Every order is still claimed by an agent session
a person started; nothing claims work automatically (DEC-97). The [monitor](misalignment.md#the-monitor)
watches the repository and post-merge CI, and files reconciliation tasks for
what it finds. The operator's job collapses to the attention queues:
pending proposals, drift, staleness.

Because the plan state and merge approval are set per task, with workspace
defaults, the practical answer is rarely one end. The workspace default can
be dark while the tasks that touch governed architecture start at planning
needed, keep merge approval on, or carry an assignee. See
[Plan state](tasks.md#plan-state) for how a task's plan state is set and
changed. Bounce limits are the backstop for the dark end: review rounds that
keep failing park the task at a human gate after `max_bounces` rounds rather
than burning tokens forever.

Document confirmation is operator-only at every light level; a task implements confirmed documents and proposes none (DEC-102), and no proposal becomes authority on its own. Misalignment signals are
likewise never auto-resolved. 

The darkest configuration Conveyor supports is a factory that writes, reviews, and merges its own code all night, and still cannot change what it is supposed to be building without a human saying so in the morning.
