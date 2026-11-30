package reports

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// fixReadReport is one stored report of a fix task with every field set,
// including fields the entry must leave out.
func fixReadReport(n int) store.FeedbackReport {
	at := time.Date(2026, 11, 25, 12, 0, n, 0, time.UTC)
	closed := at.Add(time.Hour)
	return store.FeedbackReport{
		ID: fmt.Sprintf("rpt-261125-%06d", n), EnvironmentID: "env-prod", Kind: store.FeedbackReportError, Key: "KEY-SENTINEL",
		Summary: fmt.Sprintf("Summary %d", n), Service: "api", Count: int64(n + 1), FirstSeen: at, LastSeen: at.Add(time.Minute),
		File: "FILE-SENTINEL.go", Line: 7, First: store.FeedbackReportVersion{Commit: "FIRST-SENTINEL"}, Latest: store.FeedbackReportVersion{Version: "LATEST-SENTINEL"},
		State: store.FeedbackReportClosed, InInbox: true, ClosedAt: &closed, ClosedBy: "user:CLOSER-SENTINEL", CloseReason: "REASON-SENTINEL",
		FixTaskID: "fix-task", FixTaskSetBy: "user:SETTER-SENTINEL", FixTaskSetAt: &at, CameBackAt: &closed,
	}
}

func fixLineEvidence(n int) store.FeedbackReportEvidence {
	return store.FeedbackReportEvidence{Kind: store.FeedbackEvidenceLine, File: fmt.Sprintf("file%d.go", n), Line: n + 1, Commit: strings.Repeat("a", 40)}
}

func fixTimingEvidence() store.FeedbackReportEvidence {
	elapsed := int64(4)
	prior := time.Date(2026, 11, 25, 11, 0, 0, 0, time.UTC)
	return store.FeedbackReportEvidence{Kind: store.FeedbackEvidenceTiming, ElapsedMinutes: &elapsed, PriorSignalAt: &prior,
		Deploy: &store.FeedbackReportDeploy{ID: "DEPLOY-ID-SENTINEL", Service: "api", Version: store.FeedbackReportVersion{Version: "1.2.3"}, DeployedAt: prior.Add(time.Minute), Source: "signal"}}
}

// fixRead is a read of reports with the given stored links each, every link
// to a task the workspace holds, as the backends answer it.
func fixRead(reports int, links map[string][]store.FeedbackReportLink) store.FixTaskFeedbackReports {
	read := store.NewFixTaskFeedbackReports()
	read.EnvironmentNames["env-prod"] = "Production"
	for n := range reports {
		report := fixReadReport(n)
		read.Reports = append(read.Reports, report)
		read.Links[report.ID] = links[report.ID]
		for _, link := range links[report.ID] {
			if link.TaskID != "" && !strings.HasPrefix(link.TaskID, "missing") {
				read.Tasks[link.TaskID] = store.FeedbackReportTaskRef{ID: link.TaskID, Title: "Title of " + link.TaskID}
			}
			if link.CrateID != "" {
				read.Crates[link.CrateID] = store.FeedbackReportCrateRef{ID: link.CrateID, Name: "Name of " + link.CrateID}
			}
		}
	}
	return read
}

func fixTaskLinks(reportID string, count int, state string) []store.FeedbackReportLink {
	links := make([]store.FeedbackReportLink, count)
	for i := range links {
		links[i] = store.FeedbackReportLink{ID: store.FeedbackReportLinkID(reportID, i+1), ReportID: reportID, TaskID: fmt.Sprintf("task-%s-%02d", state, i), State: state, Evidence: []store.FeedbackReportEvidence{}}
	}
	return links
}

