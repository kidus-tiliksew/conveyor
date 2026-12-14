package notifications

import (
	"bytes"
	"embed"
	htmltemplate "html/template"
	"math"
	"net/url"
	"slices"
	"strings"
	texttemplate "text/template"
	"unicode/utf8"
)

// The embedded email templates: plain text and HTML for an immediate email
// and for a digest, and the HTML parts both HTML templates share
// (component-operator-notifications invariants 12 and 15). The HTML
// templates escape every value; the text templates carry only values that
// cleanLine already folded to one line.
//
//go:embed templates/*.tmpl
var templateFiles embed.FS

var (
	immediateText = texttemplate.Must(texttemplate.ParseFS(templateFiles, "templates/immediate.txt.tmpl"))
	immediateHTML = htmltemplate.Must(htmltemplate.New("immediate.html.tmpl").Funcs(previewFuncs).ParseFS(templateFiles, "templates/immediate.html.tmpl", "templates/parts.html.tmpl"))
	digestText    = texttemplate.Must(texttemplate.ParseFS(templateFiles, "templates/digest.txt.tmpl"))
	digestHTML    = htmltemplate.Must(htmltemplate.New("digest.html.tmpl").Funcs(previewFuncs).ParseFS(templateFiles, "templates/digest.html.tmpl", "templates/parts.html.tmpl"))
)

// previewFuncs are the helpers of the shared hidden preview element in
// parts.html.tmpl. Both return plain strings, so html/template escapes them
// like every other value (invariant 12).
var previewFuncs = htmltemplate.FuncMap{
	"digestPreview": digestPreview,
	"previewFiller": previewFiller,
}

// maxPreviewRunes bounds the digest's preview text. A cut text ends with
// "…", which counts toward the bound.
const maxPreviewRunes = 200

// previewFillerPairs is the number of zero-width non-joiner and no-break
// space pairs after the preview text. A mail app neither shows nor collapses
// these pairs. 150 pairs are 300 characters, which fill the inbox preview
// after even a short preview text, so the brand mark after the hidden element
// does not show there. 150 is the fewest pairs that make 300 characters, so
// the filler adds the fewest bytes.
const previewFillerPairs = 150

// previewFiller is the filler after the preview text in the hidden element of
// both HTML emails: previewFillerPairs pairs of U+200C and U+00A0.
func previewFiller() string {
	return strings.Repeat("\u200c\u00a0", previewFillerPairs)
}

// digestPreview is the preview text of a digest email: one sentence for each
// workspace, in the email's order, "<workspace name>: <n> in <group label>,
// <n> in <group label>.", joined by one space. A workspace name is one clean
// line cut to maxSubjectWorkspaceRunes runes, and the whole text is cut to
// maxPreviewRunes runes. A model with no workspace has the digest's headline
// sentence.
func digestPreview(m digestModel) string {
	if len(m.Workspaces) == 0 {
		if m.Count == 1 {
			return "Your Conveyor digest has 1 item."
		}
		return "Your Conveyor digest has " + itoa(m.Count) + " items."
	}
	sentences := make([]string, 0, len(m.Workspaces))
	for _, workspace := range m.Workspaces {
		groups := make([]string, 0, len(workspace.Groups))
		for _, group := range workspace.Groups {
			groups = append(groups, itoa(len(group.Items))+" in "+group.Label)
		}
		name := cutRunes(cleanLine(workspace.Name, math.MaxInt), maxSubjectWorkspaceRunes)
		sentences = append(sentences, name+": "+strings.Join(groups, ", ")+".")
	}
	return cutRunes(strings.Join(sentences, " "), maxPreviewRunes)
}

// renderedEmail is one email's subject and both parts.
type renderedEmail struct {
	Subject, Text, HTML string
}

