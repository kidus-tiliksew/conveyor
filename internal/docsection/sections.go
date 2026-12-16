package docsection

import (
	"strconv"
	"strings"
)

// Section is one non-overlapping span of a document version, from its heading
// through the next recognized heading. ID is the source-order ordinal (s0,
// s1, ...), scoped to the selected immutable version, so duplicate headings
// never collide. Heading is the heading text without its markers. The
// preamble heading is empty. Level is 2 or 3, or 0 for the preamble. Start and End
// are byte offsets into the cleaned content Parse returns.
type Section struct {
	ID, Heading string
	Level       int
	Start, End  int
}

// Parse replaces invalid UTF-8 with U+FFFD, the same replacement the document
// cache used before this package owned the split, then splits Markdown at ATX
// level-two and level-three headings outside backtick or tilde code fences.
// Concatenating the returned spans reproduces the cleaned content: bytes
// before the first heading are one section with an empty heading, a
// heading-free document is one section, and empty content has none. Deeper
// and shallower headings stay inside their section, and an unclosed fence
// runs to the end of the document.
func Parse(content string) (string, []Section) {
	content = strings.ToValidUTF8(content, "\uFFFD")
	return content, split(content)
}

func split(content string) []Section {
	sections := []Section{}
	add := func(start, end, level int, heading string) {
		sections = append(sections, Section{ID: "s" + strconv.Itoa(len(sections)), Heading: heading, Level: level, Start: start, End: end})
	}
	var fenceChar byte
	fenceLength, sectionStart, sectionLevel, sectionHeading := 0, 0, 0, ""
	for lineStart := 0; lineStart < len(content); {
		lineEnd := len(content)
		if newline := strings.IndexByte(content[lineStart:], '\n'); newline >= 0 {
			lineEnd = lineStart + newline + 1
		}
		line := strings.TrimSuffix(strings.TrimSuffix(content[lineStart:lineEnd], "\n"), "\r")
		switch {
		case fenceLength > 0:
			if closesFence(line, fenceChar, fenceLength) {
				fenceLength = 0
			}
		default:
			if char, length, ok := opensFence(line); ok {
				fenceChar, fenceLength = char, length
			} else if level, heading, ok := parseHeading(line); ok {
				if lineStart > sectionStart {
					add(sectionStart, lineStart, sectionLevel, sectionHeading)
				}
				sectionStart, sectionLevel, sectionHeading = lineStart, level, heading
			}
		}
		lineStart = lineEnd
	}
	if len(content) > sectionStart {
		add(sectionStart, len(content), sectionLevel, sectionHeading)
	}
	return sections
}

func indent(line string) (string, bool) {
	rest := strings.TrimLeft(line, " ")
	if len(line)-len(rest) > 3 || strings.HasPrefix(rest, "\t") {
		return "", false
	}
	return rest, true
}

func opensFence(line string) (byte, int, bool) {
	rest, ok := indent(line)
	if !ok || rest == "" || (rest[0] != '`' && rest[0] != '~') {
		return 0, 0, false
	}
	length := 0
	for length < len(rest) && rest[length] == rest[0] {
		length++
	}
	if length < 3 || (rest[0] == '`' && strings.Contains(rest[length:], "`")) {
		return 0, 0, false
	}
	return rest[0], length, true
}

func closesFence(line string, char byte, length int) bool {
	rest, ok := indent(line)
	if !ok {
		return false
	}
	run := 0
	for run < len(rest) && rest[run] == char {
		run++
	}
	return run >= length && strings.Trim(rest[run:], " \t") == ""
}

func parseHeading(line string) (int, string, bool) {
	rest, ok := indent(line)
	if !ok {
		return 0, "", false
	}
	level := 0
	for level < len(rest) && rest[level] == '#' {
		level++
	}
	if (level != 2 && level != 3) || (level < len(rest) && rest[level] != ' ' && rest[level] != '\t') {
		return 0, "", false
	}
	heading := strings.Trim(rest[level:], " \t")
	trimmed := strings.TrimRight(heading, "#")
	if trimmed == "" {
		return level, "", true
	}
	if len(trimmed) < len(heading) && strings.ContainsAny(trimmed[len(trimmed)-1:], " \t") {
		heading = strings.TrimRight(trimmed, " \t")
	}
	return level, heading, true
}
