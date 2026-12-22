package dispatch

// Crate briefing generation (feature-crate-insights CI-2; component-crates
// invariants 29 to 32; req-crate-insights REQ-5, AC-5.2, AC-5.3, AC-5.4;
// DEC-142(1), (3), (5)). The briefing is informative text only: nothing here
// reads or writes the store, and the result never enters work-order or agent
// context (DEC-142(2)).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/crateinsight"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
)

// Crate briefing bounds in Unicode characters (component-crates invariant
// 32; req-crate-insights AC-5.1).
const (
	MaxCrateBriefingHeadlineCharacters = 200
	MaxCrateBriefingAccountCharacters  = 800
	MaxCrateBriefingReasonCharacters   = 160
	MaxCrateBriefingLookFirst          = 3
	// CrateBriefingHeadlineSentences is the headline's exact sentence count,
	// and MaxCrateBriefingAccountSentences bounds the account
	// (req-crate-insights AC-5.1).
	CrateBriefingHeadlineSentences   = 1
	MaxCrateBriefingAccountSentences = 3
)

var (
	// ErrCrateBriefingUnconfigured reports a deployment without an in-process
	// agent or without a triage route that names a model (component-crates
	// invariant 29, through component-requirement-insights invariant 10).
	ErrCrateBriefingUnconfigured = errors.New("crate briefing model is not configured")
	// ErrCrateBriefingInvalid refuses a model reply that breaks
	// component-crates invariant 32. Every wrapped reason is fixed text, so
	// the error never echoes the reply.
	ErrCrateBriefingInvalid = errors.New("model returned an invalid crate briefing")
)

// CrateBriefingInput is the whole model-visible input (DEC-142(5)). It is
// deliberately narrow: no task body, transcript, event, or repository
// content can reach the prompt through it.
type CrateBriefingInput struct {
	// Document is crateinsight.BriefingDocument's canonical JSON, sent
	// verbatim. The stored fingerprint hashes these bytes after
	// crateinsight.BriefingInstructions (component-crates invariant 31).
	Document []byte
	// MemberPhases holds the phase that Document states for each current
	// member, by task ID, as crateinsight.BriefingDocumentPhases returns it.
	// The map itself never reaches the model: the reply checks keep a
	// look_first entry only for a member, refuse prose that holds a member's
	// ID (invariant 32), and set each entry's tone from its phase
	// (DEC-231(1)).
	MemberPhases map[string]crateinsight.Phase
}

// CrateBriefing is one validated briefing with the model the result names
// and its token usage. Usage is stored telemetry only (DEC-1).
type CrateBriefing struct {
	Headline  string
	Account   string
	LookFirst []crateinsight.BriefingEntry
	Model     string
	TokensIn  int64
	TokensOut int64
}

// Prompt block markers. The document is single-line JSON, so no caller
// content can produce a line equal to the end marker.
const (
	crateBriefingDataBegin = "BEGIN CRATE_DATA"
	crateBriefingDataEnd   = "END CRATE_DATA"
)

// crateBriefingLineBreaks are the characters the headline check also counts
// as line breaks.
const crateBriefingLineBreaks = "\r\n\v\f\u0085  "

// crateBriefingIdentifier matches an identifier that req-crate-insights
// AC-5.3 keeps out of the prose: the dated ID shape of tasks, crates, and
// reference documents in any letter case, such as 261119-fbe6d9 in
// crate-261119-d9973f or 261119-ABCDEF; REQ-n, AC-n.m, or DEC-n in any
// letter case, such as dec-142 or Req-5; and
// a requirement ID such as req-crate-insights in any letter case. A hyphenated word such as
// crate-level is no identifier.
var crateBriefingIdentifier = regexp.MustCompile(`(?i:\b\d{6}-[0-9a-f]{6}\b)|(?i:\b(?:REQ|AC|DEC)-\d+(?:\.\d+)?\b)|(?i:\breq-[a-z0-9]+(?:-[a-z0-9]+)*\b)`)

// crateBriefingDesignID matches a System Design ID such as component-crates
// or feature-crate-insights, one segment or more after the prefix, in any
// letter case, so a capitalized copy such as Component-crates matches. Some
// ordinary words have the same shape, so crateBriefingDesignWords names the
// ones a briefing can use, and a match equal to one of them in lower case,
// such as Feature-rich, is no identifier.
var crateBriefingDesignID = regexp.MustCompile(`(?i)\b(?:component|feature)-[a-z0-9]+(?:-[a-z0-9]+)*\b`)

// crateBriefingDesignWords are the ordinary English words of the design ID
// shape that a briefing may hold.
var crateBriefingDesignWords = []string{"component-based", "component-level", "feature-complete", "feature-flag", "feature-flags", "feature-rich"}

