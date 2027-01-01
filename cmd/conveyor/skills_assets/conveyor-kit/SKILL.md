---
name: conveyor-kit
description: Draft and propose verification kits for confirmed acceptance criteria, and author or extend kits, manifests, operations, evidence contracts and optional UIs under an approved implementation claim. Use after a person confirms a requirement or a revision of one, to find criteria without a check and draft a plain-English scenario and expected result, and when a task adds or changes `.conveyor/kits/manifest.yaml` or a kit it declares.
---

# Author a verification kit

Citation scope: the REQ, AC, DEC, and component IDs in this guidance, and its
other requirement, design, and reference IDs, cite the Conveyor product's own
design corpus, not the corpus of the factory you work in. Task work cites the
working factory's own confirmed corpus, as the delivered contract directs.

Read and follow [docs/playbooks/conveyor-kit.md](../../../docs/playbooks/conveyor-kit.md).
It is the canonical playbook for this skill.

After a person confirms a requirement, draft checks for its uncovered criteria.
That work reads the repository and edits nothing. Only an implementation claim
whose approved plan covers the kit can edit the manifest and the kit files. Call
`propose_verification_kit` only for a pushed commit. A person approves each
scenario and expected result, and a work-order session never decides one
(req-verification-kits AC-8.5).

Write manifest schema 2, with a
description for every kit, exercise and required assertion, and convert a
schema-1 manifest to schema 2 when extending it. Keep tool observations, agent
assertions and authenticated operator observations distinct. No result grants
acceptance or operator approval (req-verification-kits REQ-8/AC-8.4).
