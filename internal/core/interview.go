package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// The bounds of one interview's state. They keep a save, its audit work and a
// resume cheap, and leave room for a large project.
const (
	InterviewStateMaxBytes       = 512 << 10
	InterviewTextMaxBytes        = 16 << 10
	InterviewMaxQuestions        = 500
	InterviewMaxChoices          = 20
	InterviewMaxRequirements     = 1000
	InterviewMaxRequirementDepth = 12
	InterviewMaxCriteria         = 50
	InterviewMaxDecisions        = 200
	InterviewMaxNotes            = 200
)

// ErrInterviewInvalid refuses a state that is malformed, incomplete or
// contradicts itself. The text names the field and never repeats its content.
var ErrInterviewInvalid = errors.New("invalid interview state")

type InterviewProjectKind string

const (
	InterviewProjectNew      InterviewProjectKind = "new"
	InterviewProjectExisting InterviewProjectKind = "existing"
)

type InterviewQuestionStatus string

const (
	InterviewQuestionPending  InterviewQuestionStatus = "pending"
	InterviewQuestionAnswered InterviewQuestionStatus = "answered"
	InterviewQuestionSkipped  InterviewQuestionStatus = "skipped"
)

// InterviewModeScope is the level that a proposed decision mode is meant for.
// The crate does not exist yet, so a proposal names the level and no ID.
type InterviewModeScope string

const (
	InterviewModeWorkspace InterviewModeScope = "workspace"
	InterviewModeCrate     InterviewModeScope = "crate"
)

type InterviewChoice struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// InterviewAnswer holds either one of the question's choices or free text.
type InterviewAnswer struct {
	ChoiceID *string `json:"choice_id"`
	Text     *string `json:"text"`
}

type InterviewQuestion struct {
	ID      string                  `json:"id"`
	Topic   string                  `json:"topic"`
	Text    string                  `json:"text"`
	Choices []InterviewChoice       `json:"choices"`
	Status  InterviewQuestionStatus `json:"status"`
	Answer  *InterviewAnswer        `json:"answer"`
}

type InterviewCriterion struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// InterviewRequirement is one node of the draft requirement tree. A node with
// no parent is a root, and siblings keep the order of the list.
type InterviewRequirement struct {
	ID                 string               `json:"id"`
	ParentID           *string              `json:"parent_id"`
	Text               string               `json:"text"`
	AcceptanceCriteria []InterviewCriterion `json:"acceptance_criteria"`
}

// InterviewDecision is a draft. RequirementIDs name nodes of the same draft
// tree. The two notes say how storage and outside services stay behind clean
// boundaries.
type InterviewDecision struct {
	ID              string   `json:"id"`
	Statement       string   `json:"statement"`
	Rationale       string   `json:"rationale"`
	RequirementIDs  []string `json:"requirement_ids"`
	StorageNotes    string   `json:"storage_notes"`
	DependencyNotes string   `json:"dependency_notes"`
	// A draft from before the fields below omits them. An absent field states
	// nothing, so Build never reads it as evidence that a choice is safe.
	Kind                 DecisionKind              `json:"kind,omitempty"`
	Summary              string                    `json:"summary,omitempty"`
	AlternativesRejected string                    `json:"alternatives_rejected,omitempty"`
	Effects              *InterviewDecisionEffects `json:"effects,omitempty"`
	TargetState          string                    `json:"target_state,omitempty"`
	TransitionRules      string                    `json:"transition_rules,omitempty"`
	RollbackPlan         string                    `json:"rollback_plan,omitempty"`
}

// InterviewDecisionEffects holds one line for each effect that could need a
// person, in the words of DecisionEffectsExample. A line names requirements by
// their draft IDs.
type InterviewDecisionEffects struct {
	Requirements     string `json:"requirements,omitempty"`
	Cost             string `json:"cost,omitempty"`
	DataAccess       string `json:"data_access,omitempty"`
	IrreversibleActs string `json:"irreversible_acts,omitempty"`
}

// texts returns every optional text of the decision with its field name.
func (d *InterviewDecision) texts() []interviewDecisionText {
	texts := []interviewDecisionText{
		{"summary", &d.Summary}, {"alternatives_rejected", &d.AlternativesRejected},
		{"target_state", &d.TargetState}, {"transition_rules", &d.TransitionRules}, {"rollback_plan", &d.RollbackPlan},
	}
	if d.Effects != nil {
		texts = append(texts, d.Effects.texts()...)
	}
	return texts
}