// crateBriefingSentenceEndMark reports whether r ends a sentence: any rune
// of the Unicode Sentence_Terminal property (STerm), such as ".", "!", "?",
// U+3002, U+203C, U+FF0E, or U+FF61, or the ellipsis U+2026, which that
// table leaves out.
func crateBriefingSentenceEndMark(r rune) bool {
	return r == '\u2026' || unicode.Is(unicode.Sentence_Terminal, r)
}

// crateBriefingHasContent reports whether text holds a letter or a digit.
func crateBriefingHasContent(text string) bool {
	return strings.IndexFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0
}

// crateBriefingASCIIDigit reports whether r is one of 0 to 9.
func crateBriefingASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

// crateBriefingSentences counts the sentences of text with a rule that can
// count too many sentences and never too few (req-crate-insights AC-5.1).
// Every maximal run of sentence-end marks counts as one sentence end,
// whatever follows it: a space, a quote, a bracket, a letter, or nothing.
// The one exception is a single "." with an ASCII digit directly on both
// sides, a decimal such as 1.5. Text after the last counted end that still
// holds a letter or a digit counts as one more sentence. An abbreviation
// such as "e.g." therefore counts as a sentence end, and the reply is
// refused, which stores nothing (AC-5.4).
func crateBriefingSentences(text string) int {
	runes := []rune(text)
	count, last := 0, 0
	for i := 0; i < len(runes); {
		if !crateBriefingSentenceEndMark(runes[i]) {
			i++
			continue
		}
		j := i
		for j < len(runes) && crateBriefingSentenceEndMark(runes[j]) {
			j++
		}
		decimal := j-i == 1 && runes[i] == '.' && i > 0 && j < len(runes) && crateBriefingASCIIDigit(runes[i-1]) && crateBriefingASCIIDigit(runes[j])
		if !decimal {
			count++
			last = j
		}
		i = j
	}
	for _, r := range runes[last:] {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			count++
			break
		}
	}
	return count
}

// crateBriefingHoldsIdentifier reports whether text holds an identifier of
// req-crate-insights AC-5.3.
func crateBriefingHoldsIdentifier(text string) bool {
	if crateBriefingIdentifier.MatchString(text) {
		return true
	}
	for _, match := range crateBriefingDesignID.FindAllString(text, -1) {
		if !slices.Contains(crateBriefingDesignWords, strings.ToLower(match)) {
			return true
		}
	}
	return false
}

// GenerateCrateBriefing produces a crate briefing through the trusted
// in-process client on the triage route (DEC-142(1)).
//
// The route resolves as GenerateRequirementHeadline resolves it: a nil
// agent, a missing triage route, or a blank route model is
// ErrCrateBriefingUnconfigured; the model is
// config.ResolveControlPlaneModel("triage", route.Model); and the route's
// positive timeout bounds the call. The reply passes ValidateCrateBriefing
// before it is returned, so a refused reply is never stored.
func (d *Dispatcher) GenerateCrateBriefing(ctx context.Context, input CrateBriefingInput) (CrateBriefing, error) {
	route, err := d.crateBriefingRoute(ctx)
	if err != nil {
		return CrateBriefing{}, err
	}
	prompt, err := CrateBriefingPrompt(input.Document)
	if err != nil {
		return CrateBriefing{}, err
	}
	model := config.ResolveControlPlaneModel(string(core.StageTriage), route.Model)
	runCtx := ctx
	cancel := func() {}
	if route.Timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, route.Timeout)
	}
	defer cancel()
	result, err := d.Agent.Run(runCtx, model, inprocess.Input{Prompt: prompt})
	if err != nil {
		return CrateBriefing{}, err
	}
	briefing, err := ValidateCrateBriefing(result.Output, input.MemberPhases)
	if err != nil {
		return CrateBriefing{}, err
	}
	briefing.Model, briefing.TokensIn, briefing.TokensOut = result.Model, result.TokensIn, result.TokensOut
	return briefing, nil
}

// CrateBriefingConfigured runs the configuration checks of
// GenerateCrateBriefing without a model call. It returns nil when a
// generation has a model to call, an error that wraps
// ErrCrateBriefingUnconfigured when it has none, and the configuration read's
// error when that read fails. The start after a join calls it, so an
// unconfigured deployment starts nothing (component-crates invariant 36).
func (d *Dispatcher) CrateBriefingConfigured(ctx context.Context) error {
	_, err := d.crateBriefingRoute(ctx)
	return err
}

// crateBriefingRoute resolves the triage route that generation uses: a nil
// agent or a route without a model is ErrCrateBriefingUnconfigured.
func (d *Dispatcher) crateBriefingRoute(ctx context.Context) (config.TriageRoute, error) {
	if d.Agent == nil {
		return config.TriageRoute{}, fmt.Errorf("%w: in-process agent is not configured", ErrCrateBriefingUnconfigured)
	}
	cfg, err := d.currentConfig(ctx)
	if err != nil {
		return config.TriageRoute{}, err
	}
	route := cfg.Routing.Triage
	if strings.TrimSpace(route.Model) == "" {
		return config.TriageRoute{}, fmt.Errorf("%w: triage route with a model is not configured", ErrCrateBriefingUnconfigured)
	}
	return route, nil
}

