package notifications

import (
	"bytes"
	"embed"
	htmltemplate "html/template"
	"net/url"
	"strings"
	texttemplate "text/template"
)

// The four embedded email templates: plain text and HTML for an immediate
// email and for a digest (component-operator-notifications invariant 12).
// The HTML templates escape every value; the text templates carry only
// values that cleanLine already folded to one line.
//
//go:embed templates/*.tmpl
var templateFiles embed.FS

var (
	immediateText = texttemplate.Must(texttemplate.ParseFS(templateFiles, "templates/immediate.txt.tmpl"))
	immediateHTML = htmltemplate.Must(htmltemplate.ParseFS(templateFiles, "templates/immediate.html.tmpl"))
	digestText    = texttemplate.Must(texttemplate.ParseFS(templateFiles, "templates/digest.txt.tmpl"))
	digestHTML    = htmltemplate.Must(htmltemplate.ParseFS(templateFiles, "templates/digest.html.tmpl"))
)

// renderedEmail is one email's subject and both parts.
type renderedEmail struct {
	Subject, Text, HTML string
}

type immediateModel struct {
	WorkspaceName string
	Title         string
	Summary       string
	SubjectURL    string
	SettingsURL   string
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
	Items           []digestItem
}

type digestItem struct {
	Title, Summary, URL string
}

func (m digestModel) workspaceIDs() []string {
	ids := make([]string, 0, len(m.Workspaces))
	for _, workspace := range m.Workspaces {
		ids = append(ids, workspace.ID)
	}
	return ids
}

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
	subject := cleanLine("Conveyor: "+model.WorkspaceName+": "+model.Title, maxTitleRunes)
	return renderedEmail{Subject: subject, Text: text.String(), HTML: html.String()}, nil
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
// selected row, Monitor, and Settings.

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

func settingsPath(workspaceID string) string {
	return "/w/" + url.PathEscape(workspaceID) + "/settings"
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
	}
	return "Notification"
}
