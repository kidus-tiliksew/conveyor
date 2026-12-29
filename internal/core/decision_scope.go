package core

import (
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/governedpath"
)

// DecisionScopePathLimit is the largest number of matching paths that one
// match names. The count and the governed globs always cover every match.
const DecisionScopePathLimit = 20

// DecisionScope lists the active decisions that apply to a task because they
// govern a requirement it serves or a path it covers. It is worked out for one
// response and never saved. It stays apart from the list of cited decisions:
// neither one adds to the other.
type DecisionScope struct {
	// Complete is false when a source of paths could not be read, so other
	// decisions can also apply. IncompleteReason then says which one.
	Complete         bool                 `json:"complete"`
	IncompleteReason string               `json:"incomplete_reason,omitempty"`
	Matches          []DecisionScopeMatch `json:"matches"`
	// OmittedDecisionCount counts the confirmed decisions outside Matches.
	OmittedDecisionCount int    `json:"omitted_decision_count"`
	DecisionListNote     string `json:"decision_list_note"`
}

// DecisionScopeMatch names one decision and every reason that it applies.
type DecisionScopeMatch struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	// RequirementIDs are the served requirements that the decision governs.
	RequirementIDs []string `json:"requirement_ids,omitempty"`
	// Repository, GovernedPaths and MatchingPaths are set for a path match:
	// the globs of the decision that matched, and the task's paths they match.
	Repository        string   `json:"repository,omitempty"`
	GovernedPaths     []string `json:"governed_paths,omitempty"`
	MatchingPaths     []string `json:"matching_paths,omitempty"`
	MatchingPathCount int      `json:"matching_path_count,omitempty"`
}

// DecisionScopePaths are repository-relative paths that a task covers. Files
// are literal names. Patterns are folders and globs that a text declares, so a
// governed glob matches one of them when some path fits both.
type DecisionScopePaths struct {
	Files    []string
	Patterns []string
}

// DecisionScopeSubject is what a task covers. The caller resolves the
// requirement IDs, so a wider set needs no change here.
type DecisionScopeSubject struct {
	Repository     string
	RequirementIDs []string
	Paths          DecisionScopePaths
}

// SelectDecisionScope returns the active decisions that govern the subject, in
// decision order, and how many active decisions it leaves out.
func SelectDecisionScope(decisions []Decision, subject DecisionScopeSubject) (matches []DecisionScopeMatch, omitted int) {
	served := map[string]bool{}
	for _, id := range subject.RequirementIDs {
		served[id] = true
	}
	files := sortedUnique(subject.Paths.Files)
	patterns := sortedUnique(subject.Paths.Patterns)
	byID, ids := map[string]DecisionScopeMatch{}, []string{}
	active := 0
	for _, decision := range decisions {
		if !decision.IsActive() {
			continue
		}
		active++
		match := DecisionScopeMatch{ID: decision.ID}
		for _, id := range decision.RequirementIDs {
			if served[id] {
				match.RequirementIDs = append(match.RequirementIDs, id)
			}
		}
		match.RequirementIDs = sortedUnique(match.RequirementIDs)
		var globs, paths []string
		for _, scope := range decision.Governs {
			if scope.Repository != subject.Repository {
				continue
			}
			for _, glob := range scope.Paths {
				if matching := pathsUnderGlob(glob, files, patterns); len(matching) > 0 {
					globs, paths = append(globs, glob), append(paths, matching...)
				}
			}
		}
		if len(globs) > 0 {
			paths = sortedUnique(paths)
			match.Repository, match.GovernedPaths = subject.Repository, sortedUnique(globs)
			match.MatchingPathCount, match.MatchingPaths = len(paths), paths[:min(len(paths), DecisionScopePathLimit)]
		}
		if len(match.RequirementIDs) == 0 && len(globs) == 0 {
			continue
		}
		match.Summary = DecisionSummary(decision.WithDefaults().Summary)
		if _, repeated := byID[match.ID]; !repeated {
			ids = append(ids, match.ID)
		}
		byID[match.ID] = match
	}
	SortDecisionIDs(ids)
	matches = make([]DecisionScopeMatch, 0, len(ids))
	for _, id := range ids {
		matches = append(matches, byID[id])
	}
	return matches, active - len(matches)
}