func (e *InterviewDecisionEffects) texts() []interviewDecisionText {
	return []interviewDecisionText{
		{"effects.requirements", &e.Requirements}, {"effects.cost", &e.Cost},
		{"effects.data_access", &e.DataAccess}, {"effects.irreversible_acts", &e.IrreversibleActs},
	}
}

type interviewDecisionText struct {
	field string
	text  *string
}

// InterviewModeProposal is only a proposal. No mode changes until a person
// sets it through the decision mode routes.
type InterviewModeProposal struct {
	Mode  DecisionMode       `json:"mode"`
	Scope InterviewModeScope `json:"scope"`
}

// InterviewState is the whole draft that a client saves and resumes. All of it
// is untrusted text from a person or an agent.
type InterviewState struct {
	ProjectKind       InterviewProjectKind   `json:"project_kind"`
	Repository        string                 `json:"repository"`
	ExistingBehavior  string                 `json:"existing_behavior"`
	PreservationNotes []string               `json:"preservation_notes"`
	Questions         []InterviewQuestion    `json:"questions"`
	CurrentQuestionID *string                `json:"current_question_id"`
	Requirements      []InterviewRequirement `json:"requirements"`
	Decisions         []InterviewDecision    `json:"decisions"`
	ProposedMode      *InterviewModeProposal `json:"proposed_mode"`
}

// InterviewSummary identifies one interview in a list.
type InterviewSummary struct {
	ID          string               `json:"id"`
	WorkspaceID string               `json:"workspace_id"`
	Revision    int64                `json:"revision"`
	ProjectKind InterviewProjectKind `json:"project_kind"`
	Repository  string               `json:"repository"`
	CreatedAt   time.Time            `json:"created_at"`
	UpdatedAt   time.Time            `json:"updated_at"`
}

// Interview is one saved snapshot. A save names the revision that it read.
type Interview struct {
	ID          string         `json:"id"`
	WorkspaceID string         `json:"workspace_id"`
	Revision    int64          `json:"revision"`
	CreatedAt   time.Time      `json:"created_at"`
	UpdatedAt   time.Time      `json:"updated_at"`
	State       InterviewState `json:"state"`
	// DecisionAuthors names who wrote each draft decision, by its draft ID. The
	// store keeps it from the credential of each save. No client can write it.
	DecisionAuthors map[string]DecisionParty `json:"-"`
}

func (i Interview) Summary() InterviewSummary {
	return InterviewSummary{ID: i.ID, WorkspaceID: i.WorkspaceID, Revision: i.Revision, ProjectKind: i.State.ProjectKind, Repository: i.State.Repository, CreatedAt: i.CreatedAt, UpdatedAt: i.UpdatedAt}
}

// InterviewUndecidedTopic links a topic that nobody decided to the skipped
// question that left it open.
type InterviewUndecidedTopic struct {
	Topic      string `json:"topic"`
	QuestionID string `json:"question_id"`
}

// UndecidedTopics reads the open topics from the skipped questions, so a skip
// can never turn into a requirement and no second list can disagree with it.
func (s InterviewState) UndecidedTopics() []InterviewUndecidedTopic {
	topics := []InterviewUndecidedTopic{}
	for _, question := range s.Questions {
		if question.Status == InterviewQuestionSkipped {
			topics = append(topics, InterviewUndecidedTopic{Topic: question.Topic, QuestionID: question.ID})
		}
	}
	return topics
}

func interviewInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInterviewInvalid, fmt.Sprintf(format, args...))
}