// TestFixReportsBoundsAtTheLimitAndOnePast: 10 reports, 20 served links,
// and 5 pieces of evidence fit with each flag false. One more of each keeps
// the first ones in order and sets its flag (component-feedback-reports
// invariant 34; feature-production-feedback-fixes FX-4).
func TestFixReportsBoundsAtTheLimitAndOnePast(t *testing.T) {
	for _, c := range []struct {
		name      string
		reports   int
		wantCount int
		wantFlag  bool
	}{{"10 reports", 10, 10, false}, {"11 reports", 11, 10, true}, {"1 report", 1, 1, false}} {
		entries, truncated := FixReports(fixRead(c.reports, nil))
		if len(entries) != c.wantCount || truncated != c.wantFlag {
			t.Fatalf("%s: %d entries, truncated %t; want %d, %t", c.name, len(entries), truncated, c.wantCount, c.wantFlag)
		}
		for i, entry := range entries {
			if entry.ID != fixReadReport(i).ID {
				t.Fatalf("%s: entry %d is %s, want the reports in ID order", c.name, i, entry.ID)
			}
		}
	}
	id := fixReadReport(0).ID
	for _, c := range []struct {
		name      string
		links     int
		wantCount int
		wantFlag  bool
	}{{"20 links", 20, 20, false}, {"21 links", 21, 20, true}} {
		entries, _ := FixReports(fixRead(1, map[string][]store.FeedbackReportLink{id: fixTaskLinks(id, c.links, store.FeedbackReportLinkPossible)}))
		links := entries[0].Links
		if len(links) != c.wantCount || entries[0].LinksTruncated != c.wantFlag {
			t.Fatalf("%s: %d links, truncated %t; want %d, %t", c.name, len(links), entries[0].LinksTruncated, c.wantCount, c.wantFlag)
		}
		for i, link := range links {
			if want := fmt.Sprintf("task-possible-%02d", i); link.Task == nil || link.Task.ID != want {
				t.Fatalf("%s: link %d = %+v, want %s in link ID order", c.name, i, link, want)
			}
		}
	}
	for _, c := range []struct {
		name      string
		pieces    int
		wantCount int
		wantFlag  bool
	}{{"5 pieces", 5, 5, false}, {"6 pieces", 6, 5, true}} {
		link := fixTaskLinks(id, 1, store.FeedbackReportLinkConfirmed)
		for n := range c.pieces {
			link[0].Evidence = append(link[0].Evidence, fixLineEvidence(n))
		}
		entries, _ := FixReports(fixRead(1, map[string][]store.FeedbackReportLink{id: link}))
		got := entries[0].Links[0]
		if len(got.Evidence) != c.wantCount || got.EvidenceTruncated != c.wantFlag {
			t.Fatalf("%s: %d pieces, truncated %t; want %d, %t", c.name, len(got.Evidence), got.EvidenceTruncated, c.wantCount, c.wantFlag)
		}
		for i, piece := range got.Evidence {
			if piece.File != fmt.Sprintf("file%d.go", i) {
				t.Fatalf("%s: piece %d = %+v, want stored order", c.name, i, piece)
			}
		}
	}
}