// immediateModel is what both parts of an immediate email render. The text
// part reads only WorkspaceName, Title, Summary, SubjectURL, SettingsURL,
// and TitleFirst. Kicker, Tone, and Belt are for the HTML part only, and
// Belt is nil when the email shows no station (invariant 15). subject is
// the subject line, built from the uncut inputs (immediateSubject), so its
// bounds never change what the text part shows.
//
// TitleFirst is true only for a feedback email built from a report that was
// read: both parts show the report's summary first and the line under it
// next (invariant 20). Every other email shows Summary first, as before.
type immediateModel struct {
	WorkspaceName string
	Title         string
	Summary       string
	SubjectURL    string
	SettingsURL   string
	Kicker        string
	Tone          tone
	Belt          *belt
	TitleFirst    bool
	subject       string
}

type digestModel struct {
	Count       int
	Workspaces  []digestWorkspace
	SettingsURL string
}

type digestWorkspace struct {
	ID, Name    string
	SettingsURL string
	Groups      []digestGroup
}

type digestGroup struct {
	Category, Label string
	Tone            tone
	Items           []digestItem
}

// digestItem is one digest row. Belt is the row's small belt, and nil for a
// row with no station (invariant 15).
type digestItem struct {
	Title, Summary, URL string
	Belt                *belt
}

// tone is the closed colour set of one category (invariant 12). Name is the
// category key, which the HTML part uses as a class suffix. Text, Fill, and
// Edge come only from toneFor's literal table, never from an event, a task,
// or a workspace, so they are typed as trusted CSS and never filtered to
// ZgotmplZ.
type tone struct {
	Name             string
	Text, Fill, Edge htmltemplate.CSS
}

// toneFor returns the approved colours of a category. An unknown category,
// which routing never records, gets the muted text colour of the footer and
// no tone class rule.
func toneFor(category string) tone {
	switch category {
	case CategoryApprovals:
		return tone{Name: CategoryApprovals, Text: "#96590c", Fill: "#e8960f", Edge: "#96590c"}
	case CategoryFailures:
		return tone{Name: CategoryFailures, Text: "#b83a34", Fill: "#d9534c", Edge: "#b83a34"}
	case CategoryProposals:
		return tone{Name: CategoryProposals, Text: "#6b47c4", Fill: "#8a66e0", Edge: "#6b47c4"}
	case CategoryFeedback:
		return tone{Name: CategoryFeedback, Text: "#11699a", Fill: "#2a8fc4", Edge: "#11699a"}
	case CategoryCompletions:
		return tone{Name: CategoryCompletions, Text: "#1a7a4c", Fill: "#2fa36b", Edge: "#1a7a4c"}
	case CategoryForum:
		return tone{Name: CategoryForum, Text: "#0e6f68", Fill: "#1c9c91", Edge: "#0e6f68"}
	}
	return tone{Name: "unknown", Text: "#5e636e", Fill: "#5e636e", Edge: "#5e636e"}
}

// The five stations of the belt, in Board order (invariant 15;
// component-web-task-surfaces invariant 5).
const (
	StationPlan      = "Plan"
	StationImplement = "Implement"
	StationVerify    = "Verify"
	StationReview    = "Review"
	StationMerge     = "Merge"
)

var stationNames = [...]string{StationPlan, StationImplement, StationVerify, StationReview, StationMerge}

// belt is the line of five stations with the crate at Current. Stations
// before the crate are passed and stations after it are ahead.
type belt struct {
	Tone     tone
	Current  string
	Stations []station
}

// station is one station of a belt. Radius rounds the ends of the belt and
// comes only from the closed values in newBelt.
type station struct {
	Name            string
	Current, Passed bool
	Radius          htmltemplate.CSS
}

// newBelt returns the belt of a category's email with the crate at the named
// station, or nil when the name is not one of the five stations: such an
// email shows no belt.
func newBelt(category, current string) *belt {
	at := slices.Index(stationNames[:], current)
	if at < 0 {
		return nil
	}
	out := &belt{Tone: toneFor(category), Current: current, Stations: make([]station, len(stationNames))}
	for i, name := range stationNames {
		radius := htmltemplate.CSS("0")
		switch i {
		case 0:
			radius = "7px 0 0 7px"
		case len(stationNames) - 1:
			radius = "0 7px 7px 0"
		}
		out.Stations[i] = station{Name: name, Current: i == at, Passed: i < at, Radius: radius}
	}
	return out
}

