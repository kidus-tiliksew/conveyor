package reports

import (
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The bounds of the fix_reports field of an order context
// (component-feedback-reports invariant 34). MaxFixReportSummary counts
// characters as the report route does (store checkFeedbackSummary), and
// MaxFixReportsBytes bounds the field's own JSON encoding.
const (
	MaxFixReports        = 10
	MaxFixReportLinks    = 20
	MaxFixReportEvidence = 5
	MaxFixReportSummary  = 1000
	MaxFixReportsBytes   = 8192
)

// The sources of an entry: a report that a watcher sent, or a message that a
// person sent through a crate's reply link (component-feedback-reports
// invariant 34).
const (
	FixReportSourceWatcher   = "watcher"
	FixReportSourceReplyLink = "reply_link"
)

// FixReportEntry is one report in the fix_reports field of the order context
// of the report's fix task. It holds the report's id, kind, source, summary
// with its truncation flag, environment name, service, count, first_seen,
// last_seen, and state, its served links with the truncation flag, and the
// fix status, and no other field. A reply message holds a null environment
// and its message_type, and every other entry leaves message_type out (component-feedback-reports invariant 34;
// req-production-feedback AC-10.5). The text is the stored text, which was
// redacted or checked when it was received (invariants 3 and 5), cut to
// MaxFixReportSummary characters.
type FixReportEntry struct {
	ID               string               `json:"id"`
	Kind             string               `json:"kind"`
	Source           string               `json:"source"`
	Summary          string               `json:"summary"`
	SummaryTruncated bool                 `json:"summary_truncated"`
	Environment      FixReportEnvironment `json:"environment"`
	MessageType      string               `json:"message_type,omitempty"`
	Service          *string              `json:"service"`
	Count            int64                `json:"count"`
	FirstSeen        time.Time            `json:"first_seen"`
	LastSeen         time.Time            `json:"last_seen"`
	State            string               `json:"state"`
	Links            []FixReportLink      `json:"links"`
	LinksTruncated   bool                 `json:"links_truncated"`
	FixStatus        FixReportStatus      `json:"fix_status"`
}

// FixReportEnvironment is the environment name of an entry. A reply message
// has no environment, and its empty name is encoded as null. Every
// environment has a name of at least one character, so no watcher entry is
// encoded as null (component-feedback-reports invariant 34).
type FixReportEnvironment string

// MarshalJSON encodes the name, or null when there is none.
func (e FixReportEnvironment) MarshalJSON() ([]byte, error) {
	if e == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(e))
}

// FixReportLink is one served link of an entry: its state, the task's ID and
// title or the crate's ID and name, and at most MaxFixReportEvidence pieces
// of evidence with the truncation flag.
type FixReportLink struct {
	State             string              `json:"state"`
	Task              *FixReportTask      `json:"task,omitempty"`
	Crate             *FixReportCrate     `json:"crate,omitempty"`
	Evidence          []FixReportEvidence `json:"evidence"`
	EvidenceTruncated bool                `json:"evidence_truncated"`
}

// FixReportTask is the task a link names.
type FixReportTask struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// FixReportCrate is the crate a link names.
type FixReportCrate struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// FixReportEvidence is one piece of a link's evidence in the served form of
// req-production-feedback AC-6.1: a line piece holds kind, file, line, and
// commit, and a timing piece holds kind, the deploy's service, version,
// deployed_at, and source, elapsed_minutes, and prior_signal_at when it is
// set (component-feedback-reports invariants 12 and 13).
type FixReportEvidence struct {
	Kind           string            `json:"kind"`
	File           string            `json:"file,omitempty"`
	Line           int               `json:"line,omitempty"`
	Commit         string            `json:"commit,omitempty"`
	Service        string            `json:"service,omitempty"`
	Version        *FixReportVersion `json:"version,omitempty"`
	DeployedAt     *time.Time        `json:"deployed_at,omitempty"`
	Source         string            `json:"source,omitempty"`
	ElapsedMinutes *int64            `json:"elapsed_minutes,omitempty"`
	PriorSignalAt  *time.Time        `json:"prior_signal_at,omitempty"`
}