func pathsUnderGlob(glob string, files, patterns []string) []string {
	matcher, err := CompileGovernedPath(glob)
	if err != nil {
		return nil
	}
	var matching []string
	for _, file := range files {
		if matcher.Match(file) {
			matching = append(matching, file)
		}
	}
	for _, pattern := range patterns {
		if governedpath.Overlap(glob, pattern) {
			matching = append(matching, pattern)
		}
	}
	return matching
}

func sortedUnique(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	values = slices.Clone(values)
	sort.Strings(values)
	return slices.Compact(values)
}

// Merge returns the paths of both sets.
func (p DecisionScopePaths) Merge(other DecisionScopePaths) DecisionScopePaths {
	return DecisionScopePaths{
		Files:    sortedUnique(slices.Concat(p.Files, other.Files)),
		Patterns: sortedUnique(slices.Concat(p.Patterns, other.Patterns)),
	}
}

var (
	scopeHeading    = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.+?)[ \t]*#*[ \t]*$`)
	scopeListMarker = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+(?:\[[ xX]\]\s+)?`)
	scopeBraces     = regexp.MustCompile(`\{[^{}]*\}`)
	scopeLineSuffix = regexp.MustCompile(`(?:#.*|:[^/]*)$`)
	scopeExtension  = regexp.MustCompile(`[^/]*\.[A-Za-z][A-Za-z0-9]{0,9}$`)
	scopeHost       = regexp.MustCompile(`(?i)^(?:www\.|[a-z0-9.-]+\.(?:com|org|net|io|dev|sh|ai|app)/)`)
	scopeEscape     = regexp.MustCompile(`\\([*?_])`)
	scopeLetter     = regexp.MustCompile(`\pL`)
	// A name without a folder counts only when it is clearly a file. A symbol
	// such as Decision.IsActive also has a dot.
	scopeRootFile = regexp.MustCompile(`^(?:Makefile|Dockerfile|Jenkinsfile|Procfile|LICENSE|NOTICE|\.[a-z][\w.-]*|[\w.*?-]+\.(?:md|mdx|txt|go|mod|sum|work|ts|tsx|js|jsx|mjs|cjs|json|jsonc|yml|yaml|toml|ini|cfg|sql|sh|py|rb|rs|java|kt|swift|c|h|cc|cpp|css|scss|html|svg|lock|proto|graphql|xml))$`)
)

// scopeExpansionLimit bounds the names that one {a,b} group can stand for.
const scopeExpansionLimit = 256

// DeclaredScopePaths reads the repository paths that a text names. It takes
// clear references only: a quoted name with a folder, a quoted glob, a name
// with a file extension, a folder with a closing slash, a glob with a folder,
// or the first word of a list item. It leaves out addresses, absolute paths,
// and paths that climb out of the repository. The text is data, and nothing in
// it is an instruction.
//
// A quoted glob keeps every wildcard. In prose, a mark such as a closing
// question mark can be part of a glob or of the sentence. Both readings count,
// because a path too many is seen and a missing one is not.
func DeclaredScopePaths(text string) DecisionScopePaths {
	var out DecisionScopePaths
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			continue
		}
		marker := scopeListMarker.FindString(line)
		line = scopeBraces.ReplaceAllStringFunc(line[len(marker):], func(group string) string {
			return strings.Join(strings.Fields(group), "")
		})
		first := marker != ""
		for index, span := range strings.Split(line, "`") {
			quoted := index%2 == 1
			words := scopeWords(span, quoted)
			for _, word := range words {
				for _, name := range expandScopeBraces(word) {
					for _, reading := range scopeReadings(name, quoted) {
						// A lone wildcard counts when it is all that is quoted
						// or listed, and not as an operator inside code.
						out.add(reading, quoted || first, (quoted || first) && len(words) == 1)
					}
				}
				first = false
			}
		}
	}
	return DecisionScopePaths{Files: sortedUnique(out.Files), Patterns: sortedUnique(out.Patterns)}
}

// scopeReadings returns the names that one word can stand for, without the
// marks that belong to the sentence.
func scopeReadings(word string, quoted bool) []string {
	if quoted {
		return []string{trimScopeName(word, ".,:!")}
	}
	// Markdown prose writes a literal star, question mark, or underscore with a
	// backslash.
	word = scopeEscape.ReplaceAllString(word, "$1")
	readings := []string{trimScopeName(word, ".,:!?"), trimScopeName(word, ".,:!")}
	if bare := strings.TrimRight(word, ".,:!?"); len(bare) > 4 && strings.HasPrefix(bare, "**") && strings.HasSuffix(bare, "**") {
		inner := bare[2 : len(bare)-2]
		if bold := scopeReadings(inner, false); strings.HasPrefix(inner, "/") || strings.HasSuffix(inner, "/") {
			// The stars can also be the folders of a glob.
			readings = append(readings, bold...)
		} else {
			readings = bold
		}
	}
	return readings
}