// TestFixReportsCountOnlyServedLinks: removed links, links in another
// state, and links whose task or crate the workspace does not hold count
// toward no bound, so 20 served links among them keep the flag false, and a
// malformed piece of evidence counts toward no bound either
// (store.FeedbackReportServed; component-feedback-reports invariants 16 and
// 21).
func TestFixReportsCountOnlyServedLinks(t *testing.T) {
	id := fixReadReport(0).ID
	links := fixTaskLinks(id, 20, store.FeedbackReportLinkPossible)
	for i, extra := range []store.FeedbackReportLink{
		{TaskID: "task-removed", State: store.FeedbackReportLinkRemoved},
		{TaskID: "task-unknown-state", State: "pending"},
		{TaskID: "missing-task", State: store.FeedbackReportLinkConfirmed},
		{TaskID: "task-both", CrateID: "crate-both", State: store.FeedbackReportLinkConfirmed},
	} {
		extra.ID, extra.ReportID = store.FeedbackReportLinkID(id, 30+i), id
		links = append(links, extra)
	}
	entries, _ := FixReports(fixRead(1, map[string][]store.FeedbackReportLink{id: links}))
	if got := entries[0]; len(got.Links) != 20 || got.LinksTruncated {
		t.Fatalf("20 served links among others: %d links, truncated %t", len(got.Links), got.LinksTruncated)
	}
	for _, link := range entries[0].Links {
		if link.State != store.FeedbackReportLinkPossible || link.Task == nil || strings.Contains(link.Task.ID, "removed") {
			t.Fatalf("a link that is not served is in the entry: %+v", link)
		}
	}

	// A removed link and a crate link the workspace does not hold, with a
	// served crate link and a link with malformed evidence.
	served := store.FeedbackReportLink{ID: store.FeedbackReportLinkID(id, 1), ReportID: id, CrateID: "crate-held", State: store.FeedbackReportLinkConfirmed,
		Evidence: []store.FeedbackReportEvidence{fixLineEvidence(0), {Kind: store.FeedbackEvidenceLine, File: "bad.go", Line: 1, Commit: "short"}, {Kind: "other"},
			fixLineEvidence(1), fixLineEvidence(2), fixLineEvidence(3), fixLineEvidence(4)}}
	gone := store.FeedbackReportLink{ID: store.FeedbackReportLinkID(id, 2), ReportID: id, CrateID: "crate-gone", State: store.FeedbackReportLinkPossible}
	read := fixRead(1, map[string][]store.FeedbackReportLink{id: {served, gone}})
	delete(read.Crates, "crate-gone")
	entries, _ = FixReports(read)
	if len(entries[0].Links) != 1 || entries[0].Links[0].Crate == nil || entries[0].Links[0].Crate.Name != "Name of crate-held" || entries[0].Links[0].Task != nil {
		t.Fatalf("crate links = %+v", entries[0].Links)
	}
	if got := entries[0].Links[0]; len(got.Evidence) != 5 || got.EvidenceTruncated {
		t.Fatalf("5 valid pieces among malformed ones: %d pieces, truncated %t", len(got.Evidence), got.EvidenceTruncated)
	}
}

// TestFixReportsStatusAndFields: every entry states not_live_yet with
// fix_merged false, and the entry holds exactly the report fields of
// invariant 34 from the stored record (component-feedback-reports
// invariants 30 and 34; req-production-feedback AC-10.5).
func TestFixReportsStatusAndFields(t *testing.T) {
	id := fixReadReport(0).ID
	link := fixTaskLinks(id, 1, store.FeedbackReportLinkConfirmed)
	link[0].Evidence = []store.FeedbackReportEvidence{fixTimingEvidence()}
	read := fixRead(1, map[string][]store.FeedbackReportLink{id: link})
	read.Reports[0].Service = ""
	entries, truncated := FixReports(read)
	if truncated || len(entries) != 1 {
		t.Fatalf("entries %d, truncated %t", len(entries), truncated)
	}
	entry, report := entries[0], read.Reports[0]
	if entry.FixStatus != (FixReportStatus{State: FixNotLiveYet, FixMerged: false}) {
		t.Fatalf("fix status = %+v", entry.FixStatus)
	}
	if entry.ID != report.ID || entry.Kind != report.Kind || entry.Summary != report.Summary || entry.Environment != "Production" || entry.Service != nil ||
		entry.Count != report.Count || !entry.FirstSeen.Equal(report.FirstSeen) || !entry.LastSeen.Equal(report.LastSeen) || entry.State != store.FeedbackReportClosed {
		t.Fatalf("entry = %+v from %+v", entry, report)
	}
	piece := entry.Links[0].Evidence[0]
	if piece.Kind != store.FeedbackEvidenceTiming || piece.Service != "api" || piece.Source != "signal" || piece.ElapsedMinutes == nil || *piece.ElapsedMinutes != 4 ||
		piece.Version == nil || piece.Version.Version == nil || *piece.Version.Version != "1.2.3" || piece.Version.Commit != nil || piece.PriorSignalAt == nil || piece.DeployedAt == nil {
		t.Fatalf("timing piece = %+v", piece)
	}
	wire, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	// Every field that the entry must leave out holds a sentinel: the key,
	// file, versions, closing, fix-task actor, and deploy record ID.
	if strings.Contains(string(wire), "SENTINEL") {
		t.Fatalf("the entry carries report metadata outside invariant 34: %s", wire)
	}
}