func (m digestModel) workspaceIDs() []string {
	ids := make([]string, 0, len(m.Workspaces))
	for _, workspace := range m.Workspaces {
		ids = append(ids, workspace.ID)
	}
	return ids
}

// immediateView is the model of an immediate email with no belt; the caller
// sets Belt from the event's station.
func immediateView(e Event, workspaceName, publicURL string) immediateModel {
	title := cleanLine(e.Title, maxTitleRunes)
	if title == "" {
		title = categoryLabel(e.Category)
	}
	return immediateModel{
		WorkspaceName: cleanLine(workspaceName, maxTitleRunes),
		Title:         title,
		Summary:       cleanLine(e.Summary, maxSummaryRunes),
		SubjectURL:    link(publicURL, e.TargetPath),
		SettingsURL:   link(publicURL, settingsPath(e.WorkspaceID)),
		Kicker:        kickerLabel(e.Category),
		Tone:          toneFor(e.Category),
		TitleFirst:    e.SubjectType == SubjectFeedbackReport && e.feedback != nil,
		subject:       immediateSubject(e, workspaceName),
	}
}

func renderImmediate(model immediateModel) (renderedEmail, error) {
	var text, html bytes.Buffer
	if err := immediateText.Execute(&text, model); err != nil {
		return renderedEmail{}, err
	}
	if err := immediateHTML.Execute(&html, model); err != nil {
		return renderedEmail{}, err
	}
	return renderedEmail{Subject: model.subject, Text: text.String(), HTML: html.String()}, nil
}

// Subject line bounds (invariant 12): the whole subject is at most
// maxTitleRunes runes, and the workspace name at most maxSubjectWorkspaceRunes.
const maxSubjectWorkspaceRunes = 60

// immediateSubject is the subject line of an immediate email:
// "<summary without its final period>: <title> (<workspace name>)". Every
// part is one clean line. The summary, which is fixed copy, is never cut.
// The workspace name is cut to maxSubjectWorkspaceRunes runes, and the title
// takes the rest of the maxTitleRunes bound. A cut part ends with "…", which
// counts toward its bound. An empty title is the category label.
//
// A feedback email has its own subject line (invariant 20; feedbackSubjectLine).
// When its report could not be read, it is the fixed summary without its
// final period and the workspace name.
func immediateSubject(e Event, workspaceName string) string {
	summary := strings.TrimSuffix(cleanLine(e.Summary, maxSummaryRunes), ".")
	workspace := cutRunes(cleanLine(workspaceName, math.MaxInt), maxSubjectWorkspaceRunes)
	if e.SubjectType == SubjectFeedbackReport {
		if e.feedback != nil {
			return feedbackSubjectLine(*e.feedback, cleanLine(e.Title, math.MaxInt), workspace)
		}
		return summary + " (" + workspace + ")"
	}
	title := cleanLine(e.Title, math.MaxInt)
	if title == "" {
		title = categoryLabel(e.Category)
	}
	const punctuation = len(": ") + len(" (") + len(")")
	budget := maxTitleRunes - utf8.RuneCountInString(summary) - utf8.RuneCountInString(workspace) - punctuation
	return summary + ": " + cutRunes(title, max(budget, 1)) + " (" + workspace + ")"
}

// feedbackSubjectLine is the subject line of a feedback email built from a
// report that was read (invariant 20):
//
//   - A watcher's report: "New <kind> in <environment name>: <summary>
//     (<workspace name>)", with the kind in lower case.
//   - A reply message: "New message from a reply link (<workspace name>)",
//     which holds no text of the message.
//
// workspace is already cut. The fixed words and the workspace part are kept
// first, and the environment's name and the summary share the rest of the
// maxTitleRunes bound: the environment gets at most half when both are long,
// and the space a short summary leaves goes to the environment. The
// environment is cut first and the summary takes the balance, so the whole
// line is never cut.
func feedbackSubjectLine(subject feedbackSubject, summary, workspace string) string {
	suffix := " (" + workspace + ")"
	if subject.reply {
		return replyMessageSubjectPrefix + suffix
	}
	prefix := "New " + subject.kind + " in "
	budget := maxTitleRunes - utf8.RuneCountInString(prefix) - utf8.RuneCountInString(": ") - utf8.RuneCountInString(suffix)
	environment := cutRunes(subject.environment, max(budget/2, budget-utf8.RuneCountInString(summary), 1))
	rest := budget - utf8.RuneCountInString(environment)
	return prefix + environment + ": " + cutRunes(summary, max(rest, 1)) + suffix
}

