package core

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// InterviewBuildMaxTasks bounds the tasks that one Build files. Each root of
	// the draft tree gives one.
	InterviewBuildMaxTasks = 50
	// InterviewBuildTaskMaxBytes bounds one task description. A longer one would
	// have to lose text that the person reviewed.
	InterviewBuildTaskMaxBytes = 64 << 10

	interviewTitleMaxRunes = 100
	interviewTitleMaxBytes = 180
)

// InterviewCorpusRequirement is one draft requirement as Build would create it.
type InterviewCorpusRequirement struct {
	LocalID  string
	ParentID string
	ID       string
	Title    string
	Prose    string
	// Statements holds one statement with the draft's criteria in order.
	Statements []RequirementStatement
}

// CorpusRequirements maps the draft tree to new requirement documents, each
// parent before its children. The IDs follow from the interview and the draft
// IDs, so every read of one revision shows the same mapping.
func (i Interview) CorpusRequirements() []InterviewCorpusRequirement {
	corpus := i.CorpusRequirementIDs()
	children := map[string][]InterviewRequirement{}
	for _, node := range i.State.Requirements {
		parent := ""
		if node.ParentID != nil {
			parent = *node.ParentID
		}
		children[parent] = append(children[parent], node)
	}
	mapped := make([]InterviewCorpusRequirement, 0, len(i.State.Requirements))
	var add func(string)
	add = func(parent string) {
		for _, node := range children[parent] {
			mapped = append(mapped, corpusRequirement(node, corpus[node.ID], corpus[parent]))
			add(node.ID)
		}
	}
	add("")
	return mapped
}

// CorpusRequirementIDs gives the document ID of each draft requirement.
func (i Interview) CorpusRequirementIDs() map[string]string {
	ids := make(map[string]string, len(i.State.Requirements))
	for _, node := range i.State.Requirements {
		sum := sha256.Sum256([]byte(i.WorkspaceID + "\x00" + i.ID + "\x00" + node.ID))
		slug := RequirementSlug(interviewTitle(node.Text))
		if len(slug) > 40 {
			slug = strings.Trim(slug[:40], "-")
		}
		ids[node.ID] = "req-" + slug + "-" + hex.EncodeToString(sum[:6])
	}
	return ids
}

func corpusRequirement(node InterviewRequirement, id, parentID string) InterviewCorpusRequirement {
	text := strings.TrimSpace(node.Text)
	mapped := InterviewCorpusRequirement{LocalID: node.ID, ParentID: parentID, ID: id, Title: interviewTitle(text)}
	mapped.Prose = "# " + mapped.Title
	if text != mapped.Title {
		mapped.Prose += "\n\n" + text
	}
	statement := RequirementStatement{ID: "REQ-1", Statement: text}
	for index, criterion := range node.AcceptanceCriteria {
		statement.AcceptanceCriteria = append(statement.AcceptanceCriteria, AcceptanceCriterion{ID: fmt.Sprintf("AC-1.%d", index+1), Statement: strings.TrimSpace(criterion.Text)})
	}
	mapped.Statements = []RequirementStatement{statement}
	return mapped
}

var interviewHeadingMark = regexp.MustCompile(`^#{1,6}\s+`)

// interviewTitle is the first line of a requirement, cut to a title's length.
func interviewTitle(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(strings.ReplaceAll(text, "\r", "\n")), "\n")
	line = strings.Join(strings.Fields(interviewHeadingMark.ReplaceAllString(line, "")), " ")
	if line == "" {
		return "Requirement"
	}
	runes := []rune(line)
	if len(runes) <= interviewTitleMaxRunes && len(line) <= interviewTitleMaxBytes {
		return line
	}
	line = string(runes[:min(len(runes), interviewTitleMaxRunes)])
	for len(line) > interviewTitleMaxBytes {
		_, size := utf8.DecodeLastRuneInString(line)
		line = line[:len(line)-size]
	}
	return strings.TrimSpace(line) + "…"
}

// InterviewCorpusTask is one initial task: a root of the tree with its subtree.
type InterviewCorpusTask struct {
	LocalID        string
	Title          string
	Body           string
	RequirementIDs []string
}

