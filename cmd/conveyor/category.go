package main

// Bulk category assignment for requirements and System Designs. The whole file
// is checked against the server's documents before the first write, so a wrong
// line changes nothing.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/spf13/cobra"
)

const (
	categoryKindRequirement  = "requirement"
	categoryKindSystemDesign = "system_design"
)

type categoryFile struct {
	Documents []categoryEntry `yaml:"documents"`
}

type categoryEntry struct {
	Kind string `yaml:"kind"`
	ID   string `yaml:"id"`
	// Category is a pointer so a missing or null value is refused instead of
	// clearing the document's category.
	Category *string `yaml:"category"`
}

func categoryCmd() *cobra.Command {
	command := &cobra.Command{
		Use:   "category",
		Short: "Set the categories of requirements and System Designs",
	}
	var dryRun bool
	apply := &cobra.Command{
		Use:   "apply <file>",
		Short: "Set document categories from a YAML file",
		Long: "Set document categories from a YAML file:\n\n" +
			"  documents:\n" +
			"    - kind: requirement\n" +
			"      id: req-260101-abc123\n" +
			"      category: Billing\n" +
			"    - kind: system_design\n" +
			"      id: component-tracking\n" +
			"      category: Tracking\n\n" +
			"apply checks every entry first and changes nothing when any entry is wrong.\n" +
			"An empty category clears a requirement. A System Design always keeps a category.\n" +
			"Your credential needs the confirm documents capability.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCategoryApply(cmd.Context(), args[0], dryRun, newPlanAPI(), cmd.OutOrStdout())
		},
	}
	apply.Flags().BoolVar(&dryRun, "dry-run", false, "check the file and change nothing")
	command.AddCommand(apply)
	return command
}

func runCategoryApply(ctx context.Context, path string, dryRun bool, api *planAPI, out io.Writer) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("category apply: %w", err)
	}
	var file categoryFile
	if err := decodePlanYAML(string(data), &file); err != nil {
		return fmt.Errorf("category apply: %s: %w; nothing changed", path, err)
	}
	if len(file.Documents) == 0 {
		return fmt.Errorf("category apply: %s lists no documents under `documents`", path)
	}
	requirements, err := api.requirements(ctx)
	if err != nil {
		return fmt.Errorf("category apply: list requirements: %w; nothing changed", err)
	}
	designs, err := api.systemDesigns(ctx)
	if err != nil {
		return fmt.Errorf("category apply: list System Designs: %w; nothing changed", err)
	}
	known := map[[2]string]bool{}
	for _, requirement := range requirements {
		known[[2]string{categoryKindRequirement, requirement.ID}] = true
	}
	for _, design := range designs {
		known[[2]string{categoryKindSystemDesign, design.ID}] = true
	}

	var problems []string
	listed := map[[2]string]int{}
	for index, entry := range file.Documents {
		number := index + 1
		problem := func(format string, args ...any) {
			problems = append(problems, fmt.Sprintf("entry %d: ", number)+fmt.Sprintf(format, args...))
		}
		if entry.Kind != categoryKindRequirement && entry.Kind != categoryKindSystemDesign {
			problem("unknown kind %q; use %s or %s", entry.Kind, categoryKindRequirement, categoryKindSystemDesign)
			continue
		}
		key := [2]string{entry.Kind, entry.ID}
		if first, seen := listed[key]; seen {
			problem("%s %q is already listed in entry %d", entry.Kind, entry.ID, first)
		} else {
			listed[key] = number
			if !known[key] {
				problem("unknown %s %q", entry.Kind, entry.ID)
			}
		}
		if entry.Category == nil {
			problem("category is required")
		} else if _, err := core.NormalizeDocumentCategory(*entry.Category, entry.Kind == categoryKindSystemDesign); err != nil {
			problem("%v", err)
		}
	}
	if len(problems) > 0 {
		for _, problem := range problems {
			if _, err := fmt.Fprintln(out, problem); err != nil {
				return err
			}
		}
		return fmt.Errorf("category apply: %d problem(s) in %s; nothing changed", len(problems), path)
	}
	if dryRun {
		_, err := fmt.Fprintf(out, "%d entries are valid; nothing changed\n", len(file.Documents))
		return err
	}

	failed := 0
	for _, entry := range file.Documents {
		result, err := putCategory(ctx, api, entry)
		if err != nil {
			failed++
			result = "failed: " + err.Error()
		}
		if _, err := fmt.Fprintf(out, "%s %s: %s\n", entry.Kind, entry.ID, result); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("category apply: %d of %d documents failed", failed, len(file.Documents))
	}
	return nil
}

// putCategory sends one checked entry and reports "changed" or "unchanged".
func putCategory(ctx context.Context, api *planAPI, entry categoryEntry) (string, error) {
	route := "/v1/requirements/"
	if entry.Kind == categoryKindSystemDesign {
		route = "/v1/system-designs/"
	}
	body, err := json.Marshal(map[string]string{"category": *entry.Category})
	if err != nil {
		return "", err
	}
	var answer struct {
		Changed bool `json:"changed"`
	}
	if err := api.send(ctx, http.MethodPut, route+planEscape(entry.ID)+"/category", "application/json", body, &answer); err != nil {
		return "", err
	}
	if answer.Changed {
		return "changed", nil
	}
	return "unchanged", nil
}