// CrateBriefingPrompt renders the fixed instructions followed by the one
// delimited untrusted-data block that holds the briefing document
// (component-crates invariant 30).
func CrateBriefingPrompt(document []byte) (string, error) {
	document = bytes.TrimSpace(document)
	if len(document) == 0 || !json.Valid(document) || bytes.ContainsAny(document, "\r\n") {
		return "", fmt.Errorf("crate briefing input requires the canonical briefing document")
	}
	var prompt strings.Builder
	prompt.WriteString(crateinsight.BriefingInstructions)
	prompt.WriteString("\n\n" + crateBriefingDataBegin + "\n")
	prompt.Write(document)
	prompt.WriteString("\n" + crateBriefingDataEnd + "\n")
	return prompt.String(), nil
}

// crateBriefingReply is the one JSON object the model must return. Pointer
// fields tell an absent or null field from an empty one.
type crateBriefingReply struct {
	Headline  *string               `json:"headline"`
	Account   *string               `json:"account"`
	LookFirst *[]crateBriefingEntry `json:"look_first"`
}

// crateBriefingEntry is one look_first entry of the reply. It has no tone, so
// a reply that carries one is refused as any unknown field is (DEC-231(1)).
type crateBriefingEntry struct {
	TaskID *string `json:"task_id"`
	Reason *string `json:"reason"`
}

// crateBriefingTone returns the tone of a look_first entry from the phase that
// the model was sent for its task (DEC-231(1)): attention for a task that
// waits on a person or is blocked, positive for a merged one, and info for
// every other phase, including one this switch does not name.
func crateBriefingTone(phase crateinsight.Phase) string {
	switch phase {
	case crateinsight.PhaseNeedsYou, crateinsight.PhaseBlocked:
		return crateinsight.ToneAttention
	case crateinsight.PhaseMerged:
		return crateinsight.TonePositive
	default:
		return crateinsight.ToneInfo
	}
}

// invalidCrateBriefing wraps ErrCrateBriefingInvalid with a fixed reason.
func invalidCrateBriefing(reason string) error {
	return fmt.Errorf("%w: %s", ErrCrateBriefingInvalid, reason)
}

