package core

import "strings"

// TaskSourceAutoFix is the source of a fix task that Conveyor filed by itself for
// a watcher's report.
const TaskSourceAutoFix = "auto_fix"

// TaskSourceNamesAutoFix reports whether a source claims to be an automatic fix,
// in any letter case. Only the system files such a task, so every other intake
// refuses the source.
func TaskSourceNamesAutoFix(source string) bool {
	name, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(source)), ":")
	return strings.TrimSpace(name) == TaskSourceAutoFix
}