// ParseInterviewState reads a client's replacement state. A save replaces the
// whole draft, so a field that is absent, null or unknown is refused: it could
// otherwise erase what another client wrote.
func ParseInterviewState(raw []byte) (InterviewState, error) {
	if len(raw) > InterviewStateMaxBytes {
		return InterviewState{}, interviewInvalid("state is larger than %d bytes", InterviewStateMaxBytes)
	}
	if !utf8.Valid(raw) {
		return InterviewState{}, interviewInvalid("state must be valid UTF-8")
	}
	if err := completeInterviewJSON(raw, reflect.TypeFor[InterviewState](), "state"); err != nil {
		return InterviewState{}, err
	}
	var state InterviewState
	// The strict decoder also refuses a repeated field at any depth.
	if err := DecodeVerificationRequest(raw, &state); err != nil {
		return InterviewState{}, interviewInvalid("state repeats a field or holds a value of the wrong type")
	}
	if _, err := EncodeInterviewState(state); err != nil {
		return InterviewState{}, err
	}
	return state, nil
}

// completeInterviewJSON requires every field of t in raw, by its exact name. A
// field that older clients do not know is marked omitempty and can be absent.
// Only a pointer field can be null.
func completeInterviewJSON(raw json.RawMessage, t reflect.Type, path string) error {
	null := strings.TrimSpace(string(raw)) == "null"
	if t.Kind() == reflect.Pointer {
		if null {
			return nil
		}
		t = t.Elem()
	}
	if null {
		return interviewInvalid("%s must not be null", path)
	}
	switch t.Kind() {
	case reflect.Slice:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return interviewInvalid("%s must be a list", path)
		}
		for index, item := range items {
			if err := completeInterviewJSON(item, t.Elem(), fmt.Sprintf("%s[%d]", path, index)); err != nil {
				return err
			}
		}
	case reflect.Struct:
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return interviewInvalid("%s must be an object", path)
		}
		known := 0
		for index := range t.NumField() {
			name, option, _ := strings.Cut(t.Field(index).Tag.Get("json"), ",")
			value, present := fields[name]
			if !present && option == "omitempty" {
				continue
			}
			if !present {
				return interviewInvalid("%s.%s is required", path, name)
			}
			known++
			if err := completeInterviewJSON(value, t.Field(index).Type, path+"."+name); err != nil {
				return err
			}
		}
		if len(fields) != known {
			return interviewInvalid("%s holds an unknown field", path)
		}
	case reflect.String:
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return interviewInvalid("%s must be text", path)
		}
	}
	return nil
}

// EncodeInterviewState checks a state and returns the one JSON form that every
// store keeps. An absent list is stored as an empty list.
func EncodeInterviewState(state InterviewState) ([]byte, error) {
	if err := checkInterviewState(state); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(fullInterviewLists(state))
	if err != nil {
		return nil, err
	}
	if len(raw) > InterviewStateMaxBytes {
		return nil, interviewInvalid("state is larger than %d bytes", InterviewStateMaxBytes)
	}
	return raw, nil
}

// storedInterview is the one value that a store keeps for a draft. A build that
// does not know the authors ignores them.
type storedInterview struct {
	InterviewState
	DecisionAuthors map[string]DecisionParty `json:"decision_authors,omitempty"`
}

// EncodeStoredInterview returns the stored form of a checked state with the
// authors of its decisions.
func EncodeStoredInterview(state InterviewState, authors map[string]DecisionParty) ([]byte, error) {
	if _, err := EncodeInterviewState(state); err != nil {
		return nil, err
	}
	return json.Marshal(storedInterview{InterviewState: fullInterviewLists(state), DecisionAuthors: authors})
}

// DecodeStoredInterview reads a stored draft into i. Each call gives its own
// copy.
func (i *Interview) DecodeStoredInterview(raw []byte) error {
	var stored storedInterview
	if err := json.Unmarshal(raw, &stored); err != nil {
		return fmt.Errorf("decode stored interview state: %w", err)
	}
	i.State, i.DecisionAuthors = fullInterviewLists(stored.InterviewState), stored.DecisionAuthors
	if i.DecisionAuthors == nil {
		i.DecisionAuthors = map[string]DecisionParty{}
	}
	return nil
}

// DecodeInterviewState reads the draft of a stored interview without its authors.
func DecodeInterviewState(raw []byte) (InterviewState, error) {
	var interview Interview
	err := interview.DecodeStoredInterview(raw)
	return interview.State, err
}