// TestFixReportsEmitOnlyTheDesignFields reads every field name the entries
// emit against the list of component-feedback-reports v9 invariant 34: an
// entry holds id, kind, source, summary with summary_truncated, the
// environment name, service, count, first_seen, last_seen, state, its links
// with links_truncated, and fix_status; a link holds its state, the task's ID and title or the
// crate's ID and name, and its evidence with evidence_truncated. A piece of
// evidence holds the served members of req-production-feedback AC-6.1.
func TestFixReportsEmitOnlyTheDesignFields(t *testing.T) {
	id := fixReadReport(0).ID
	links := fixTaskLinks(id, 1, store.FeedbackReportLinkConfirmed)
	links[0].Evidence = []store.FeedbackReportEvidence{fixLineEvidence(0), fixTimingEvidence()}
	links = append(links, store.FeedbackReportLink{ID: store.FeedbackReportLinkID(id, 9), ReportID: id, CrateID: "crate-a", State: store.FeedbackReportLinkPossible, Evidence: []store.FeedbackReportEvidence{}})
	entries, _ := FixReports(fixRead(1, map[string][]store.FeedbackReportLink{id: links}))
	wire, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string][]string{
		"entry":      {"id", "kind", "source", "summary", "summary_truncated", "environment", "service", "count", "first_seen", "last_seen", "state", "links", "links_truncated", "fix_status"},
		"fix_status": {"state", "fix_merged"},
		"link":       {"state", "task", "crate", "evidence", "evidence_truncated"},
		"task":       {"id", "title"},
		"crate":      {"id", "name"},
		"evidence":   {"kind", "file", "line", "commit", "service", "version", "deployed_at", "source", "elapsed_minutes", "prior_signal_at"},
		"version":    {"repository", "commit", "version"},
	}
	seen := map[string]map[string]bool{}
	check := func(level string, object map[string]json.RawMessage) {
		t.Helper()
		if seen[level] == nil {
			seen[level] = map[string]bool{}
		}
		for key := range object {
			if !slices.Contains(allowed[level], key) {
				t.Fatalf("%s field %q is not on the list of invariant 34", level, key)
			}
			seen[level][key] = true
		}
	}
	var decoded []map[string]json.RawMessage
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, entry := range decoded {
		check("entry", entry)
		var status map[string]json.RawMessage
		requireJSON(t, entry["fix_status"], &status)
		check("fix_status", status)
		var entryLinks []map[string]json.RawMessage
		requireJSON(t, entry["links"], &entryLinks)
		for _, link := range entryLinks {
			check("link", link)
			if _, isTask := link["task"]; isTask == (link["crate"] != nil) {
				t.Fatalf("a link names both or neither of a task and a crate: %v", link)
			}
			for _, level := range []string{"task", "crate"} {
				if raw, ok := link[level]; ok {
					var object map[string]json.RawMessage
					requireJSON(t, raw, &object)
					check(level, object)
				}
			}
			var pieces []map[string]json.RawMessage
			requireJSON(t, link["evidence"], &pieces)
			for _, piece := range pieces {
				check("evidence", piece)
				if raw, ok := piece["version"]; ok {
					var version map[string]json.RawMessage
					requireJSON(t, raw, &version)
					check("version", version)
				}
			}
		}
	}
	// Every listed entry, status, link, task, and crate field is emitted, so
	// the list and the wire agree in both directions.
	for _, level := range []string{"entry", "fix_status", "task", "crate"} {
		for _, key := range allowed[level] {
			if !seen[level][key] {
				t.Fatalf("%s field %q is listed but not emitted", level, key)
			}
		}
	}
}

// fixEvidenceLinks is count served task links of a report, each with
// MaxFixReportEvidence valid pieces of evidence.
func fixEvidenceLinks(reportID string, count int) []store.FeedbackReportLink {
	links := fixTaskLinks(reportID, count, store.FeedbackReportLinkConfirmed)
	for i := range links {
		for n := range MaxFixReportEvidence {
			links[i].Evidence = append(links[i].Evidence, fixLineEvidence(n))
		}
	}
	return links
}

func fixEntryIDs(entries []FixReportEntry) []string {
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.ID
	}
	return ids
}