// FixReportVersion is the version a deploy ran, exactly as it was reported.
// A member that was not reported is null.
type FixReportVersion struct {
	Repository *string `json:"repository"`
	Commit     *string `json:"commit"`
	Version    *string `json:"version"`
}

// FixReportStatus is the fix status of an entry. An order is worked before
// its task merges, so the state is not_live_yet with fix_merged false, or
// no_environment with fix_merged false for a reply message
// (component-feedback-reports invariants 30, 34, and 37).
type FixReportStatus struct {
	State     string `json:"state"`
	FixMerged bool   `json:"fix_merged"`
}

// FixReports builds the fix_reports entries from one read of the reports
// whose fix task is the order's task (store.ReadFixTaskFeedbackReports). It
// does no I/O and reads no live status. The first MaxFixReports reports in
// ID order are the candidates, and truncated is true when the read held
// another. Each entry keeps the first MaxFixReportLinks served links in link
// ID order, and each link the first MaxFixReportEvidence pieces of evidence
// in stored order. A removed link, a link in another state, and a link whose
// task or crate the workspace does not hold are not served and count toward
// no bound (store.FeedbackReportServed). A piece of evidence that is
// malformed proves nothing and is left out before the bound, as the served
// report leaves it out (component-feedback-reports invariants 16, 21, and
// 34).
//
// The candidates are then added in ID order while the JSON encoding of the
// entries stays within MaxFixReportsBytes. A candidate that does not fit is
// tried again without its links, with links_truncated true. A candidate that
// still does not fit is left out, truncated is true, and the next candidate
// is tried. No report after the candidates takes the place of one left out
// (component-feedback-reports invariant 34; feature-production-feedback-people
// PE-1).
func FixReports(read store.FixTaskFeedbackReports) (entries []FixReportEntry, truncated bool) {
	reports := read.Reports
	if len(reports) > MaxFixReports {
		reports, truncated = reports[:MaxFixReports], true
	}
	entries = make([]FixReportEntry, 0, len(reports))
	for _, report := range reports {
		entry := fixReportEntry(report, read)
		if fixReportsFit(entries, entry) {
			entries = append(entries, entry)
			continue
		}
		entry.Links, entry.LinksTruncated = []FixReportLink{}, true
		if fixReportsFit(entries, entry) {
			entries = append(entries, entry)
			continue
		}
		truncated = true
	}
	return entries, truncated
}

// FixReportsBytes is the length of the JSON encoding of entries as the
// fix_reports field holds it: the array with its brackets, commas, and the
// escapes of the default encoder, without the field name.
func FixReportsBytes(entries []FixReportEntry) int {
	wire, err := json.Marshal(entries)
	if err != nil {
		// The entries hold only strings, numbers, booleans, and times that
		// the projection set, so the encoder has nothing to refuse. A
		// failure counts as a field over the bound, so nothing is added.
		return MaxFixReportsBytes + 1
	}
	return len(wire)
}

// fixReportsFit reports whether entries with entry appended stay within
// MaxFixReportsBytes. It never writes to the backing array of entries.
func fixReportsFit(entries []FixReportEntry, entry FixReportEntry) bool {
	candidate := make([]FixReportEntry, len(entries), len(entries)+1)
	copy(candidate, entries)
	return FixReportsBytes(append(candidate, entry)) <= MaxFixReportsBytes
}

// fixReportEntry is the entry form of one report with its served links,
// before the byte bound.
func fixReportEntry(report store.FeedbackReport, read store.FixTaskFeedbackReports) FixReportEntry {
	summary, summaryTruncated := fixReportSummary(report.Summary)
	entry := FixReportEntry{
		ID: report.ID, Kind: report.Kind, Source: FixReportSourceWatcher, Summary: summary, SummaryTruncated: summaryTruncated,
		Service: optionalText(report.Service), Count: report.Count,
		FirstSeen: report.FirstSeen.UTC(), LastSeen: report.LastSeen.UTC(), State: report.State, Links: []FixReportLink{},
		FixStatus: FixReportStatus{State: FixNotLiveYet, FixMerged: false},
	}
	if report.IsReplyMessage() {
		entry.Source, entry.MessageType = FixReportSourceReplyLink, report.MessageType
		entry.FixStatus.State = FixNoEnvironment
	} else {
		entry.Environment = FixReportEnvironment(read.EnvironmentNames[report.EnvironmentID])
	}
	for _, link := range read.Links[report.ID] {
		served, ok := fixReportLink(link, read)
		if !ok {
			continue
		}
		if len(entry.Links) == MaxFixReportLinks {
			entry.LinksTruncated = true
			break
		}
		entry.Links = append(entry.Links, served)
	}
	return entry
}

