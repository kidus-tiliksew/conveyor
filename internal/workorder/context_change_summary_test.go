package workorder

import (
	"strings"
	"testing"
)

func TestParseChangeSummary(t *testing.T) {
	t.Parallel()
	const diff = `diff --git a/added.go b/added.go
new file mode 100644
index 0000000..1111111
--- /dev/null
+++ b/added.go
@@ -0,0 +1,2 @@
+one
+two
diff --git a/deleted.go b/deleted.go
deleted file mode 100644
index 1111111..0000000
--- a/deleted.go
+++ /dev/null
@@ -1,2 +0,0 @@
-one
-two
diff --git a/modified.go b/modified.go
index 1111111..2222222 100644
--- a/modified.go
+++ b/modified.go
@@ -1,2 +1,3 @@
 same
-old
+new
+extra
diff --git a/old.go b/new.go
similarity index 80%
rename from old.go
rename to new.go
index 1111111..2222222 100644
--- a/old.go
+++ b/new.go
@@ -1 +1 @@
-old
+new
diff --git a/moved.go b/placed.go
similarity index 100%
rename from moved.go
rename to placed.go
diff --git a/source.go b/copy.go
similarity index 90%
copy from source.go
copy to copy.go
index 1111111..2222222 100644
--- a/source.go
+++ b/copy.go
@@ -1 +1,2 @@
 keep
+added
diff --git a/mode.sh b/mode.sh
old mode 100644
new mode 100755
diff --git a/hunks-mode.sh b/hunks-mode.sh
old mode 100644
new mode 100755
index 1111111..2222222
--- a/hunks-mode.sh
+++ b/hunks-mode.sh
@@ -1 +1 @@
-old
+new
diff --git a/image.png b/image.png
new file mode 100644
index 0000000..1111111
Binary files /dev/null and b/image.png differ
diff --git a/blob.bin b/blob.bin
old mode 100644
new mode 100755
Binary files a/blob.bin and b/blob.bin differ
diff --git "a/dir/tab\tname.txt" "b/dir/tab\tname.txt"
index 1111111..2222222 100644
--- "a/dir/tab\tname.txt"
+++ "b/dir/tab\tname.txt"
@@ -1 +1 @@
-a
+b
diff --git a/plus.go b/plus.go
index 1111111..2222222 100644
--- a/plus.go
+++ b/plus.go
@@ -1 +1,3 @@
-old
+++added line looks like a header
+--removed line looks like a header
\ No newline at end of file
`
	summary := ParseChangeSummary(diff)
	if summary.FileCount != len(summary.Files) || summary.FileCount != 12 {
		t.Fatalf("file count = %d, files = %d", summary.FileCount, len(summary.Files))
	}
	if summary.TotalBytes != len(diff) {
		t.Fatalf("total bytes = %d, want %d", summary.TotalBytes, len(diff))
	}
	want := []DiffChangeSummary{
		{Path: "added.go", Kind: "added", Added: 2, Removed: 0},
		{Path: "deleted.go", Kind: "deleted", Added: 0, Removed: 2},
		{Path: "modified.go", Kind: "modified", Added: 2, Removed: 1},
		{Path: "new.go", PreviousPath: "old.go", Kind: "renamed", Added: 1, Removed: 1},
		{Path: "placed.go", PreviousPath: "moved.go", Kind: "renamed", Added: 0, Removed: 0},
		{Path: "copy.go", PreviousPath: "source.go", Kind: "copied", Added: 1, Removed: 0},
		{Path: "mode.sh", Kind: "mode_changed", Added: 0, Removed: 0},
		{Path: "hunks-mode.sh", Kind: "modified", Added: 1, Removed: 1},
		{Path: "image.png", Kind: "added", Binary: true, Added: 0, Removed: 0},
		{Path: "blob.bin", Kind: "modified", Binary: true, Added: 0, Removed: 0},
		{Path: "dir/tab\tname.txt", Kind: "modified", Added: 1, Removed: 1},
		{Path: "plus.go", Kind: "modified", Added: 2, Removed: 1},
	}
	if len(summary.Files) != len(want) {
		t.Fatalf("files = %+v", summary.Files)
	}
	entries := parseDiffEntries(diff)
	for index, expected := range want {
		got := summary.Files[index]
		if got.Path != expected.Path || got.PreviousPath != expected.PreviousPath || got.Kind != expected.Kind || got.Binary != expected.Binary || got.Added != expected.Added || got.Removed != expected.Removed {
			t.Fatalf("file[%d] = %+v, want %+v", index, got, expected)
		}
		if got.PatchBytes != len(entries[index].text) || got.PatchBytes == 0 {
			t.Fatalf("file[%d] patch bytes = %d, text = %d", index, got.PatchBytes, len(entries[index].text))
		}
	}
}

func TestParseChangeSummaryInlineBoundary(t *testing.T) {
	t.Parallel()
	prefix := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n"
	exact := prefix + strings.Repeat("x", reviewDiffInlineLimit-len(prefix))
	if len(exact) != reviewDiffInlineLimit {
		t.Fatalf("fixture is %d bytes", len(exact))
	}
	if !ParseChangeSummary(exact).DiffInline {
		t.Fatal("32,768 bytes reported as not inline")
	}
	over := exact + "x"
	summary := ParseChangeSummary(over)
	if summary.DiffInline {
		t.Fatal("32,769 bytes reported as inline")
	}
	if summary.FileCount != 1 || summary.Files[0].Path != "a.go" {
		t.Fatalf("summary = %+v", summary)
	}
}