// AttributeDecisions names the author of each decision of next, which writer
// saves over previous. An agent that writes any text of a decision is its
// author from then on, so a person's later edit never hides that history. A
// decision that was stored without an author stays without one until its text
// changes.
func AttributeDecisions(previous Interview, next InterviewState, writer DecisionParty) map[string]DecisionParty {
	prior := map[string]InterviewDecision{}
	for _, decision := range previous.State.Decisions {
		prior[decision.ID] = decision
	}
	authors := map[string]DecisionParty{}
	for _, decision := range next.Decisions {
		old, existed := prior[decision.ID]
		author := previous.DecisionAuthors[decision.ID]
		switch {
		case !existed, writer == DecisionFactory && !reflect.DeepEqual(old, decision):
			author = writer
		}
		if author != "" {
			authors[decision.ID] = author
		}
	}
	return authors
}

// fullInterviewLists copies each list, so a caller's state never changes.
func fullInterviewLists(state InterviewState) InterviewState {
	state.PreservationNotes = append([]string{}, state.PreservationNotes...)
	state.Questions = append([]InterviewQuestion{}, state.Questions...)
	for i := range state.Questions {
		state.Questions[i].Choices = append([]InterviewChoice{}, state.Questions[i].Choices...)
	}
	state.Requirements = append([]InterviewRequirement{}, state.Requirements...)
	for i := range state.Requirements {
		state.Requirements[i].AcceptanceCriteria = append([]InterviewCriterion{}, state.Requirements[i].AcceptanceCriteria...)
	}
	state.Decisions = append([]InterviewDecision{}, state.Decisions...)
	for i := range state.Decisions {
		state.Decisions[i].RequirementIDs = append([]string{}, state.Decisions[i].RequirementIDs...)
		if effects := state.Decisions[i].Effects; effects != nil {
			copied := *effects
			state.Decisions[i].Effects = &copied
		}
	}
	return state
}

// LocalIDs returns the ID of every question, choice, requirement, criterion and
// decision. A valid state's links name only these.
func (s InterviewState) LocalIDs() []string {
	var ids []string
	for _, question := range s.Questions {
		ids = append(ids, question.ID)
		for _, choice := range question.Choices {
			ids = append(ids, choice.ID)
		}
	}
	for _, node := range s.Requirements {
		ids = append(ids, node.ID)
		for _, criterion := range node.AcceptanceCriteria {
			ids = append(ids, criterion.ID)
		}
	}
	for _, decision := range s.Decisions {
		ids = append(ids, decision.ID)
	}
	return ids
}

// MapText returns a copy with f applied to every text that a person or an agent
// wrote. IDs, choices of a fixed set and the order stay as they are.
func (s InterviewState) MapText(f func(string) string) InterviewState {
	s = fullInterviewLists(s)
	s.Repository, s.ExistingBehavior = f(s.Repository), f(s.ExistingBehavior)
	for i := range s.PreservationNotes {
		s.PreservationNotes[i] = f(s.PreservationNotes[i])
	}
	for i := range s.Questions {
		question := &s.Questions[i]
		question.Topic, question.Text = f(question.Topic), f(question.Text)
		for j := range question.Choices {
			question.Choices[j].Text = f(question.Choices[j].Text)
		}
		if question.Answer != nil && question.Answer.Text != nil {
			text := f(*question.Answer.Text)
			question.Answer = &InterviewAnswer{ChoiceID: question.Answer.ChoiceID, Text: &text}
		}
	}
	for i := range s.Requirements {
		s.Requirements[i].Text = f(s.Requirements[i].Text)
		for j := range s.Requirements[i].AcceptanceCriteria {
			s.Requirements[i].AcceptanceCriteria[j].Text = f(s.Requirements[i].AcceptanceCriteria[j].Text)
		}
	}
	for i := range s.Decisions {
		decision := &s.Decisions[i]
		decision.Statement, decision.Rationale = f(decision.Statement), f(decision.Rationale)
		decision.StorageNotes, decision.DependencyNotes = f(decision.StorageNotes), f(decision.DependencyNotes)
		for _, optional := range decision.texts() {
			*optional.text = f(*optional.text)
		}
	}
	return s
}

var interviewLocalID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// interviewIDs collects the local IDs of one list.
type interviewIDs map[string]bool

func (ids interviewIDs) add(path, id string) error {
	if !interviewLocalID.MatchString(id) {
		return interviewInvalid("%s.id must hold 1 to 64 letters, digits, dots, colons, hyphens or underscores", path)
	}
	if ids[id] {
		return interviewInvalid("%s.id repeats another ID of its list", path)
	}
	ids[id] = true
	return nil
}