// fixReportSummary is the first MaxFixReportSummary characters of a stored
// summary, cut at a character boundary, and true when it cut any. It counts
// characters as the report route does (store checkFeedbackSummary) and
// leaves the stored summary as it is.
func fixReportSummary(summary string) (string, bool) {
	if utf8.RuneCountInString(summary) <= MaxFixReportSummary {
		return summary, false
	}
	count := 0
	for at := range summary {
		if count == MaxFixReportSummary {
			return summary[:at], true
		}
		count++
	}
	return summary, false
}

// fixReportLink is the entry form of one link, and false for a link that is
// not served.
func fixReportLink(link store.FeedbackReportLink, read store.FixTaskFeedbackReports) (FixReportLink, bool) {
	if !store.FeedbackReportServed(link, read.Tasks, read.Crates) {
		return FixReportLink{}, false
	}
	served := FixReportLink{State: link.State, Evidence: []FixReportEvidence{}}
	if link.TaskID != "" {
		task := read.Tasks[link.TaskID]
		served.Task = &FixReportTask{ID: task.ID, Title: task.Title}
	} else {
		crate := read.Crates[link.CrateID]
		served.Crate = &FixReportCrate{ID: crate.ID, Name: crate.Name}
	}
	for _, piece := range link.Evidence {
		evidence, ok := fixReportEvidence(piece)
		if !ok {
			continue
		}
		if len(served.Evidence) == MaxFixReportEvidence {
			served.EvidenceTruncated = true
			break
		}
		served.Evidence = append(served.Evidence, evidence)
	}
	return served, true
}

// fixReportEvidence is the entry form of one stored piece of evidence, and
// false for a piece that is malformed or lacks a member it needs. It applies
// the rule of the served report (component-feedback-reports invariants 12,
// 13, and 16).
func fixReportEvidence(piece store.FeedbackReportEvidence) (FixReportEvidence, bool) {
	switch piece.Kind {
	case store.FeedbackEvidenceLine:
		if piece.File == "" || piece.Line < 1 || piece.Line > store.MaxFeedbackReportLine || !store.FeedbackCommitID(piece.Commit) || piece.Deploy != nil {
			return FixReportEvidence{}, false
		}
		return FixReportEvidence{Kind: piece.Kind, File: piece.File, Line: piece.Line, Commit: piece.Commit}, true
	case store.FeedbackEvidenceTiming:
		deploy := piece.Deploy
		if deploy == nil || deploy.Service == "" || deploy.DeployedAt.IsZero() || deploy.Source == "" ||
			piece.ElapsedMinutes == nil || *piece.ElapsedMinutes < 0 || piece.File != "" || piece.Commit != "" {
			return FixReportEvidence{}, false
		}
		deployedAt, elapsed := deploy.DeployedAt.UTC(), *piece.ElapsedMinutes
		evidence := FixReportEvidence{Kind: piece.Kind, Service: deploy.Service, DeployedAt: &deployedAt, Source: deploy.Source, ElapsedMinutes: &elapsed,
			Version: &FixReportVersion{Repository: optionalText(deploy.Version.Repository), Commit: optionalText(deploy.Version.Commit), Version: optionalText(deploy.Version.Version)}}
		if piece.PriorSignalAt != nil {
			at := piece.PriorSignalAt.UTC()
			evidence.PriorSignalAt = &at
		}
		return evidence, true
	}
	return FixReportEvidence{}, false
}

func optionalText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