// TestFixReportsSummaryCutAndSource: a summary of 1,000 characters is kept
// whole, and one of 1,001 is cut to its first 1,000 at a character boundary
// with summary_truncated true. Characters are counted as the report route
// counts them, so multibyte text counts one per character. The stored
// summary is unchanged. Every entry states source watcher, a watcher report
// of kind message included (component-feedback-reports invariant 34;
// feature-production-feedback-people PE-1).
func TestFixReportsSummaryCutAndSource(t *testing.T) {
	for _, c := range []struct {
		name        string
		summary     string
		wantSummary string
		wantCut     bool
	}{
		{"1,000 ASCII characters", strings.Repeat("a", 1000), strings.Repeat("a", 1000), false},
		{"1,000 multibyte characters", strings.Repeat("é", 999) + "界", strings.Repeat("é", 999) + "界", false},
		{"1,001 multibyte characters", strings.Repeat("界", 1000) + "é", strings.Repeat("界", 1000), true},
		{"1,001 four-byte characters", strings.Repeat("😀", 1001), strings.Repeat("😀", 1000), true},
	} {
		read := fixRead(2, nil)
		read.Reports[0].Summary = c.summary
		read.Reports[1].Kind = store.FeedbackReportMessage
		entries, truncated := FixReports(read)
		if truncated || len(entries) != 2 {
			t.Fatalf("%s: %d entries, truncated %t", c.name, len(entries), truncated)
		}
		if entries[0].Summary != c.wantSummary || entries[0].SummaryTruncated != c.wantCut {
			t.Fatalf("%s: summary of %d characters, cut %t; want %d, %t", c.name, utf8.RuneCountInString(entries[0].Summary), entries[0].SummaryTruncated,
				utf8.RuneCountInString(c.wantSummary), c.wantCut)
		}
		if !utf8.ValidString(entries[0].Summary) {
			t.Fatalf("%s: the cut summary is not valid UTF-8", c.name)
		}
		if read.Reports[0].Summary != c.summary {
			t.Fatalf("%s: the stored summary changed", c.name)
		}
		if entries[1].Summary != fixReadReport(1).Summary || entries[1].SummaryTruncated {
			t.Fatalf("%s: a short summary = %q, cut %t", c.name, entries[1].Summary, entries[1].SummaryTruncated)
		}
		for _, entry := range entries {
			if entry.Source != FixReportSourceWatcher {
				t.Fatalf("%s: entry %s of kind %s has source %q, want watcher", c.name, entry.ID, entry.Kind, entry.Source)
			}
		}
		wire, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf(`"summary_truncated":%t`, c.wantCut); !strings.Contains(string(wire), want) || !strings.Contains(string(wire), `"source":"watcher"`) {
			t.Fatalf("%s: the wire lacks %s or the source: %.300s", c.name, want, wire)
		}
	}
}

