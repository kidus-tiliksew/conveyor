---
name: conveyor-testing-doc
description: Revise an existing testing-strategy System Design for a project or repository scope by discovering its real verification surfaces, evidence boundaries, and known gaps first. Use when the operator asks to revise a testing strategy that already exists as a System Design. It creates none, because Conveyor accepts no new System Designs; to record a new rule for judging evidence, use conveyor-plan.
---

# Conveyor testing-strategy documents

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

Read and follow
[docs/playbooks/conveyor-testing-doc.md](../../../docs/playbooks/conveyor-testing-doc.md)
— it is the canonical, tool-neutral method for discovery, testing taxonomy,
verification judgment, evidence, known gaps, and governed scope. It applies only
to a testing strategy that already exists, because Conveyor accepts no new System
Design (DEC-304(3)).

Non-negotiables, restated: every push is a **proposal**; the operator confirms.
Never perform operator-only acts or fabricate lineage, origins, verification,
or governed relationships. Keep this wrapper thin and the canonical guidance
in the playbook.