// ValidateCrateBriefing checks a model reply against component-crates
// invariant 32 and returns the briefing to store. Every check reads each
// field exactly as decoded, and only a field that passes them all has the
// spaces and tabs at its ends trimmed for storage. Whitespace around the JSON
// object itself is not part of a field. The reply must be valid
// UTF-8 and exactly one JSON object holding headline, account, and
// look_first, with no other field and nothing after it. The headline and the
// account must be non-empty, at most 200 and 800 Unicode characters, and
// free of line breaks, a leading Markdown heading marker, and fences. The
// headline is exactly one sentence and the account at most three, as
// crateBriefingSentences counts them
// (req-crate-insights AC-5.1). look_first holds at most three entries, each
// naming a different current member, a key of memberPhases, with a non-empty
// reason of at most 160 characters on one line. An entry that carries a tone
// is refused as an unknown field, and crateBriefingTone sets the stored tone
// from the member's phase (DEC-231(1)). No text may hold a member's task ID or
// another identifier (req-crate-insights AC-5.3). Every refusal is
// ErrCrateBriefingInvalid with a fixed reason that never echoes the reply.
func ValidateCrateBriefing(output string, memberPhases map[string]crateinsight.Phase) (CrateBriefing, error) {
	if !utf8.ValidString(output) {
		return CrateBriefing{}, invalidCrateBriefing("the reply is not valid UTF-8")
	}
	decoder := json.NewDecoder(strings.NewReader(strings.TrimSpace(output)))
	decoder.DisallowUnknownFields()
	var reply crateBriefingReply
	if err := decoder.Decode(&reply); err != nil {
		return CrateBriefing{}, invalidCrateBriefing("the reply is not one JSON object of the briefing shape")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return CrateBriefing{}, invalidCrateBriefing("the reply holds output after the JSON object")
	}
	if reply.Headline == nil || reply.Account == nil || reply.LookFirst == nil {
		return CrateBriefing{}, invalidCrateBriefing("the reply lacks headline, account, or look_first")
	}
	// Every check reads each field exactly as decoded. Only a field that
	// passes them all is trimmed, and only for storage.
	headline, account := *reply.Headline, *reply.Account
	if err := crateBriefingProse("headline", headline, MaxCrateBriefingHeadlineCharacters); err != nil {
		return CrateBriefing{}, err
	}
	if crateBriefingSentences(headline) != CrateBriefingHeadlineSentences {
		return CrateBriefing{}, invalidCrateBriefing("the headline is not exactly one sentence")
	}
	if err := crateBriefingProse("account", account, MaxCrateBriefingAccountCharacters); err != nil {
		return CrateBriefing{}, err
	}
	if crateBriefingSentences(account) > MaxCrateBriefingAccountSentences {
		return CrateBriefing{}, invalidCrateBriefing("the account holds more than three sentences")
	}
	if len(*reply.LookFirst) > MaxCrateBriefingLookFirst {
		return CrateBriefing{}, invalidCrateBriefing("look_first holds more than three entries")
	}
	briefing := CrateBriefing{LookFirst: make([]crateinsight.BriefingEntry, 0, len(*reply.LookFirst))}
	texts := []string{headline, account}
	for _, entry := range *reply.LookFirst {
		if entry.TaskID == nil || entry.Reason == nil {
			return CrateBriefing{}, invalidCrateBriefing("a look_first entry lacks task_id or reason")
		}
		phase, member := memberPhases[*entry.TaskID]
		if !member {
			return CrateBriefing{}, invalidCrateBriefing("a look_first entry names a task that is not a member of the crate")
		}
		if slices.ContainsFunc(briefing.LookFirst, func(kept crateinsight.BriefingEntry) bool { return kept.TaskID == *entry.TaskID }) {
			return CrateBriefing{}, invalidCrateBriefing("look_first names the same task twice")
		}
		reason := *entry.Reason
		switch {
		case strings.TrimSpace(reason) == "":
			return CrateBriefing{}, invalidCrateBriefing("a look_first reason is empty")
		case utf8.RuneCountInString(reason) > MaxCrateBriefingReasonCharacters:
			return CrateBriefing{}, invalidCrateBriefing(fmt.Sprintf("a look_first reason exceeds %d characters", MaxCrateBriefingReasonCharacters))
		case strings.ContainsAny(reason, crateBriefingLineBreaks):
			return CrateBriefing{}, invalidCrateBriefing("a look_first reason contains a line break")
		case !crateBriefingHasContent(reason):
			return CrateBriefing{}, invalidCrateBriefing("a look_first reason holds no letter or digit")
		}
		texts = append(texts, reason)
		briefing.LookFirst = append(briefing.LookFirst, crateinsight.BriefingEntry{TaskID: *entry.TaskID, Tone: crateBriefingTone(phase), Reason: crateBriefingStorageTrim(reason)})
	}
	for _, text := range texts {
		lower := strings.ToLower(text)
		for id := range memberPhases {
			if id != "" && strings.Contains(lower, strings.ToLower(id)) {
				return CrateBriefing{}, invalidCrateBriefing("the text holds a member task ID")
			}
		}
		if crateBriefingHoldsIdentifier(text) {
			return CrateBriefing{}, invalidCrateBriefing("the text holds a task, requirement, or document identifier")
		}
	}
	briefing.Headline, briefing.Account = crateBriefingStorageTrim(headline), crateBriefingStorageTrim(account)
	return briefing, nil
}

// crateBriefingHeading matches a Markdown ATX heading marker at the start of
// a field, after any spaces or tabs that the storage trim would remove.
var crateBriefingHeading = regexp.MustCompile(`^[ \t]*#{1,6}(\s|$)`)

// crateBriefingStorageTrim trims the spaces and tabs at the ends of a field
// that passed every check. No other rune is trimmed, so the stored text holds
// no character the checks did not see.
func crateBriefingStorageTrim(value string) string { return strings.Trim(value, " \t") }

// crateBriefingProse checks the headline or the account exactly as decoded,
// before any trim (component-crates invariant 32). It refuses a field that
// is empty or only whitespace, is longer than limit Unicode characters, holds
// a line break anywhere, starts with a Markdown heading marker, holds a
// fence, or holds no letter or digit. The reasons name the field and never
// the text.
func crateBriefingProse(field, value string, limit int) error {
	switch {
	case strings.TrimSpace(value) == "":
		return invalidCrateBriefing("the " + field + " is empty")
	case utf8.RuneCountInString(value) > limit:
		return invalidCrateBriefing(fmt.Sprintf("the %s exceeds %d characters", field, limit))
	case strings.ContainsAny(value, crateBriefingLineBreaks):
		return invalidCrateBriefing("the " + field + " contains a line break")
	case crateBriefingHeading.MatchString(value):
		return invalidCrateBriefing("the " + field + " contains a Markdown heading")
	case strings.Contains(value, "```") || strings.Contains(value, "~~~"):
		return invalidCrateBriefing("the " + field + " contains a fenced block")
	case !crateBriefingHasContent(value):
		return invalidCrateBriefing("the " + field + " holds no letter or digit")
	}
	return nil
}