// TestFixReportsByteBound: the field's JSON is at most 8,192 bytes. A field
// that fits keeps every entry with its links. A field of exactly 8,192 bytes
// keeps everything. One byte more drops the last entry's links with
// links_truncated true, and no report is left out. A first entry of 1,000
// characters that are each escaped in JSON still fits without its links, an
// entry that fits in no form is left out with fix_reports_truncated true, and
// a later candidate that fits is added after it. The limit of 10 sets the
// field-level flag alone (component-feedback-reports invariant 34;
// feature-production-feedback-people PE-1).
func TestFixReportsByteBound(t *testing.T) {
	t.Run("a field that fits", func(t *testing.T) {
		id := fixReadReport(1).ID
		entries, truncated := FixReports(fixRead(3, map[string][]store.FeedbackReportLink{id: fixEvidenceLinks(id, 2)}))
		if truncated || len(entries) != 3 || len(entries[1].Links) != 2 || entries[1].LinksTruncated {
			t.Fatalf("entries %v, truncated %t, links %d", fixEntryIDs(entries), truncated, len(entries[1].Links))
		}
		if size := FixReportsBytes(entries); size > MaxFixReportsBytes {
			t.Fatalf("the field is %d bytes", size)
		}
	})

	t.Run("the exact bound and one byte over", func(t *testing.T) {
		id := fixReadReport(1).ID
		// Find the link count whose field, with a one-character summary on
		// the second report, leaves room that a summary pad can fill.
		build := func(links, pad int) store.FixTaskFeedbackReports {
			read := fixRead(2, map[string][]store.FeedbackReportLink{id: fixEvidenceLinks(id, links)})
			read.Reports[1].Summary = strings.Repeat("s", pad)
			return read
		}
		links, room := -1, 0
		for n := 1; n <= MaxFixReportLinks; n++ {
			entries, truncated := FixReports(build(n, 1))
			if truncated || entries[1].LinksTruncated {
				break
			}
			if gap := MaxFixReportsBytes - FixReportsBytes(entries); gap >= 0 && gap < MaxFixReportSummary {
				links, room = n, gap
				break
			}
		}
		if links < 0 {
			t.Fatal("no link count leaves room that a summary pad can fill")
		}
		entries, truncated := FixReports(build(links, 1+room))
		if size := FixReportsBytes(entries); size != MaxFixReportsBytes || truncated || len(entries) != 2 || len(entries[1].Links) != links || entries[1].LinksTruncated {
			t.Fatalf("at the bound: %d bytes, entries %v, truncated %t, links %d", size, fixEntryIDs(entries), truncated, len(entries[1].Links))
		}
		entries, truncated = FixReports(build(links, 2+room))
		if truncated || len(entries) != 2 || len(entries[1].Links) != 0 || !entries[1].LinksTruncated || entries[0].LinksTruncated {
			t.Fatalf("one byte over: entries %v, truncated %t, links %d", fixEntryIDs(entries), truncated, len(entries[1].Links))
		}
		if size := FixReportsBytes(entries); size > MaxFixReportsBytes {
			t.Fatalf("one byte over: the field is %d bytes", size)
		}
		wire, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(wire), `"links":[],"links_truncated":true`) {
			t.Fatalf("the entry without links is not on the wire: %.300s", wire)
		}
	})

	t.Run("an escaped first entry fits without links and a skip goes on", func(t *testing.T) {
		first, second := fixReadReport(0).ID, fixReadReport(1).ID
		escaped := strings.Repeat("<", MaxFixReportSummary)
		read := fixRead(3, map[string][]store.FeedbackReportLink{first: fixEvidenceLinks(first, MaxFixReportLinks), second: fixEvidenceLinks(second, 1)})
		read.Reports[0].Summary, read.Reports[1].Summary = escaped, escaped
		entries, truncated := FixReports(read)
		if got, want := fixEntryIDs(entries), []string{first, fixReadReport(2).ID}; !slices.Equal(got, want) || !truncated {
			t.Fatalf("entries %v, truncated %t; want %v, true", got, truncated, want)
		}
		if entries[0].Summary != escaped || entries[0].SummaryTruncated || len(entries[0].Links) != 0 || !entries[0].LinksTruncated {
			t.Fatalf("the escaped first entry: summary cut %t, links %d, links truncated %t", entries[0].SummaryTruncated, len(entries[0].Links), entries[0].LinksTruncated)
		}
		if entries[1].LinksTruncated {
			t.Fatal("the later entry lost links it never had")
		}
		if size := FixReportsBytes(entries); size > MaxFixReportsBytes {
			t.Fatalf("the field is %d bytes", size)
		}
		wire, err := json.Marshal(entries[:1])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(wire), strings.Repeat(`\u003c`, MaxFixReportSummary)) {
			t.Fatal("the summary is not escaped on the wire, so the case proves nothing")
		}
	})

	t.Run("each cause of fix_reports_truncated", func(t *testing.T) {
		for _, c := range []struct {
			name      string
			read      func() store.FixTaskFeedbackReports
			wantIDs   int
			wantFlag  bool
			wantLinks bool
		}{
			{"count only", func() store.FixTaskFeedbackReports { return fixRead(MaxFixReports+1, nil) }, MaxFixReports, true, false},
			{"bytes only", func() store.FixTaskFeedbackReports {
				read := fixRead(3, nil)
				for i := range read.Reports {
					read.Reports[i].Summary = strings.Repeat("<", MaxFixReportSummary)
				}
				return read
			}, 1, true, false},
			{"links only", func() store.FixTaskFeedbackReports {
				id := fixReadReport(0).ID
				return fixRead(2, map[string][]store.FeedbackReportLink{id: fixEvidenceLinks(id, MaxFixReportLinks)})
			}, 2, false, true},
		} {
			entries, truncated := FixReports(c.read())
			linksCut := false
			for _, entry := range entries {
				linksCut = linksCut || entry.LinksTruncated
			}
			if len(entries) != c.wantIDs || truncated != c.wantFlag || linksCut != c.wantLinks {
				t.Fatalf("%s: %d entries, truncated %t, links cut %t; want %d, %t, %t", c.name, len(entries), truncated, linksCut, c.wantIDs, c.wantFlag, c.wantLinks)
			}
			for i, entry := range entries {
				if entry.ID != fixReadReport(i).ID {
					t.Fatalf("%s: entry %d is %s, want ID order", c.name, i, entry.ID)
				}
			}
			if size := FixReportsBytes(entries); size > MaxFixReportsBytes {
				t.Fatalf("%s: the field is %d bytes", c.name, size)
			}
		}
	})
}

