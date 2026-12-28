// Package docs exposes the documentation that Conveyor's binaries serve. The
// Markdown files stay the only authored source, so a binary cannot carry other
// rules than the ones people read.
package docs

import _ "embed"

// WritingGuide is the one guide to writing requirements, designs, and
// decisions.
//
//go:embed writing-documents.md
var WritingGuide string