// cutRunes returns text when it has at most limit runes. Otherwise it
// returns the first limit-1 runes, without trailing spaces, and "…".
func cutRunes(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return strings.TrimRight(string(runes[:limit-1]), " ") + "…"
}

func renderDigest(model digestModel) (renderedEmail, error) {
	var text, html bytes.Buffer
	if err := digestText.Execute(&text, model); err != nil {
		return renderedEmail{}, err
	}
	if err := digestHTML.Execute(&html, model); err != nil {
		return renderedEmail{}, err
	}
	subject := "Conveyor digest: 1 item"
	if model.Count != 1 {
		subject = "Conveyor digest: " + itoa(model.Count) + " items"
	}
	return renderedEmail{Subject: subject, Text: text.String(), HTML: html.String()}, nil
}

// link resolves a trusted relative path against CONVEYOR_PUBLIC_URL. It
// returns empty when no public URL is set, the URL is not absolute HTTP(S),
// the URL holds user information, a query, or a fragment (the path would land
// inside that component), or the path is not a rooted relative path, so the
// email carries no link (invariant 12). A path prefix on the public URL is
// kept.
func link(publicURL, path string) string {
	publicURL = strings.TrimSpace(publicURL)
	if publicURL == "" || path == "" || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return ""
	}
	base, err := url.Parse(publicURL)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" {
		return ""
	}
	if base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || strings.ContainsAny(publicURL, "?#") {
		return ""
	}
	return strings.TrimRight(base.String(), "/") + path
}

// Relative dashboard paths (web/src/router.tsx): task detail, Inbox with a
// selected row, Monitor, a Forum thread, and Settings.

// TaskPath is the task detail page.
func TaskPath(workspaceID, taskID string) string {
	return "/w/" + url.PathEscape(workspaceID) + "/tasks/" + url.PathEscape(taskID)
}

// InboxPath is the Inbox with one row selected, in the decisions band when
// band is set.
func InboxPath(workspaceID, band, selected string) string {
	query := url.Values{}
	if band != "" {
		query.Set("band", band)
	}
	query.Set("selected", selected)
	return "/w/" + url.PathEscape(workspaceID) + "/inbox?" + query.Encode()
}

// MonitorPath is the workspace's Monitor page, where a drift signal shows.
func MonitorPath(workspaceID string) string {
	return "/w/" + url.PathEscape(workspaceID) + "/monitor"
}

// ForumThreadPath is one thread on the workspace's Forum page. Each segment
// is escaped, so an ID can never add a path segment, a query, or a fragment.
func ForumThreadPath(workspaceID, threadID string) string {
	return "/w/" + url.PathEscape(workspaceID) + "/forum/" + url.PathEscape(threadID)
}

func settingsPath(workspaceID string) string {
	return "/w/" + url.PathEscape(workspaceID) + "/settings"
}

// kickerLabel is the singular category name above an immediate email's
// summary. Digest groups keep the plural categoryLabel.
func kickerLabel(category string) string {
	switch category {
	case CategoryApprovals:
		return "Approval"
	case CategoryFailures:
		return "Failure"
	case CategoryProposals:
		return "Proposal"
	case CategoryFeedback:
		return "Feedback"
	case CategoryCompletions:
		return "Completion"
	case CategoryForum:
		return "Forum"
	}
	return "Notification"
}

func categoryLabel(category string) string {
	switch category {
	case CategoryApprovals:
		return "Approvals"
	case CategoryFailures:
		return "Failures"
	case CategoryProposals:
		return "Proposals"
	case CategoryFeedback:
		return "Feedback"
	case CategoryCompletions:
		return "Completions"
	case CategoryForum:
		return "Forum"
	}
	return "Notification"
}
