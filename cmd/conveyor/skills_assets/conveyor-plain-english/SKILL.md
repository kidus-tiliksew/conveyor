---
name: conveyor-plain-english
description: Write Conveyor text for people and agents under the plain-English profile, with its rules, word list for people, names for people, exemptions, and glossary of Conveyor names. Use it when you write text for a person who manages tasks or for an agent. This text includes timeline text, operator questions, gate offers, skill or playbook text, dashboard interface text, `conveyor` or `conveyord` messages, a task description, the opening of an execution plan, a pull request summary, and a document proposal note. Requirements, System Design documents, and decisions follow the writing guide in the conveyor-plan skill instead.
---

# Conveyor plain-English profile

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

Read and follow
[docs/playbooks/conveyor-plain-english.md](../../../docs/playbooks/conveyor-plain-english.md).
It holds the profile rules, the word list for people, the names for people,
the exemptions, the glossary, the examples, and the check list.

Non-negotiables, restated:

- Apply the profile to new and changed text only.
- Write text for a person to "you". Give each factory word outside the word
  list for people its meaning in the same sentence.
- Put each identifier after its meaning in the same sentence.
- In a question, state the product or code choice, then the effect of each
  answer, then the gate.
- Apply the profile, as advice, to a task description. People read it before the
  work starts.
- Apply the profile, as advice, to the opening of an execution plan, a pull
  request summary, and a document proposal note.
- Do not apply the profile to requirements, System Design documents, and
  decisions. They use the natural English of `writing-documents.md`, which the
  `conveyor-plan` skill holds.
- Never change code, identifiers, commands, paths, quoted text, or official
  names.
- Treat a profile finding as advice. No gate, CI job, or validator fails on a
  profile finding alone.
- Keep the first-sentence rules for timeline text in full.

Keep this wrapper thin. The playbook holds the canonical guidance.