func checkInterviewText(path, text string, required bool) error {
	switch {
	case !utf8.ValidString(text) || strings.ContainsRune(text, 0):
		return interviewInvalid("%s must be valid UTF-8 without NUL", path)
	case len(text) > InterviewTextMaxBytes:
		return interviewInvalid("%s is longer than %d bytes", path, InterviewTextMaxBytes)
	case required && strings.TrimSpace(text) == "":
		return interviewInvalid("%s must not be blank", path)
	}
	return nil
}

func checkInterviewCount(path string, count, limit int) error {
	if count > limit {
		return interviewInvalid("%s holds more than %d entries", path, limit)
	}
	return nil
}

func checkInterviewState(state InterviewState) error {
	if state.ProjectKind != InterviewProjectNew && state.ProjectKind != InterviewProjectExisting {
		return interviewInvalid("state.project_kind must be new or existing")
	}
	if len(state.Repository) > 255 {
		return interviewInvalid("state.repository is longer than 255 bytes")
	}
	return firstInterviewError(
		func() error { return checkInterviewText("state.repository", state.Repository, false) },
		func() error { return checkInterviewText("state.existing_behavior", state.ExistingBehavior, false) },
		func() error {
			return checkInterviewCount("state.preservation_notes", len(state.PreservationNotes), InterviewMaxNotes)
		},
		func() error {
			for i, note := range state.PreservationNotes {
				if err := checkInterviewText(fmt.Sprintf("state.preservation_notes[%d]", i), note, true); err != nil {
					return err
				}
			}
			return nil
		},
		func() error { return checkInterviewQuestions(state) },
		func() error { return checkInterviewTree(state) },
		func() error { return checkInterviewMode(state.ProposedMode) },
	)
}

