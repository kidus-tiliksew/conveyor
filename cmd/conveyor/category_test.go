package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// categoryFactory serves both document lists one record per page, so every
// document after the first is found only on a later page.
type categoryFactory struct {
	requirements []string
	designs      []string
	categories   map[string]string
	writes       int
	failing      string
}

func (f *categoryFactory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut {
		var body struct {
			Category string `json:"category"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := strings.Split(r.URL.Path, "/")[3]
		f.writes++
		if id == f.failing {
			http.Error(w, "the store is unavailable", http.StatusInternalServerError)
			return
		}
		changed := f.categories[id] != body.Category
		f.categories[id] = body.Category
		_ = json.NewEncoder(w).Encode(map[string]any{"changed": changed})
		return
	}
	var rows []any
	switch r.URL.Path {
	case "/v1/requirements":
		for _, id := range f.requirements {
			rows = append(rows, map[string]any{"requirement": core.Requirement{ID: id}})
		}
	case "/v1/system-designs":
		for _, id := range f.designs {
			rows = append(rows, map[string]any{"document": core.SystemDesign{ID: id}})
		}
	default:
		http.NotFound(w, r)
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	w.Header().Set("X-Conveyor-Total", strconv.Itoa(len(rows)))
	_ = json.NewEncoder(w).Encode(rows[min(offset, len(rows)):min(offset+1, len(rows))])
}

func newCategoryFactory(t *testing.T) *categoryFactory {
	t.Helper()
	f := &categoryFactory{requirements: []string{"req-a", "req-b"}, designs: []string{"component-a", "component-b"}, categories: map[string]string{}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CONVEYOR_ADDR", server.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "category-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	return f
}

func applyCategories(t *testing.T, text string, flags ...string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "categories.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append([]string{"category", "apply", path}, flags...))
	err := root.Execute()
	return out.String(), err
}

func categoryEntryText(kind, id, category string) string {
	return fmt.Sprintf("  - kind: %s\n    id: %s\n    category: %q\n", kind, id, category)
}

func TestCategoryApplyChangesThenReportsUnchanged(t *testing.T) {
	f := newCategoryFactory(t)
	f.categories["req-b"] = "Old"
	file := "documents:\n" +
		categoryEntryText("requirement", "req-a", "Billing") +
		categoryEntryText("requirement", "req-b", "") +
		categoryEntryText("system_design", "component-b", "Tracking")

	out, err := applyCategories(t, file, "--dry-run")
	if err != nil || f.writes != 0 {
		t.Fatalf("dry run err=%v writes=%d\n%s", err, f.writes, out)
	}
	for _, want := range []string{"changed", "unchanged"} {
		out, err = applyCategories(t, file)
		if err != nil {
			t.Fatalf("apply: %v\n%s", err, out)
		}
		for _, document := range []string{"requirement req-a", "requirement req-b", "system_design component-b"} {
			expectPlanLine(t, out, document+":", ": "+want)
		}
	}
	if f.categories["req-a"] != "Billing" || f.categories["req-b"] != "" || f.categories["component-b"] != "Tracking" {
		t.Fatalf("categories = %v", f.categories)
	}
}

func TestCategoryApplyRefusesWholeFile(t *testing.T) {
	valid := categoryEntryText("requirement", "req-a", "Billing")
	for _, tc := range []struct {
		name, text string
		reported   []string
	}{
		{"unknown document", "documents:\n" + valid + categoryEntryText("requirement", "req-none", "Billing"), []string{"entry 2:"}},
		{"kind does not own the id", "documents:\n" + valid + categoryEntryText("system_design", "req-b", "Billing"), []string{"entry 2:"}},
		{"unknown kind", "documents:\n" + valid + categoryEntryText("decision", "DEC-1", "Billing"), []string{"entry 2:"}},
		{"duplicate", "documents:\n" + valid + valid, []string{"entry 2:"}},
		{"invalid values", "documents:\n" + valid + categoryEntryText("requirement", "req-b", strings.Repeat("x", 81)) + categoryEntryText("system_design", "component-a", " "), []string{"entry 2:", "entry 3:"}},
		{"missing category", "documents:\n" + valid + "  - kind: requirement\n    id: req-b\n", []string{"entry 2:"}},
		{"null category", "documents:\n" + valid + "  - kind: requirement\n    id: req-b\n    category: null\n", []string{"entry 2:"}},
		{"misspelled field", "documents:\n" + valid + "  - kind: requirement\n    id: req-b\n    categroy: Billing\n", nil},
		{"second YAML document", "documents:\n" + valid + "---\ndocuments: []\n", nil},
		{"no documents", "documents: []\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCategoryFactory(t)
			out, err := applyCategories(t, tc.text)
			if err == nil || f.writes != 0 {
				t.Fatalf("err=%v writes=%d\n%s", err, f.writes, out)
			}
			for _, prefix := range tc.reported {
				expectPlanLine(t, out, prefix)
			}
		})
	}
}

func TestCategoryApplyContinuesAfterFailedWrite(t *testing.T) {
	f := newCategoryFactory(t)
	f.failing = "req-a"
	out, err := applyCategories(t, "documents:\n"+categoryEntryText("requirement", "req-a", "Billing")+categoryEntryText("requirement", "req-b", "Billing"))
	if err == nil {
		t.Fatalf("apply with a failed write succeeded\n%s", out)
	}
	expectPlanLine(t, out, "requirement req-a: failed", "the store is unavailable")
	expectPlanLine(t, out, "requirement req-b: changed")
}