func requireJSON(t *testing.T, raw json.RawMessage, into any) {
	t.Helper()
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

// TestFixReportsReplyMessageEntry: a reply message's entry has the source
// reply_link, a null environment, its message_type, and fix_status
// no_environment with fix_merged false, and every other entry keeps the
// watcher shape with no message_type. A reply summary of 2,000 characters
// that are each escaped in JSON is cut to 1,000 and still fits the byte
// bound without its links, and the stored summary is not changed
// (component-feedback-reports invariants 34 and 35;
// feature-production-feedback-people PE-1 and PE-3).
func TestFixReportsReplyMessageEntry(t *testing.T) {
	read := fixRead(2, nil)
	reply := &read.Reports[1]
	reply.EnvironmentID, reply.Kind, reply.MessageType, reply.Service = "", store.FeedbackReportMessage, store.ReplyMessageRequest, ""
	reply.Origin = store.FeedbackReportOrigin{Source: store.FeedbackSourceReplyLink, Label: "reply_link"}
	stored := strings.Repeat("<\"\n", 667)[:2000]
	reply.Summary = stored
	read.Links[reply.ID] = []store.FeedbackReportLink{{ID: store.FeedbackReportLinkID(reply.ID, 1), ReportID: reply.ID, CrateID: "crate-1", State: store.FeedbackReportLinkConfirmed, Evidence: []store.FeedbackReportEvidence{}}}
	read.Crates["crate-1"] = store.FeedbackReportCrateRef{ID: "crate-1", Name: "Spring"}
	entries, truncated := FixReports(read)
	if truncated || len(entries) != 2 {
		t.Fatalf("%d entries, truncated %t", len(entries), truncated)
	}
	if bytes := FixReportsBytes(entries); bytes > MaxFixReportsBytes {
		t.Fatalf("the field holds %d bytes", bytes)
	}
	watcher, got := entries[0], entries[1]
	if got.Source != FixReportSourceReplyLink || got.MessageType != store.ReplyMessageRequest || got.Environment != "" ||
		got.FixStatus != (FixReportStatus{State: FixNoEnvironment}) || !got.SummaryTruncated || utf8.RuneCountInString(got.Summary) != MaxFixReportSummary {
		t.Fatalf("reply entry = %+v", got)
	}
	if reply.Summary != stored {
		t.Fatal("the stored summary changed")
	}
	if watcher.Source != FixReportSourceWatcher || watcher.MessageType != "" || watcher.Environment != "Production" || watcher.FixStatus != (FixReportStatus{State: FixNotLiveYet}) {
		t.Fatalf("watcher entry = %+v", watcher)
	}
	wire, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if environment, ok := decoded[1]["environment"]; !ok || environment != nil {
		t.Fatalf("reply environment = %v, want null", decoded[1]["environment"])
	}
	if decoded[1]["message_type"] != store.ReplyMessageRequest || decoded[1]["source"] != "reply_link" ||
		fmt.Sprint(decoded[1]["fix_status"]) != fmt.Sprint(map[string]any{"state": "no_environment", "fix_merged": false}) {
		t.Fatalf("reply wire = %v", decoded[1])
	}
	if _, ok := decoded[0]["message_type"]; ok || decoded[0]["environment"] != "Production" {
		t.Fatalf("watcher wire = %v", decoded[0])
	}
}