// CorpusTasks derives one task for each root of the tree. The task serves the
// root and every requirement below it.
func (i Interview) CorpusTasks(requirements []InterviewCorpusRequirement) []InterviewCorpusTask {
	tasks := []InterviewCorpusTask{}
	root := map[string]int{}
	for _, requirement := range requirements {
		index, below := root[requirement.ParentID]
		if !below {
			index = len(tasks)
			tasks = append(tasks, InterviewCorpusTask{LocalID: requirement.LocalID, Title: "Build: " + requirement.Title})
		}
		root[requirement.ID] = index
		tasks[index].RequirementIDs = append(tasks[index].RequirementIDs, requirement.ID)
	}
	texts := map[string]string{}
	for _, node := range i.State.Requirements {
		texts[node.ID] = strings.TrimSpace(node.Text)
	}
	for index := range tasks {
		tasks[index].Body = i.taskBody(texts[tasks[index].LocalID], tasks[index].RequirementIDs)
	}
	return tasks
}

func (i Interview) taskBody(text string, requirementIDs []string) string {
	var body strings.Builder
	body.WriteString("Build the product behavior that this requirement and the requirements below it describe.\n\n")
	body.WriteString(text)
	if existing := strings.TrimSpace(i.State.ExistingBehavior); existing != "" {
		body.WriteString("\n\n## What the project does now\n\n" + existing)
	}
	if len(i.State.PreservationNotes) > 0 {
		body.WriteString("\n\n## Behavior that must stay\n")
		for _, note := range i.State.PreservationNotes {
			body.WriteString("\n- " + strings.TrimSpace(note))
		}
	}
	links := make([]string, len(requirementIDs))
	for index, id := range requirementIDs {
		links[index] = "`" + id + "`"
	}
	body.WriteString("\n\nLinks: " + strings.Join(links, ", "))
	return body.String()
}

// CorpusDecision is the draft decision as Build would record it, with its links
// and effect lines naming the new documents. missing lists the evidence that a
// choice of the factory needs and that the draft does not state. The decision
// itself then says that the draft states none.
func (d InterviewDecision) CorpusDecision(corpus map[string]string) (decision Decision, missing []string) {
	decision = Decision{
		Statement: strings.TrimSpace(d.Statement), Context: strings.TrimSpace(d.Rationale), AlternativesRejected: strings.TrimSpace(d.AlternativesRejected),
		Kind: d.Kind, Summary: strings.TrimSpace(d.Summary),
		TargetState: strings.TrimSpace(d.TargetState), TransitionRules: strings.TrimSpace(d.TransitionRules), RollbackPlan: strings.TrimSpace(d.RollbackPlan),
	}
	if decision.Kind == "" {
		decision.Kind = DecisionStandard
		missing = append(missing, "kind")
	}
	if decision.Summary == "" {
		decision.Summary = DecisionSummary(decision.Statement)
		missing = append(missing, "summary")
	}
	if decision.Context == "" {
		decision.Context = "The interview states no rationale."
		missing = append(missing, "rationale")
	}
	if decision.AlternativesRejected == "" {
		decision.AlternativesRejected = "The interview states no rejected alternative."
		missing = append(missing, "alternatives_rejected")
	}
	effects := InterviewDecisionEffects{}
	if d.Effects != nil {
		effects = *d.Effects
	}
	for _, effect := range effects.texts() {
		if strings.TrimSpace(*effect.text) == "" {
			missing = append(missing, effect.field)
		}
	}
	for _, id := range d.RequirementIDs {
		decision.RequirementIDs = append(decision.RequirementIDs, corpus[id])
	}
	for _, note := range []struct{ heading, text string }{{"Storage", d.StorageNotes}, {"Dependencies", d.DependencyNotes}} {
		if text := strings.TrimSpace(note.text); text != "" {
			decision.Context += "\n\n## " + note.heading + "\n\n" + text
		}
	}
	var lines []string
	for index, effect := range effects.texts() {
		if text := strings.TrimSpace(*effect.text); text != "" {
			lines = append(lines, "- "+decisionEffects[index].label+": "+corpusEffect(index, text, d.RequirementIDs, corpus))
		}
	}
	if len(lines) > 0 {
		decision.Context += "\n\n## " + DecisionEffectsHeading + "\n\n" + strings.Join(lines, "\n")
	}
	return decision, missing
}

// corpusEffect puts the document IDs into a claim that names exactly the draft
// IDs of the decision's links. Any other line stays as its author wrote it, so
// it can only leave the effect open.
func corpusEffect(index int, line string, links []string, corpus map[string]string) string {
	claim := decisionEffects[index].claim.FindStringSubmatchIndex(line)
	if claim == nil || len(links) == 0 || !claimCoversLinks(line[claim[2]:claim[3]], links) {
		return line
	}
	named := make([]string, len(links))
	for i, id := range slices.Sorted(slices.Values(links)) {
		named[i] = corpus[id]
	}
	return line[:claim[2]] + strings.Join(named, ", ") + "."
}