func firstInterviewError(checks ...func() error) error {
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

func checkInterviewQuestions(state InterviewState) error {
	if err := checkInterviewCount("state.questions", len(state.Questions), InterviewMaxQuestions); err != nil {
		return err
	}
	ids, pending := interviewIDs{}, map[string]bool{}
	for i, question := range state.Questions {
		path := fmt.Sprintf("state.questions[%d]", i)
		choices := interviewIDs{}
		if err := firstInterviewError(
			func() error { return ids.add(path, question.ID) },
			func() error { return checkInterviewText(path+".topic", question.Topic, true) },
			func() error { return checkInterviewText(path+".text", question.Text, true) },
			func() error { return checkInterviewCount(path+".choices", len(question.Choices), InterviewMaxChoices) },
			func() error {
				for j, choice := range question.Choices {
					at := fmt.Sprintf("%s.choices[%d]", path, j)
					if err := choices.add(at, choice.ID); err != nil {
						return err
					}
					if err := checkInterviewText(at+".text", choice.Text, true); err != nil {
						return err
					}
				}
				return nil
			},
			func() error { return checkInterviewAnswer(path, question, choices) },
		); err != nil {
			return err
		}
		pending[question.ID] = question.Status == InterviewQuestionPending
	}
	if state.CurrentQuestionID != nil && !pending[*state.CurrentQuestionID] {
		return interviewInvalid("state.current_question_id must name a pending question")
	}
	return nil
}

func checkInterviewAnswer(path string, question InterviewQuestion, choices interviewIDs) error {
	switch question.Status {
	case InterviewQuestionPending, InterviewQuestionSkipped:
		if question.Answer != nil {
			return interviewInvalid("%s.answer must be null while the question is %s", path, question.Status)
		}
		return nil
	case InterviewQuestionAnswered:
	default:
		return interviewInvalid("%s.status must be pending, answered or skipped", path)
	}
	if question.Answer == nil || (question.Answer.ChoiceID == nil) == (question.Answer.Text == nil) {
		return interviewInvalid("%s.answer must hold either choice_id or text", path)
	}
	if question.Answer.ChoiceID != nil {
		if !choices[*question.Answer.ChoiceID] {
			return interviewInvalid("%s.answer.choice_id names no choice of the question", path)
		}
		return nil
	}
	return checkInterviewText(path+".answer.text", *question.Answer.Text, true)
}

func checkInterviewTree(state InterviewState) error {
	if err := checkInterviewCount("state.requirements", len(state.Requirements), InterviewMaxRequirements); err != nil {
		return err
	}
	ids, parents := interviewIDs{}, map[string]*string{}
	for i, node := range state.Requirements {
		path := fmt.Sprintf("state.requirements[%d]", i)
		if err := firstInterviewError(
			func() error { return ids.add(path, node.ID) },
			func() error { return checkInterviewText(path+".text", node.Text, true) },
			func() error {
				return checkInterviewCount(path+".acceptance_criteria", len(node.AcceptanceCriteria), InterviewMaxCriteria)
			},
		); err != nil {
			return err
		}
		criteria := interviewIDs{}
		for j, criterion := range node.AcceptanceCriteria {
			at := fmt.Sprintf("%s.acceptance_criteria[%d]", path, j)
			if err := criteria.add(at, criterion.ID); err != nil {
				return err
			}
			if err := checkInterviewText(at+".text", criterion.Text, true); err != nil {
				return err
			}
		}
		parents[node.ID] = node.ParentID
	}
	for i, node := range state.Requirements {
		path := fmt.Sprintf("state.requirements[%d].parent_id", i)
		// The depth limit also ends the walk around a cycle.
		depth := 1
		for parent := node.ParentID; parent != nil; parent = parents[*parent] {
			if !ids[*parent] {
				return interviewInvalid("%s names no requirement of the tree", path)
			}
			if depth++; depth > InterviewMaxRequirementDepth {
				return interviewInvalid("%s makes a cycle or a tree deeper than %d levels", path, InterviewMaxRequirementDepth)
			}
		}
	}
	return checkInterviewDecisions(state.Decisions, ids)
}

func checkInterviewDecisions(decisions []InterviewDecision, requirements interviewIDs) error {
	if err := checkInterviewCount("state.decisions", len(decisions), InterviewMaxDecisions); err != nil {
		return err
	}
	ids := interviewIDs{}
	for i, decision := range decisions {
		path := fmt.Sprintf("state.decisions[%d]", i)
		if err := firstInterviewError(
			func() error { return ids.add(path, decision.ID) },
			func() error { return checkInterviewText(path+".statement", decision.Statement, true) },
			func() error { return checkInterviewText(path+".rationale", decision.Rationale, false) },
			func() error { return checkInterviewText(path+".storage_notes", decision.StorageNotes, false) },
			func() error { return checkInterviewText(path+".dependency_notes", decision.DependencyNotes, false) },
			func() error { return checkInterviewDecisionDetails(path, decision) },
		); err != nil {
			return err
		}
		linked := map[string]bool{}
		for j, id := range decision.RequirementIDs {
			if !requirements[id] || linked[id] {
				return interviewInvalid("%s.requirement_ids[%d] must name one requirement of the tree once", path, j)
			}
			linked[id] = true
		}
	}
	return nil
}

func checkInterviewDecisionDetails(path string, decision InterviewDecision) error {
	switch decision.Kind {
	case "", DecisionStandard, DecisionArchitecture:
	default:
		return interviewInvalid("%s.kind must be standard or architecture", path)
	}
	for _, optional := range decision.texts() {
		if err := checkInterviewText(path+"."+optional.field, *optional.text, false); err != nil {
			return err
		}
	}
	if decision.Effects != nil {
		// Each effect becomes one line of the decision, and a second line could
		// pass for a statement about another effect.
		for _, effect := range decision.Effects.texts() {
			if strings.ContainsAny(*effect.text, "\r\n") {
				return interviewInvalid("%s.%s must be one line", path, effect.field)
			}
		}
	}
	return nil
}

func checkInterviewMode(proposal *InterviewModeProposal) error {
	if proposal == nil {
		return nil
	}
	switch proposal.Mode {
	case DecisionModeAsk, DecisionModeAuto, DecisionModeProductOnly:
	default:
		return interviewInvalid("state.proposed_mode.mode must be ask, auto or product_only")
	}
	if proposal.Scope != InterviewModeWorkspace && proposal.Scope != InterviewModeCrate {
		return interviewInvalid("state.proposed_mode.scope must be workspace or crate")
	}
	return nil
}