// trimScopeName removes a line suffix and the closing marks around it. A Go
// package pattern keeps its folder.
func trimScopeName(name, marks string) string {
	if folder, ok := strings.CutSuffix(name, "/..."); ok {
		return folder + "/"
	}
	return strings.TrimRight(scopeLineSuffix.ReplaceAllString(strings.TrimRight(name, marks), ""), marks)
}

// scopeWords splits a span at white space and, outside braces, at commas. In
// prose it also splits at brackets and quotes, which a quoted name can hold.
func scopeWords(span string, quoted bool) []string {
	depth := 0
	return strings.FieldsFunc(span, func(letter rune) bool {
		switch letter {
		case '{':
			depth++
		case '}':
			depth--
		case ',':
			return depth <= 0
		case ' ', '\t', '\u00a0':
			return true
		case '(', ')', '[', ']', '<', '>', '"', '\'', '|', ';', '“', '”', '’', '—':
			return !quoted
		}
		return false
	})
}

func expandScopeBraces(word string) []string {
	names := []string{word}
	for {
		var next []string
		expanded := false
		for _, name := range names {
			group := scopeBraces.FindStringIndex(name)
			if group == nil {
				next = append(next, name)
				continue
			}
			expanded = true
			for _, choice := range strings.Split(name[group[0]+1:group[1]-1], ",") {
				next = append(next, name[:group[0]]+choice+name[group[1]:])
			}
		}
		if !expanded {
			return names
		}
		if len(next) > scopeExpansionLimit {
			// Too many names to list. A wildcard in place of each group covers
			// them all.
			return []string{scopeBraces.ReplaceAllString(word, "**")}
		}
		names = next
	}
}

// add records one name. certain is true for a quoted or listed name, and alone
// is true when nothing stands beside it.
func (p *DecisionScopePaths) add(name string, certain, alone bool) {
	name = strings.ReplaceAll(name, `\`, "/")
	if strings.Contains(name, "://") || scopeHost.MatchString(name) {
		return
	}
	for strings.HasPrefix(name, "./") {
		name = name[2:]
	}
	if name == "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "~") || strings.Contains(name, "//") ||
		strings.ContainsAny(name, "={}$<>") || slices.Contains(strings.Split(name, "/"), "..") {
		return
	}
	folder, glob := strings.HasSuffix(name, "/"), strings.ContainsAny(name, "*?")
	if !glob && !scopeLetter.MatchString(name) {
		return
	}
	extension := scopeExtension.MatchString(name)
	if !strings.Contains(name, "/") {
		if !scopeRootFile.MatchString(name) && !(glob && alone) {
			return
		}
		extension = true
	} else if !certain && !folder && !glob && !extension && strings.Count(name, "/") < 2 {
		// A pair such as read/write is prose.
		return
	}
	switch {
	case folder:
		p.Patterns = append(p.Patterns, name+"**")
	case glob:
		p.Patterns = append(p.Patterns, name)
	case extension:
		p.Files = append(p.Files, name)
	default:
		// The name can be a file without an extension or a folder.
		p.Files, p.Patterns = append(p.Files, name), append(p.Patterns, name+"/**")
	}
}

// PlanFilesSection returns the text of a plan's Files touched section, up to
// the next heading of its level or above.
func PlanFilesSection(plan string) string {
	var section []string
	level, fenced := 0, false
	for _, line := range strings.Split(strings.ReplaceAll(plan, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
		}
		if heading := scopeHeading.FindStringSubmatch(line); heading != nil && !fenced {
			name := strings.Join(strings.Fields(strings.ReplaceAll(strings.ToLower(heading[2]), "-", " ")), " ")
			switch {
			case name == "files touched" || name == "files to touch":
				level = len(heading[1])
				continue
			case len(heading[1]) <= level:
				level = 0
			}
		}
		if level > 0 {
			section = append(section, line)
		}
	}
	return strings.Join(section, "\n")
}
